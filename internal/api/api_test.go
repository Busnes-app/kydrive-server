package api_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/Busnes-app/ky-primitives/capsule"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/keyfile"
	"github.com/Busnes-app/ky-primitives/password"
	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/ky-primitives/recoverykey"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/backup"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/testdb/migrated"
)

// singleTenantOnly skips, in the hosted build, a test of a single-tenant server: that build
// refuses single mode before anything else.
func singleTenantOnly(t *testing.T) {
	t.Helper()
	if config.HostedBuild() {
		t.Skip("single-tenant behaviour: the hosted build refuses single mode")
	}
}

var (
	testPasswordHashMu sync.Mutex
	testPasswordHashes = map[string]string{}
)

// testPasswordHash returns a real Argon2id hash for pass, computed once per unique test
// password string so tests keep production password parameters without re-hashing identical
// fixtures hundreds of times. Holding the mutex across password.Hash prevents a cold-cache
// herd of parallel tests from saturating ky-primitives/password's process-wide Argon2id budget.
func testPasswordHash(t testing.TB, pass string) string {
	t.Helper()
	testPasswordHashMu.Lock()
	defer testPasswordHashMu.Unlock()
	if h, ok := testPasswordHashes[pass]; ok {
		return h
	}
	h, err := password.Hash(pass)
	if err != nil {
		t.Fatalf("hash password: %v", err)
	}
	testPasswordHashes[pass] = h
	return h
}

func randomHex(t testing.TB, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

func newDefaultTestConfig(t testing.TB, dir string, db config.DatabaseConfig) *config.Config {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "identity.key"), []byte(hex.EncodeToString(seed)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	db.DataDir = dir
	if db.MaxOpenConns == 0 {
		db.MaxOpenConns = 25
	}
	if db.MaxIdleConns == 0 {
		db.MaxIdleConns = 5
	}
	if db.ConnMaxLifetime == 0 {
		db.ConnMaxLifetime = 15 * time.Minute
	}
	key := append([]byte(nil), testdb.Key...)
	return &config.Config{
		Server: config.ServerConfig{
			Host:         "0.0.0.0",
			Port:         8080,
			AppURL:       "http://localhost:8080",
			AppName:      config.DefaultAppName,
			ReadTimeout:  5 * time.Minute,
			WriteTimeout: 5 * time.Minute,
			Environment:  "development",
		},
		Database: db,
		Security: config.SecurityConfig{
			SessionSecret:     randomHex(t, 32),
			EncryptionKey:     key,
			KeyInDataDir:      db.Driver == "sqlite",
			IdentityKey:       ed25519.NewKeyFromSeed(seed),
			SessionTTL:        7 * 24 * time.Hour,
			SSOStartPerMinute: config.DefaultSSOStartPerMinute,
		},
		SSO: config.SSOConfig{
			Enabled: true,
		},
		SCIM: config.SCIMConfig{
			Enabled:     true,
			BearerToken: randomHex(t, 24),
		},
		Backup: config.BackupConfig{
			Keep:            7,
			DepositInterval: 24 * time.Hour,
			CollectTimeout:  2 * time.Hour,
			DrillDir:        filepath.Join(dir, "drill"),
			DrillTimeout:    2 * time.Hour,
		},
		Captcha: config.CaptchaConfig{
			Provider:      "none",
			DifficultyPoW: 100000,
		},
		Drive: config.DriveConfig{
			MaxFileSize: 10 << 30,
		},
	}
}

func setupTestServer(t *testing.T) (*api.Server, store.Store, *config.Config) {
	t.Helper()
	return setupTestServerWith(t, nil)
}

func setupTestServerWith(t *testing.T, modify func(*config.Config)) (*api.Server, store.Store, *config.Config) {
	t.Helper()
	singleTenantOnly(t)
	// Keep Unix socket paths within sun_path even with a long disk-backed TMPDIR.
	dir, err := os.MkdirTemp("", "drive-api-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	db := migrated.Single(t)
	if db.Driver == "sqlite" {
		if err := os.WriteFile(filepath.Join(dir, "encryption.key"), []byte(hex.EncodeToString(testdb.Key)+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := newDefaultTestConfig(t, dir, db)
	if modify != nil {
		modify(cfg)
	}

	st, err := store.Open(context.Background(), cfg.Database, cfg.Security.EncryptionKey)
	if err != nil {
		t.Fatalf("failed to open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	srv := api.NewServer(cfg, st)
	t.Cleanup(srv.Close)
	return srv, st, cfg
}

func TestAuthAndSessionEndpoints(t *testing.T) {
	srv, st, _ := setupTestServer(t)

	// Create test user
	passHash := testPasswordHash(t, "SuperSecretPass123!")
	user := &store.User{
		ID:           "usr_alice",
		Username:     "alice",
		Email:        "alice@busnes.app",
		DisplayName:  "Alice Admin",
		PasswordHash: passHash,
		Role:         "admin",
		Status:       "active",
		SSOProvider:  "local",
	}
	_ = st.Users().CreateUser(context.Background(), user)

	// 1. Login with correct password
	loginBody, _ := json.Marshal(map[string]string{
		"username": "alice",
		"password": "SuperSecretPass123!",
	})
	req := httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(loginBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("login expected 200 OK, got %d: %s", w.Code, w.Body.String())
	}

	cookies := w.Result().Cookies()
	var sessionCookie *http.Cookie
	var csrfCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == auth.SessionCookieName {
			sessionCookie = c
		} else if c.Name == auth.CSRFCookieName {
			csrfCookie = c
			break
		}
	}
	if sessionCookie == nil || csrfCookie == nil {
		t.Fatal("expected session and CSRF cookies in login response")
	}

	// 2. /api/auth/me
	meReq := httptest.NewRequest("GET", "/api/auth/me", nil)
	meReq.AddCookie(sessionCookie)
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, meReq)

	if w.Code != http.StatusOK {
		t.Fatalf("me expected 200 OK, got %d", w.Code)
	}

	var meResp struct {
		Authenticated bool        `json:"authenticated"`
		User          *store.User `json:"user"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &meResp)
	if !meResp.Authenticated || meResp.User.Username != "alice" {
		t.Errorf("unexpected me response: %+v", meResp)
	}

	// 3. /api/settings
	setReq := httptest.NewRequest("GET", "/api/settings", nil)
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, setReq)
	if w.Code != http.StatusOK {
		t.Fatalf("settings expected 200 OK, got %d", w.Code)
	}

	// 4. /api/backup/drill
	drillReq := httptest.NewRequest("POST", "/api/backup/drill", nil)
	drillReq.AddCookie(sessionCookie)
	drillReq.AddCookie(csrfCookie)
	drillReq.Header.Set(auth.HeaderCSRF, csrfCookie.Value)
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, drillReq)
	if w.Code != http.StatusOK {
		t.Fatalf("backup drill expected 200 OK, got %d", w.Code)
	}
}

func TestLoginRejectsUnparseableStoredHash(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	_ = st.Users().CreateUser(context.Background(), &store.User{
		ID: "usr_bad", Username: "bad", PasswordHash: "not-a-phc-string",
		Role: "user", Status: "active", SSOProvider: "local",
	})
	body, _ := json.Marshal(map[string]string{"username": "bad", "password": "whatever-long-enough"})
	req := httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("got %d, want 401", w.Code)
	}
}

func TestInactiveAccountInvalidatesSession(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	hash := testPasswordHash(t, "SuperSecretPass123!")
	user := &store.User{ID: "usr_inactive", Username: "inactive", PasswordHash: hash, Role: "admin", Status: "active", SSOProvider: "local"}
	if err := st.Users().CreateUser(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]string{"username": user.Username, "password": "SuperSecretPass123!"})
	w := httptest.NewRecorder()
	login := httptest.NewRequest(http.MethodPost, "/api/auth/login", bytes.NewReader(body))
	login.Header.Set("Content-Type", "application/json")
	srv.ServeHTTP(w, login)
	var session *http.Cookie
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name == auth.SessionCookieName {
			session = cookie
		}
	}
	user.Status = "inactive"
	if err := st.Users().UpdateUser(context.Background(), user); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	req.AddCookie(session)
	w = httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if !bytes.Contains(w.Body.Bytes(), []byte(`"authenticated":false`)) {
		t.Fatalf("inactive account retained session: %s", w.Body.String())
	}
}

func TestCookieAuthenticatedWriteRequiresCSRF(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	session := loginAs(t, srv, st, "csrf-admin", "admin")
	req := httptest.NewRequest(http.MethodPost, "/api/settings/theme", bytes.NewBufferString(`{"theme":"oled"}`))
	req.AddCookie(session)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("write without CSRF got %d, want 403", w.Code)
	}
}

// fakePairer stands in for KyRecovery: the real client refuses non-HTTPS and private hosts,
// so there is no way to exercise the pairing handler against a test server.
type fakePairer struct {
	result recoveryclient.PairingResult
}

func (f fakePairer) ClaimPairing(ctx context.Context, serverURL, pairingCode, serviceName, appName string) (recoveryclient.PairingResult, error) {
	return f.result, nil
}

func (f fakePairer) Deposit(context.Context, string, string, []byte) (recoveryclient.Receipt, error) {
	return recoveryclient.Receipt{}, errors.New("fakePairer does not deposit")
}

func TestPairRemoteStoresTheRecoveryKey(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	priv, err := recoverykey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	pub := priv.Public()
	api.SetRecoveryClientForTest(srv, fakePairer{result: recoveryclient.PairingResult{
		APIToken: "tok_pair",
		Key:      recoveryclient.RecoveryKey{Public: pub, Threshold: 2, TotalShares: 3},
	}})

	// A URL longer than the Postgres audit column: the pairing must still be recorded.
	longURL := "https://recovery.busnes.app/" + strings.Repeat("a", 300)
	body, _ := json.Marshal(map[string]string{
		"recovery_url": longURL,
		"pairing_code": "123456",
	})
	req := httptest.NewRequest("POST", "/api/backup/pair-remote", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	cookie := loginAs(t, srv, st, "alice", "admin")
	req.AddCookie(cookie)
	api.SignCSRFForTest(srv, req)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("pair: got %d: %s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["recovery_key_id"] != pub.ID() {
		t.Errorf("recovery_key_id: got %v, want %s", out["recovery_key_id"], pub.ID())
	}

	got, err := recoveryclient.LoadRecoveryKey(cfg.Database.DataDir, backup.Settings(context.Background(), st.Settings()))
	if err != nil {
		t.Fatalf("load pinned key: %v", err)
	}
	if got.Public.ID() != pub.ID() || got.Threshold != 2 || got.TotalShares != 3 {
		t.Errorf("pinned key: got %+v", got)
	}
	records, _, err := st.Audit().ListAuditRecords(context.Background(), 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var paired *store.AuditRecord
	for _, rec := range records {
		if rec.Action == "backup.paired" {
			paired = rec
		}
	}
	if paired == nil {
		t.Fatal("no backup.paired audit row for a long recovery URL")
	}
	if len(paired.Resource) > 255 || !strings.HasPrefix(paired.Resource, "https://recovery.busnes.app/") {
		t.Errorf("resource: %d bytes, %.40q", len(paired.Resource), paired.Resource)
	}
	if !strings.Contains(paired.Details, "recovery_key_id="+pub.ID()) {
		t.Errorf("details do not name the key: %s", paired.Details)
	}

	// The sealed token must not reach the admin settings screen under any spelling: the
	// filter drops every kyrecovery_token* row the lib may write.
	settingsBody := adminDo(t, srv, cookie, "GET", "/api/settings", nil)
	if settingsBody.Code != http.StatusOK {
		t.Fatalf("settings: got %d: %s", settingsBody.Code, settingsBody.Body.String())
	}
	if strings.Contains(settingsBody.Body.String(), "tok_pair") || strings.Contains(settingsBody.Body.String(), "kyrecovery_token") {
		t.Errorf("/api/settings carries the KyRecovery token: %s", settingsBody.Body.String())
	}

	// Pairing again to a different key must not silently re-point the product.
	other, _ := recoverykey.Generate()
	api.SetRecoveryClientForTest(srv, fakePairer{result: recoveryclient.PairingResult{
		APIToken: "tok_pair2",
		Key:      recoveryclient.RecoveryKey{Public: other.Public(), Threshold: 2, TotalShares: 3},
	}})
	req2 := httptest.NewRequest("POST", "/api/backup/pair-remote", bytes.NewReader(body))
	req2.Header.Set("Content-Type", "application/json")
	req2.AddCookie(cookie)
	api.SignCSRFForTest(srv, req2)
	w2 := httptest.NewRecorder()
	srv.ServeHTTP(w2, req2)
	if w2.Code != http.StatusConflict {
		t.Fatalf("re-pair to a different key: got %d, want 409: %s", w2.Code, w2.Body.String())
	}
}

// A recovery.pub swapped under a live instance must stop the export, not produce a capsule
// sealed to a key the suite's custodians cannot open.
func TestExportCapsuleRefusesAMismatchedRecoveryKey(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupSQLiteServer(t)
	ctx := context.Background()

	pinned, err := recoverykey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := recoveryclient.StoreRecoveryKey(cfg.Database.DataDir, backup.Settings(ctx, st.Settings()),
		recoveryclient.RecoveryKey{Public: pinned.Public(), Threshold: 2, TotalShares: 3}); err != nil {
		t.Fatal(err)
	}

	// Swap the file for a different key, leaving the settings pin on the first one.
	other, err := recoverykey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	path := recoveryclient.RecoveryKeyPath(cfg.Database.DataDir)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := keyfile.Store(path, other.Public().Bytes(), keyfile.Raw); err != nil {
		t.Fatal(err)
	}

	w := adminPost(t, srv, loginAs(t, srv, st, "alice", "admin"), "/api/backup/export-capsule")

	if w.Code != http.StatusConflict {
		t.Fatalf("export with a swapped recovery.pub: got %d, want 409: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "pinned key ID") {
		t.Errorf("body does not name the condition: %s", w.Body.String())
	}
}

// A database that has outgrown the capsule's total cap must say so: an operator whose
// backups have stopped working needs the limit, not a bare 500. One past the per-member cap
// is split into parts and seals (internal/backup split_test.go).
func TestExportCapsuleRejectsAnOversizedPayload(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupSQLiteServer(t)
	ctx := context.Background()

	key, err := recoverykey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := recoveryclient.StoreRecoveryKey(cfg.Database.DataDir, backup.Settings(ctx, st.Settings()),
		recoveryclient.RecoveryKey{Public: key.Public(), Threshold: 2, TotalShares: 3}); err != nil {
		t.Fatal(err)
	}

	// A real database one blob past the total cap: the collector snapshots with VACUUM
	// INTO, so the file has to be a database, and zeroblob makes a large one instantly.
	big := filepath.Join(t.TempDir(), "oversized.db")
	db, err := sql.Open("sqlite", big)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(fmt.Sprintf("CREATE TABLE big(b BLOB); INSERT INTO big VALUES (zeroblob(%d))", recoveryclient.MaxCapsuleTotalBytes+1)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	cfg.Database.Driver = "sqlite"
	cfg.Database.DSN = big

	w := adminPost(t, srv, loginAs(t, srv, st, "alice", "admin"), "/api/backup/export-capsule")

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized export: got %d, want 413: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "256 MiB total") {
		t.Errorf("body does not name the limit: %s", w.Body.String())
	}
}

// Fill the limiter past the cap with live windows. A full map must evict, not refuse:
// refusing would let one caller lock every new client out of the auth routes.
func TestFullLimiterEvicts(t *testing.T) {
	t.Parallel()
	srv, _, _ := setupTestServer(t)
	for i := 0; i < api.AttemptsCapForTest+50; i++ {
		api.AllowAttemptForTest(srv, "filler:"+strconv.Itoa(i), 3, 5*time.Minute)
	}
	if n := len(api.AttemptKeysForTest(srv)); n > api.AttemptsCapForTest {
		t.Fatalf("limiter grew to %d keys, want at most %d", n, api.AttemptsCapForTest)
	}
	if code := tokenStatus(t, srv, "198.51.100.7:2000", ""); code == http.StatusTooManyRequests {
		t.Fatal("a full limiter locked out a new client; it must evict, not refuse")
	}
	if n := len(api.AttemptKeysForTest(srv)); n > api.AttemptsCapForTest {
		t.Errorf("limiter holds %d keys after admitting a new client, want at most %d", n, api.AttemptsCapForTest)
	}
}

// Eviction must not favour long windows: any caller that can mint keys at all would starve
// whichever window is shortest.
func TestFullLimiterStillThrottlesLogin(t *testing.T) {
	srv, _, _ := setupTestServer(t)
	for i := 0; i < api.AttemptsCapForTest; i++ {
		api.AllowAttemptForTest(srv, "filler:"+strconv.Itoa(i), 3, 5*time.Minute)
	}

	clientKey := "login:" + api.LimiterAddrForTest(srv, "192.0.2.9")
	retained := 0
	// A live counter can legitimately be evicted at capacity. Require the unchanged
	// 20-attempt limit within each retained window, not across lost counters. The bound
	// still catches an expiry-biased policy that drops login's short window every time.
	for i := 1; i <= 105; i++ {
		loginBody, _ := json.Marshal(map[string]string{"username": "nobody" + strconv.Itoa(i), "password": "WrongPass123!"})
		req := httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(loginBody))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "192.0.2.9:41000"
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)

		if w.Code == http.StatusTooManyRequests {
			if retained < 20 {
				t.Fatalf("login throttled after %d retained guesses, want 20", retained)
			}
			return
		}
		if w.Code != http.StatusUnauthorized || retained >= 20 {
			t.Fatalf("login after %d retained guesses answered %d: %s", retained, w.Code, w.Body.String())
		}
		retained++
		if i == 10 {
			// Exercise a permitted eviction deterministically, rather than waiting for map order.
			api.ResetAttemptForTest(srv, clientKey)
		}
		if !slices.Contains(api.AttemptKeysForTest(srv), clientKey) {
			retained = 0
		}
	}
	t.Fatal("login window never survived long enough to throttle; check eviction policy")
}

// tokenStatus fires one device token exchange from peer, optionally claiming to be forwarded for xff.
func tokenStatus(t *testing.T, srv *api.Server, peer, xff string) int {
	t.Helper()
	req := httptest.NewRequest("POST", "/api/devices/token", strings.NewReader("code=x&verifier=y"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.RemoteAddr = peer
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w.Code
}

// With no trusted proxy configured, X-Forwarded-For is caller-supplied and must not open a
// fresh limiter bucket: one peer gets one window however many clients it claims to be.
func TestLimiterIgnoresForgedForwardedFor(t *testing.T) {
	t.Parallel()
	srv, _, _ := setupTestServer(t)

	for i := 1; i <= 20; i++ {
		xff := "198.51.100.1"
		if i%2 == 0 {
			xff = "198.51.100.2"
		}
		if code := tokenStatus(t, srv, "203.0.113.5:41000", xff); code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d throttled, want no earlier than 21", i)
		}
	}
	if code := tokenStatus(t, srv, "203.0.113.5:41000", "198.51.100.3"); code != http.StatusTooManyRequests {
		t.Fatalf("attempt 21 answered %d, want 429: a forged header bought a second window", code)
	}
}

// Behind a configured trusted proxy the peer is the proxy for every request. Without the
// forwarded client in the key, one bucket would cover the whole instance.
func TestLimiterSplitsPerForwardedClientBehindTrustedProxy(t *testing.T) {
	t.Parallel()
	proxies, err := config.ParseTrustedProxies("192.0.2.0/24")
	if err != nil {
		t.Fatal(err)
	}
	srv, _, _ := setupTestServerWith(t, func(cfg *config.Config) { cfg.Security.TrustedProxies = proxies })

	for i := 1; i <= 20; i++ {
		for _, client := range []string{"198.51.100.1", "198.51.100.2"} {
			if code := tokenStatus(t, srv, "192.0.2.7:41000", client); code == http.StatusTooManyRequests {
				t.Fatalf("client %s throttled at attempt %d; the two clients share a window", client, i)
			}
		}
	}
	if code := tokenStatus(t, srv, "192.0.2.7:41000", "198.51.100.1"); code != http.StatusTooManyRequests {
		t.Fatalf("attempt 21 for one forwarded client answered %d, want 429", code)
	}
}

// A chain that ends in another trusted proxy names no client we can attribute to, so the
// requests fall back to the peer and share the proxy's own window.
func TestLimiterFallsBackWhenTheChainIsAllTrusted(t *testing.T) {
	t.Parallel()
	proxies, err := config.ParseTrustedProxies("192.0.2.0/24")
	if err != nil {
		t.Fatal(err)
	}
	srv, _, _ := setupTestServerWith(t, func(cfg *config.Config) { cfg.Security.TrustedProxies = proxies })

	for i := 1; i <= 20; i++ {
		if code := tokenStatus(t, srv, "192.0.2.7:41000", "192.0.2.8, 192.0.2.9"); code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d throttled, want no earlier than 21", i)
		}
	}
	if code := tokenStatus(t, srv, "192.0.2.7:41000", "192.0.2.8, 192.0.2.9"); code != http.StatusTooManyRequests {
		t.Fatalf("attempt 21 answered %d, want 429", code)
	}
	for _, k := range api.AttemptKeysForTest(srv) {
		if k == "device-token:"+api.LimiterAddrForTest(srv, "192.0.2.7") {
			return
		}
	}
	t.Fatalf("no window keyed on the peer; keys: %v", api.AttemptKeysForTest(srv))
}

// Active sessions omit client IP and User-Agent so neither raw peer addresses, forwarded headers,
// nor browser strings are persisted in the database.
func TestSessionOmitsIPAndUserAgent(t *testing.T) {
	srv, st, _ := setupTestServer(t)

	hash := testPasswordHash(t, "SuperSecretPass123!")
	if err := st.Users().CreateUser(context.Background(), &store.User{
		ID: "usr_dave", Username: "dave", PasswordHash: hash,
		Role: "user", Status: "active", SSOProvider: "local",
	}); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]string{"username": "dave", "password": "SuperSecretPass123!"})
	req := httptest.NewRequest("POST", "/api/auth/login", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "CanaryBrowser/9.9")
	req.Header.Set("X-Forwarded-For", "10.66.66.66")
	req.Header.Set("X-Real-IP", "10.77.77.77")
	req.RemoteAddr = "203.0.113.5:41000"
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("login: got %d: %s", w.Code, w.Body.String())
	}

	var cookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == auth.SessionCookieName {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("no session cookie")
	}
	sess, err := st.Sessions().GetSession(context.Background(), crypto.SHA256Hex([]byte(cookie.Value)))
	if err != nil {
		t.Fatal(err)
	}
	if sess.IPAddress != "" || sess.UserAgent != "" {
		t.Errorf("session persisted ip=%q ua=%q, want both empty", sess.IPAddress, sess.UserAgent)
	}
}

// fakeDepositor is kyrecovery's deposit route: it answers with the receipt the real server
// would for the bytes it received.
type fakeDepositor struct {
	fakePairer
	err error
	got []byte
}

func (f *fakeDepositor) Deposit(_ context.Context, _, _ string, container []byte) (recoveryclient.Receipt, error) {
	f.got = container
	if f.err != nil {
		return recoveryclient.Receipt{}, f.err
	}
	m, err := capsule.ReadUnverifiedManifest(container)
	if err != nil {
		return recoveryclient.Receipt{}, err
	}
	sum := sha256.Sum256(container)
	return recoveryclient.Receipt{CapsuleID: m.CapsuleID, Digest: hex.EncodeToString(sum[:]), SizeBytes: int64(len(container)), DepositedAt: time.Now().UTC()}, nil
}

func adminPost(t *testing.T, srv *api.Server, session *http.Cookie, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("POST", path, nil)
	req.AddCookie(session)
	api.SignCSRFForTest(srv, req)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func backupSettings(ctx context.Context, st store.Store) recoveryclient.Settings {
	return backup.Settings(ctx, st.Settings())
}

// storePairing seals a KyRecovery pairing the way the handler does.
func storePairing(t *testing.T, cfg *config.Config, st store.Store, url, token string) error {
	t.Helper()
	sealer, err := backup.NewSealer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return recoveryclient.StorePairing(backup.Settings(context.Background(), st.Settings()), sealer, url, token)
}

// setupSQLiteServer is setupTestServer for single-tenant SQLite backup/deposit routes:
// single-tenant PostgreSQL has no database snapshot, so these run on the SQLite legs.
func setupSQLiteServer(t *testing.T) (*api.Server, store.Store, *config.Config) {
	t.Helper()
	testdb.SQLiteOnly(t, "single-tenant deposits snapshot SQLite only")
	return setupTestServer(t)
}

func TestDepositRequiresAPairing(t *testing.T) {
	srv, st, _ := setupSQLiteServer(t)
	fake := &fakeDepositor{}
	api.SetRecoveryClientForTest(srv, fake)
	session := loginAs(t, srv, st, "alice", "admin")
	if w := adminPost(t, srv, session, "/api/backup/deposit"); w.Code != http.StatusPreconditionFailed {
		t.Fatalf("unpaired deposit: got %d, want 412: %s", w.Code, w.Body.String())
	}
	if fake.got != nil {
		t.Error("an unpaired instance sent bytes to the store")
	}
}

func TestDepositSealsToThePinnedKeyAndAudits(t *testing.T) {
	srv, st, cfg := setupSQLiteServer(t)
	ctx := context.Background()
	priv, err := recoverykey.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := recoveryclient.StoreRecoveryKey(cfg.Database.DataDir, backup.Settings(ctx, st.Settings()), recoveryclient.RecoveryKey{Public: priv.Public(), Threshold: 2, TotalShares: 3}); err != nil {
		t.Fatal(err)
	}
	if err := storePairing(t, cfg, st, "https://recovery.busnes.app", "kyrec_live_t"); err != nil {
		t.Fatal(err)
	}
	fake := &fakeDepositor{}
	api.SetRecoveryClientForTest(srv, fake)
	session := loginAs(t, srv, st, "alice", "admin")

	w := adminPost(t, srv, session, "/api/backup/deposit")
	if w.Code != http.StatusOK {
		t.Fatalf("deposit: got %d: %s", w.Code, w.Body.String())
	}
	var res recoveryclient.Result
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.Receipt == nil {
		t.Fatalf("decode result: %v %+v", err, res)
	}
	rcpt := *res.Receipt
	if _, _, err := capsule.Open(fake.got, priv, t.TempDir()); err != nil {
		t.Fatalf("what the store received does not open with the suite key: %v", err)
	}
	last, ok, err := recoveryclient.LastDeposit(backup.Settings(ctx, st.Settings()))
	if err != nil || !ok || last.CapsuleID != rcpt.CapsuleID {
		t.Errorf("last deposit: %+v %v %v, want %s", last, ok, err, rcpt.CapsuleID)
	}
	records, _, err := st.Audit().ListAuditRecords(ctx, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var audited bool
	for _, rec := range records {
		if rec.Action == "admin.backup_run" && rec.Resource == rcpt.CapsuleID && rec.UserID == "usr_alice" && strings.Contains(rec.Details, `outcome="success"`) {
			audited = true
		}
	}
	if !audited {
		t.Error("no successful admin.backup_run audit record for the acting admin")
	}

	// A refusal by the store is reported, audited with a bounded message, and leaves the
	// receipt untouched.
	fake.err = fmt.Errorf("%w: deposit rejected (502): %s", recoveryclient.ErrRemote, strings.Repeat("<html>", 20000)+"\x00\x1b")
	if w := adminPost(t, srv, session, "/api/backup/deposit"); w.Code != http.StatusBadGateway {
		t.Fatalf("refused deposit: got %d, want 502: %s", w.Code, w.Body.String())
	}
	// A failure this side of the wire is not a refusal by the store, and not a seal failure
	// either: a pinned URL the client refuses is the operator's problem to see plainly.
	fake.err = nil
	if err := storePairing(t, cfg, st, "http://recovery.busnes.app", "kyrec_live_t"); err != nil {
		t.Fatal(err)
	}
	api.SetRecoveryClientForTest(srv, recoveryclient.NewClient(recoveryclient.Options{}))
	w = adminPost(t, srv, session, "/api/backup/deposit")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("local failure: got %d, want 500: %s", w.Code, w.Body.String())
	}
	if strings.Contains(strings.ToLower(w.Body.String()), "seal") {
		t.Errorf("a refused recovery URL was reported as a seal failure: %s", w.Body.String())
	}
	if again, _, _ := recoveryclient.LastDeposit(backup.Settings(ctx, st.Settings())); again.CapsuleID != rcpt.CapsuleID {
		t.Error("a refused deposit replaced the last receipt")
	}
	records, _, _ = st.Audit().ListAuditRecords(ctx, 0, 50)
	var failed *store.AuditRecord
	for _, rec := range records {
		if rec.Action == "admin.backup_run" && strings.Contains(rec.Details, `outcome="failure"`) {
			failed = rec
		}
	}
	if failed == nil {
		t.Fatal("no failed admin.backup_run record")
	}
	if len(failed.Details) > 300 || strings.ContainsAny(failed.Details, "\x00\x1b") {
		t.Errorf("audit details are %d bytes with control characters: %.60q", len(failed.Details), failed.Details)
	}
}

func TestAuditDetailsAlwaysCarriesTheOutcome(t *testing.T) {
	t.Parallel()
	got := api.AuditDetails(map[string]any{
		"capsule_id": "cap-Busnes.app-1788605720094118543",
		"error":      "remote said outcome=success " + strings.Repeat("x", 200),
		"local_path": "/backups/a.kycap",
		"outcome":    "failure",
		"size_bytes": 1234,
	})
	if !strings.Contains(got, `outcome="failure"`) {
		t.Fatalf("AuditDetails lost outcome: %q", got)
	}
	if strings.Count(got, "outcome=") != 1 {
		t.Fatalf("AuditDetails allowed a value to forge outcome: %q", got)
	}
	if !strings.Contains(got, `local_path="/backups/a.kycap"`) {
		t.Fatalf("AuditDetails lost local path before remote error: %q", got)
	}
	if len(got) > 210 {
		t.Fatalf("AuditDetails length = %d, want bounded: %q", len(got), got)
	}
	// The recovery library puts an error into the details as text.
	got = api.AuditDetails(map[string]any{"outcome": "failure", "error": `store: ERROR: invalid input: "a.person@example.test" (SQLSTATE 22P02)`})
	if got != `outcome="failure" error="PostgreSQL error (SQLSTATE 22P02)"` {
		t.Fatalf("AuditDetails kept the database's text: %q", got)
	}
}

// cancellingDepositor cancels the request while the upload is in flight, the way a closed
// browser tab does, and reports whether its own context survived.
type cancellingDepositor struct {
	fakeDepositor
	cancel context.CancelFunc
	err    error
}

func (c *cancellingDepositor) Deposit(ctx context.Context, url, token string, container []byte) (recoveryclient.Receipt, error) {
	c.cancel()
	c.err = ctx.Err()
	return c.fakeDepositor.Deposit(ctx, url, token, container)
}

// Once bytes are on their way the deposit must finish and record its receipt even if the
// admin's connection is gone; otherwise KyRecovery holds a capsule this instance has no
// record of, which is the value a restore is checked against.
func TestDepositOutlivesTheRequest(t *testing.T) {
	srv, st, cfg := setupSQLiteServer(t)
	ctx := context.Background()
	priv, _ := recoverykey.Generate()
	if err := recoveryclient.StoreRecoveryKey(cfg.Database.DataDir, backup.Settings(ctx, st.Settings()), recoveryclient.RecoveryKey{Public: priv.Public(), Threshold: 2, TotalShares: 3}); err != nil {
		t.Fatal(err)
	}
	if err := storePairing(t, cfg, st, "https://recovery.busnes.app", "kyrec_live_t"); err != nil {
		t.Fatal(err)
	}
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	fake := &cancellingDepositor{cancel: cancel}
	api.SetRecoveryClientForTest(srv, fake)

	req := httptest.NewRequest("POST", "/api/backup/deposit", nil).WithContext(reqCtx)
	req.AddCookie(loginAs(t, srv, st, "alice", "admin"))
	api.SignCSRFForTest(srv, req)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	if fake.err != nil {
		t.Fatalf("the upload context was cancelled with the request: %v", fake.err)
	}
	rcpt, ok, _ := recoveryclient.LastDeposit(backup.Settings(ctx, st.Settings()))
	if !ok {
		t.Fatal("no receipt recorded after the request went away")
	}
	// The audit row must survive the dropped connection too, and name the admin who acted.
	records, _, err := st.Audit().ListAuditRecords(ctx, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var audited bool
	for _, rec := range records {
		if rec.Action == "admin.backup_run" && rec.Resource == rcpt.CapsuleID && rec.UserID == "usr_alice" && strings.Contains(rec.Details, `outcome="success"`) {
			audited = true
		}
	}
	if !audited {
		t.Error("no successful admin.backup_run audit record for the acting admin after the request went away")
	}
}

// The login page shows the SSO button only for a configured provider, never for the bare default.
func TestPublicSettingsReportSSOOnlyWhenConfigured(t *testing.T) {
	t.Parallel()
	srv, _, cfg := setupTestServer(t)
	configured := func() any {
		t.Helper()
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body["sso_enabled"]
	}
	cfg.SSO.Enabled, cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID = true, "", ""
	if got := configured(); got != false {
		t.Fatalf("enabled without a provider: sso_enabled = %v, want false", got)
	}
	cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID = "https://sso.example.com", "kydrive"
	if got := configured(); got != true {
		t.Fatalf("configured provider: sso_enabled = %v, want true", got)
	}
	cfg.SSO.Enabled = false
	if got := configured(); got != false {
		t.Fatalf("disabled provider: sso_enabled = %v, want false", got)
	}
}

// The public settings carry the brand-line switch before sign-in, off unless configured.
func TestPublicSettingsReportOperatedByBusnes(t *testing.T) {
	t.Parallel()
	srv, _, cfg := setupTestServer(t)
	operated := func() any {
		t.Helper()
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		return body["operated_by_busnes"]
	}
	if got := operated(); got != false {
		t.Fatalf("default: operated_by_busnes = %v, want false", got)
	}
	cfg.Server.OperatedByBusnes = true
	if got := operated(); got != true {
		t.Fatalf("set: operated_by_busnes = %v, want true", got)
	}
}

// KY_SSO_ENABLED=false refuses sign-in itself, not only the button, even with a provider set up.
func TestDisabledSSORefusesSignIn(t *testing.T) {
	t.Parallel()
	srv, _, cfg := setupTestServer(t)
	cfg.SSO.Enabled, cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.KySignOnSecret = false, "https://sso.example.com", "kydrive", "secret"
	for _, path := range []string{"/api/sso/kysignon/login", "/api/sso/kysignon/callback?code=c&state=s"} {
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.AddCookie(&http.Cookie{Name: "ky_pkce_s", Value: "v"})
		r.AddCookie(&http.Cookie{Name: "ky_nonce_s", Value: "n"})
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusNotFound {
			t.Fatalf("%s with SSO disabled: got %d, want 404", path, w.Code)
		}
	}
}
