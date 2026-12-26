package api_test

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// TestServeExportBrowser is the server web/browser/export-only.spec.mjs drives, run only by it: a
// multi-tenant KyDrive with the embedded page and a real checkpoint witness on
// KYDRIVE_BROWSER_LISTEN, and a KyIdentity that signs "kim" in, hands over the same app key each
// time and keeps the account's seen-heads record. POST /__test/stop suspends kim's organization,
// which may still export: from then on KyIdentity signs in for the export only.
func TestServeExportBrowser(t *testing.T) {
	listen := os.Getenv("KYDRIVE_BROWSER_LISTEN")
	if listen == "" {
		t.Skip("run by web/browser/export-only.spec.mjs")
	}
	m, f := multiSSO(t)
	org := uuid.NewString()
	recordOrgs(t, m.st.Drive(), m.db, org)
	if _, err := m.db.Exec(`INSERT INTO users(id,username,email,role,status,sso_provider,sso_subject,created_at,updated_at,org_id) VALUES('usr_kim','kim','kim@local.test','user','active','kysignon','kim',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,?)`, org); err != nil {
		t.Fatal(err)
	}
	v := &uploadVault{t: t, kind: vault.Workspace, st: m.st, cfg: m.cfg, org: org}
	v.configure()
	witness := httptest.NewTLSServer(v.witness.Handler())
	t.Cleanup(witness.Close)
	m.cfg.Vault.WitnessURL, m.cfg.SSO.Enabled = witness.URL, true
	m.cfg.Server.AppURL = "http://" + listen

	id := &browserIdentity{t: t, f: f, org: org, kek: make([]byte, 32), ring: uuid.NewString()}
	if _, err := rand.Read(id.kek); err != nil {
		t.Fatal(err)
	}
	f.authorize, f.seen = id.authorize, id.record
	srv := api.NewServer(m.cfg, m.st)
	t.Cleanup(srv.Close)

	ln, err := net.Listen("tcp", listen)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	page := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/__test/stop":
			if _, err := m.db.Exec(`UPDATE drive_orgs SET status='suspended',export_allowed=revision WHERE id=?`, org); err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			id.mu.Lock()
			id.export = true
			id.mu.Unlock()
		case "/__test/quit":
			close(done)
		default:
			srv.ServeHTTP(w, r)
		}
	})}
	go func() { _ = page.Serve(ln) }()
	<-done
	_ = page.Shutdown(t.Context())
}

// browserIdentity is the KyIdentity of TestServeExportBrowser.
type browserIdentity struct {
	t      *testing.T
	f      *fakeKySignOn
	org    string
	kek    []byte
	ring   string
	mu     sync.Mutex
	export bool
	signed int
	issued map[string]bool // access token -> of an export-only sign-in
	key    []byte          // the account's record key
	log    []seenPut
}

type seenPut struct {
	Link      vault.Link `json:"link"`
	Sealed    []byte     `json:"sealed"`
	RecordKey []byte     `json:"record_key,omitempty"`
}

// authorize signs kim in at once and hands the app key over as KyIdentity does (docs/KEYRING.md):
// sealed to the browser's key, in the fragment of the way back.
func (b *browserIdentity) authorize(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	q := r.URL.Query()
	b.signed++
	code := "code-" + strconv.Itoa(b.signed)
	claims := map[string]any{"sub": "kim", "preferred_username": "kim", "sid": code, "nonce": q.Get("nonce"), "org_id": b.org,
		"keyring_handoff": map[string]any{"org_id": b.org, "keyring_version": b.ring, "key_version": 1, "delivered": !b.export}}
	if b.export {
		claims["export_only"] = true
	}
	b.f.idToken = b.f.sign(b.t, "", claims)
	b.f.tokens = []map[string]any{{"access_token": code, "expires_in": 3600}}
	if b.issued == nil {
		b.issued = map[string]bool{}
	}
	b.issued[code] = b.export
	back := q.Get("redirect_uri") + "?" + url.Values{"code": {code}, "state": {q.Get("state")}}.Encode()
	if pk := q.Get("keyring_pk"); pk != "" {
		raw, err := base64.RawURLEncoding.DecodeString(pk)
		if err != nil {
			b.t.Error(err)
		}
		key, err := xwing.ParsePublicKey(raw)
		if err != nil {
			b.t.Error(err)
		}
		info, aad, err := keyringhandoff.HandoffTranscript(keyringhandoff.Binding{Issuer: b.f.issuer, OrgID: b.org, UserID: "kim", ClientID: "client",
			RedirectURI: q.Get("redirect_uri"), Code: code, Nonce: q.Get("nonce"), KeyringPK: pk}, 1, b.ring)
		if err != nil {
			b.t.Error(err)
		}
		sealed, err := xwing.Seal(key, info, aad, b.kek)
		if err != nil {
			b.t.Error(err)
		}
		back += "#" + url.Values{"kh": {base64.RawURLEncoding.EncodeToString(sealed)}, "kh_pk": {"xwing:1"}, "kh_kv": {"1"}, "kh_rv": {b.ring}}.Encode()
	}
	http.Redirect(w, r, back, http.StatusFound)
}

// record is the seen-heads record in one log. It checks If-Match; the page verifies every entry. As
// KyIdentity does (its docs/SEEN-HEADS.md), it takes only a token it issued, and only the read from an
// export-only sign-in.
func (b *browserIdentity) record(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	head := func() any {
		if len(b.log) == 0 {
			return nil
		}
		last := b.log[len(b.log)-1].Link
		return map[string]any{"log_index": 0, "log": b.log[0].Link.Hash(), "sequence": last.Sequence, "hash": last.Hash()}
	}
	export, known := b.issued[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	switch {
	case !known:
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
	case r.Method != http.MethodGet && export:
		b.t.Error("an export-only sign-in wrote to the account's record")
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
	case strings.Contains(r.URL.Path, "/pins/"):
		_, _ = w.Write([]byte(`{}`))
	case r.Method == http.MethodPut:
		var put seenPut
		if err := json.NewDecoder(r.Body).Decode(&put); err != nil {
			http.Error(w, `{"error":"invalid"}`, http.StatusBadRequest)
			return
		}
		at := strings.Repeat("0", 64)
		if len(b.log) > 0 {
			at = b.log[len(b.log)-1].Link.Hash()
		}
		if r.Header.Get("If-Match") != at {
			http.Error(w, `{"error":"precondition_failed"}`, http.StatusPreconditionFailed)
			return
		}
		if b.key == nil {
			b.key = put.RecordKey
		}
		b.log = append(b.log, seenPut{Link: put.Link, Sealed: put.Sealed})
		_ = json.NewEncoder(w).Encode(map[string]any{"head": head(), "receipt": map[string]any{"log": b.log[0].Link.Hash(), "link": put.Link, "signature": "cg=="}})
	default:
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		entries, print := []seenPut{}, ""
		if b.key != nil {
			sum := sha256.Sum256(b.key)
			entries, print = b.log[min(after, len(b.log)):], hex.EncodeToString(sum[:])
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"log_index": 0, "log": "", "entries": entries, "more": false, "head": head(),
			"record_key": map[string]any{"fingerprint": print, "generation": 1, "new_log_required": false}, "reserve": []string{"evidence", "hold"}})
	}
}
