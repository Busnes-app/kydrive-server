package api_test

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
	"github.com/Busnes-app/kydrive-server/pkg/vaultmobile"
	"github.com/google/uuid"
)

// recordEntry is an entry as KyIdentity stores and serves it.
type recordEntry struct {
	Link    vault.Link `json:"link"`
	Sealed  []byte     `json:"sealed"`
	Receipt []byte     `json:"receipt_signature"`
}

// recordServer is KyIdentity's seen-heads record of one account, one log long: it checks what KyIdentity
// checks (its docs/SEEN-HEADS.md) and answers as it does, pageSize entries at a time.
type recordServer struct {
	t         *testing.T
	origin    string
	token     string
	sub       string
	publisher *hybridsig.PrivateKey
	key       []byte
	entries   []recordEntry
	pins      map[string][2]int64 // counter, sequence
	pageSize  int
	refused   []string
}

func (s *recordServer) head() *vaulttest.SeenHead {
	if len(s.entries) == 0 {
		return nil
	}
	last := s.entries[len(s.entries)-1].Link
	return &vaulttest.SeenHead{Log: s.entries[0].Link.Hash(), Sequence: last.Sequence, Hash: last.Hash()}
}

func (s *recordServer) signed(r *http.Request, body []byte) bool {
	h := r.Header
	raw, _ := base64.StdEncoding.DecodeString(h.Get("KyIdentity-Device-Key"))
	key, err := x509.ParsePKIXPublicKey(raw)
	if err != nil || h.Get("Authorization") != "Bearer "+s.token {
		return false
	}
	match := h.Get("If-Match")
	if match == "" {
		match = "-"
	}
	msg := strings.Join([]string{"kyidentity-seen-heads-request-v1", s.origin, r.Method, r.RequestURI, h.Get("KyIdentity-Date"), h.Get("KyIdentity-Nonce"), match, hexSum(body), hexSum([]byte(s.token))}, "|")
	sum := sha256.Sum256([]byte(msg))
	sig, _ := base64.StdEncoding.DecodeString(h.Get("KyIdentity-Signature"))
	return ecdsa.VerifyASN1(key.(*ecdsa.PublicKey), sum[:], sig)
}

func (s *recordServer) opSigned(key, sig []byte, op string, fields ...string) bool {
	pub, err := hybridsig.ParsePublicKey(key)
	msg := strings.Join(append([]string{"kydrive-seen-heads-op-v1", op, s.origin, s.sub, "0"}, fields...), "|")
	return err == nil && pub.Verify("kydrive-seen-heads-op-v1", []byte(msg), sig) == nil
}

func (s *recordServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	refuse := func(status int, code string) {
		s.refused = append(s.refused, r.Method+" "+code)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": code})
	}
	if !s.signed(r, body) {
		refuse(401, "invalid_token")
		return
	}
	n := func(v int64) string { return strconv.FormatInt(v, 10) }
	switch {
	case r.Method == "GET":
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		print := ""
		if s.key != nil {
			print = hexSum(s.key)
		}
		key := map[string]any{"fingerprint": print, "generation": 0, "new_log_required": false}
		if r.URL.Query().Get("log") != "0" {
			refuse(404, "log_not_found")
			return
		}
		rest := s.entries[min(after, len(s.entries)):]
		page := map[string]any{"log_index": 0, "log": "", "entries": rest[:min(len(rest), s.pageSize)], "more": len(rest) > s.pageSize,
			"head": s.head(), "record_key": key, "restore": nil, "reserve": []string{"evidence", "hold"}}
		if h := s.head(); h != nil {
			page["log"] = h.Log
		}
		_ = json.NewEncoder(w).Encode(page)
	case r.URL.Path == "/api/v1/drive/seen-heads":
		var in struct {
			LogIndex  int64      `json:"log_index"`
			Link      vault.Link `json:"link"`
			Sealed    []byte     `json:"sealed"`
			Signature []byte     `json:"signature"`
			RecordKey []byte     `json:"record_key"`
			Reserve   string     `json:"reserve"`
		}
		if err := vault.Decode(bytes.NewReader(body), &in); err != nil || hexSum(in.Sealed) != in.Link.Record {
			refuse(400, "invalid_request")
			return
		}
		match, key := strings.Repeat("0", 64), s.key
		if h := s.head(); h != nil {
			match = h.Hash
		}
		if key == nil {
			key = in.RecordKey
		} else if in.RecordKey != nil {
			refuse(400, "invalid_request")
			return
		}
		previous := in.Link.Previous
		if previous == "" {
			previous = "-"
		}
		fields := []string{n(in.LogIndex), n(in.Link.Sequence), previous, in.Link.Record}
		if in.Reserve != "" {
			fields = append(fields, in.Reserve)
		}
		if !s.opSigned(key, in.Signature, "append", fields...) {
			refuse(403, "record_key_refused")
			return
		}
		if r.Header.Get("If-Match") != match || in.Link.Sequence != int64(len(s.entries)+1) {
			refuse(412, "precondition_failed")
			return
		}
		log := in.Link.Hash()
		if len(s.entries) > 0 {
			log = s.head().Log
		}
		receipt := must(vault.SignReceipt(s.publisher, log, in.Link))
		s.key, s.entries = key, append(s.entries, recordEntry{in.Link, in.Sealed, receipt.Signature})
		_ = json.NewEncoder(w).Encode(map[string]any{"receipt": receipt, "head": s.head()})
	default:
		device := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		var in struct {
			Counter   int64  `json:"counter"`
			LogIndex  int64  `json:"log_index"`
			Sequence  int64  `json:"sequence"`
			Signature []byte `json:"signature"`
		}
		if vault.Decode(bytes.NewReader(body), &in) != nil || in.Counter <= s.pins[device][0] || in.Sequence > int64(len(s.entries)) {
			refuse(400, "invalid_request")
			return
		}
		if !s.opSigned(s.key, in.Signature, "pin", device, n(in.Counter), n(in.LogIndex), n(in.Sequence)) {
			refuse(403, "record_key_refused")
			return
		}
		s.pins[device] = [2]int64{in.Counter, in.Sequence}
		w.WriteHeader(204)
	}
}

// phoneFloors is the app's floors file.
type phoneFloors struct{ data []byte }

func (f *phoneFloors) Load() ([]byte, error) { return slices.Clone(f.data), nil }
func (f *phoneFloors) Save(b []byte) error   { f.data = slices.Clone(b); return nil }

// phoneHost sends the library's requests to the server, as the app does. before may answer in its place, and
// after sees and may change each answer.
type phoneHost struct {
	p      *phoneFixture
	d      *signer
	before func(method, path string) *vaultmobile.Answer
	after  func(method, path string, a *vaultmobile.Answer)
	calls  []string
	native bool // d is linked as an Android phone; otherwise as a browser, the only link with an account record so far
}

func (h *phoneHost) Do(method, path string, headers, body []byte, _ int64) (*vaultmobile.Answer, error) {
	h.calls = append(h.calls, method+" "+path)
	if h.before != nil {
		if a := h.before(method, path); a != nil {
			return a, nil
		}
	}
	var all map[string]string
	if err := json.Unmarshal(headers, &all); err != nil {
		return nil, err
	}
	var flat []string
	if !h.native {
		flat = []string{"Origin", h.p.app}
	}
	for k, v := range all {
		flat = append(flat, k, v)
	}
	w := serve(h.p.srv, h.d.request(method, path, body, flat...))
	retry, _ := strconv.Atoi(w.Header().Get("Retry-After"))
	a := &vaultmobile.Answer{Status: w.Code, RetryAfter: retry, Body: w.Body.Bytes()}
	if h.after != nil {
		h.after(method, path, a)
	}
	return a, nil
}

func (h *phoneHost) Sign(digest []byte) ([]byte, error) {
	return ecdsa.SignASN1(rand.Reader, h.d.key, digest)
}
func (h *phoneHost) PublicKey() []byte { return must(x509.MarshalPKIXPublicKey(&h.d.key.PublicKey)) }

// phoneFixture is a hosted KyDrive with both witnesses and KyIdentity, a manager, and the workspace they
// share with the phone's account.
type phoneFixture struct {
	*seenRelay
	r        recoveryFixture
	record   *recordServer
	mgr      *signer
	mgrID    *vaultclient.Identity
	user     string // the phone's account
	identity *vaultclient.Identity
	keys     map[string]vaultclient.MemberKey
	chains   map[string][]vaultclient.RecoveryRecord
	vault    string
	floors   *phoneFloors
	device   string
	trust    vaultmobile.Trust
	host     *phoneHost
}

const phoneManager = "usr_phonemgr"

func newPhoneFixture(t *testing.T) *phoneFixture {
	t.Helper()
	x := newSeenRelay(t, map[string]any{"access_token": "access-one", "refresh_token": "refresh-one", "expires_in": 3600})
	witness := func(publisher *hybridsig.PrivateKey) (*vault.Witness, *hybridsig.PrivateKey, string) {
		key := must(hybridsig.Generate())
		w := must(vault.InitializeWitness(t.Context(), filepath.Join(t.TempDir(), "witness.db"), witnessMarker(t), key, publisher.Public()))
		t.Cleanup(func() { w.Close() })
		s := httptest.NewServer(w.Handler())
		t.Cleanup(s.Close)
		return w, key, s.URL
	}
	publisher, records := must(hybridsig.Generate()), must(hybridsig.Generate())
	w, key, address := witness(publisher)
	_, seenKey, seenAddress := witness(records)
	x.cfg.Vault = config.VaultConfig{Publisher: publisher, Witness: key.Public(), WitnessURL: address, SeenWitness: seenKey.Public(), SeenWitnessURL: seenAddress}
	x.srv = api.NewServer(x.cfg, x.st)

	b64 := func(k *hybridsig.PrivateKey) string { return base64.StdEncoding.EncodeToString(k.Public().Bytes()) }
	p := &phoneFixture{seenRelay: x, mgrID: must(vaultclient.GenerateIdentity()), identity: must(vaultclient.GenerateIdentity()),
		floors: &phoneFloors{}, device: uuid.NewString(), chains: map[string][]vaultclient.RecoveryRecord{},
		record: &recordServer{t: t, origin: x.f.issuer, token: "access-one", sub: "seen-user", publisher: records, pins: map[string][2]int64{}, pageSize: 64},
		trust:  vaultmobile.Trust{IdentityOrigin: x.f.issuer, WitnessKey: b64(key), SeenWitnessKey: b64(seenKey), Deployment: "test", NoticeKeys: []string{b64(key)}}}
	p.r = recoveryFixture{t: t, srv: x.srv, witness: w, wkey: b64(key)}
	x.f.seen = p.record.ServeHTTP
	p.mgr = linkSigned(t, x.srv, loginAs(t, x.srv, x.st, "phonemgr", "user"), x.app)
	p.host = &phoneHost{p: p, d: x.d}
	var account struct {
		User string `json:"user_id"`
	}
	out := serve(x.srv, x.d.request("GET", "/api/vault/account", nil, "Origin", x.app))
	if json.Unmarshal(out.Body.Bytes(), &account) != nil || account.User == "" {
		t.Fatalf("account: %d %s", out.Code, out.Body)
	}
	p.user = account.User
	p.keys = map[string]vaultclient.MemberKey{phoneManager: p.mgrID.PublicKey(), p.user: p.identity.PublicKey()}
	p.r.do(p.mgr, "PUT", "/api/vault-keys", p.mgrID.PublicKey(), 204)
	if out := serve(x.srv, x.d.request("PUT", "/api/vault-keys", must(json.Marshal(p.identity.PublicKey())), "Origin", x.app)); out.Code != 204 {
		t.Fatalf("enrol: %d %s", out.Code, out.Body)
	}
	create := must(must(vaultclient.NewSession(phoneManager, drive.DefaultOrg, p.mgrID)).CreateVault(vault.Workspace))
	p.vault = create.Vault
	p.r.do(p.mgr, "POST", "/api/vaults/"+p.vault+"/records", create, 200)
	p.members("add", p.user, p.identity)
	return p
}

// session is the manager's browser after it opened the workspace anew.
func (p *phoneFixture) session() (*vaultclient.Session, *vaultclient.Tree) {
	p.t.Helper()
	s, tree := must(vaultclient.NewSession(phoneManager, drive.DefaultOrg, p.mgrID)), vaultclient.NewTree(p.vault)
	if err := p.r.open(s, p.mgr, p.vault, pin(phoneManager, p.mgrID.PublicKey()), p.keys, p.chains); err != nil {
		p.t.Fatal(err)
	}
	var feed struct{ Entries []vault.FeedEntry }
	p.r.decode(p.r.do(p.mgr, "GET", "/api/vaults/"+p.vault+"/feed", nil, 200), &feed)
	if err := s.VerifyFeed(tree, feed.Entries); err != nil {
		p.t.Fatal(err)
	}
	return s, tree
}

// members changes who is in the workspace, without telling the witness.
func (p *phoneFixture) members(action, user string, id *vaultclient.Identity) {
	p.t.Helper()
	s, _ := p.session()
	change := vaultclient.MembershipChange{Action: action, Target: pin(user, id.PublicKey())}
	if action == "add" {
		change.Key = id.PublicKey()
	}
	p.r.do(p.mgr, "POST", "/api/vaults/"+p.vault+"/records", must(s.ChangeMembership(change)), 200)
}

// file saves a new file as the manager's browser does.
func (p *phoneFixture) file(name string, body []byte) string {
	p.t.Helper()
	id := uuid.NewString()
	s, tree := p.session()
	op := must(s.SignTreeChange(tree, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FileItem, Item: id, Name: name}))
	p.r.do(p.mgr, "POST", "/api/vaults/"+p.vault+"/items/"+id, map[string]any{"op": op, "checkpoint": p.r.cp}, 204)
	s, tree = p.session()
	sealed := must(s.SealRevision(vaultclient.RevisionInput{File: id, Number: 1, Body: body}))
	header := func(v any) string { return base64.RawURLEncoding.EncodeToString(must(json.Marshal(v))) }
	r := p.mgr.request("PUT", "/api/vaults/"+p.vault+"/files/"+id+"/versions/1", sealed.Body,
		"KyDrive-Vault-Revision", header(must(s.SignRevision(tree, sealed.Manifest))), "KyDrive-Vault-Checkpoint", header(p.r.cp))
	if out := serve(p.srv, r); out.Code != 204 {
		p.t.Fatalf("version: %d %s", out.Code, out.Body)
	}
	return id
}

// client is the app after a start: nothing but the sealed identity, the floors file and the device ID last.
func (p *phoneFixture) client() *vaultmobile.Client {
	p.t.Helper()
	recipient, ml, ed := p.identity.Secrets()
	account := must(vaultmobile.OpenAccount(must(json.Marshal(map[string]any{"org": drive.DefaultOrg, "user": p.user, "recipient": recipient, "ml": ml, "ed": ed})), p.floors))
	p.t.Cleanup(account.Close)
	return must(vaultmobile.NewClient(account, p.host, must(json.Marshal(p.trust)), p.device))
}

type phoneOutcome struct {
	Code   string
	Change *vaultmobile.KeyChange
	raw    string
}

func (p *phoneFixture) check(c *vaultmobile.Client, want string) (*vaultmobile.Vault, phoneOutcome) {
	p.t.Helper()
	checked, err := c.Check(p.vault, "workspace", nil)
	if err != nil {
		p.t.Fatalf("check: %v (KyIdentity refused %q)", err, p.record.refused)
	}
	out := phoneOutcome{raw: string(must(checked.Outcome()))}
	if err := json.Unmarshal([]byte(out.raw), &out); err != nil {
		p.t.Fatal(err)
	}
	if out.Code != want {
		p.t.Fatalf("outcome %s, want %s (KyIdentity refused %q, calls %q)", out.raw, want, p.record.refused, p.host.calls)
	}
	if shown := checked.Vault() != nil; shown != (want == vaulttest.OK) {
		p.t.Fatalf("%s, workspace shown: %v", out.raw, shown)
	}
	return checked.Vault(), out
}

func (p *phoneFixture) names(v *vaultmobile.Vault) string {
	p.t.Helper()
	var items []vaultmobile.Item
	if err := json.Unmarshal(must(v.List("")), &items); err != nil {
		p.t.Fatal(err)
	}
	var names []string
	for _, it := range items {
		names = append(names, it.Name)
	}
	return strings.Join(names, ",")
}

// The phone's library against this server: what it opens, stores and reports over several starts.
func TestPhoneOpensWorkspace(t *testing.T) {
	p := newPhoneFixture(t)
	plain := bytes.Repeat([]byte("drive for phones "), 9000)
	file := p.file("Plan.txt", plain)
	c := p.client()
	v, _ := p.check(c, vaulttest.OK)
	if got := p.names(v); got != "Plan.txt" {
		t.Fatalf("listed %q", got)
	}
	if len(p.record.entries) != 2 { // the log's anchor and the phone's first entry
		t.Fatalf("%d entries in the account's record", len(p.record.entries))
	}

	out := serve(p.srv, p.d.request("GET", "/api/vaults/"+p.vault+"/files/"+file+"/versions/1", nil, "Origin", p.app))
	manifest := must(base64.RawURLEncoding.DecodeString(out.Header().Get("KyDrive-Vault-Revision")))
	path := filepath.Join(t.TempDir(), "body")
	if err := os.WriteFile(path, out.Body.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := v.OpenFile(file, 1, manifest, path)
	if err != nil {
		t.Fatal(err)
	}
	if got := must(f.Read(0, 1<<20)); !bytes.Equal(got, plain) {
		t.Fatalf("read %d bytes, want %d", len(got), len(plain))
	}
	f.Close()

	device := strings.ReplaceAll(p.device, "-", "")
	for i := int64(1); i <= 2; i++ {
		if err := c.Report(); err != nil || p.record.pins[device] != [2]int64{i, 2} {
			t.Fatalf("report %d: %v, %v (refused %q)", i, p.record.pins, err, p.record.refused)
		}
	}

	// Another start, nothing new: nothing is written.
	p.check(p.client(), vaulttest.OK)
	if len(p.record.entries) != 2 {
		t.Fatalf("an unchanged workspace added to the record: %d entries", len(p.record.entries))
	}

	// New files reach the phone and the record, which then takes several pages to read from the start.
	for i := range 3 {
		p.file(fmt.Sprintf("More %d.txt", i), []byte("more"))
		p.check(p.client(), vaulttest.OK)
	}
	p.record.pageSize = 2
	c = p.client()
	if err := c.Recheck(); err != nil {
		t.Fatal(err)
	}
	v, _ = p.check(c, vaulttest.OK)
	if got := p.names(v); got != "More 0.txt,More 1.txt,More 2.txt,Plan.txt" {
		t.Fatalf("listed %q", got)
	}
	if len(p.record.refused) > 0 {
		t.Fatalf("KyIdentity refused %q", p.record.refused)
	}
	if err := c.Report(); err != nil || p.record.pins[device] != [2]int64{3, 5} {
		t.Fatalf("the counter began anew: %v, %v", p.record.pins, err)
	}

	// A report KyIdentity did not take is an error, whichever request fails.
	for _, failing := range []string{"/token", "/pins/" + device} {
		for _, status := range []int{503, 403, 200} { // 200 is a page of a proxy, which has no token
			if status == 200 && failing != "/token" {
				continue
			}
			p.host.before = func(_, path string) *vaultmobile.Answer {
				if strings.HasSuffix(path, failing) {
					return &vaultmobile.Answer{Status: status}
				}
				return nil
			}
			if err := c.Report(); err == nil || p.record.pins[device] != [2]int64{3, 5} {
				t.Errorf("%s answered %d: %v, %v", failing, status, p.record.pins, err)
			}
		}
	}
	p.host.before = nil
	if err := c.Report(); err != nil || p.record.pins[device][0] <= 3 {
		t.Errorf("the next report: %v, %v", p.record.pins, err)
	}
}

// An older copy of the feed, as a server put back would serve it, is not shown.
func TestPhoneRefusesOlderFeed(t *testing.T) {
	p := newPhoneFixture(t)
	p.file("One.txt", []byte("one"))
	feed := "GET /api/vaults/" + p.vault + "/feed"
	isFeed := func(call string) bool { return call == feed || strings.HasPrefix(call, feed+"?") }
	var old []byte
	p.host.after = func(method, path string, a *vaultmobile.Answer) {
		if isFeed(method+" "+path) && old == nil {
			old = slices.Clone(a.Body)
		}
	}
	p.check(p.client(), vaulttest.OK)
	p.file("Two.txt", []byte("two"))
	p.check(p.client(), vaulttest.OK)
	p.host.after = func(method, path string, a *vaultmobile.Answer) {
		if isFeed(method + " " + path) {
			a.Body = old
		}
	}
	p.check(p.client(), vaulttest.RolledBack)
	p.host.after = nil
	v, _ := p.check(p.client(), vaulttest.OK)
	if got := p.names(v); got != "One.txt,Two.txt" {
		t.Fatalf("listed %q", got)
	}
}

// A member added while the phone checks makes it read the members again, also when everything was compared
// already and only the last look before showing it is left.
func TestPhoneMembersMoving(t *testing.T) {
	for name, at := range map[string]func(method, path string) bool{
		"reading": func(_, path string) bool {
			return strings.HasPrefix(path, "/api/vaults/") && strings.HasSuffix(path, "/records")
		},
		"compared": func(method, path string) bool { return method == "PUT" && path == "/api/vault-seen-heads" },
	} {
		t.Run(name, func(t *testing.T) {
			p := newPhoneFixture(t)
			p.file("One.txt", []byte("one"))
			other := must(vaultclient.GenerateIdentity())
			d := linkSigned(t, p.srv, loginAs(t, p.srv, p.st, "phoneother", "user"), p.app)
			p.r.do(d, "PUT", "/api/vault-keys", other.PublicKey(), 204)
			p.keys["usr_phoneother"] = other.PublicKey()
			moved := false
			p.host.after = func(method, path string, _ *vaultmobile.Answer) {
				if !moved && at(method, path) {
					moved = true
					p.members("add", "usr_phoneother", other)
					p.session() // which tells the witness
				}
			}
			p.check(p.client(), vaulttest.OK)
			reads := 0
			for _, call := range p.host.calls {
				if call == "GET /api/vaults/"+p.vault+"/records" {
					reads++
				}
			}
			if !moved || reads != 2 {
				t.Fatalf("moved %v, %d reads of the members", moved, reads)
			}
		})
	}
}

// A member's new key is shown to the person before anything else, once.
func TestPhoneMemberKeyChanged(t *testing.T) {
	p := newPhoneFixture(t)
	const other = "usr_phoneother"
	old, next, recovery := must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateRecoveryKey())
	d := linkSigned(t, p.srv, loginAs(t, p.srv, p.st, "phoneother", "user"), p.app)
	p.r.do(d, "POST", "/api/vault-recovery", must(vaultclient.RegisterRecovery(drive.DefaultOrg, other, old, recovery)), 204)
	p.keys[other] = old.PublicKey()
	p.members("add", other, old)
	p.check(p.client(), vaulttest.OK)

	p.r.do(d, "POST", "/api/vault-recovery", must(vaultclient.ReplaceIdentity(p.r.head(d, other), recovery, next)), 204)
	var chain struct{ Records []vaultclient.RecoveryRecord }
	p.r.decode(p.r.do(p.mgr, "GET", "/api/vault-recovery/"+other+"/records", nil, 200), &chain)
	p.keys[other], p.chains[other] = next.PublicKey(), chain.Records
	p.members("remove", other, old)
	p.members("add", other, next)
	c := p.client()
	_, out := p.check(c, "key_changed")
	if want := (vaultmobile.KeyChange{User: other, Known: old.PublicKey().Fingerprint(), Now: next.PublicKey().Fingerprint()}); out.Change == nil || *out.Change != want {
		t.Fatalf("change %s", out.raw)
	}
	p.check(p.client(), "key_changed") // the question stays until it is answered
	if err := c.AcceptKey(other, next.PublicKey().Fingerprint()); err != nil {
		t.Fatal(err)
	}
	p.check(p.client(), vaulttest.OK)
}

// What the server's refusals become. None of them touches what the phone stored.
func TestPhoneRefusals(t *testing.T) {
	p := newPhoneFixture(t)
	p.file("One.txt", []byte("one"))
	p.check(p.client(), vaulttest.OK)
	stored := slices.Clone(p.floors.data)

	p.d.now = func() time.Time { return time.Now().Add(-time.Hour) }
	p.check(p.client(), "device_clock")
	p.d.now = time.Now

	session := sha256.Sum256([]byte(p.seenRelay.user.Value))
	if err := p.st.Drive().SetLoginTokens(t.Context(), hex.EncodeToString(session[:]), drive.LoginTokensReauth); err != nil {
		t.Fatal(err)
	}
	p.file("Two.txt", []byte("two"))
	p.check(p.client(), "sign_in_again")

	p.members("remove", p.user, p.identity)
	p.check(p.client(), "not_listed")

	// GET /api/drive/device answers phones only.
	stepUpSession(t, p.st, p.seenRelay.user, "")
	p.host.d, p.host.native = linkSigned(t, p.srv, p.seenRelay.user, p.app), true
	p.check(p.client(), "not_listed")
	var devices []struct{ ID, Platform string }
	list := send(t, p.srv, "GET", "/api/devices", "", p.seenRelay.user, "")
	if err := json.Unmarshal(list.Body.Bytes(), &devices); err != nil {
		t.Fatalf("devices: %v %s", err, list.Body)
	}
	phone := slices.IndexFunc(devices, func(d struct{ ID, Platform string }) bool { return d.Platform == "android" })
	if phone < 0 {
		t.Fatalf("devices: %s", list.Body)
	}
	if out := send(t, p.srv, "DELETE", "/api/devices/"+devices[phone].ID+"?wipe=false", "", p.seenRelay.user, ""); out.Code != 200 {
		t.Fatalf("revoke: %d %s", out.Code, out.Body)
	}
	_, out := p.check(p.client(), "device_revoked")
	if strings.Contains(out.raw, "wipe") {
		t.Fatalf("asked for the files to go: %s", out.raw)
	}
	if !bytes.Equal(stored, p.floors.data) {
		t.Fatal("a refusal changed the floors")
	}
}

// One answer that names a revocation is not one: the check then proves nothing.
func TestPhoneRevokedByOneAnswer(t *testing.T) {
	p := newPhoneFixture(t)
	p.check(p.client(), vaulttest.OK)
	revoked := &vaultmobile.Answer{Status: 401, Body: []byte(`{"error":"device_revoked","wipe":true}`)}
	for name, forged := range map[string]func(path string) bool{
		"a workspace route": func(path string) bool { return strings.HasPrefix(path, "/api/vaults/") },
		"and one of the two": func(path string) bool {
			return strings.HasPrefix(path, "/api/vaults/") || path == "/api/drive/device"
		},
		"and the other": func(path string) bool {
			return strings.HasPrefix(path, "/api/vaults/") || path == "/api/vault/account"
		},
	} {
		p.host.before = func(_, path string) *vaultmobile.Answer {
			if forged(path) {
				return revoked
			}
			return nil
		}
		if out, err := p.client().Check(p.vault, "workspace", nil); err == nil {
			t.Errorf("%s: %s", name, must(out.Outcome()))
		}
	}
	p.host.before = nil
	p.check(p.client(), vaulttest.OK)
}

// A sign-in that KyDrive calls over, at whichever request, is the outcome, and nothing is shown or forgotten.
func TestPhoneSignInOver(t *testing.T) {
	p := newPhoneFixture(t)
	p.file("One.txt", []byte("one"))
	p.check(p.client(), vaulttest.OK)
	stored, routes := slices.Clone(p.floors.data), map[string]bool{}
	answers := func(status int, body string, at func(path string) bool) func(string, string) *vaultmobile.Answer {
		return func(_, path string) *vaultmobile.Answer {
			path, _, _ = strings.Cut(path, "?")
			routes[path] = true
			if at(path) {
				return &vaultmobile.Answer{Status: status, Body: []byte(body)}
			}
			return nil
		}
	}
	const over = `{"error":"sign_in_again"}`
	p.host.before = answers(401, over, func(string) bool { return false })
	p.check(p.client(), vaulttest.OK)
	for route := range maps.Clone(routes) {
		p.host.before = answers(401, over, func(path string) bool { return path == route })
		p.check(p.client(), "sign_in_again")
	}
	if len(routes) < 5 || !bytes.Equal(stored, p.floors.data) {
		t.Fatalf("%d routes, or the floors changed", len(routes))
	}
}

// Two clients over one floors file, as when the app opens the account anew: the first one keeps to what the
// second has seen, and neither loses what the other stored.
func TestPhoneSharesFloors(t *testing.T) {
	p := newPhoneFixture(t)
	p.file("One.txt", []byte("one"))
	feed := "/api/vaults/" + p.vault + "/feed"
	isFeed := func(path string) bool { return path == feed || strings.HasPrefix(path, feed+"?") }
	var old []byte
	p.host.after = func(_, path string, a *vaultmobile.Answer) {
		if isFeed(path) && old == nil {
			old = slices.Clone(a.Body)
		}
	}
	first, second := p.client(), p.client()
	p.check(first, vaulttest.OK)
	p.file("Two.txt", []byte("two"))
	p.check(second, vaulttest.OK)
	if err := second.Report(); err != nil {
		t.Fatal(err)
	}
	if err := first.Report(); err == nil {
		t.Fatal("a report over floors it has not read")
	}
	p.host.after = func(_, path string, a *vaultmobile.Answer) {
		if isFeed(path) {
			a.Body = old
		}
	}
	p.check(first, vaulttest.RolledBack)

	// The second one writes while the first one checks: the first starts again.
	p.file("Three.txt", []byte("three"))
	reads := 0
	p.host.after = func(_, path string, _ *vaultmobile.Answer) {
		if isFeed(path) {
			if reads++; reads == 1 {
				if err := second.AcceptKey("usr_someone", strings.Repeat("a", 64)); err != nil {
					t.Error(err)
				}
			}
		}
	}
	v, _ := p.check(first, vaulttest.OK)
	if got := p.names(v); got != "One.txt,Three.txt,Two.txt" || reads < 2 {
		t.Fatalf("listed %q after %d reads", got, reads)
	}
	if !bytes.Contains(p.floors.data, []byte("kydrive-mobile-key:usr_someone")) {
		t.Fatal("the other client's change is lost")
	}
	if err := first.Report(); err != nil || len(p.record.refused) > 0 {
		t.Fatalf("report: %v (KyIdentity refused %q)", err, p.record.refused)
	}
}

// An answer past the limit ends the check, whichever request it answers: also on the record's routes, where a
// missing answer is allowed.
func TestPhoneAnswerTooLong(t *testing.T) {
	p := newPhoneFixture(t)
	long := append([]byte(`{}`), bytes.Repeat([]byte(" "), 32<<20)...)
	check := func(at int) (done bool) {
		before := len(p.host.calls)
		p.host.after = func(_, _ string, a *vaultmobile.Answer) {
			if len(p.host.calls) == before+at {
				a.Body = long
			}
		}
		out, err := p.client().Check(p.vault, "workspace", nil)
		if len(p.host.calls) < before+at {
			if err != nil || out.Vault() == nil {
				t.Fatalf("a check within the limit: %v", err)
			}
			return true
		}
		if err == nil {
			t.Errorf("request %d (%s): %s", at, p.host.calls[before+at-1], must(out.Outcome()))
		}
		return false
	}
	at := 1
	for ; !check(at); at++ {
	}
	if at < 8 {
		t.Fatalf("only %d requests", at-1)
	}
}
