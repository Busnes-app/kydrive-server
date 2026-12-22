package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// twoReplicas is setupMultiServer's server and a second replica on the same PostgreSQL
// database, each with its own store, as two hosts run them (tenancy design R4).
func twoReplicas(t *testing.T) (*multiAPI, *api.Server) {
	t.Helper()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only: replicas share this state there; SQLite keeps it in memory")
	}
	m := setupMultiServer(t)
	return m, anotherReplica(t, m)
}

// anotherReplica is one more replica on m's database, with its own store and its own iphash key.
func anotherReplica(t *testing.T, m *multiAPI) *api.Server {
	t.Helper()
	st, err := store.Open(context.Background(), m.cfg.Database, m.cfg.Security.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := api.NewServer(m.cfg, st)
	t.Cleanup(srv.Close)
	return srv
}

// Password guesses against one account meet a fleet-wide window keyed on the account alone
// (20 per 15 minutes), so an address that spreads its guesses across replicas (each with its
// own iphash key, so a fresh per-client window on each) gains nothing. Past it, guessing slows
// and never locks out: every attempt from any address on any replica needs a fresh, single-use
// proof-of-work solution at ten times the sign-in difficulty, and the right password with one
// still signs in. A right password hands back its own attempt and never resets the window.
func TestFleetGuessWindowSpansReplicas(t *testing.T) {
	m, b := twoReplicas(t)
	c := anotherReplica(t, m)
	m.cfg.Captcha.DifficultyPoW = 2000 // proofs at 20 000
	const guesser = "198.51.100.30:1"
	type answer struct {
		Code      string            `json:"code"`
		Challenge auth.PoWChallenge `json:"challenge"`
	}
	login := func(srv *api.Server, ip, pass, proof string) (int, string, answer) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"username": "staff", "password": pass, "proof_token": proof})
		w := exemptCall(t, srv, "POST", "/api/auth/login", string(body), ip, "", nil)
		var a answer
		_ = json.Unmarshal(w.Body.Bytes(), &a)
		return w.Code, w.Body.String(), a
	}
	fleet := func() (hits int) {
		t.Helper()
		if err := m.db.QueryRow(`SELECT hits FROM shared_windows WHERE key = 'login-account:staff'`).Scan(&hits); err != nil {
			t.Fatal(err)
		}
		return hits
	}
	guess := func(srv *api.Server, n int) {
		t.Helper()
		for i := 1; i <= n; i++ {
			if code, body, _ := login(srv, guesser, "WrongPass123!", ""); code != http.StatusUnauthorized {
				t.Fatalf("guess %d answered %d %s", i, code, body)
			}
		}
	}
	// needsProof checks a challenge answer, not a lockout, and returns the solved challenge.
	needsProof := func(what string, code int, body string, a answer) string {
		t.Helper()
		if code != http.StatusForbidden || a.Code != "proof_required" || a.Challenge.MaxNumber != 20000 {
			t.Fatalf("%s: %d %s, want 403 proof_required with a 20 000 challenge", what, code, body)
		}
		return solveChallenge(t, a.Challenge)
	}

	guess(m.srv, 5)
	if code, body, _ := login(b, "198.51.100.31:1", "SuperSecretPass123!", ""); code != http.StatusOK {
		t.Fatalf("the owner answered %d %s", code, body)
	}
	if got := fleet(); got != 5 {
		t.Fatalf("after five guesses and a sign-in the fleet window holds %d, want 5", got)
	}
	guess(m.srv, 5)
	guess(b, 10)
	if got := fleet(); got != 20 {
		t.Fatalf("twenty guesses over two replicas left the fleet window at %d", got)
	}

	// (b) Past the window, every attempt without proof gets a challenge, from the guesser on a
	// third replica and from an unrelated address, with the right password too.
	code, body, a := login(c, guesser, "SuperSecretPass123!", "")
	proof := needsProof("the guesser on a third replica", code, body, a)
	code, body, a = login(c, "198.51.100.32:1", "SuperSecretPass123!", "")
	needsProof("an unrelated address without proof", code, body, a)
	var clientHits int
	err := m.db.QueryRow(`SELECT COALESCE(SUM(hits), 0) FROM shared_windows WHERE key = $1`, "login-user:staff|"+api.LimiterAddrForTest(c, "198.51.100.30")).Scan(&clientHits)
	if err != nil || clientHits != 0 || fleet() != 20 {
		t.Fatalf("a challenge answer kept an attempt (client %d, fleet %d, %v)", clientHits, fleet(), err)
	}

	// (c) Each guess past the window costs one fresh proof at the raised difficulty: a sign-in
	// CAPTCHA solution is too easy, and a proof spent on one replica is spent on every one.
	w := exemptCall(t, c, "GET", "/api/auth/pow-challenge", "", guesser, "", nil)
	var easy auth.PoWChallenge
	if err := json.Unmarshal(w.Body.Bytes(), &easy); err != nil || easy.MaxNumber != 2000 {
		t.Fatalf("sign-in challenge: %v %+v", err, easy)
	}
	code, body, a = login(c, guesser, "WrongPass123!", solveChallenge(t, easy))
	needsProof("a sign-in-difficulty proof", code, body, a)
	if code, body, _ := login(c, guesser, "WrongPass123!", proof); code != http.StatusUnauthorized {
		t.Fatalf("a wrong password with proof answered %d %s, want 401", code, body)
	}
	code, body, a = login(b, guesser, "WrongPass123!", proof)
	needsProof("a proof replayed on another replica", code, body, a)

	// (a) The right password with a fresh proof signs in from an unrelated address, and the
	// window is not reset by it.
	code, body, a = login(m.srv, "198.51.100.33:1", "SuperSecretPass123!", "")
	fresh := needsProof("the owner before solving", code, body, a)
	if code, body, _ := login(m.srv, "198.51.100.33:1", "SuperSecretPass123!", fresh); code != http.StatusOK {
		t.Fatalf("the right password with proof answered %d %s", code, body)
	}
	code, body, a = login(b, "198.51.100.34:1", "SuperSecretPass123!", "")
	needsProof("after the owner signed in", code, body, a)
}

// Each replica keys per-address windows (per-IP and per-account sign-in) under its own iphash
// key, so they bind per replica. ponytail: an address meets at most replicas x limit; the
// upgrade path is a replica-shared ephemeral key. Address-free windows stay shared.
func TestReplicaSignInWindows(t *testing.T) {
	m, b := twoReplicas(t)
	for i := 1; i <= 20; i++ {
		if code := exemptCall(t, m.srv, "POST", "/api/auth/login", `{}`, "198.51.100.20:1", "", nil).Code; code != http.StatusBadRequest {
			t.Fatalf("attempt %d answered %d, want 400", i, code)
		}
	}
	if code := exemptCall(t, m.srv, "POST", "/api/auth/login", `{}`, "198.51.100.20:1", "", nil).Code; code != http.StatusTooManyRequests {
		t.Fatalf("attempt 21 answered %d, want 429", code)
	}
	if code := exemptCall(t, b, "POST", "/api/auth/login", `{}`, "198.51.100.20:1", "", nil).Code; code != http.StatusBadRequest {
		t.Fatalf("the other replica answered %d; its own key gives the address its own window", code)
	}
	login := func(srv *api.Server, ip, pass string) int {
		return exemptCall(t, srv, "POST", "/api/auth/login", `{"username":"staff","password":"`+pass+`"}`, ip, "", nil).Code
	}
	for i := 1; i <= 10; i++ {
		if code := login(m.srv, "198.51.100.21:1", "WrongPass123!"); code != http.StatusUnauthorized {
			t.Fatalf("guess %d answered %d", i, code)
		}
	}
	if code := login(m.srv, "198.51.100.21:1", "SuperSecretPass123!"); code != http.StatusForbidden {
		t.Fatalf("the right password without proof passed an exhausted window: %d, want 403 proof_required", code)
	}
	if code := login(b, "198.51.100.22:1", "SuperSecretPass123!"); code != http.StatusOK {
		t.Fatalf("the owner from another client answered %d", code)
	}
	if !api.AllowAttemptForTest(m.srv, "password-change-user:x", 1, time.Minute) || api.AllowAttemptForTest(b, "password-change-user:x", 1, time.Minute) {
		t.Fatal("an address-free window is not shared between replicas")
	}
}

// In multi-tenant mode a spent per-client window asks for the same proof as the fleet window
// instead of refusing, so a guesser who shares the owner's address (an office NAT) cannot keep
// the owner out: from that same address, the right password without proof gets
// proof_required, and with a valid proof it signs in.
func TestSpentClientWindowTakesAProof(t *testing.T) {
	m, _ := twoReplicas(t)
	m.cfg.Captcha.DifficultyPoW = 2000 // proofs at 20 000
	const office = "198.51.100.50:1"
	login := func(pass, proof string) (int, string, auth.PoWChallenge) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"username": "staff", "password": pass, "proof_token": proof})
		w := exemptCall(t, m.srv, "POST", "/api/auth/login", string(body), office, "", nil)
		var a struct {
			Code      string            `json:"code"`
			Challenge auth.PoWChallenge `json:"challenge"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &a)
		if w.Code == http.StatusForbidden && (a.Code != "proof_required" || a.Challenge.MaxNumber != 20000) {
			t.Fatalf("403 without a proof_required challenge: %s", w.Body)
		}
		return w.Code, w.Body.String(), a.Challenge
	}
	for i := 1; i <= 10; i++ {
		if code, body, _ := login("WrongPass123!", ""); code != http.StatusUnauthorized {
			t.Fatalf("guess %d answered %d %s", i, code, body)
		}
	}
	code, body, challenge := login("SuperSecretPass123!", "")
	if code != http.StatusForbidden {
		t.Fatalf("the right password from the spent address without proof: %d %s, want 403 proof_required", code, body)
	}
	if code, body, _ := login("SuperSecretPass123!", solveChallenge(t, challenge)); code != http.StatusOK {
		t.Fatalf("the right password with proof from the same address: %d %s", code, body)
	}
	var fleet int
	if err := m.db.QueryRow(`SELECT hits FROM shared_windows WHERE key = 'login-account:staff'`).Scan(&fleet); err != nil || fleet != 10 {
		t.Fatalf("the fleet window holds %d (%v), want the 10 guesses", fleet, err)
	}
}

// After rate-limited requests in shared mode, no table holds the client's address or its /64:
// shared_windows carries iphash tokens only, and the limits still bind per address.
func TestSharedStateHoldsNoClientAddress(t *testing.T) {
	m, _ := twoReplicas(t)
	for i := 0; i < 21; i++ {
		limitedCalls(t, m.srv, "198.51.100.40:4000")
		limitedCalls(t, m.srv, fmt.Sprintf("[2001:db8:40:1::%x]:4000", 7+i))
	}
	if code := tokenStatus(t, m.srv, "198.51.100.40:4000", ""); code != http.StatusTooManyRequests {
		t.Fatalf("the IPv4 window did not bind: %d", code)
	}
	if code := tokenStatus(t, m.srv, "[2001:db8:40:1::ffff]:4000", ""); code != http.StatusTooManyRequests {
		t.Fatalf("the /64 window did not bind: %d", code)
	}
	if code := tokenStatus(t, m.srv, "198.51.100.43:4000", ""); code == http.StatusTooManyRequests {
		t.Fatal("another address shares the window")
	}
	var hashed int
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM shared_windows WHERE key LIKE '%iph_%'`).Scan(&hashed); err != nil || hashed == 0 {
		t.Fatalf("no hashed windows (%d, %v)", hashed, err)
	}
	rows, err := m.db.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Close(); err != nil || len(tables) == 0 {
		t.Fatalf("listing tables: %v (%d)", err, len(tables))
	}
	for _, table := range tables {
		rows, err := m.db.Query(`SELECT CAST(t AS TEXT) FROM "` + table + `" t`)
		if err != nil {
			t.Fatal(table, err)
		}
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(table, err)
			}
			for _, trace := range clientTraces {
				if strings.Contains(row, trace) {
					t.Fatalf("%s holds the client address %q: %s", table, trace, row)
				}
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatal(table, err)
		}
	}
}

// A CAPTCHA solution spent on one replica is spent on all of them.
func TestReplicasSpendACaptchaOnce(t *testing.T) {
	m, b := twoReplicas(t)
	m.cfg.Captcha.Provider, m.cfg.Captcha.DifficultyPoW = "pow", 2000
	token := solvePoW(t, m.srv)
	body := map[string]string{"username": "nobody", "password": "WrongPassword123!", "captcha_token": token}
	if w := postLogin(m.srv, "198.51.100.23", body); w.Code != http.StatusUnauthorized {
		t.Fatalf("first use: %d %s", w.Code, w.Body)
	}
	if w := postLogin(b, "198.51.100.24", body); w.Code != http.StatusForbidden {
		t.Fatalf("the solution replayed to the other replica answered %d, want 403", w.Code)
	}
}

// A signed device request captured on its way to one replica cannot be replayed to another.
func TestReplicasRefuseAReplayedDeviceSignature(t *testing.T) {
	t.Parallel()
	m, b := twoReplicas(t)
	d := linkSigned(t, m.srv, m.session["a1"], api.DeviceOriginForTest(m.srv))
	r := d.request("GET", "/api/drive/workspaces", nil)
	replay := r.Clone(context.Background())
	if got := serve(m.srv, r); got.Code != http.StatusOK {
		t.Fatalf("first: %d %s", got.Code, got.Body.String())
	}
	if got := serve(b, replay); got.Code != http.StatusUnauthorized {
		t.Fatalf("replay to the other replica: %d, want 401", got.Code)
	}
}

// A KyPost event ID accepted by one replica is a replay on the other, until it is forgotten
// (the 429 and 5xx answers do that), after which the sender's retry is accepted.
func TestReplicasShareKyPostReplays(t *testing.T) {
	t.Parallel()
	m, b := twoReplicas(t)
	ga, gb := api.KyPostReplayForTest(m.srv), api.KyPostReplayForTest(b)
	at := time.Now()
	if err := ga.Check("evt-1", at); err != nil {
		t.Fatal(err)
	}
	if err := gb.Check("evt-1", at); !errors.Is(err, syncauth.ErrReplay) {
		t.Fatalf("the other replica's check: %v, want ErrReplay", err)
	}
	gb.(syncauth.Forgetter).Forget("evt-1")
	if err := ga.Check("evt-1", at); err != nil {
		t.Fatalf("the retry after Forget: %v", err)
	}
}

// When the shared state cannot answer, a limit refuses: it never falls back to a fresh window.
func TestSharedStateFailureRefuses(t *testing.T) {
	m, _ := twoReplicas(t)
	if _, err := m.db.Exec(`DROP TABLE shared_windows`); err != nil {
		t.Fatal(err)
	}
	if code := exemptCall(t, m.srv, "POST", "/api/auth/login", `{}`, "198.51.100.25:1", "", nil).Code; code != http.StatusTooManyRequests {
		t.Fatalf("login with the windows table gone answered %d, want 429", code)
	}
}
