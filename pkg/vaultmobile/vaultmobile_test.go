package vaultmobile

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
	"weak"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
	"github.com/google/uuid"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// workspace is one owner's workspace with a file, its witness, and what the server serves.
type workspace struct {
	cfg      vaulttest.Config
	server   *vaulttest.ServedTransport // one server: it keeps the record the phone writes
	file     string
	manifest []byte
	body     []byte // ciphertext
	id       *vaultclient.Identity
}

func newWorkspace(t *testing.T, plain []byte) *workspace {
	t.Helper()
	now, org, user := time.Now(), uuid.NewString(), uuid.NewString()
	witness, seen, id := must(hybridsig.Generate()), must(hybridsig.Generate()), must(vaultclient.GenerateIdentity())
	key := base64.StdEncoding.EncodeToString(witness.Public().Bytes())
	ml, ed := seen.Seeds()
	s := must(vaultclient.NewSession(user, org, id))
	records := []vault.Record{must(s.CreateVault(vault.Workspace))}
	name := records[0].Vault
	members := vault.Head{Log: records[0].Link().Hash(), Sequence: 1, Hash: records[0].Link().Hash()}
	checkpoint := func(h vault.Head) vault.Checkpoint { return must(vault.SignCheckpoint(witness, h, now, 0)) }
	w := &workspace{id: id, file: uuid.NewString(), cfg: vaulttest.Config{Org: org, User: user, Device: uuid.NewString(), Kind: vault.Workspace, WitnessKey: key,
		SeenWitnessKey: base64.StdEncoding.EncodeToString(seen.Public().Bytes()),
		Invite:         vaultclient.Invitation{Vault: name, Owner: vaultclient.MemberPin{User: user, Fingerprint: id.PublicKey().Fingerprint()}},
		Keys:           map[string]vaultclient.MemberKey{user: id.PublicKey()}}}
	w.cfg.Identity.Recipient, w.cfg.Identity.ML, w.cfg.Identity.Ed = id.Secrets()
	must(s.OpenHistory(vaultclient.HistoryInput{Kind: vault.Workspace, Invite: w.cfg.Invite, Records: records, Keys: w.cfg.Keys, FirstOpen: true, WitnessKey: key, Checkpoint: checkpoint(members)}))

	tree, feed, head := vaultclient.NewTree(name), []vault.FeedEntry(nil), vault.FeedGenesis(members.Log, 0)
	push := func(e vault.FeedEntry) {
		e.Seq = int64(len(feed) + 1)
		if err := s.VerifyFeed(tree, []vault.FeedEntry{e}); err != nil {
			t.Fatal(err)
		}
		link, _ := vault.FeedLink(members.Log, 0, head, e)
		feed, head = append(feed, e), vault.Head{Log: vault.FeedLog(members.Log, 0), Sequence: link.Sequence, Hash: link.Hash()}
	}
	op := must(s.SignTreeChange(tree, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FileItem, Item: w.file, Name: "Plan.txt"}))
	push(vault.FeedEntry{Op: &op})
	sealed := must(s.SealRevision(vaultclient.RevisionInput{File: w.file, Number: 1, Body: plain}))
	manifest := must(s.SignRevision(tree, sealed.Manifest))
	push(vault.FeedEntry{Revision: &manifest})
	w.manifest, w.body = must(json.Marshal(manifest)), sealed.Body
	w.server = must(vaulttest.NewServedTransport(vaulttest.Served{Membership: records, MembershipCheckpoint: checkpoint(members), Feed: feed, Checkpoints: map[string]vault.Checkpoint{head.Log: checkpoint(head)},
		Seen: &vaulttest.SeenServed{WitnessML: ml, WitnessEd: ed}}))
	return w
}

// open is one check of the workspace by an account over store.
func (w *workspace) open(t *testing.T, store Floors) (*Account, *Vault) {
	t.Helper()
	a, err := OpenAccount(sealedIdentity(w.cfg), store)
	if err != nil {
		t.Fatal(err)
	}
	out, v, err := a.check(w.cfg, w.server, nil)
	if err != nil || v == nil || out.Code != vaulttest.OK {
		t.Fatalf("%+v, %v", out, err)
	}
	return a, v
}

func (w *workspace) stored(t *testing.T, body []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "body")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestOpenFile(t *testing.T) {
	t.Parallel()
	plain := make([]byte, 5<<19+7) // over two whole reads
	for i := range plain {
		plain[i] = byte(i * 13 >> 5)
	}
	w := newWorkspace(t, plain)
	a, v := w.open(t, &memory{})
	var items []Item
	if err := json.Unmarshal(must(v.List("")), &items); err != nil || len(items) != 1 || items[0].Name != "Plan.txt" || items[0].Latest != 1 || *items[0].Size != int64(len(plain)) {
		t.Fatalf("%+v, %v", items, err)
	}
	f, err := v.OpenFile(w.file, 1, w.manifest, w.stored(t, w.body))
	if err != nil || f.Size() != int64(len(plain)) {
		t.Fatal(f, err)
	}
	var got []byte
	for {
		b, err := f.Read(int64(len(got)), 1<<40)
		if err != nil || len(b) > maxRead {
			t.Fatal(len(b), err)
		}
		if len(b) == 0 {
			break
		}
		got = append(got, b...)
	}
	if !bytes.Equal(got, plain) {
		t.Fatal("other contents")
	}
	if b, err := f.Read(70000, 10); err != nil || !bytes.Equal(b, plain[70000:70010]) {
		t.Fatal(b, err)
	}
	for _, r := range [][2]int64{{-1, 1}, {0, -1}} {
		if _, err := f.Read(r[0], r[1]); err == nil {
			t.Errorf("read %v", r)
		}
	}

	changed := slices.Clone(w.body)
	changed[len(changed)/2] ^= 1
	for name, open := range map[string]func() (*File, error){
		"a changed byte":          func() (*File, error) { return v.OpenFile(w.file, 1, w.manifest, w.stored(t, changed)) },
		"a part of it":            func() (*File, error) { return v.OpenFile(w.file, 1, w.manifest, w.stored(t, w.body[:len(w.body)/2])) },
		"another version":         func() (*File, error) { return v.OpenFile(w.file, 2, w.manifest, w.stored(t, w.body)) },
		"another file":            func() (*File, error) { return v.OpenFile(uuid.NewString(), 1, w.manifest, w.stored(t, w.body)) },
		"no manifest":             func() (*File, error) { return v.OpenFile(w.file, 1, []byte("{}"), w.stored(t, w.body)) },
		"a damaged manifest":      func() (*File, error) { return v.OpenFile(w.file, 1, []byte("{"), w.stored(t, w.body)) },
		"a file that isn't there": func() (*File, error) { return v.OpenFile(w.file, 1, w.manifest, filepath.Join(t.TempDir(), "none")) },
	} {
		if f, err := open(); err == nil || f != nil {
			t.Errorf("%s was opened", name)
		}
	}

	second := must(v.OpenFile(w.file, 1, w.manifest, w.stored(t, w.body)))
	second.Close()
	second.Close()
	if _, err := second.Read(0, 1); !errors.Is(err, errClosed) {
		t.Errorf("a closed file: %v", err)
	}
	a.Close()
	_, readErr := f.Read(0, 1)
	_, listErr := v.List("")
	_, versionsErr := v.Versions(w.file)
	_, openErr := v.OpenFile(w.file, 1, w.manifest, w.stored(t, w.body))
	_, _, checkErr := a.check(w.cfg, w.server, nil)
	for name, err := range map[string]error{"read": readErr, "list": listErr, "versions": versionsErr, "open": openErr, "check": checkErr} {
		if !errors.Is(err, errClosed) {
			t.Errorf("%s after Close: %v", name, err)
		}
	}
	f.Close()
}

// closing is a served workspace whose account closes while the check runs.
type closing struct {
	*vaulttest.ServedTransport
	a *Account
}

func (c closing) Feed() ([]vault.FeedEntry, error) {
	c.a.Close()
	return c.ServedTransport.Feed()
}

type panics struct{ vaulttest.Transport }

func TestCheckEndsSafely(t *testing.T) {
	t.Parallel()
	w := newWorkspace(t, []byte("text"))
	a := must(OpenAccount(sealedIdentity(w.cfg), &memory{}))
	if _, v, err := a.check(w.cfg, panics{}, nil); err == nil || v != nil {
		t.Errorf("a panic: %v", err)
	}
	bad := w.cfg
	bad.Device = "phone"
	if _, v, err := a.check(bad, w.server, nil); err == nil || v != nil {
		t.Error("a check without a device")
	}
	if _, v, err := a.check(w.cfg, w.server, nil); err != nil || v == nil {
		t.Errorf("the check after them: %v", err)
	}
	if _, v, err := a.check(w.cfg, closing{w.server, a}, nil); !errors.Is(err, errClosed) || v != nil {
		t.Errorf("closed while it ran: %v", err)
	}
}

func TestFloors(t *testing.T) {
	t.Parallel()
	w := newWorkspace(t, []byte("text"))
	store := &memory{}
	w.open(t, store)
	if store.saves == 0 {
		t.Fatal("no floor was stored")
	}
	good := slices.Clone(store.data)

	// The same server state still opens; one without its last entry does not, after a new start too.
	w.open(t, store)
	w.server.Served.Feed = w.server.Served.Feed[:1]
	a := must(OpenAccount(sealedIdentity(w.cfg), store))
	if out, v, err := a.check(w.cfg, w.server, nil); err != nil || v != nil || out.Code != vaulttest.RolledBack {
		t.Errorf("an older feed: %+v, %v", out, err)
	}

	var file floorsFile
	if err := json.Unmarshal(good, &file); err != nil {
		t.Fatal(err)
	}
	with := func(change func(*floorsFile)) []byte {
		f := file
		change(&f)
		return must(json.Marshal(f))
	}
	for name, data := range map[string][]byte{
		"damaged":                good[:len(good)-2],
		"empty":                  []byte("{}"),
		"null":                   []byte("null"),
		"another account's":      with(func(f *floorsFile) { f.User = uuid.NewString() }),
		"another organisation's": with(func(f *floorsFile) { f.Org = uuid.NewString() }),
		"a newer version's":      with(func(f *floorsFile) { f.Version = 2 }),
		"without its values":     with(func(f *floorsFile) { f.Values = nil }),
	} {
		if _, err := OpenAccount(sealedIdentity(w.cfg), &memory{data: data}); err == nil {
			t.Errorf("a record that is %s was taken", name)
		}
	}
	if _, err := OpenAccount(sealedIdentity(w.cfg), &memory{fail: errors.New("locked")}); err == nil {
		t.Error("a store that can't be read was taken as empty")
	}
}

func TestFloorsFailedSave(t *testing.T) {
	t.Parallel()
	w := newWorkspace(t, []byte("text"))
	store := &memory{}
	a := must(OpenAccount(sealedIdentity(w.cfg), store))
	store.fail = errors.New("full")
	if _, v, err := a.check(w.cfg, w.server, nil); err == nil || v != nil {
		t.Fatalf("shown without its floor: %v", err)
	}
	if keys := must(a.floors.Keys("")); len(keys) != 0 || len(store.data) != 0 {
		t.Errorf("a failed save left %v", keys)
	}
	store.fail = nil
	if _, v, err := a.check(w.cfg, w.server, nil); err != nil || v == nil {
		t.Errorf("the check after it: %v", err)
	}
}

func TestRestoreIdentity(t *testing.T) {
	t.Parallel()
	org, user := uuid.NewString(), uuid.NewString()
	id := must(vaultclient.GenerateIdentity())
	key := must(vaultclient.GenerateRecoveryKey())
	upload := must(json.Marshal(must(vaultclient.RegisterRecovery(org, user, id, key))))
	print := id.PublicKey().Fingerprint()
	sealed, err := restoreIdentity(org, user, key.String(), upload, print)
	if err != nil {
		t.Fatal(err)
	}
	a, err := OpenAccount(sealed, &memory{})
	if err != nil || must(a.secrets().Identity()).PublicKey().Fingerprint() != print {
		t.Fatal(err)
	}
	other := must(vaultclient.GenerateRecoveryKey()).String()
	for name, c := range map[string]struct {
		org, user, key string
		upload         []byte
		print          string
	}{
		"another key":          {org, user, other, upload, print},
		"another account":      {org, uuid.NewString(), key.String(), upload, print},
		"another organisation": {uuid.NewString(), user, key.String(), upload, print},
		"another fingerprint":  {org, user, key.String(), upload, "x"},
		"no fingerprint":       {org, user, key.String(), upload, ""},
		"no copy":              {org, user, key.String(), nil, print},
	} {
		if out, err := restoreIdentity(c.org, c.user, c.key, c.upload, c.print); err == nil || out != nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// Two accounts over one store, as after a sign-out and a new sign-in while a check still runs: neither
// writes over floors it has not read.
func TestFloorsOfTwoAccounts(t *testing.T) {
	t.Parallel()
	w := newWorkspace(t, []byte("text"))
	store := &memory{}
	a, b := must(OpenAccount(sealedIdentity(w.cfg), store)), must(OpenAccount(sealedIdentity(w.cfg), store))
	put := func(x *Account, key string) error {
		return x.floors.Update(map[string][]byte{key: []byte(key)}, nil)
	}
	if err := put(a, "a"); err != nil {
		t.Fatal(err)
	}
	if err := put(b, "b"); !errors.Is(err, errFloorsMoved) {
		t.Fatalf("written over: %v", err)
	}
	if same, err := b.floors.current(); same || err != nil {
		t.Fatalf("still current: %v", err)
	}
	if err := b.floors.refresh(); err != nil {
		t.Fatal(err)
	}
	if err := put(b, "b"); err != nil {
		t.Fatal(err)
	}
	if keys := must(must(OpenAccount(sealedIdentity(w.cfg), store)).floors.Keys("")); !slices.Equal(keys, []string{"a", "b"}) {
		t.Fatalf("stored %v", keys)
	}
	store.data = nil
	if err := b.floors.refresh(); err == nil {
		t.Error("a record that went away was taken as empty")
	}
	if err := put(b, "c"); !errors.Is(err, errFloorsMoved) || store.data != nil {
		t.Errorf("a record that went away was begun anew: %v", err)
	}
}

// What the app still holds keeps no key and no open file once the account closed.
func TestCloseReleasesWhatTheAppHolds(t *testing.T) {
	t.Parallel()
	w := newWorkspace(t, []byte("text"))
	a, v := w.open(t, &memory{})
	_, other, err := a.check(w.cfg, w.server, nil)
	if err != nil {
		t.Fatal(err)
	}
	open := func() *File { return must(v.OpenFile(w.file, 1, w.manifest, w.stored(t, w.body))) }
	f, early := open(), open()
	src := f.src
	early.Close()
	if len(a.files) != 1 || len(a.vaults) != 2 {
		t.Fatalf("%d files, %d vaults", len(a.files), len(a.vaults))
	}
	o := v.opened.Load()
	a.Close()
	if v.opened.Load() != nil || other.opened.Load() != nil {
		t.Error("a workspace kept its keys")
	}
	if f.src != nil || f.plain != nil {
		t.Error("a file kept its key")
	}
	if _, err := src.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("the stored file is still open: %v", err)
	}
	// What was running while the account closed hands out nothing.
	if v, err := a.issue(o); v != nil || !errors.Is(err, errClosed) {
		t.Errorf("a workspace after Close: %v", err)
	}
	if err := a.keep(f); !errors.Is(err, errClosed) || len(a.files) != 0 {
		t.Errorf("a file after Close: %v", err)
	}
	f.Close()
	a.Close()
}

// Once the account closed, nothing the app can still hold keeps the keys in memory.
func TestCloseLetsKeysGo(t *testing.T) {
	t.Parallel()
	w := newWorkspace(t, []byte("text"))
	a := must(OpenAccount(sealedIdentity(w.cfg), &memory{}))
	out, v, err := a.check(w.cfg, w.server, nil)
	if err != nil {
		t.Fatal(err)
	}
	checked := &Checked{out, v}
	f := must(v.OpenFile(w.file, 1, w.manifest, w.stored(t, w.body)))
	session, tree := weak.Make(v.opened.Load().session), weak.Make(v.opened.Load().tree)
	runtime.GC()
	if session.Value() == nil || tree.Value() == nil {
		t.Fatal("an open workspace lost its keys")
	}
	a.Close()
	for range 100 {
		if runtime.GC(); session.Value() == nil && tree.Value() == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if session.Value() != nil || tree.Value() != nil {
		t.Error("the keys are still in memory")
	}
	runtime.KeepAlive(a)
	runtime.KeepAlive(checked)
	runtime.KeepAlive(f)
}

// A workspace the app let go of isn't kept by the account's note of it.
func TestAccountKeepsNoVault(t *testing.T) {
	t.Parallel()
	a := &Account{}
	for range 50 {
		if _, err := a.issue(&opened{}); err != nil {
			t.Fatal(err)
		}
		runtime.GC()
	}
	if len(a.vaults) > 10 {
		t.Errorf("%d vaults noted", len(a.vaults))
	}
}

// Reads in other goroutines end when the account closes, and none of them meets a closed descriptor.
func TestCloseDuringReads(t *testing.T) {
	t.Parallel()
	w := newWorkspace(t, bytes.Repeat([]byte("text"), 1<<17))
	a, v := w.open(t, &memory{})
	var wg sync.WaitGroup
	begun := make(chan struct{}, 8)
	for range 4 {
		f := must(v.OpenFile(w.file, 1, w.manifest, w.stored(t, w.body)))
		wg.Go(func() {
			for n := 0; ; n++ {
				if _, err := f.Read(0, maxRead); err != nil {
					if !errors.Is(err, errClosed) {
						t.Errorf("read: %v", err)
					}
					return
				}
				if n == 0 {
					begun <- struct{}{}
				}
			}
		})
		wg.Go(func() {
			for n := 0; ; n++ {
				if _, err := v.List(""); err != nil {
					if !errors.Is(err, errClosed) {
						t.Errorf("list: %v", err)
					}
					return
				}
				if n == 0 {
					begun <- struct{}{}
				}
			}
		})
	}
	for range 8 {
		<-begun
	}
	a.Close()
	wg.Wait()
}

// Account.Close returns only once every file is closed, also when something else began to close it.
func TestCloseWaitsForAnotherClose(t *testing.T) {
	t.Parallel()
	for name, first := range map[string]func(*Account, *File){
		"file":    func(_ *Account, f *File) { f.Close() },
		"account": func(a *Account, _ *File) { a.Close() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			w := newWorkspace(t, []byte("text"))
			a, v := w.open(t, &memory{})
			f := must(v.OpenFile(w.file, 1, w.manifest, w.stored(t, w.body)))
			var wg sync.WaitGroup
			defer wg.Wait()
			f.mu.RLock() // a Read that is running
			wg.Go(func() { first(a, f) })
			for f.mu.TryRLock() { // until the first one waits for it
				f.mu.RUnlock()
				time.Sleep(time.Millisecond)
			}
			closed := make(chan struct{})
			wg.Go(func() {
				a.Close()
				close(closed)
			})
			select {
			case <-closed:
				t.Error("the account closed with a file still open")
			case <-time.After(100 * time.Millisecond):
			}
			f.mu.RUnlock()
			<-closed
			// Under the locks: the first one may still be dropping its note, which is gone by now.
			f.mu.RLock()
			open := f.src != nil
			f.mu.RUnlock()
			a.use.Lock()
			open = open || len(a.files) != 0
			a.use.Unlock()
			if open {
				t.Error("the file is still open")
			}
		})
	}
}

func TestCloseClearsIdentity(t *testing.T) {
	t.Parallel()
	w := newWorkspace(t, []byte("text"))
	gone := func(a *Account, ml, ed []byte) bool {
		return a.id.Recipient == "" && a.id.ML == nil && a.id.Ed == nil && !slices.ContainsFunc(append(slices.Clone(ml), ed...), func(b byte) bool { return b != 0 })
	}
	a := must(OpenAccount(sealedIdentity(w.cfg), &memory{}))
	ml, ed := a.id.ML, a.id.Ed
	a.Close()
	if !gone(a, ml, ed) {
		t.Error("an idle account kept its identity")
	}
	a = must(OpenAccount(sealedIdentity(w.cfg), &memory{}))
	ml, ed = a.id.ML, a.id.Ed
	if err := a.begin(); err != nil {
		t.Fatal(err)
	}
	a.Close()
	if _, err := a.secrets().Identity(); err != nil {
		t.Errorf("cleared under a running check: %v", err)
	}
	if err := a.begin(); !errors.Is(err, errClosed) {
		t.Errorf("something began after Close: %v", err)
	}
	a.end()
	if !gone(a, ml, ed) {
		t.Error("the identity outlived the last operation")
	}
}
