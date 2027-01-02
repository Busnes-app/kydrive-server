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

// ownDevice is another device of the phone's account, which made its workspaces.
func (p *phoneFixture) ownDevice() *signer {
	p.t.Helper()
	stepUpSession(p.t, p.st, p.seenRelay.user, "")
	return linkSigned(p.t, p.srv, p.seenRelay.user, p.app)
}

// own makes a workspace with the account's present key.
func (p *phoneFixture) own(d *signer) string {
	p.t.Helper()
	create := must(must(vaultclient.NewSession(p.user, drive.DefaultOrg, p.identity)).CreateVault(vault.Workspace))
	p.r.do(d, "POST", "/api/vaults/"+create.Vault+"/records", create, 200)
	return create.Vault
}

func (p *phoneFixture) checkOwn(c *vaultmobile.Client, id, want string, reduced bool) {
	p.t.Helper()
	checked, err := c.CheckOwn(id, nil)
	if err != nil {
		p.t.Fatalf("check: %v (KyIdentity refused %q)", err, p.record.refused)
	}
	var out struct {
		Code    string
		Reduced bool
	}
	raw := must(checked.Outcome())
	if err := json.Unmarshal(raw, &out); err != nil {
		p.t.Fatal(err)
	}
	if out.Code != want || out.Reduced != reduced || (checked.Vault() != nil) != (want == vaulttest.OK) {
		p.t.Fatalf("outcome %s, workspace shown %v; want %s, reduced %v", raw, checked.Vault() != nil, want, reduced)
	}
}

// unpinned fails if the floors hold anything about a workspace or a member but the mark of an unfinished opening.
func (p *phoneFixture) unpinned() {
	p.t.Helper()
	for _, name := range []string{"kydrive-mobile-founder:", "kydrive-mobile-key:", "kydrive-vault-head:", "kydrive-vault-feed:"} {
		if bytes.Contains(p.floors.data, []byte(name)) {
			p.t.Fatalf("a refused workspace left %s in %s", name, p.floors.data)
		}
	}
}

// What the server calls the account's own workspace is shown only when the account made it, and the first time
// only as a question.
func TestPhoneOwnWorkspace(t *testing.T) {
	p := newPhoneFixture(t)
	d := p.ownDevice()

	p.checkOwn(p.client(), p.vault, "not_own_workspace", false) // made by the manager, with this account in it
	// A server that signs whatever it serves, so that only the first record's own signature is wrong.
	made := p.own(d)
	feed := false // whether the check came as far as the feed
	serveAs := func(kind vault.Kind, key *hybridsig.PrivateKey) {
		var receipt vault.Receipt
		feed = false
		p.host.after = func(method, path string, a *vaultmobile.Answer) {
			if method == "POST" && path == "/api/vault-witness/"+receipt.Link.Hash() {
				a.Status, a.Body = 200, must(json.Marshal(must(p.r.witness.Advance(t.Context(), receipt.Log, []vault.Receipt{receipt}))))
			}
			feed = feed || strings.HasPrefix(path, "/api/vaults/"+made+"/feed")
			if path != "/api/vaults/"+made+"/records" {
				return
			}
			var page struct {
				Records  []vault.Record  `json:"records"`
				Receipts []vault.Receipt `json:"receipts"`
				Head     vault.Head      `json:"head"`
			}
			if err := json.Unmarshal(a.Body, &page); err != nil {
				t.Fatalf("records: %v %s", err, a.Body)
			}
			page.Records[0] = must(kind.Sign(page.Records[0], key))
			link := page.Records[0].Link()
			receipt = must(vault.SignReceipt(p.cfg.Vault.Publisher, link.Hash(), link))
			page.Receipts[0] = receipt
			page.Head = vault.Head{Log: link.Hash(), Sequence: 1, Hash: link.Hash()}
			a.Body = must(json.Marshal(page))
		}
	}
	serveAs(vault.Workspace, signingKey(t, p.mgrID)) // in this account's name
	p.checkOwn(p.client(), made, "refused", false)
	serveAs(vault.People, signingKey(t, p.identity)) // a people folder of this account
	p.checkOwn(p.client(), made, "refused", false)
	p.unpinned()
	if feed {
		t.Fatal("the feed of a refused workspace was read")
	}
	// Nothing else was wrong with it: as this account's workspace it is believed, and the check goes on to the
	// feed, whose receipts are for the log of the first record this server really has.
	serveAs(vault.Workspace, signingKey(t, p.identity))
	if checked, err := p.client().CheckOwn(made, nil); err == nil || !feed {
		t.Fatalf("a workspace signed by its owner: %v %v, feed read %v", checked, err, feed)
	}
	p.host.after = nil

	mine, other := p.own(d), p.own(d)
	p.checkOwn(p.client(), mine, vaulttest.OK, true)
	c := p.client()
	p.checkOwn(c, mine, vaulttest.OK, true) // the question stays until it is answered
	pinned := func(name string) bool { return bytes.Contains(p.floors.data, []byte(name)) }
	if pinned("kydrive-mobile-founder:") || pinned("kydrive-mobile-key:") || pinned("kydrive-mobile-own") {
		t.Fatalf("pinned before the answer: %s", p.floors.data)
	}
	if err := c.ConfirmReduced(mine); err != nil {
		t.Fatal(err)
	}
	if !pinned("kydrive-mobile-founder:"+mine) || !pinned("kydrive-mobile-key:"+p.user) || pinned("kydrive-mobile-asked:") {
		t.Fatalf("not pinned by the answer: %s", p.floors.data)
	}
	p.checkOwn(p.client(), mine, vaulttest.OK, false)
	// The records don't say which workspace a vault belongs to, so another one of this person is a question again.
	c = p.client()
	p.checkOwn(c, other, vaulttest.OK, true)
	// The word about it as a shared one doesn't answer that question.
	if checked, err := c.Check(other, string(vault.Workspace), nil); err != nil || checked.Vault() == nil {
		t.Fatalf("as a shared workspace: %v %v", checked, err)
	}
	if err := c.ConfirmReduced(other); err != nil {
		t.Fatal(err)
	}
	p.checkOwn(p.client(), other, vaulttest.OK, true)
	p.checkOwn(p.client(), mine, vaulttest.OK, false)
	p.checkOwn(p.client(), p.vault, "not_own_workspace", false)
	p.check(p.client(), vaulttest.OK) // as the shared workspace it is
	p.checkOwn(p.client(), p.vault, "not_own_workspace", false)
}

// A workspace made with an earlier key of the account is its own only through a recovery chain that ends at the
// key this phone holds.
func TestPhoneOwnWorkspaceEarlierKey(t *testing.T) {
	p := newPhoneFixture(t)
	d := p.ownDevice()
	old, next, recovery := p.identity, must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateRecoveryKey())
	p.r.do(d, "POST", "/api/vault-recovery", must(vaultclient.RegisterRecovery(drive.DefaultOrg, p.user, old, recovery)), 204)
	id := p.own(d)
	// The manager takes the old key out and puts the new one in, so that no record of the workspace itself needs the
	// chain: only the check of who made it does.
	open := func(d *signer, user string, identity *vaultclient.Identity) *vaultclient.Session {
		t.Helper()
		s := must(vaultclient.NewSession(user, drive.DefaultOrg, identity))
		if err := p.r.open(s, d, id, pin(p.user, old.PublicKey()), p.keys, p.chains); err != nil {
			t.Fatal(err)
		}
		return s
	}
	change := func(d *signer, s *vaultclient.Session, in vaultclient.MembershipChange) {
		t.Helper()
		p.r.do(d, "POST", "/api/vaults/"+id+"/records", must(s.ChangeMembership(in)), 200)
	}
	manager := pin(phoneManager, p.mgrID.PublicKey())
	change(d, open(d, p.user, old), vaultclient.MembershipChange{Action: "add", Target: manager, Key: p.mgrID.PublicKey(), Role: vault.Manager})
	p.r.do(d, "POST", "/api/vault-recovery", must(vaultclient.ReplaceIdentity(p.r.head(d, p.user), recovery, next)), 204)
	var chain struct{ Records []vaultclient.RecoveryRecord }
	p.r.decode(p.r.do(p.mgr, "GET", "/api/vault-recovery/"+p.user+"/records", nil, 200), &chain)
	p.identity, p.keys[p.user], p.chains[p.user] = next, next.PublicKey(), chain.Records
	change(p.mgr, open(p.mgr, phoneManager, p.mgrID), vaultclient.MembershipChange{Action: "remove", Target: pin(p.user, old.PublicKey())})
	change(p.mgr, open(p.mgr, phoneManager, p.mgrID), vaultclient.MembershipChange{Action: "add", Target: pin(p.user, next.PublicKey()), Key: next.PublicKey()})

	serveChain := func(records []vaultclient.RecoveryRecord) {
		p.host.after = func(_, path string, a *vaultmobile.Answer) {
			if strings.HasPrefix(path, "/api/vault-recovery/"+p.user+"/records") {
				a.Body = must(json.Marshal(map[string]any{"records": records, "more": false}))
			}
		}
	}
	if len(chain.Records) != 2 {
		t.Fatalf("%d records in the chain", len(chain.Records))
	}
	// Only the earlier key's own record: anybody can make one like it for a key of theirs.
	serveChain(chain.Records[:1])
	p.checkOwn(p.client(), id, "own_key_unproven", false)
	p.unpinned()
	broken := slices.Clone(chain.Records)
	broken[1].Previous = strings.Repeat("0", 64)
	for _, records := range [][]vaultclient.RecoveryRecord{broken, {chain.Records[1], chain.Records[0]}, chain.Records[1:], {}} {
		serveChain(records)
		p.checkOwn(p.client(), id, "refused", false)
		p.unpinned()
	}
	p.host.after = nil
	p.checkOwn(p.client(), id, vaulttest.OK, true)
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

type testUploadProgress struct {
	calls  int
	last   int64
	total  int64
	failAt int
}

func (p *testUploadProgress) OnProgress(done, total int64) error {
	p.calls++
	if done < p.last || done > total {
		return fmt.Errorf("non-monotonic progress %d (prev %d) / %d", done, p.last, total)
	}
	p.last, p.total = done, total
	if p.failAt > 0 && p.calls >= p.failAt {
		return fmt.Errorf("cancelled by user")
	}
	return nil
}

// TestPhonePersonalWritesEndToEnd exercises vaultmobile's encrypted write operations (CreateFolder,
// UploadFile new/empty/replace, RenameItem, MoveItem, SetTrashed trash/restore, progress cancel,
// lost-answer intent settlement, Reduced refusal, and sign_in_again) against the real handlers and
// witnesses.
func TestPhonePersonalWritesEndToEnd(t *testing.T) {
	p := newPhoneFixture(t)
	d := p.ownDevice()
	mine := p.own(d)

	// Before ConfirmReduced, CheckOwn is Reduced and writes are refused.
	p.checkOwn(p.client(), mine, vaulttest.OK, true)
	if _, err := p.client().CreateFolder(mine, "", "Docs", nil); err == nil {
		t.Fatal("CreateFolder succeeded while workspace was still Reduced")
	}
	if err := p.client().ConfirmReduced(mine); err != nil {
		t.Fatal(err)
	}
	p.checkOwn(p.client(), mine, vaulttest.OK, false)

	listByParent := func(v *vaultmobile.Vault, parent string) map[string]vaultmobile.Item {
		t.Helper()
		var items []vaultmobile.Item
		if err := json.Unmarshal(must(v.List(parent)), &items); err != nil {
			t.Fatal(err)
		}
		out := map[string]vaultmobile.Item{}
		for _, it := range items {
			out[it.Name] = it
		}
		return out
	}

	// 1. CreateFolder at root and nested.
	checked, err := p.client().CreateFolder(mine, "", "Docs", nil)
	if err != nil || checked.Vault() == nil {
		t.Fatalf("CreateFolder Docs: %v", err)
	}
	docs, ok := listByParent(checked.Vault(), "")["Docs"]
	if !ok || docs.Kind != "folder" || docs.State != "live" {
		t.Fatalf("Docs missing: %+v", docs)
	}
	// Duplicate live folder name is refused.
	if _, err := p.client().CreateFolder(mine, "", "Docs", nil); err == nil {
		t.Fatal("duplicate CreateFolder Docs succeeded")
	}
	checked, err = p.client().CreateFolder(mine, docs.ID, "Sub", nil)
	if err != nil || checked.Vault() == nil {
		t.Fatalf("CreateFolder Sub: %v", err)
	}
	sub := listByParent(checked.Vault(), docs.ID)["Sub"]
	if sub.ID == "" {
		t.Fatal("Sub missing")
	}

	// 2. UploadFile: new file with progress, plus 0-byte empty file, plus replace version 2.
	plain1 := bytes.Repeat([]byte("hello krotri encrypted phone upload! "), 3000)
	src1 := filepath.Join(t.TempDir(), "src1.txt")
	tmp1 := filepath.Join(t.TempDir(), "tmp1.age")
	if err := os.WriteFile(src1, plain1, 0o600); err != nil {
		t.Fatal(err)
	}
	prog := &testUploadProgress{}
	checked, err = p.client().UploadFile(mine, docs.ID, "note.txt", "", src1, tmp1, prog, nil)
	if err != nil || checked.Vault() == nil {
		t.Fatalf("UploadFile note.txt: %v", err)
	}
	if _, err := os.Stat(tmp1); !os.IsNotExist(err) {
		t.Fatalf("temp file %s was not removed", tmp1)
	}
	if prog.calls == 0 || prog.last != prog.total {
		t.Fatalf("unexpected progress: %+v", prog)
	}
	note := listByParent(checked.Vault(), docs.ID)["note.txt"]
	if note.ID == "" || note.Latest != 1 || note.Size == nil || *note.Size != int64(len(plain1)) {
		t.Fatalf("uploaded note.txt: %+v", note)
	}

	// Download & open version 1 through Vault.OpenFile and compare plaintext bytes.
	readVersion := func(v *vaultmobile.Vault, fileID string, num int64) []byte {
		t.Helper()
		w := serve(p.srv, p.host.d.request("GET", fmt.Sprintf("/api/vaults/%s/files/%s/versions/%d", mine, fileID, num), nil, "Origin", p.app))
		if w.Code != 200 {
			t.Fatalf("download v%d: %d %s", num, w.Code, w.Body)
		}
		manifest, err := base64.RawURLEncoding.DecodeString(w.Header().Get("KyDrive-Vault-Revision"))
		if err != nil {
			t.Fatal(err)
		}
		cipherPath := filepath.Join(t.TempDir(), fmt.Sprintf("v%d.age", num))
		if err := os.WriteFile(cipherPath, w.Body.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := v.OpenFile(fileID, num, manifest, cipherPath)
		if err != nil {
			t.Fatalf("OpenFile v%d: %v", num, err)
		}
		defer f.Close()
		var got []byte
		for {
			chunk, err := f.Read(int64(len(got)), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			if len(chunk) == 0 {
				break
			}
			got = append(got, chunk...)
		}
		return got
	}
	if got := readVersion(checked.Vault(), note.ID, 1); !bytes.Equal(got, plain1) {
		t.Fatalf("v1 plaintext mismatch: got %d bytes, want %d", len(got), len(plain1))
	}

	// Empty (0-byte) file upload works cleanly.
	emptySrc := filepath.Join(t.TempDir(), "empty.txt")
	emptyTmp := filepath.Join(t.TempDir(), "empty.age")
	if err := os.WriteFile(emptySrc, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	checked, err = p.client().UploadFile(mine, docs.ID, "empty.txt", "", emptySrc, emptyTmp, nil, nil)
	if err != nil || checked.Vault() == nil {
		t.Fatalf("UploadFile empty.txt: %v", err)
	}
	emptyIt := listByParent(checked.Vault(), docs.ID)["empty.txt"]
	if emptyIt.ID == "" || emptyIt.Size == nil || *emptyIt.Size != 0 {
		t.Fatalf("empty.txt: %+v", emptyIt)
	}
	if got := readVersion(checked.Vault(), emptyIt.ID, 1); len(got) != 0 {
		t.Fatalf("empty.txt decoded %d bytes", len(got))
	}

	// Replace existing file -> version 2.
	plain2 := []byte("version two of note.txt")
	src2 := filepath.Join(t.TempDir(), "src2.txt")
	tmp2 := filepath.Join(t.TempDir(), "tmp2.age")
	if err := os.WriteFile(src2, plain2, 0o600); err != nil {
		t.Fatal(err)
	}
	checked, err = p.client().UploadFile(mine, "", "", note.ID, src2, tmp2, nil, nil)
	if err != nil || checked.Vault() == nil {
		t.Fatalf("UploadFile replace v2: %v", err)
	}
	var versions []vaultmobile.Version
	if err := json.Unmarshal(must(checked.Vault().Versions(note.ID)), &versions); err != nil || len(versions) != 2 || versions[0].Number != 2 {
		t.Fatalf("versions after replace: %+v, %v", versions, err)
	}
	if got := readVersion(checked.Vault(), note.ID, 2); !bytes.Equal(got, plain2) {
		t.Fatalf("v2 plaintext mismatch: %q", got)
	}

	// 3. RenameItem, MoveItem (preserving name and renaming), SetTrashed (trash & restore).
	checked, err = p.client().RenameItem(mine, note.ID, "renamed.txt", nil)
	if err != nil || checked.Vault() == nil {
		t.Fatalf("RenameItem: %v", err)
	}
	if _, ok := listByParent(checked.Vault(), docs.ID)["renamed.txt"]; !ok {
		t.Fatal("renamed.txt not in Docs")
	}
	checked, err = p.client().MoveItem(mine, note.ID, sub.ID, "", nil)
	if err != nil || checked.Vault() == nil {
		t.Fatalf("MoveItem keep name: %v", err)
	}
	if _, ok := listByParent(checked.Vault(), sub.ID)["renamed.txt"]; !ok {
		t.Fatal("renamed.txt not in Sub")
	}
	checked, err = p.client().SetTrashed(mine, note.ID, true, nil)
	if err != nil || checked.Vault() == nil {
		t.Fatalf("SetTrashed true: %v", err)
	}
	if it := listByParent(checked.Vault(), sub.ID)["renamed.txt"]; it.State != "trashed" {
		t.Fatalf("expected trashed, got %+v", it)
	}
	checked, err = p.client().SetTrashed(mine, note.ID, false, nil)
	if err != nil || checked.Vault() == nil {
		t.Fatalf("SetTrashed false: %v", err)
	}
	if it := listByParent(checked.Vault(), sub.ID)["renamed.txt"]; it.State != "live" {
		t.Fatalf("expected live after restore, got %+v", it)
	}

	// 4. Upload cancellation via UploadProgress deletes tempPath and leaves tree clean.
	cancelTmp := filepath.Join(t.TempDir(), "cancel.age")
	if _, err := p.client().UploadFile(mine, "", "cancelled.txt", "", src1, cancelTmp, &testUploadProgress{failAt: 1}, nil); err == nil {
		t.Fatal("cancelled UploadFile succeeded")
	}
	if _, err := os.Stat(cancelTmp); !os.IsNotExist(err) {
		t.Fatalf("cancelled temp file %s was not removed", cancelTmp)
	}

	// 5. Lost-answer recovery: server commits POST /items, client sees synthetic 500 -> settles intent
	// and confirms the rename landed without duplicating or leaking an intent key.
	dropped := false
	p.host.after = func(method, path string, a *vaultmobile.Answer) {
		if !dropped && method == "POST" && strings.HasPrefix(path, "/api/vaults/"+mine+"/items/") && a.Status == 204 {
			dropped = true
			a.Status, a.Body = 500, []byte(`{"error":"connection lost"}`)
		}
	}
	checked, err = p.client().RenameItem(mine, note.ID, "recovered.txt", nil)
	p.host.after = nil
	if err != nil || checked.Vault() == nil || !dropped {
		t.Fatalf("lost-answer recovery failed: dropped=%v err=%v", dropped, err)
	}
	if _, ok := listByParent(checked.Vault(), sub.ID)["recovered.txt"]; !ok {
		t.Fatal("recovered.txt missing after lost-answer recovery")
	}
	if bytes.Contains(p.floors.data, []byte("kydrive-vault-intent:")) {
		t.Fatalf("unsettled write intent left in floors: %s", p.floors.data)
	}

	// 5b. A server that answers 204 without committing the statement is rejected on post-write verification.
	faked := false
	p.host.before = func(method, path string) *vaultmobile.Answer {
		if !faked && method == "POST" && strings.HasPrefix(path, "/api/vaults/"+mine+"/items/") {
			faked = true
			return &vaultmobile.Answer{Status: 204}
		}
		return nil
	}
	if _, err := p.client().CreateFolder(mine, "", "Ghost", nil); err == nil || !faked {
		t.Fatalf("fake 204 should fail post-write check: faked=%v err=%v", faked, err)
	}
	p.host.before = nil

	// 5c. A 409 feed-head conflict retries on the fresh feed head and succeeds.
	conflicted := false
	p.host.before = func(method, path string) *vaultmobile.Answer {
		if !conflicted && method == "POST" && strings.HasPrefix(path, "/api/vaults/"+mine+"/items/") {
			conflicted = true
			return &vaultmobile.Answer{Status: 409, Body: []byte(`{"error":"Vault state changed"}`)}
		}
		return nil
	}
	checked, err = p.client().CreateFolder(mine, "", "AfterRetry", nil)
	p.host.before = nil
	if err != nil || checked.Vault() == nil || !conflicted {
		t.Fatalf("409 retry failed: conflicted=%v err=%v", conflicted, err)
	}
	if _, ok := listByParent(checked.Vault(), "")["AfterRetry"]; !ok {
		t.Fatal("AfterRetry missing after 409 retry")
	}

	// 6. Shared workspace (p.vault) is refused by CheckOwn (not_own_workspace) when writing.
	sharedChecked, err := p.client().CreateFolder(p.vault, "", "Nope", nil)
	if err != nil || sharedChecked == nil || sharedChecked.Vault() != nil {
		t.Fatalf("shared CreateFolder: checked=%v err=%v", sharedChecked, err)
	}
	if !strings.Contains(string(must(sharedChecked.Outcome())), `"not_own_workspace"`) {
		t.Fatalf("shared outcome: %s", must(sharedChecked.Outcome()))
	}

	// 7. sign_in_again during a write returns a Checked outcome with sign_in_again.
	p.host.before = func(method, path string) *vaultmobile.Answer {
		if method == "PUT" && strings.Contains(path, "/turns/") {
			return &vaultmobile.Answer{Status: 401, Body: []byte(`{"error":"sign_in_again"}`)}
		}
		return nil
	}
	overChecked, err := p.client().CreateFolder(mine, "", "AfterSignOut", nil)
	p.host.before = nil
	if err != nil || overChecked == nil || overChecked.Vault() != nil {
		t.Fatalf("sign_in_again CreateFolder: checked=%v err=%v", overChecked, err)
	}
	if !strings.Contains(string(must(overChecked.Outcome())), `"sign_in_again"`) {
		t.Fatalf("sign_in_again outcome: %s", must(overChecked.Outcome()))
	}
}
