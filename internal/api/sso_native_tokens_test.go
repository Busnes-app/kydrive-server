package api_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

const seenHeadsToken = "/api/vault-seen-heads/token"

func phoneTokens(access, refresh string, expires int) map[string]any {
	return map[string]any{"access_token": access, "refresh_token": refresh, "expires_in": expires}
}

// A phone reaches the seen-heads record with the tokens of its own sign-in, for as long as that lasts.
func TestPhoneReachesTheSeenHeads(t *testing.T) {
	h := newPhoneSignIn(t)
	var auth []string
	h.f.seen = func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		_, _ = io.WriteString(w, `{"entries":[]}`)
	}
	sessions := h.m.count(t, `SELECT COUNT(*) FROM sessions`)
	h.f.tokens = []map[string]any{phoneTokens("access-1", "refresh-1", 3600)}
	fl := h.begin("upmgr")
	d := phoneKey(h)
	linked := phoneSaid(t, h.post(nativeExchange, h.body(fl, d)), 200)
	d.token = linked.Token
	says := func(what string, d *signer, access string) {
		t.Helper()
		w := serve(h.srv, d.request("GET", seenHeadsToken, nil))
		if want := `{"sub":"upmgr","token_sha256":"` + tokenHash(access) + `"}`; w.Code != 200 || strings.TrimSpace(w.Body.String()) != want {
			t.Fatalf("%s: %d %s", what, w.Code, w.Body)
		}
		auth = nil
		w = serve(h.srv, d.request("GET", "/api/vault-seen-heads?log=0&after=0", nil,
			"KyIdentity-Device-Key", "key", "KyIdentity-Date", "1", "KyIdentity-Nonce", "nonce", "KyIdentity-Signature", "sig"))
		if w.Code != 200 || len(auth) != 1 || auth[0] != "Bearer "+access {
			t.Fatalf("%s, the record: %d %s, sent %d requests", what, w.Code, w.Body, len(auth))
		}
	}
	says("signed in", d, "access-1")
	if n := h.m.count(t, `SELECT COUNT(*) FROM sessions`); n != sessions {
		t.Errorf("%d web sessions, %d before", n, sessions)
	}
	if n := h.m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE identity_tokens<>'' AND identity_tokens NOT LIKE '%ccess%' AND identity_tokens NOT LIKE '%refresh%'`); n != 1 {
		t.Errorf("%d links with sealed tokens", n)
	}

	// Signing in again replaces them, and the pair before gets nothing.
	h.f.tokens = []map[string]any{phoneTokens("access-2", "refresh-2", 3600)}
	again := h.begin("upmgr")
	next := phoneKey(h)
	next.token = phoneSaid(t, h.renew(again, linked.Device, d, next), 200).Token
	if e := h.ask(d, "GET", seenHeadsToken, 401); e.Error != "sign_in_again" {
		t.Errorf("the pair before: %+v", e)
	}
	says("signed in again", next, "access-2")

	// A sign-out at KyIdentity ends them, and never the link.
	if w := postLogout(h.srv, h.f.logoutToken(t, "upmgr", again.sid)); w.Code != 200 {
		t.Fatalf("logout: %d %s", w.Code, w.Body)
	}
	if e := h.ask(next, "GET", seenHeadsToken, 401); e.Error != "sign_in_again" {
		t.Errorf("signed out: %+v", e)
	}
	h.ask(next, "GET", "/api/drive/device", 200)
	if n := h.m.count(t, `SELECT COUNT(*) FROM drive_devices WHERE identity_tokens<>''`); n != 0 {
		t.Error("the tokens are kept after the sign-out")
	}
}

// A sign-in that kept no tokens is told to sign in again, as a browser's is.
func TestPhoneWithoutKeptTokens(t *testing.T) {
	h := newPhoneSignIn(t)
	d, _ := h.link("upmgr")
	h.m.exec(t, `UPDATE drive_devices SET identity_tokens=''`)
	if e := h.ask(d, "GET", seenHeadsToken, 403); e.Code != "sign_in_again" {
		t.Errorf("%+v", e)
	}
	h.ask(d, "GET", "/api/vault/account", 200)
}

func (h *phoneSignIn) replica() *api.Server {
	h.t.Helper()
	st, err := store.Open(h.t.Context(), h.cfg.Database, h.cfg.Security.EncryptionKey)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = st.Close() })
	srv := api.NewServer(h.cfg, st)
	h.t.Cleanup(srv.Close)
	return srv
}

// KyIdentity ends the sign-in when a refresh token comes back, so a phone's is refreshed once however
// many replicas it asks at once, and a renewal during a refresh keeps its own tokens.
func TestPhoneTokensRefreshOnceDuringRequests(t *testing.T) {
	h := newPhoneSignIn(t)
	h.f.tokens = []map[string]any{phoneTokens("access-1", "refresh-1", 30)}
	d, linked := h.link("upmgr")
	p := newRotatingRefresh("refresh-1")
	p.gate = make(chan struct{})
	h.f.refresh = p.serve
	servers := []*api.Server{h.srv, h.replica()}
	ask := func(n int) chan string {
		out := make(chan string, n)
		for i := range n {
			r := d.request("GET", seenHeadsToken, nil)
			go func() { w := serve(servers[i%2], r); out <- http.StatusText(w.Code) + w.Body.String() }()
		}
		return out
	}
	answers := ask(6)
	<-p.arrived
	awaitRefreshWaiter(t, h.cfg.Database)
	close(p.gate)
	for range 6 {
		if a := <-answers; !strings.HasPrefix(a, "OK") || !strings.Contains(a, tokenHash("access-2")) {
			t.Errorf("answer %s", a)
		}
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v), want 1", calls, revoked)
	}

	// The next sign-in's tokens are stale too; it is renewed while they are being refreshed.
	h.f.tokens = []map[string]any{phoneTokens("access-3", "refresh-3", 30), phoneTokens("access-4", "refresh-4", 3600)}
	next := phoneKey(h)
	next.token = phoneSaid(t, h.renew(h.begin("upmgr"), linked.Device, d, next), 200).Token
	d = next
	p = newRotatingRefresh("refresh-3")
	p.gate = make(chan struct{})
	h.f.refresh = p.serve
	answers = ask(1)
	<-p.arrived
	last := phoneKey(h)
	last.token = phoneSaid(t, h.renew(h.begin("upmgr"), linked.Device, d, last), 200).Token
	close(p.gate)
	if a := <-answers; !strings.HasPrefix(a, "Forbidden") || !strings.Contains(a, "sign_in_again") {
		t.Errorf("the refresh of the replaced sign-in: %s", a)
	}
	if w := serve(h.srv, last.request("GET", seenHeadsToken, nil)); w.Code != 200 || !strings.Contains(w.Body.String(), tokenHash("access-4")) {
		t.Errorf("the new sign-in: %d %s", w.Code, w.Body)
	}
}

// A sign-in that runs out while its tokens are refreshed gets none of them.
func TestPhoneSignInRunsOutDuringARefresh(t *testing.T) {
	h := newPhoneSignIn(t)
	h.f.tokens = []map[string]any{phoneTokens("access-1", "refresh-1", 30)}
	d, _ := h.link("upmgr")
	p := newRotatingRefresh("refresh-1")
	p.gate = make(chan struct{})
	h.f.refresh = p.serve
	var late atomic.Int64
	start := h.now
	api.SetClockForTest(h.srv, func() time.Time { return start.Add(time.Duration(late.Load())) })
	answer := make(chan *httptest.ResponseRecorder, 1)
	r := d.request("GET", seenHeadsToken, nil)
	go func() { answer <- serve(h.srv, r) }()
	<-p.arrived
	late.Store(int64(drive.NativeSignInLife))
	close(p.gate)
	if w := <-answer; w.Code != 403 || strings.Contains(w.Body.String(), "token_sha256") {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}
