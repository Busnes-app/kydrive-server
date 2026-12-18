package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// staleLogin is a sign-in's code exchange whose access token is already within the refresh margin.
var staleLogin = map[string]any{"access_token": "access-1", "refresh_token": "refresh-1", "expires_in": 30}

// rotatingRefresh answers refresh grants as KyIdentity does: a refresh token works once and is
// rotated; a spent one revokes the family, and every refresh after that is invalid_grant.
type rotatingRefresh struct {
	mu      sync.Mutex
	live    string // the family's unspent refresh token
	calls   int
	revoked bool
	arrived chan struct{} // gets a value as each refresh arrives (buffered)
	gate    chan struct{} // when not nil, each refresh waits for it to close before answering
}

func newRotatingRefresh(live string) *rotatingRefresh {
	return &rotatingRefresh{live: live, arrived: make(chan struct{}, 64)}
}

func (p *rotatingRefresh) serve(w http.ResponseWriter, r *http.Request) {
	p.arrived <- struct{}{}
	if p.gate != nil {
		<-p.gate
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	if p.revoked || r.PostForm.Get("refresh_token") != p.live {
		p.revoked = true
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":"invalid_grant"}`)
		return
	}
	p.live = fmt.Sprintf("refresh-%d", p.calls+1)
	_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fmt.Sprintf("access-%d", p.calls+1), "token_type": "Bearer",
		"refresh_token": p.live, "expires_in": 3600})
}

func (p *rotatingRefresh) count() (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls, p.revoked
}

// replica is a second KyDrive replica: its own server on its own store handle to the same database.
func (x *seenRelay) replica() *api.Server {
	x.t.Helper()
	st, err := store.Open(context.Background(), x.cfg.Database, x.cfg.Security.EncryptionKey)
	if err != nil {
		x.t.Fatal(err)
	}
	x.t.Cleanup(func() { _ = st.Close() })
	srv := api.NewServer(x.cfg, st)
	x.t.Cleanup(srv.Close)
	return srv
}

func (x *seenRelay) tokenRequest() *http.Request {
	return x.d.request("GET", "/api/vault-seen-heads/token", nil, "Origin", x.app)
}

// tokens runs the requests at once, one per server in turn, and returns each answer.
func (x *seenRelay) tokens(servers []*api.Server, n int) []string {
	reqs := make([]*http.Request, n)
	for i := range reqs {
		reqs[i] = x.tokenRequest() // signed here: the signer is not shared across goroutines
	}
	out := make([]string, n)
	var wg sync.WaitGroup
	for i, r := range reqs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := serve(servers[i%len(servers)], r)
			out[i] = fmt.Sprintf("%d %s", w.Code, strings.TrimSpace(w.Body.String()))
		}()
	}
	wg.Wait()
	return out
}

func (x *seenRelay) sessionHash() string {
	x.t.Helper()
	var hash string
	if err := testdb.Open(x.t, x.cfg.Database).QueryRow(`SELECT token_hash FROM sessions WHERE identity_tokens<>''`).Scan(&hash); err != nil {
		x.t.Fatal(err)
	}
	return hash
}

// awaitRefreshWaiter returns once another request waits on a sign-in's refresh lock: on
// PostgreSQL an ungranted advisory lock, on SQLite (an in-process lock) after a pause.
func awaitRefreshWaiter(t *testing.T, cfg config.DatabaseConfig) {
	t.Helper()
	if !testdb.Postgres() {
		time.Sleep(300 * time.Millisecond)
		return
	}
	db := testdb.Open(t, cfg)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND NOT granted`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
	}
	t.Fatal("no request waited on the refresh lock")
}

// TestSeenHeadsRefreshIsSingleAcrossReplicas: concurrent requests for one sign-in on two replicas
// (two store handles) make exactly one refresh at KyIdentity, and all get its new token. Without
// the store's lock the second replica would present the spent refresh token, and KyIdentity would
// revoke the family.
func TestSeenHeadsRefreshIsSingleAcrossReplicas(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-1")
	p.gate = make(chan struct{})
	x.f.refresh = p.serve
	servers := []*api.Server{x.srv, x.replica()}
	answers := make(chan []string, 1)
	go func() { answers <- x.tokens(servers, 8) }()
	<-p.arrived                           // one replica's refresh is at KyIdentity, holding the lock
	awaitRefreshWaiter(t, x.cfg.Database) // the other replica's waits for it
	close(p.gate)
	got := <-answers
	want := "200 " + `{"sub":"seen-user","token_sha256":"` + tokenHash("access-2") + `"}`
	for i, g := range got {
		if g != want {
			t.Errorf("request %d on replica %d: %s", i, i%2, g)
		}
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes at KyIdentity (revoked %v), want exactly 1", calls, revoked)
	}
	// Later requests on either replica use the stored pair.
	if got := x.tokens(servers, 2); got[0] != want || got[1] != want {
		t.Fatalf("after the refresh: %v", got)
	}
	if calls, _ := p.count(); calls != 1 {
		t.Fatalf("%d refreshes", calls)
	}
}

// TestSeenHeadsRefreshUsesTheStoredPair: a replica that read the stale pair while another
// replica's refresh was in flight waits for the lock, rereads, and uses the pair that refresh
// stored instead of refreshing with the spent token.
func TestSeenHeadsRefreshUsesTheStoredPair(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-1")
	p.gate = make(chan struct{})
	x.f.refresh = p.serve
	other := x.replica()
	first, second := x.tokenRequest(), x.tokenRequest()
	answers := make(chan string, 2)
	go func() { w := serve(x.srv, first); answers <- fmt.Sprint(w.Code, " ", w.Body.String()) }()
	<-p.arrived // the first replica holds the lock, its refresh at KyIdentity
	go func() { w := serve(other, second); answers <- fmt.Sprint(w.Code, " ", w.Body.String()) }()
	awaitRefreshWaiter(t, x.cfg.Database) // the second read the stale pair and waits for the lock
	close(p.gate)
	for range 2 {
		if a := <-answers; !strings.HasPrefix(a, "200 ") || !strings.Contains(a, tokenHash("access-2")) {
			t.Errorf("answer %s", a)
		}
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v), want 1", calls, revoked)
	}
}

// TestSeenHeadsRefreshRevokedFamily: KyIdentity's invalid_grant marks the sign-in for a new
// sign-in. The token route and the relay answer 403 sign_in_again on every replica, and nothing
// refreshes or reaches KyIdentity again.
func TestSeenHeadsRefreshRevokedFamily(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-spent-elsewhere") // the family is already revoked
	x.f.refresh = p.serve
	signInAgain := func(code int, body string) bool {
		var v struct{ Code string }
		return code == http.StatusForbidden && json.Unmarshal([]byte(body), &v) == nil && v.Code == "sign_in_again"
	}
	servers := []*api.Server{x.srv, x.replica()}
	for i := range 4 {
		w := serve(servers[i%2], x.tokenRequest())
		if !signInAgain(w.Code, w.Body.String()) || strings.Contains(w.Body.String(), "token_sha256") {
			t.Fatalf("token %d: %d %s", i, w.Code, w.Body)
		}
	}
	if code, body := x.send(x.d, "GET", "/api/vault-seen-heads?log=0&after=0", nil); !signInAgain(code, body) {
		t.Fatalf("relay: %d %s", code, body)
	}
	if hits := x.taken(); len(hits) != 0 {
		t.Fatalf("an ended sign-in reached KyIdentity: %v", hits)
	}
	if calls, _ := p.count(); calls != 1 {
		t.Fatalf("%d refreshes, want 1 and no retry", calls)
	}
	var marked string
	if err := testdb.Open(t, x.cfg.Database).QueryRow(`SELECT identity_tokens FROM sessions WHERE identity_tokens<>''`).Scan(&marked); err != nil || marked != "reauth" {
		t.Fatalf("sign-in marked %q: %v", marked, err)
	}
}

// TestSeenHeadsRefreshLockTimeout: a request that cannot take the sign-in's refresh lock within
// the wait answers 503 and refreshes nothing; once the holder releases it, the next refreshes.
func TestSeenHeadsRefreshLockTimeout(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-1")
	x.f.refresh = p.serve
	api.SetSeenRefreshTimingForTest(t, 200*time.Millisecond, 10*time.Second)
	session := x.sessionHash()
	holder, err := store.Open(context.Background(), x.cfg.Database, x.cfg.Security.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- holder.Drive().RefreshLoginTokens(context.Background(), session, time.Second, func(_ context.Context, sealed string) (string, error) {
			close(held)
			<-release
			return sealed, nil
		})
	}()
	<-held
	start := time.Now()
	w := serve(x.srv, x.tokenRequest())
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("while the lock is held: %d %s", w.Code, w.Body)
	}
	if waited := time.Since(start); waited < 150*time.Millisecond || waited > 5*time.Second {
		t.Errorf("waited %v for a 200ms lock wait", waited)
	}
	if calls, _ := p.count(); calls != 0 {
		t.Fatalf("refreshed without the lock: %d", calls)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if w := serve(x.srv, x.tokenRequest()); w.Code != 200 || !strings.Contains(w.Body.String(), tokenHash("access-2")) {
		t.Fatalf("after the lock was released: %d %s", w.Code, w.Body)
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v)", calls, revoked)
	}
}
