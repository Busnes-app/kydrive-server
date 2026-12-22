package api_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
		done <- holder.Drive().RefreshLoginTokens(context.Background(), session, time.Second, func(string) (bool, error) {
			close(held)
			<-release
			return false, nil
		}, nil)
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

// refuseSessionWrites makes the database refuse updates of sessions that set column, while
// reads go on: the first n (n > 0), or every one (n < 0). It undoes itself at the test's end, and
// liftRefusal undoes it earlier. Refusing identity_refresh_state refuses a refresh's claim (and
// its completion); refusing identity_tokens lets the claim through and refuses the completion.
func refuseSessionWrites(t *testing.T, cfg config.DatabaseConfig, column string, n int) {
	t.Helper()
	db := testdb.Open(t, cfg)
	var setup []string
	if testdb.Postgres() {
		cond := "true"
		if n > 0 {
			setup = append(setup, `CREATE SEQUENCE seen_fail_seq`) // nextval survives the rollback
			cond = fmt.Sprintf("nextval('seen_fail_seq') <= %d", n)
		}
		setup = append(setup, `CREATE FUNCTION seen_fail() RETURNS trigger AS $$ BEGIN IF `+cond+` THEN RAISE EXCEPTION 'refused'; END IF; RETURN NEW; END $$ LANGUAGE plpgsql`,
			`CREATE TRIGGER seen_fail BEFORE UPDATE OF `+column+` ON sessions FOR EACH ROW EXECUTE FUNCTION seen_fail()`)
	} else {
		body := `SELECT RAISE(FAIL, 'refused');`
		when := ""
		if n > 0 {
			// RAISE(FAIL) keeps what the statement already changed, so the count goes down.
			setup = append(setup, `CREATE TABLE seen_fail_left (n INTEGER)`, fmt.Sprintf(`INSERT INTO seen_fail_left VALUES (%d)`, n))
			when = ` WHEN (SELECT n FROM seen_fail_left) > 0`
			body = `UPDATE seen_fail_left SET n = n - 1; ` + body
		}
		setup = append(setup, `CREATE TRIGGER seen_fail BEFORE UPDATE OF `+column+` ON sessions`+when+` BEGIN `+body+` END`)
	}
	for _, q := range setup {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	t.Cleanup(func() { lift(t, db) })
}

// liftRefusal makes the database writable again (refuseSessionWrites).
func liftRefusal(t *testing.T, cfg config.DatabaseConfig) { lift(t, testdb.Open(t, cfg)) }

func lift(t *testing.T, db *sql.DB) {
	for _, q := range map[bool][]string{
		true:  {`DROP TRIGGER IF EXISTS seen_fail ON sessions`, `DROP FUNCTION IF EXISTS seen_fail()`, `DROP SEQUENCE IF EXISTS seen_fail_seq`},
		false: {`DROP TRIGGER IF EXISTS seen_fail`, `DROP TABLE IF EXISTS seen_fail_left`},
	}[testdb.Postgres()] {
		if _, err := db.Exec(q); err != nil {
			t.Errorf("%s: %v", q, err)
		}
	}
}

// loginRow is a sign-in's sessions row as a refresh leaves it.
type loginRow struct {
	tokens, state string
	attempt       int64
}

func (x *seenRelay) loginRow(session string) loginRow {
	x.t.Helper()
	var r loginRow
	if err := testdb.Open(x.t, x.cfg.Database).QueryRow(`SELECT identity_tokens, identity_refresh_state, identity_refresh_attempt FROM sessions WHERE token_hash=?`, session).Scan(&r.tokens, &r.state, &r.attempt); err != nil {
		x.t.Fatal(err)
	}
	return r
}

func (x *seenRelay) storedTokens() string {
	x.t.Helper()
	return x.loginRow(x.sessionHash()).tokens
}

func isSignInAgain(code int, body string) bool {
	var v struct{ Code string }
	return code == http.StatusForbidden && json.Unmarshal([]byte(body), &v) == nil && v.Code == "sign_in_again"
}

// refusesEverywhere checks that the token route on each server, and the relay, answer
// sign_in_again and that nothing reached KyIdentity's seen-heads routes.
func (x *seenRelay) refusesEverywhere(servers ...*api.Server) {
	x.t.Helper()
	for i, srv := range servers {
		if w := serve(srv, x.tokenRequest()); !isSignInAgain(w.Code, w.Body.String()) || strings.Contains(w.Body.String(), "token_sha256") {
			x.t.Fatalf("token on server %d: %d %s", i, w.Code, w.Body)
		}
		headers := []string{"Origin", x.app, "KyIdentity-Device-Key", "key", "KyIdentity-Date", "1", "KyIdentity-Nonce", "nonce", "KyIdentity-Signature", "sig"}
		if w := serve(srv, x.d.request("GET", "/api/vault-seen-heads?log=0&after=0", nil, headers...)); !isSignInAgain(w.Code, w.Body.String()) {
			x.t.Fatalf("relay on server %d: %d %s", i, w.Code, w.Body)
		}
	}
	if hits := x.taken(); len(hits) != 0 {
		x.t.Fatalf("an ended sign-in reached KyIdentity: %v", hits)
	}
}

// newSignInWorks signs the user in again (a new sessions row, its own refresh family), links a
// vault browser from it, and checks that its stale token refreshes once and is answered.
func (x *seenRelay) newSignInWorks(servers ...*api.Server) {
	x.t.Helper()
	x.f.tokens = []map[string]any{{"access_token": "access-new", "refresh_token": "refresh-new", "expires_in": 30}}
	cookie := sessionCookie(ssoLogin(x.t, x.srv, x.f, "seen-user", "sid-seen-again"))
	if cookie == nil {
		x.t.Fatal("the new SSO login issued no session")
	}
	stepUpSession(x.t, x.st, cookie, "approve")
	d := linkBrowserStepped(x.t, x.srv, cookie, x.app)
	p := newRotatingRefresh("refresh-new")
	x.f.refresh = p.serve
	want := "200 " + `{"sub":"seen-user","token_sha256":"` + tokenHash("access-2") + `"}`
	for i, srv := range servers {
		w := serve(srv, d.request("GET", "/api/vault-seen-heads/token", nil, "Origin", x.app))
		if got := fmt.Sprintf("%d %s", w.Code, strings.TrimSpace(w.Body.String())); got != want {
			x.t.Fatalf("new sign-in on server %d: %s", i, got)
		}
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		x.t.Fatalf("new sign-in: %d refreshes (revoked %v), want 1", calls, revoked)
	}
	x.refusesEverywhere(servers...) // the old sign-in stays ended
}

// TestSeenHeadsRefreshStoreIsRetried: the store refuses a refreshed pair twice. The refresh tries
// again under the same lock, stores it with the claim cleared, and every replica then uses it;
// KyIdentity sees one refresh and never a spent token.
func TestSeenHeadsRefreshStoreIsRetried(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-1")
	x.f.refresh = p.serve
	session := x.sessionHash()
	before := x.loginRow(session)
	refuseSessionWrites(t, x.cfg.Database, "identity_tokens", 2)
	want := "200 " + `{"sub":"seen-user","token_sha256":"` + tokenHash("access-2") + `"}`
	if got := x.tokens([]*api.Server{x.srv}, 1); got[0] != want {
		t.Fatalf("token: %s", got[0])
	}
	if after := x.loginRow(session); after.tokens == before.tokens || after.tokens == "reauth" || after.state != "idle" || after.attempt != before.attempt+1 {
		t.Fatalf("the refreshed pair was not stored: %+v", after)
	}
	if got := x.tokens([]*api.Server{x.srv, x.replica()}, 4); got[0] != want || got[1] != want || got[2] != want || got[3] != want {
		t.Fatalf("after the retried store: %v", got)
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v), want 1", calls, revoked)
	}
}

// TestSeenHeadsRefreshClaimRefused: a database that serves reads but refuses writes refuses the
// claim, so no replica calls KyIdentity: each answers 503 with Retry-After, and the row is
// unchanged. Once the database takes writes again, the same refresh token refreshes once,
// because it was never presented.
func TestSeenHeadsRefreshClaimRefused(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-1")
	x.f.refresh = p.serve
	session := x.sessionHash()
	before := x.loginRow(session)
	refuseSessionWrites(t, x.cfg.Database, "identity_refresh_state", -1)
	servers := []*api.Server{x.srv, x.replica()}
	for i := range 4 {
		w := serve(servers[i%2], x.tokenRequest())
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Fatalf("token %d with the claim refused: %d %s", i, w.Code, w.Body)
		}
	}
	if calls, _ := p.count(); calls != 0 || len(p.arrived) != 0 {
		t.Fatalf("KyIdentity was called %d times without a claim", calls)
	}
	if after := x.loginRow(session); after != before {
		t.Fatalf("row changed: %+v, was %+v", after, before)
	}
	liftRefusal(t, x.cfg.Database)
	want := "200 " + `{"sub":"seen-user","token_sha256":"` + tokenHash("access-2") + `"}`
	if got := x.tokens(servers, 2); got[0] != want || got[1] != want {
		t.Fatalf("once writable: %v", got)
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v), want 1", calls, revoked)
	}
}

// TestSeenHeadsRefreshStoreLostFailsClosed: the claim commits, KyIdentity rotates the pair, and
// then the database refuses the completion on every attempt (it still serves reads). The
// refreshing replica answers sign_in_again, never the unstored pair. The row keeps the spent pair
// under the uncompleted claim, so the other replica (its own store handle) refuses too without
// presenting the spent token, and so does a replica started after the database recovers. A new
// sign-in then works as usual.
func TestSeenHeadsRefreshStoreLostFailsClosed(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-1")
	x.f.refresh = p.serve
	session := x.sessionHash()
	before := x.loginRow(session)
	refuseSessionWrites(t, x.cfg.Database, "identity_tokens", -1)
	other := x.replica()
	if w := serve(x.srv, x.tokenRequest()); !isSignInAgain(w.Code, w.Body.String()) {
		t.Fatalf("refreshing replica: %d %s", w.Code, w.Body)
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v), want 1", calls, revoked)
	}
	if got := x.loginRow(session); got.tokens != before.tokens || got.state != "in_flight" || got.attempt != before.attempt+1 {
		t.Fatalf("row after the lost completion: %+v", got)
	}
	x.refusesEverywhere(other, x.srv)
	liftRefusal(t, x.cfg.Database)
	restarted := x.replica()
	x.refusesEverywhere(restarted, other)
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v): a spent refresh token was presented", calls, revoked)
	}
	x.newSignInWorks(restarted, other)
}

// TestSeenHeadsRefreshCrashAfterClaim: a replica claims the refresh, KyIdentity rotates the pair,
// and the replica dies before storing it (its goroutine exits, its store closes, its lock goes).
// A restarted replica, and any other, refuses the sign-in without presenting the spent token. A
// new sign-in then works as usual.
func TestSeenHeadsRefreshCrashAfterClaim(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-1")
	x.f.refresh = p.serve
	session := x.sessionHash()
	crashed, err := store.Open(context.Background(), x.cfg.Database, x.cfg.Security.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		_ = crashed.Drive().RefreshLoginTokens(context.Background(), session, time.Second, func(string) (bool, error) { return true, nil },
			func(context.Context, string) (string, error) {
				p.mu.Lock()
				p.calls, p.live = p.calls+1, "refresh-2" // KyIdentity spent refresh-1
				p.mu.Unlock()
				runtime.Goexit() // the crash: nothing after the call runs
				return "", nil
			})
	}()
	<-gone
	_ = crashed.Close()
	if got := x.loginRow(session); got.state != "in_flight" {
		t.Fatalf("row after the crash: %+v", got)
	}
	restarted := x.replica()
	x.refusesEverywhere(restarted, x.srv)
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v): a spent refresh token was presented", calls, revoked)
	}
	x.newSignInWorks(restarted, x.srv)
}

// TestSeenHeadsRefreshOutcomeUnknown: KyIdentity answers a refresh with a server error, so the
// refresh token may be spent. The sign-in is marked reauth, and no replica presents it again.
func TestSeenHeadsRefreshOutcomeUnknown(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-1")
	x.f.refresh = func(w http.ResponseWriter, r *http.Request) {
		p.serve(httptest.NewRecorder(), r) // KyIdentity rotated, then its answer was lost
		w.WriteHeader(http.StatusBadGateway)
	}
	session := x.sessionHash()
	x.refusesEverywhere(x.srv, x.replica())
	if got := x.loginRow(session); got.tokens != "reauth" || got.state != "idle" {
		t.Fatalf("row: %+v", got)
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v), want 1", calls, revoked)
	}
}

// TestSeenHeadsRefreshRefusalIsUnknown: KyIdentity (or a proxy in front of it) receives the
// refresh, spends the token, then answers 429 or an OAuth error other than invalid_grant. A status
// does not prove the token unspent, so the sign-in is marked reauth, and no replica presents the
// token again.
func TestSeenHeadsRefreshRefusalIsUnknown(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"rate limited":    {http.StatusTooManyRequests, `{"error":"slow_down"}`},
		"invalid_request": {http.StatusBadRequest, `{"error":"invalid_request"}`},
		// Not KyIdentity's refusal of the client: only a 401 with the code invalid_client is.
		"401 without a code":  {http.StatusUnauthorized, `<html>Unauthorized</html>`},
		"invalid_client, 400": {http.StatusBadRequest, `{"error":"invalid_client"}`},
		"a proxy's 429":       {http.StatusTooManyRequests, `Too Many Requests`},
		"request_timeout":     {http.StatusServiceUnavailable, `{"error":"request_timeout"}`},
		"a proxy's 503":       {http.StatusServiceUnavailable, `Service Unavailable`},
	} {
		t.Run(name, func(t *testing.T) {
			x := newSeenRelay(t, staleLogin)
			p := newRotatingRefresh("refresh-1")
			x.f.refresh = func(w http.ResponseWriter, r *http.Request) {
				p.serve(httptest.NewRecorder(), r) // the token was spent before the refusal
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.body)
			}
			session := x.sessionHash()
			x.refusesEverywhere(x.srv, x.replica())
			if got := x.loginRow(session); got.tokens != "reauth" || got.state != "idle" {
				t.Fatalf("row: %+v", got)
			}
			if calls, revoked := p.count(); calls != 1 || revoked {
				t.Fatalf("%d refreshes (revoked %v), want 1", calls, revoked)
			}
		})
	}
}

// TestSeenHeadsRefreshClientRefused: KyIdentity refuses KyDrive's own client (a wrong secret)
// before it looks at the refresh token. The sign-in keeps its pair, the requests get 503, and
// KyIdentity is not asked again for a while: a 429 without KyIdentity's code, as a proxy's limit
// would answer, says nothing about the token. Once the secret is right the same sign-in refreshes.
func TestSeenHeadsRefreshClientRefused(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-1")
	var refused atomic.Int32
	x.f.refresh = func(w http.ResponseWriter, _ *http.Request) {
		if refused.Add(1) > 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid_client","error_description":"refresh-1"}`)
	}
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })

	session := x.sessionHash()
	before := x.loginRow(session)
	for i := range 3 {
		w := serve(x.srv, x.tokenRequest())
		if w.Code != http.StatusServiceUnavailable || !retryWithin(w, 30) || strings.Contains(w.Body.String(), "sign_in_again") {
			t.Fatalf("request %d with a refused client: %d %s", i, w.Code, w.Body)
		}
	}
	if n := refused.Load(); n != 1 {
		t.Fatalf("KyIdentity was asked %d times, want 1", n)
	}
	if got := x.loginRow(session); got.tokens != before.tokens || got.state != "idle" || got.attempt != before.attempt+1 {
		t.Fatalf("row after a refused client: %+v, before %+v", got, before)
	}
	log.SetOutput(prev)
	if out := logs.String(); strings.Count(out, "invalid_client") != 1 || strings.Contains(out, "refresh-1") || strings.Contains(out, "access-1") || strings.Contains(out, x.cfg.SSO.KySignOnSecret) {
		t.Fatalf("log: %s", out)
	}

	x.f.refresh = p.serve // the secret is right again
	want := "200 " + `{"sub":"seen-user","token_sha256":"` + tokenHash("access-2") + `"}`
	if got := x.tokens([]*api.Server{x.replica()}, 1); got[0] != want { // a restart, or another replica
		t.Fatalf("with the right secret: %s", got[0])
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v), want 1", calls, revoked)
	}
}

// TestSeenHeadsRefreshClientRefusedEnds: the pause after a refused client ends without a restart.
func TestSeenHeadsRefreshClientRefusedEnds(t *testing.T) {
	api.SetSeenRefreshPauseForTest(t, 50*time.Millisecond)
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-1")
	x.f.refresh = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":"invalid_client"}`)
	}
	if w := serve(x.srv, x.tokenRequest()); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("with a refused client: %d %s", w.Code, w.Body)
	}
	x.f.refresh = p.serve
	time.Sleep(60 * time.Millisecond)
	if w := serve(x.srv, x.tokenRequest()); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tokenHash("access-2")) {
		t.Fatalf("after the pause: %d %s", w.Code, w.Body)
	}
}

// TestSeenHeadsRefreshRateLimited: KyIdentity's own 429 comes before it looks at the refresh token.
// The sign-in keeps its pair, the requests get 503, nothing is refreshed until the pause ends, and
// then the same sign-in refreshes.
func TestSeenHeadsRefreshRateLimited(t *testing.T) {
	api.SetSeenRefreshPauseForTest(t, time.Hour)
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-1")
	var limited atomic.Int32
	x.f.refresh = func(w http.ResponseWriter, _ *http.Request) {
		limited.Add(1)
		http.Error(w, `{"error":"rate_limit_exceeded","error_description":"Too many requests"}`, http.StatusTooManyRequests)
	}
	session := x.sessionHash()
	before := x.loginRow(session)
	for i := range 3 {
		w := serve(x.srv, x.tokenRequest())
		if w.Code != http.StatusServiceUnavailable || !retryWithin(w, 3600) || strings.Contains(w.Body.String(), "sign_in_again") {
			t.Fatalf("request %d while limited: %d %s", i, w.Code, w.Body)
		}
	}
	if n := limited.Load(); n != 1 {
		t.Fatalf("KyIdentity was asked %d times, want 1", n)
	}
	if got := x.loginRow(session); got.tokens != before.tokens || got.state != "idle" || got.attempt != before.attempt+1 {
		t.Fatalf("row while limited: %+v, before %+v", got, before)
	}
	x.f.refresh = p.serve
	want := "200 " + `{"sub":"seen-user","token_sha256":"` + tokenHash("access-2") + `"}`
	if got := x.tokens([]*api.Server{x.replica()}, 1); got[0] != want { // the pause is this replica's own
		t.Fatalf("after the limit: %s", got[0])
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v), want 1", calls, revoked)
	}
}

// retryWithin reports a Retry-After of at most limit seconds, and more than none.
func retryWithin(w *httptest.ResponseRecorder, limit int) bool {
	s, err := strconv.Atoi(w.Header().Get("Retry-After"))
	return err == nil && s > 0 && s <= limit
}

// TestSeenHeadsRefreshTryLater: KyIdentity answers 503 temporarily_unavailable or database_busy.
// The sign-in keeps its pair, the request gets 503, and it is not refreshed before KyIdentity's
// Retry-After. The next refresh presents the same token. If that is still good, the sign-in goes
// on; if it was spent after all (a connection lost during KyIdentity's commit), invalid_grant ends
// the sign-in, once, and nothing presents the token again.
func TestSeenHeadsRefreshTryLater(t *testing.T) {
	for name, c := range map[string]struct {
		code, after string
		spent       bool
	}{
		"temporarily_unavailable, then 200":           {"temporarily_unavailable", "5", false},
		"database_busy, then 200":                     {"database_busy", "7", false},
		"temporarily_unavailable, then invalid_grant": {"temporarily_unavailable", "5", true},
	} {
		t.Run(name, func(t *testing.T) {
			x := newSeenRelay(t, staleLogin)
			p := newRotatingRefresh("refresh-1")
			var asked atomic.Int32
			x.f.refresh = func(w http.ResponseWriter, r *http.Request) {
				asked.Add(1)
				if c.spent {
					p.serve(httptest.NewRecorder(), r) // the rotation was saved, its answer lost
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", c.after)
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = fmt.Fprintf(w, `{"error":%q,"error_description":"refresh-1"}`, c.code)
			}
			session := x.sessionHash()
			before := x.loginRow(session)
			limit, _ := strconv.Atoi(c.after)
			start := time.Now()
			if w := serve(x.srv, x.tokenRequest()); w.Code != http.StatusServiceUnavailable || !retryWithin(w, limit) || strings.Contains(w.Body.String(), "sign_in_again") {
				t.Fatalf("answer: %d %v %s", w.Code, w.Header(), w.Body)
			}
			if got := x.loginRow(session); got.tokens != before.tokens || got.state != "idle" || got.attempt != before.attempt+1 {
				t.Fatalf("row: %+v, before %+v", got, before)
			}
			// A longer wait, so that the next request falls in it however slow this test is.
			if end := api.SetSeenWaitLeftForTest(x.srv, session, time.Hour); end.Before(start.Add(time.Duration(limit) * time.Second)) {
				t.Fatalf("the wait ended %v after the request, before Retry-After", end.Sub(start))
			}
			if w := serve(x.srv, x.tokenRequest()); w.Code != http.StatusServiceUnavailable || asked.Load() != 1 {
				t.Fatalf("before Retry-After: %d %s, KyIdentity asked %d times", w.Code, w.Body, asked.Load())
			}

			x.f.refresh = p.serve
			api.SetSeenWaitLeftForTest(x.srv, session, 0)
			w := serve(x.srv, x.tokenRequest())
			if !c.spent {
				if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tokenHash("access-2")) {
					t.Fatalf("retry: %d %s", w.Code, w.Body)
				}
				if calls, revoked := p.count(); calls != 1 || revoked {
					t.Fatalf("%d refreshes (revoked %v), want 1", calls, revoked)
				}
				return
			}
			if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "sign_in_again") {
				t.Fatalf("retry of a spent token: %d %s", w.Code, w.Body)
			}
			x.refusesEverywhere(x.srv, x.replica())
			if got := x.loginRow(session); got.tokens != "reauth" || got.state != "idle" {
				t.Fatalf("row after invalid_grant: %+v", got)
			}
			if calls, _ := p.count(); calls != 2 {
				t.Fatalf("the token was presented %d times, want 2", calls)
			}
		})
	}
}

// TestSeenHeadsWaitIsPerSignIn: KyIdentity could not complete one sign-in's refresh. Another
// sign-in on the same replica refreshes at once; the first asks again only when its wait is over,
// and then goes on.
func TestSeenHeadsWaitIsPerSignIn(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	a := x.sessionHash()
	var asked atomic.Int32
	pa := newRotatingRefresh("refresh-1")
	x.f.refresh = func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"error":"temporarily_unavailable"}`)
	}
	if w := serve(x.srv, x.tokenRequest()); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("sign-in A: %d %s", w.Code, w.Body)
	}
	api.SetSeenWaitLeftForTest(x.srv, a, time.Hour) // however slow this test is

	x.f.tokens = []map[string]any{{"access_token": "access-b", "refresh_token": "refresh-b", "expires_in": 30}}
	b := sessionCookie(ssoLogin(t, x.srv, x.f, "seen-user-b", "sid-seen-b"))
	if b == nil {
		t.Fatal("second sign-in issued no session")
	}
	stepUpSession(t, x.st, b, "approve")
	db := linkBrowserStepped(t, x.srv, b, x.app)
	x.f.refresh = newRotatingRefresh("refresh-b").serve
	if w := serve(x.srv, db.request("GET", "/api/vault-seen-heads/token", nil, "Origin", x.app)); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tokenHash("access-2")) {
		t.Fatalf("sign-in B while A waits: %d %s", w.Code, w.Body)
	}

	x.f.refresh = pa.serve
	if w := serve(x.srv, x.tokenRequest()); w.Code != http.StatusServiceUnavailable || !retryWithin(w, 3600) {
		t.Fatalf("sign-in A in its wait: %d %s", w.Code, w.Body)
	}
	if calls, _ := pa.count(); calls != 0 || asked.Load() != 1 {
		t.Fatalf("KyIdentity was asked for A %d times, want 1", int(asked.Load())+calls)
	}
	api.SetSeenWaitLeftForTest(x.srv, a, 0)
	if w := serve(x.srv, x.tokenRequest()); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tokenHash("access-2")) {
		t.Fatalf("sign-in A after its wait: %d %s", w.Code, w.Body)
	}
}

// TestSeenHeadsWaitsAreBounded: a full table of waits drops those that are over, or else the one
// that ends first; and one log line in seenRefreshPause covers every sign-in.
func TestSeenHeadsWaitsAreBounded(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	const most = api.SeenWaitsMaxForTest
	held := func(session string, want bool) {
		t.Helper()
		if n, ok := api.SeenWaitsForTest(x.srv, session); ok != want || n > most {
			t.Fatalf("%s held %v of %d waits, want %v", session, ok, n, want)
		}
	}
	reports := 0
	for i := range most {
		if api.WaitSeenForTest(x.srv, fmt.Sprint(i), time.Hour+time.Duration(i)*time.Second) {
			reports++
		}
	}
	if reports != 1 {
		t.Fatalf("%d waits logged, want 1", reports)
	}
	if n, _ := api.SeenWaitsForTest(x.srv, ""); n != most {
		t.Fatalf("%d waits, want %d", n, most)
	}
	api.WaitSeenForTest(x.srv, "one more", 2*time.Hour)
	held("0", false)
	held("1", true)
	held("one more", true)
	api.SetSeenWaitLeftForTest(x.srv, "7", 0)
	api.WaitSeenForTest(x.srv, "another", 2*time.Hour)
	held("7", false)
	held("1", true)
	held("another", true)
}

// TestSeenHeadsLongerPauseWins: a sign-in's short wait does not end the pause of a refused client,
// nor the pause a sign-in's longer wait.
func TestSeenHeadsLongerPauseWins(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	for name, c := range map[string][2]time.Duration{"pause": {time.Hour, time.Second}, "wait": {time.Second, time.Hour}} {
		api.SetSeenRefreshPauseForTest(t, c[0])
		api.PauseSeenForTest(x.srv)
		api.WaitSeenForTest(x.srv, x.sessionHash(), c[1])
		w := serve(x.srv, x.tokenRequest())
		if s, err := strconv.Atoi(w.Header().Get("Retry-After")); w.Code != http.StatusServiceUnavailable || err != nil || s < 3000 {
			t.Fatalf("longer %s: %d, Retry-After %q", name, w.Code, w.Header().Get("Retry-After"))
		}
	}
}

// TestSeenHeadsRefreshNotSent: no connection to KyIdentity's token endpoint can be made, so the
// refresh token never left KyDrive. The claim is released with the pair kept, the request gets
// 502, and the next refresh presents the same, unspent token.
func TestSeenHeadsRefreshNotSent(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-1")
	x.f.refresh = p.serve
	reachable := http.DefaultTransport
	refusing := reachable.(*http.Transport).Clone()
	refusing.DialContext = func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}
	http.DefaultTransport = refusing
	session := x.sessionHash()
	before := x.loginRow(session)
	w := serve(x.srv, x.tokenRequest())
	http.DefaultTransport = reachable
	if w.Code != http.StatusBadGateway {
		t.Fatalf("unreachable token endpoint: %d %s", w.Code, w.Body)
	}
	if got := x.loginRow(session); got.tokens != before.tokens || got.state != "idle" || got.attempt != before.attempt+1 {
		t.Fatalf("row after a refresh never sent: %+v", got)
	}
	if calls, _ := p.count(); calls != 0 {
		t.Fatalf("%d refreshes reached KyIdentity", calls)
	}
	want := "200 " + `{"sub":"seen-user","token_sha256":"` + tokenHash("access-2") + `"}`
	if got := x.tokens([]*api.Server{x.replica()}, 1); got[0] != want {
		t.Fatalf("next refresh: %s", got[0])
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v), want 1", calls, revoked)
	}
}

// TestSeenHeadsRefreshFinishesBeforeShutdown: a refresh in flight when its request is cancelled
// and the server shuts down is counted as detached work. WaitDetached waits for it, and the pair
// it got is stored before the store closes.
func TestSeenHeadsRefreshFinishesBeforeShutdown(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	p := newRotatingRefresh("refresh-1")
	p.gate = make(chan struct{})
	x.f.refresh = p.serve
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() { serve(x.srv, x.tokenRequest().WithContext(ctx)); close(served) }()
	<-p.arrived
	cancel() // the connection is gone, as at shutdown
	waited := make(chan struct{})
	go func() { x.srv.WaitDetached(); close(waited) }()
	select {
	case <-waited:
		t.Fatal("shutdown did not wait for the refresh at KyIdentity")
	case <-time.After(300 * time.Millisecond):
	}
	close(p.gate)
	select {
	case <-waited:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown still waiting after the refresh finished")
	}
	<-served
	want := "200 " + `{"sub":"seen-user","token_sha256":"` + tokenHash("access-2") + `"}`
	if got := x.tokens([]*api.Server{x.replica()}, 1); got[0] != want {
		t.Fatalf("after shutdown, a new replica: %s", got[0])
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v), want 1", calls, revoked)
	}
}

// TestSeenHeadsRefreshSharedSignIn: two vault browsers linked from one sign-in share its tokens.
// Their concurrent requests on two replicas make one refresh, and both browsers get its token.
func TestSeenHeadsRefreshSharedSignIn(t *testing.T) {
	x := newSeenRelay(t, staleLogin)
	stepUpSession(t, x.st, x.user, "approve")
	second := linkBrowserStepped(t, x.srv, x.user, x.app)
	p := newRotatingRefresh("refresh-1")
	p.gate = make(chan struct{})
	x.f.refresh = p.serve
	servers := []*api.Server{x.srv, x.replica()}
	reqs := make([]*http.Request, 8)
	for i := range reqs {
		d := x.d
		if i%4 >= 2 {
			d = second
		}
		reqs[i] = d.request("GET", "/api/vault-seen-heads/token", nil, "Origin", x.app)
	}
	out := make([]string, len(reqs))
	var wg sync.WaitGroup
	for i, r := range reqs {
		wg.Go(func() {
			w := serve(servers[i%2], r)
			out[i] = fmt.Sprintf("%d %s", w.Code, strings.TrimSpace(w.Body.String()))
		})
	}
	<-p.arrived
	awaitRefreshWaiter(t, x.cfg.Database)
	close(p.gate)
	wg.Wait()
	want := "200 " + `{"sub":"seen-user","token_sha256":"` + tokenHash("access-2") + `"}`
	for i, g := range out {
		if g != want {
			t.Errorf("request %d (browser %d, replica %d): %s", i, i%4/2+1, i%2, g)
		}
	}
	if calls, revoked := p.count(); calls != 1 || revoked {
		t.Fatalf("%d refreshes (revoked %v), want 1", calls, revoked)
	}
}
