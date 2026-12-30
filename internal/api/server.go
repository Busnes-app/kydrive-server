package api

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"log"
	"mime"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky-primitives/iphash"
	"github.com/Busnes-app/ky-primitives/netallow"
	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/scim"
	"github.com/Busnes-app/kydrive-server/internal/sso"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/web"
)

// recoveryClient is the KyRecovery client as the handlers use it, narrowed so tests can stand
// in a fake without reaching the network.
type recoveryClient interface {
	ClaimPairing(ctx context.Context, serverURL, pairingCode, serviceName, appName string) (recoveryclient.PairingResult, error)
	recoveryclient.Depositor
}

type Server struct {
	ready     readiness // /readyz
	now       func() time.Time
	maxExport int64 // personal export cap in bytes (export.go)
	// statementLimit ends a single database statement of a request. Jobs, migrations and commands have none,
	// nor has a route wrapped in unhurried.
	statementLimit time.Duration
	revokeMu       sync.Mutex
	orgsTurn       chan struct{} // one org poll at a time: each starts from the last one's revision
	orgsOK         time.Time     // the last successful org poll, in a turn
	orgsBegan      time.Time     // when it began, in a turn
	orgsAsked      atomic.Int64  // when askForOrgs last polled, in Unix nanoseconds
	personReads    chan struct{} // at most maxPersonReads at once
	config         *config.Config
	store          store.Store
	sessions       *auth.SessionManager
	kysignon       *sso.KySignOnClient
	scim           *scim.Server
	recovery       recoveryClient
	mux            *http.ServeMux
	attemptsMu     sync.Mutex
	attempts       map[string]attemptWindow
	// leases holds per-replica leased chunks drawn from shared_windows via TakeBatch
	// (allowLeased), enforcing fleet-wide ceilings without a DB round-trip per request.
	leases map[string]budgetLease
	// shared replaces attempts, deviceNonces and the KyPost replay guard
	// in multi-tenant PostgreSQL, where every replica must see them (store.Shared).
	shared *store.Shared
	// vaultBudget is the vault routes' request budgets (vault.go).
	vaultBudget VaultBudget
	// deviceNonces holds each signing device's replay guard (devicesig.go), by device ID.
	deviceNonces sync.Map
	powSpent     auth.PoWSpent
	// seen is this replica's seen-heads token refresh state (vault_seen.go).
	seen seenState
	// exempt is the office-network allowlist: environment plus admin setting.
	exempt atomic.Pointer[netallow.List]
	// detached counts the requests running on a context deliberately separated from their
	// connection. http.Server.Shutdown does not know about them, so runServer waits on this
	// before the store closes.
	detached detachedCounter
	// collecting outlives requests but not shutdown: a detached deposit still collecting
	// has sent nothing, so StopBackupCollection may abandon it.
	collecting     context.Context
	stopCollecting context.CancelFunc
	bucket         *objects.Bucket
	storageErr     error
	suiteApps      suiteAppsCache
	suiteDomains   suiteDomainCache
	standings      suiteStandingCache
	kypost         kypostLink // KyPost pairing (kypost.go)
	// TLS pin probe (tls_pin.go): roots nil is the system pool; tests inject a CA.
	pinProbeRoots    *x509.CertPool
	pinProbeMu       sync.Mutex
	pinProbeFailedAt time.Time
	// plaintextForTest lets in-package tests reach hosted plaintext routes (hosted_plaintext.go).
	// Only export_test.go sets it (TestPlaintextRoutesAreGuarded).
	plaintextForTest atomic.Bool
	// csp is the baseline Content-Security-Policy for non-guest responses; cryptPadOrigins
	// holds the validated CryptPad main and sandbox origins (empty when unconfigured).
	csp             string
	cryptPadOrigins []string
	// ipHasher produces ephemeral 24-hour rotating keyed IP hashes for failure/denial audit rows.
	ipHasher *iphash.Hasher
	// reportFrom is the org the next storage report pass begins after (reportStorage): where
	// the last pass stopped at a failed request or a call's page cap, "" (or nil) from the first
	// org. reportFull is a check of every org that has not reached the last one yet.
	reportFrom atomic.Pointer[string]
	reportFull atomic.Bool

	// installerLogged is when each unreadable installer record's key was last logged
	// (reportInstallerRecord), under installerLogMu.
	installerLogMu  sync.Mutex
	installerLogged map[string]time.Time
}

const defaultCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'"

// detachedCounter is a WaitGroup that tolerates a registration arriving while the wait is
// already running. sync.WaitGroup panics on an Add from zero concurrent with Wait, and there is
// no barrier that rules that out here: Shutdown returns when its own timeout expires, with
// requests still in flight, so a second admin request can register just as the first finishes
// and drops the count to zero. A counter under a condition variable has no such rule.
type detachedCounter struct {
	once sync.Once
	mu   sync.Mutex
	cond *sync.Cond
	n    int
}

// signal builds the condition variable on first use, so the zero value of Server works.
func (d *detachedCounter) signal() *sync.Cond {
	d.once.Do(func() { d.cond = sync.NewCond(&d.mu) })
	return d.cond
}

func (d *detachedCounter) add() {
	c := d.signal()
	c.L.Lock()
	d.n++
	c.L.Unlock()
}

func (d *detachedCounter) done() {
	c := d.signal()
	c.L.Lock()
	d.n--
	c.L.Unlock()
	c.Broadcast()
}

// tracked counts a request as detached for as long as h runs. It wraps the auth middleware
// rather than the handler: requireAdmin authenticates against the store before the handler is
// reached, ReadTimeout (15s) outlasts cmd/server's shutdownTimeout (5s), and a SIGTERM landing
// during that lookup would otherwise leave the counter at zero, WaitDetached returning and the
// store closing under a request about to pin a key.
//
// The window before ServeHTTP is entered -- while net/http is still reading the request line
// and headers -- cannot be covered by any counter: there is no handler goroutine to register
// yet. Shutdown's own drain is all that covers it, which is why shutdownTimeout is spent first.
func (s *Server) tracked(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.detached.add()
		defer s.detached.done()
		h(w, r)
	}
}

// WaitDetached blocks until every request that detached from its connection has finished. It is
// called after http.Server.Shutdown and before the store is closed: pairing, the key pin and a
// deposit all keep writing after their connection is gone, and a closed store under them leaves
// a key pinned on disk with no row recording it.
func (s *Server) WaitDetached() {
	c := s.detached.signal()
	c.L.Lock()
	defer c.L.Unlock()
	for s.detached.n > 0 {
		c.Wait()
	}
}

type attemptWindow struct {
	count int
	reset time.Time
}

// attemptsCap bounds the limiter map. Unauthenticated callers influence the keys, so the map
// is itself attack surface. At the cap we evict, never refuse: refusing every unknown key
// would let one caller fill the map and lock every new client out of login.
//
// The trade-off: memory is bounded, but an attacker who fills the map shortens other clients'
// windows, since an evicted counter starts again from zero. That weakens throttling while the
// attack runs; it never locks anyone out, which is the failure mode worth avoiding.
//
// Eviction is deliberately blind to how much of a window is left. Picking the entry nearest to
// expiry would always sacrifice the shortest windows first, so a caller minting keys with a
// long window could keep the one-minute login counter from ever reaching its limit. Every key
// is therefore equally likely to go. The real defence is that no key carries caller-supplied
// bytes, so filling the map costs an attacker one slot per IP.
const attemptsCap = 10000

func NewServer(cfg *config.Config, st store.Store) *Server {
	sessions := auth.NewSessionManager(st, cfg.Security)
	kysignon := sso.NewKySignOnClient(cfg.SSO, st)
	scimSrv := scim.NewServer(st, cfg.SCIM, cfg.Server.AppURL)
	recovery := recoveryclient.NewClient(recoveryclient.Options{AllowPrivate: cfg.Backup.AllowPrivateRecovery})

	s := &Server{
		orgsTurn:       make(chan struct{}, 1),
		personReads:    make(chan struct{}, maxPersonReads),
		config:         cfg,
		store:          st,
		sessions:       sessions,
		kysignon:       kysignon,
		scim:           scimSrv,
		recovery:       recovery,
		mux:            http.NewServeMux(),
		attempts:       make(map[string]attemptWindow),
		leases:         make(map[string]budgetLease),
		now:            time.Now,
		maxExport:      maxExport,
		statementLimit: time.Minute,
		shared:         st.Shared(),
		ipHasher:       iphash.New(),
	}
	s.vaultBudget = defaultVaultBudget
	if d := st.Drive(); d != nil && (cfg.Drive.CompletionCellLimit > 0 || cfg.Drive.CompletionOrgLimit > 0 || cfg.Drive.CompletionQueueLimit > 0) {
		a := drive.DefaultAdmission
		if cfg.Drive.CompletionCellLimit > 0 {
			a.Cell = cfg.Drive.CompletionCellLimit
		}
		if cfg.Drive.CompletionOrgLimit > 0 {
			a.Org = cfg.Drive.CompletionOrgLimit
		}
		if cfg.Drive.CompletionQueueLimit > 0 {
			a.Queue = cfg.Drive.CompletionQueueLimit
		}
		d.SetAdmission(a)
	}
	s.csp = defaultCSP
	if origins, err := config.CryptPadOrigins(cfg.Vault, cfg.Server.AppURL, cfg.Server.Environment == "development"); err == nil && len(origins) == 2 {
		s.cryptPadOrigins = origins
		extra := origins[0] + " " + origins[1]
		s.csp = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self' " + extra + "; frame-src 'self' " + extra + "; frame-ancestors 'none'; base-uri 'self'; form-action 'self'"
	}
	s.collecting, s.stopCollecting = context.WithCancel(context.Background())
	s.openObjects()
	s.loadExemptNetworks()
	s.newKyPost()
	s.routes()
	return s
}

// Close releases background resources owned by the server, including stopping
// the ephemeral IP hasher's rotation timer and zeroing its in-memory key.
func (s *Server) Close() {
	if s.ipHasher != nil {
		s.ipHasher.Close()
	}
}

// StopBackupCollection cancels detached deposits still collecting their payload, so shutdown
// waits only for those sealing or uploading.
func (s *Server) StopBackupCollection() { s.stopCollecting() }

// sharedTimeout bounds one shared-state statement. Limits and keys are checked on paths
// without a request context to hand, so each gets its own.
const sharedTimeout = 5 * time.Second

// onShared runs one shared-state call. A failure is logged; callers treat it as a refusal
// (the replica pattern: a counter-store failure never admits).
func (s *Server) onShared(what string, call func(context.Context) error) bool {
	// With the statement limit of a request, whose connections these calls share: another one costs two
	// more round trips (qmark.WithStatementLimit).
	ctx, cancel := context.WithTimeout(qmark.WithStatementLimit(context.Background(), s.statementLimit), sharedTimeout)
	defer cancel()
	if err := call(ctx); err != nil {
		log.Printf("shared state %s: %s", what, qmark.LogText(err))
		return false
	}
	return true
}

// spend records a one-time key on the shared state and reports whether it was unspent.
func (s *Server) spend(kind, id string, until time.Time) bool {
	var fresh bool
	return s.onShared("spend", func(ctx context.Context) (err error) {
		fresh, err = s.shared.Spend(ctx, kind, id, until)
		return err
	}) && fresh
}

// sharedReplay is a syncauth replay guard on the shared state: an ID of kind is held through
// at+window, on every replica.
type sharedReplay struct {
	s      *Server
	kind   string
	window time.Duration
}

func (g sharedReplay) Check(id string, at time.Time) error {
	var fresh bool
	if !g.s.onShared("replay", func(ctx context.Context) (err error) {
		fresh, err = g.s.shared.Spend(ctx, g.kind, id, at.Add(g.window+time.Millisecond))
		return err
	}) {
		return errSharedState
	}
	if !fresh {
		return syncauth.ErrReplay
	}
	return nil
}

func (g sharedReplay) Forget(id string) {
	g.s.onShared("forget", func(ctx context.Context) error { return g.s.shared.Unspend(ctx, g.kind, id) })
}

var errSharedState = errors.New("shared state unavailable")

func (s *Server) allowAttempt(key string, limit int, window time.Duration) bool {
	if s.shared != nil {
		var ok bool
		return s.onShared("limit", func(ctx context.Context) (err error) {
			ok, err = s.shared.Take(ctx, key, limit, window)
			return err
		}) && ok
	}
	return s.allowLocal(key, limit, window)
}

// budgetLease is a chunk of fleet-wide tokens leased from shared_windows via TakeBatch; with none
// remaining it says that the window is used up until it expires.
type budgetLease struct {
	remaining int
	expires   time.Time
}

// allowLocal is allowAttempt in this replica's memory only: no database round trip, used for
// pre-authentication ceilings and single-replica/SQLite fallback.
func (s *Server) allowLocal(key string, limit int, window time.Duration) bool {
	now := s.now()
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	if _, known := s.attempts[key]; !known && len(s.attempts) >= attemptsCap {
		s.makeRoom(now)
	}
	entry := bumpWindow(s.attempts[key], now, window)
	s.attempts[key] = entry
	return entry.count <= limit
}

// allowLeased enforces a fleet-wide ceiling across replicas (strictly <= limit total in
// shared_windows) while amortizing database writes by leasing small token chunks in memory.
// Chunk size is max(1, min(limit/20, 500)): small limits count 1-for-1, a 4800/min device
// ceiling leases 240 tokens (at most 20 DB writes/min/device), and a 30000/min org ceiling
// leases 500 tokens (at most 60 DB writes/min/org = 1 QPS). Outside multi-tenant PostgreSQL
// (s.shared == nil) it falls back directly to allowLocal. A used-up window is remembered until it
// ends, since nobody gives tokens back: whoever goes on asking then writes nothing.
func (s *Server) allowLeased(key string, limit int, window time.Duration) bool {
	if s.shared == nil {
		return s.allowLocal(key, limit, window)
	}
	now := s.now()
	s.attemptsMu.Lock()
	if l, ok := s.leases[key]; ok && now.Before(l.expires) {
		if l.remaining <= 0 {
			s.attemptsMu.Unlock()
			return false
		}
		l.remaining--
		if l.remaining == 0 {
			delete(s.leases, key)
		} else {
			s.leases[key] = l
		}
		s.attemptsMu.Unlock()
		return true
	}
	s.attemptsMu.Unlock()

	batch := max(1, min(limit/20, 500))
	callStart := s.now()
	var granted int
	var ttl time.Duration
	ok := s.onShared("limit", func(ctx context.Context) (err error) {
		granted, ttl, err = s.shared.TakeBatch(ctx, key, batch, limit, window)
		return err
	})
	if !ok {
		return false
	}
	if rem := granted - 1; rem != 0 && ttl > 0 {
		// Base expiry on callStart (before the DB RTT) so leased tokens never outlive
		// the authoritative PostgreSQL window.
		exp := callStart.Add(ttl)
		s.attemptsMu.Lock()
		if _, known := s.leases[key]; !known && len(s.leases) >= attemptsCap {
			s.makeLeaseRoom(callStart)
		}
		if cur, exists := s.leases[key]; exists && cur.remaining > 0 && callStart.Before(cur.expires) {
			if cur.expires.Before(exp) {
				exp = cur.expires
			}
			s.leases[key] = budgetLease{remaining: cur.remaining + max(rem, 0), expires: exp}
		} else {
			s.leases[key] = budgetLease{remaining: max(rem, 0), expires: exp}
		}
		s.attemptsMu.Unlock()
	}
	return granted > 0
}

func (s *Server) makeLeaseRoom(now time.Time) {
	for candidate, l := range s.leases {
		if !now.Before(l.expires) || l.remaining <= 0 {
			delete(s.leases, candidate)
		}
	}
	if len(s.leases) >= attemptsCap {
		for candidate := range s.leases {
			delete(s.leases, candidate)
			break
		}
	}
}

// attemptsExceeded reports, without counting, whether key already reached limit in its window.
func (s *Server) attemptsExceeded(key string, limit int) bool {
	if s.shared != nil {
		var over bool
		return !s.onShared("limit", func(ctx context.Context) (err error) {
			over, err = s.shared.Exceeded(ctx, key, limit)
			return err
		}) || over
	}
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	w, ok := s.attempts[key]
	return ok && s.now().Before(w.reset) && w.count >= limit
}

// refundAttempt returns one attempt allowAttempt counted that the request did not spend. A
// window refunded to nothing is dropped, so refunded requests leave no key behind to crowd
// live windows out of the map.
func (s *Server) refundAttempt(key string) {
	if s.shared != nil {
		s.onShared("refund", func(ctx context.Context) error { return s.shared.Refund(ctx, key) })
		return
	}
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	w, ok := s.attempts[key]
	if !ok {
		return
	}
	if w.count--; w.count <= 0 {
		delete(s.attempts, key)
		return
	}
	s.attempts[key] = w
}

func (s *Server) resetAttempts(key string) {
	if s.shared != nil {
		s.onShared("reset", func(ctx context.Context) error { return s.shared.Reset(ctx, key) })
		return
	}
	s.attemptsMu.Lock()
	delete(s.attempts, key)
	s.attemptsMu.Unlock()
}

// makeRoom frees a slot for a new key: it drops every expired window, and if the map is still
// full it drops one live entry chosen at random, never the one nearest expiry. Caller holds
// attemptsMu. The scan is O(attemptsCap) and only runs for a new key while the map is full;
// 10 000 entries is microseconds.
func (s *Server) makeRoom(now time.Time) {
	for candidate, w := range s.attempts {
		if now.After(w.reset) {
			delete(s.attempts, candidate)
		}
	}
	if len(s.attempts) >= attemptsCap {
		// Go randomises map iteration, so the first entry is an unbiased victim.
		for candidate := range s.attempts {
			delete(s.attempts, candidate)
			break
		}
	}
}

func bumpWindow(entry attemptWindow, now time.Time, window time.Duration) attemptWindow {
	if now.After(entry.reset) {
		entry = attemptWindow{reset: now.Add(window)}
	}
	entry.count++
	return entry
}

// requestIP is the limiter's key for unauthenticated routes. It honours X-Forwarded-For only
// from a configured trusted proxy: keying on a caller-supplied header would make every limit
// here bypassable.
func (s *Server) requestIP(r *http.Request) string {
	return auth.ClientIP(r, s.config.Security.TrustedProxies)
}

// limiterAddr is the client's part of every per-address limiter key: an iphash bucket token
// (keyed HMAC of the IPv4 address or the IPv6 /64, under this replica's in-memory key that
// rotates every 24 hours). Raw addresses never reach a limiter key, so shared_windows holds no
// IP. ponytail: each replica hashes under its own key, so in multi-tenant PostgreSQL a
// per-address window binds per replica (an address gets at most replicas x limit); the
// upgrade path is a replica-shared ephemeral key that is never written down.
func (s *Server) limiterAddr(r *http.Request) string {
	return s.ipHasher.HashBucket(s.requestIP(r))
}

// hashIP returns an ephemeral 24-hour rotating keyed hash ("iph_...") of the caller's IP for
// failure and denial audit rows. Raw IPs are never written to audit records or logs.
func (s *Server) hashIP(r *http.Request) string {
	if r == nil || s.ipHasher == nil {
		return ""
	}
	return s.ipHasher.Hash(s.requestIP(r))
}

// officeBudget is what all allowlisted office networks together may spend each minute on one
// per-IP limit before their requests fall back to that limit, so one host inside an office
// cannot make unbounded attempts. It also bounds the account keys an office can mint: the limit
// whose callers choose the account name (sign-in) at this rate for a whole 15-minute account
// window comes to 3 000 keys, well under attemptsCap, so office
// traffic cannot fill the map and evict live account windows. TestOfficeBudgetFitsTheLimiter
// pins that sum.
const officeBudget = 200

// officeDraw spends one unit of bucket's shared office budget if the request comes from an
// allowlisted office network and the budget is not yet spent this minute. It matches the
// address requestIP resolved, so a forged X-Forwarded-For from an untrusted peer cannot claim
// an allowlisted address. It does not count the request as exempted: countExempt does that,
// once the per-IP limit was actually skipped.
func (s *Server) officeDraw(r *http.Request, bucket string) bool {
	addr, err := netip.ParseAddr(s.requestIP(r))
	return err == nil && s.exempt.Load().Contains(addr) && s.allowAttempt(bucket+":office", officeBudget, time.Minute)
}

// countExempt counts a request that skipped a per-IP limit, for the admin screen.
func (s *Server) countExempt(r *http.Request) {
	if addr, err := netip.ParseAddr(s.requestIP(r)); err == nil {
		s.exempt.Load().Exempt(addr)
	}
}

// allowPerIP is allowAttempt for a limit keyed only on the client address (key
// bucket+":"+limiterAddr). A request from an allowlisted office network draws on the shared
// office budget instead, and meets the ordinary per-IP window once that is spent. Only per-IP
// limits come here: per-account windows, the CAPTCHA and every later check run regardless.
func (s *Server) allowPerIP(r *http.Request, bucket string, limit int, window time.Duration) bool {
	if s.officeDraw(r, bucket) {
		s.countExempt(r)
		return true
	}
	return s.allowAttempt(bucket+":"+s.limiterAddr(r), limit, window)
}

// allowSSOStart is the per-address ceiling for a pure sign-on start (the hosted keyring start, the
// email routing step): KY_RATE_LIMIT_SSO_START_PER_MINUTE, sized for an office behind one NAT
// address, since KyIdentity checks and throttles the credentials. These starts store nothing here
// (the flow lives in the caller's cookies), so only the request rate needs a ceiling. The window
// is keyed by an iphash token (IPv6 by /64; keyed, rotating every 24 h) and held in this replica's
// memory only, never in shared_windows. ponytail: per replica; upgrade path is a shared keyed counter.
// Office networks still draw on the shared office budget first.
func (s *Server) allowSSOStart(r *http.Request, bucket string) bool {
	if s.officeDraw(r, bucket) {
		s.countExempt(r)
		return true
	}
	return s.allowLocal(bucket+":"+s.limiterAddr(r), s.config.Security.SSOStartPerMinute, time.Minute)
}

// accountKey is a per-account failure window for one client (limiterAddr: an IPv6 address by
// its /64, which one host holds whole), so guessing from elsewhere never locks the account's
// owner out.
func (s *Server) accountKey(kind, username string, r *http.Request) string {
	return kind + ":" + strings.ToLower(username) + "|" + s.limiterAddr(r)
}

// Password guesses against one account, per client (accountKey).
const (
	clientGuessLimit = 10
	guessWindow      = 15 * time.Minute
)

// allowGuess reserves one password guess against username in the client's account window, which a
// guess from elsewhere never touches. A multi-tenant server has no password routes (passwordRoute).
func (s *Server) allowGuess(r *http.Request, username string) bool {
	return s.allowAttempt(s.accountKey("login-user", username, r), clientGuessLimit, guessWindow)
}

// refundGuess returns a reserved guess the request did not spend (an internal error).
func (s *Server) refundGuess(r *http.Request, username string) {
	s.refundAttempt(s.accountKey("login-user", username, r))
}

// rightGuess settles a correct password: the client's window resets.
func (s *Server) rightGuess(r *http.Request, username string) {
	s.resetAttempts(s.accountKey("login-user", username, r))
}

func (s *Server) routes() {
	if s.store.Drive() != nil {
		s.driveRoutes()
		s.publicLinkRoutes()
	}
	// Auth
	s.mux.Handle("/api/auth/pow-challenge", passwordRoute(s.handlePoWChallenge))
	s.mux.Handle("/api/auth/login", passwordRoute(s.handleLogin))
	s.mux.HandleFunc("/api/auth/logout", s.handleLogout)
	s.mux.HandleFunc("/api/auth/me", s.handleMe)
	s.mux.Handle("/api/auth/change-password", passwordRoute(s.handleChangePassword))
	s.mux.HandleFunc("PUT /api/auth/preferences", s.requireAuthenticated(s.handleSetPreferences))
	s.mux.HandleFunc("GET /api/suite/apps", s.requireAuthenticated(s.handleSuiteApps))
	// KyPost's signed routes (kypost.go); the ticket upload is ServeHTTP's. Tickets store
	// server-readable files, so hosted refuses both until KyPost's encrypted drop box exists.
	s.mux.HandleFunc("POST /api/suite/kypost/upload-tickets", s.plaintext(s.kypostSigned(kypostEventTicket, 60, s.kypostTicket)))
	s.mux.HandleFunc("POST /api/suite/kypost/status", s.kypostSigned(kypostEventStatus, 120, s.kypostStatusRoute))
	s.mux.HandleFunc("GET /api/settings/kypost", s.platformAdmin(s.handleKyPostStatus))
	s.mux.Handle("/api/auth/step-up", passwordRoute(s.requireAuthenticated(s.handleStepUp)))

	// SSO
	s.mux.HandleFunc("POST /api/sso/route", s.handleSignInRoute)
	s.mux.HandleFunc("/api/sso/kysignon/login", s.handleKySignOnLogin)
	s.mux.HandleFunc("POST /api/sso/kysignon/start", s.handleKeyringStart)
	s.mux.HandleFunc("POST /api/auth/sso/keyring-binding", s.requireAuthenticated(s.handleKeyringBinding))
	s.mux.HandleFunc("/api/sso/kysignon/callback", s.handleKySignOnCallback)
	s.mux.HandleFunc("POST /api/sso/kysignon/native/start", s.handleNativeStart)
	s.mux.HandleFunc("POST /api/sso/kysignon/native/exchange", s.handleNativeExchange)
	s.mux.HandleFunc("POST /api/sso/kysignon/native/binding", s.handleNativeBinding)
	s.mux.HandleFunc("GET /auth/android/callback", s.handleAndroidCallback)
	s.mux.HandleFunc("GET /.well-known/assetlinks.json", s.handleAndroidAssetLinks)
	s.mux.HandleFunc("/api/sso/kysignon/sync", s.handleKySignOnSyncWebhook)
	s.mux.HandleFunc("POST /api/sso/kysignon/backchannel-logout", s.handleKySignOnBackchannelLogout)

	// Feature 0 KyBackup & Restore Drills. Capsules carry site data and keys: admins only, and a
	// recent step-up for the routes that send a capsule, or the key that opens one, off the install.
	// Method patterns: only the declared method reaches a handler. Export is a POST so the
	// CSRF check covers a download that carries the whole instance.
	s.mux.HandleFunc("POST /api/backup/drill", s.capsuleAdmin(unhurried(s.handleBackupDrill)))
	s.mux.HandleFunc("POST /api/backup/export-capsule", s.capsuleAdmin(s.requireStepUp(unhurried(s.handleExportCapsule))))
	s.mux.HandleFunc("POST /api/backup/pair-remote", s.tracked(s.capsuleAdmin(s.requireStepUp(s.handlePairRemoteRecovery))))
	s.mux.HandleFunc("POST /api/backup/deposit", s.tracked(s.capsuleAdmin(unhurried(s.handleRunBackup))))
	s.mux.HandleFunc("DELETE /api/backup/pairing", s.capsuleAdmin(s.handleUnpair))
	s.mux.HandleFunc("POST /api/backup/pin-key", s.tracked(s.capsuleAdmin(s.requireStepUp(s.handlePinKey))))
	s.mux.HandleFunc("PUT /api/backup/schedule", s.capsuleAdmin(s.handleSetSchedule))
	s.mux.HandleFunc("PUT /api/backup/bulk-retention", s.capsuleAdmin(s.handleSetBulkRetention))
	s.mux.HandleFunc("GET /api/backup/status", s.platformAdmin(s.handleBackupStatus))

	// Settings & Theme. The read endpoint tiers its own payload by role.
	s.mux.HandleFunc("/api/settings", s.handleGetSettings)
	s.mux.HandleFunc("/api/settings/theme", s.platformAdmin(s.handleSetTheme))
	s.mux.HandleFunc("GET /api/settings/rate-limit-networks", s.platformAdmin(s.handleGetExemptNetworks))
	s.mux.HandleFunc("PUT /api/settings/rate-limit-networks", s.platformAdmin(s.handleSetExemptNetworks))

	// SCIM 2.0 routes
	if d := s.store.Drive(); d != nil && d.Multi() {
		// Inbound SCIM is single-tenant: KyIdentity's signed webhooks carry each org's directory.
		s.mux.HandleFunc("/scim/", func(w http.ResponseWriter, r *http.Request) { s.writeError(w, http.StatusNotFound, "Not found") })
	} else {
		s.scim.RegisterRoutes(s.mux)
	}

	// Retired integrations (WebDAV, MCP, the agent skill, the Euro-Office editor and viewer
	// pages, organisation links' /l/ page, the picker) answer 404, not the SPA shell, so an
	// old client or link fails plainly.
	for _, p := range []string{"/dav", "/dav/", "/mcp", "/agent/", "/editor.html", "/editor-bootstrap.js", "/view.html", "/view-bootstrap.js", "/l", "/l/", "/pick"} {
		s.mux.HandleFunc(p, http.NotFound)
	}

	// Unknown API paths are JSON 404s, not the SPA shell.
	s.mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		s.writeError(w, http.StatusNotFound, "Not found")
	})

	// The whiteboard is a separate HTML entry, not part of the signed-in SPA.
	frontend := web.Handler(s.cryptPadOrigins...)
	if s.multi() {
		s.mux.HandleFunc("GET /whiteboard.html", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			if _, _, err := s.sessions.AuthenticateRequest(r); auth.SignedOut(err) || auth.Restricted(err) {
				http.Redirect(w, r, signInPage(r.URL.RequestURI(), false), http.StatusFound)
				return
			} else if err != nil {
				s.writeUnavailable(w, err)
				return
			}
			frontend.ServeHTTP(w, r)
		})
	}
	s.mux.Handle("/", frontend)
}

// requireAdmin rejects requests without a valid session, or with a non-admin one.
func (s *Server) requireAdmin(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, sess, err := s.sessions.AuthenticateRequest(r)
		if err != nil {
			s.writeAuthFailure(w, err)
			return
		}
		// Role and bar in one read: a hold that begins or ends meanwhile never reads as a missing role.
		if err := store.Standing(r.Context(), s.store, user, store.Admin); errors.Is(err, drive.ErrDenied) {
			s.writeError(w, http.StatusForbidden, "Administrator role required")
			return
		} else if err != nil {
			s.writeUnavailable(w, err) // the cell's state or the org's, not the role's
			return
		}
		// The session rides along for requireStepUp.
		ctx := context.WithValue(r.Context(), sessionKey{}, sess)
		h(w, r.WithContext(context.WithValue(ctx, driveUserKey{}, user)))
	}
}

// Every administrator route has one class (tenancy design, Admin surface). requireAdmin itself
// is for these three only.

// platformAdmin is an install-wide setting or operation: one for every org.
func (s *Server) platformAdmin(h http.HandlerFunc) http.HandlerFunc {
	return s.requireAdmin(s.confirmChange(h))
}

// capsuleAdmin is platformAdmin for the capsule routes, which a multi-tenant server refuses before
// it asks for a confirmation.
func (s *Server) capsuleAdmin(h http.HandlerFunc) http.HandlerFunc {
	return s.requireAdmin(s.capsules(h))
}

// confirmChange asks for a recent step-up before an administrator's change on a multi-tenant
// server. A step-up reads the role from KyIdentity again (tokenRole), so a role that was taken away
// changes nothing more, although the open session can still read.
func (s *Server) confirmChange(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.multi() && r.Method != http.MethodGet && r.Method != http.MethodHead {
			if !s.stepUpOK(w, r, "") {
				return
			}
			r = r.WithContext(drive.WithConfirmation(r.Context()))
		}
		h(w, r)
	}
}

// orgAdmin binds the request to one org. On a multi-tenant install staff select it with
// X-Ky-Org (400 org_required without one it may select) and each read is audited in that
// org; a single-tenant install ignores the header and binds its one org.
func (s *Server) orgAdmin(h http.HandlerFunc) http.HandlerFunc {
	return s.requireAdmin(s.confirmChange(func(w http.ResponseWriter, r *http.Request) {
		d := s.store.Drive()
		if d == nil || !d.Multi() {
			h(w, r)
			return
		}
		org := r.Header.Get("X-Ky-Org")
		ok, err := d.OrgSelectable(r.Context(), org)
		if err != nil {
			s.writeUnavailable(w, err)
			return
		}
		if !ok {
			s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Select an organisation with X-Ky-Org", "code": "org_required"})
			return
		}
		ctx := drive.WithOrg(r.Context(), org)
		if r.Method == http.MethodGet {
			route := r.Pattern
			if route == "" {
				route = "orgAdmin.read"
			}
			if err := d.StaffRead(ctx, s.driveUser(r).ID, route); err != nil {
				s.writeUnavailable(w, err)
				return
			}
		}
		h(w, r.WithContext(ctx))
	}))
}

// singleTenantAdmin is shared workspace administration, which a multi-tenant install leaves
// to suite groups and billing (D5, D7, D10): 404 there.
func (s *Server) singleTenantAdmin(h http.HandlerFunc) http.HandlerFunc {
	admin := s.requireAdmin(h)
	return func(w http.ResponseWriter, r *http.Request) {
		if d := s.store.Drive(); d != nil && d.Multi() {
			s.writeError(w, http.StatusNotFound, "Not found")
			return
		}
		admin(w, r)
	}
}

func (s *Server) requireAuthenticated(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/drive/") && strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") && s.store.Drive() != nil {
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if strings.HasPrefix(token, drive.DevicePrefix) {
				if user, ok := s.deviceUser(w, r, token); ok {
					h(w, r.WithContext(context.WithValue(drive.WithDevice(r.Context()), driveUserKey{}, user)))
				}
				return
			}
			id, access, err := s.store.Drive().ServiceToken(r.Context(), token)
			if err != nil {
				if errors.Is(err, drive.ErrTokenExpired) {
					s.writeJSON(w, 401, map[string]string{"error": "Service token expired; renew it in Workspace settings", "code": "service_token_expired"})
					return
				}
				if !errors.Is(err, drive.ErrDenied) {
					s.writeUnavailable(w, err)
					return
				}
				s.writeError(w, 401, "Invalid service credential")
				return
			}
			user, err := s.store.Users().GetUserByID(r.Context(), id)
			if errors.Is(err, store.ErrNotFound) {
				s.writeError(w, 401, "Service account unavailable")
				return
			} else if err != nil {
				s.writeUnavailable(w, err)
				return
			}
			ctx := drive.WithServiceAccess(r.Context(), access)
			if !s.allowInstallerActor(w, r, user) {
				return
			}
			h(w, r.WithContext(context.WithValue(ctx, driveUserKey{}, user)))
			return
		}
		a, err := s.sessions.Authenticate(r)
		if err != nil {
			s.writeAuthFailure(w, err)
			return
		}
		user, sess := a.User, a.Session
		// The installer answer came with the session, in the same statement.
		if !s.allowDedicated(w, r, a.Installer, a.InstallerErr) {
			return
		}
		proved := sess.StepUpAt
		if sess.BoundStepUpAt.After(proved) {
			proved = sess.BoundStepUpAt
		}
		ctx := drive.WithLogin(r.Context(), drive.Login{TokenHash: sess.TokenHash, SSOSID: sess.SSOSID, At: sess.CreatedAt, Proved: proved, HardExpiresAt: sess.HardExpiresAt})
		ctx = context.WithValue(ctx, sessionKey{}, sess)
		h(w, r.WithContext(context.WithValue(ctx, driveUserKey{}, user)))
	}
}

// unhurried lifts statementLimit for a route that reads a whole account or installation: an export or a backup.
func unhurried(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h(w, r.WithContext(qmark.WithStatementLimit(r.Context(), 0)))
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := s.store.Drive().FenceWrites(r.Context(), time.Now()) // multi-tenant blob writes are fenced by it
	r = r.WithContext(qmark.WithStatementLimit(ctx, s.statementLimit))
	if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/scim/") {
		w.Header().Set("Cache-Control", "no-store")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
	csp := s.csp
	if guestPath(r.URL.Path) {
		// Guest and public link pages and their API never pass a referrer, are never indexed or cached,
		// and keep the strict base CSP without CryptPad origins.
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		w.Header().Set("Cache-Control", "no-store")
		csp = defaultCSP
	}
	w.Header().Set("Content-Security-Policy", csp)
	if s.config.Security.CookieSecure {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}

	// Ahead of everything that can answer a route: preflight, the same-site and type checks, the body.
	if s.multi() {
		if h, _ := s.mux.Handler(r); isPasswordRoute(h) {
			s.writeError(w, http.StatusNotFound, "Not found")
			return
		}
	}

	// A ticket upload is the one route another origin may call: the paired KyPost's origin,
	// reflected, without credentials. The ticket is the credential, so no referrer leaves it.
	if strings.HasPrefix(r.URL.Path, ticketPath) {
		w.Header().Set("Vary", "Origin")
		w.Header().Set("Referrer-Policy", "no-referrer")
		p := s.kypost.peer.Load()
		origin := r.Header.Get("Origin")
		if origin != "" && !s.kypostOrigin(p, origin) {
			s.ticketRefuse(w, http.StatusForbidden, "bad_origin")
			return
		}
		if origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "PUT, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Range")
			w.Header().Set("Access-Control-Expose-Headers", "Upload-Offset")
		}
		s.plaintext(func(w http.ResponseWriter, r *http.Request) { s.handleTicketUpload(w, r, p) })(w, r)
		return
	}

	// Vault browser requests authenticate with a scoped device credential. The app's own
	// origin is the general CORS grant. TestCORSNeverGrantsAnotherOrigin checks the boundary.
	origin := r.Header.Get("Origin")
	w.Header().Set("Vary", "Origin")
	// Only routes that authenticate by device signature (vaultDevice) are listed: with the app's
	// own origin as the vault origin, a cookie route here would lose its CSRF check.
	vaultBrowser := s.vaultBrowserOrigin(r) && r.URL.EscapedPath() == r.URL.Path && path.Clean(r.URL.Path) == r.URL.Path &&
		(r.URL.Path == vaultBrowserTokenPath || r.URL.Path == "/api/vault-keys" || r.URL.Path == "/api/vault-recovery" ||
			strings.HasPrefix(r.URL.Path, "/api/vault-keys/") || strings.HasPrefix(r.URL.Path, "/api/vaults/") ||
			strings.HasPrefix(r.URL.Path, "/api/vault-recovery/") || strings.HasPrefix(r.URL.Path, "/api/vault-witness/") ||
			strings.HasPrefix(r.URL.Path, "/api/vault-seen-witness/") ||
			strings.HasPrefix(r.URL.Path, "/api/vault-uploads/") ||
			r.URL.Path == peopleFoldersPath || strings.HasPrefix(r.URL.Path, peopleFoldersPath+"/"))
	if vaultBrowser {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, KyDrive-Date, KyDrive-Nonce, KyDrive-Signature, KyDrive-Content-SHA256, KyDrive-Vault-Revision, KyDrive-Vault-Checkpoint, KyDrive-Vault-Intent, KyDrive-Vault-Format, KyDrive-Vault, Content-Range")
		w.Header().Set("Access-Control-Expose-Headers", "KyDrive-Vault-Revision, Upload-Offset")
	} else if origin != "" && sameOrigin(origin, s.config.Server.AppURL) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Credentials", "true")
	}
	if !vaultBrowser {
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, X-CSRF-Token, X-KySignOn-Signature")
	}

	if r.Method == http.MethodOptions {
		if origin != "" && !vaultBrowser && !sameOrigin(origin, s.config.Server.AppURL) {
			http.Error(w, "Origin not allowed", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	if isUnsafeMethod(r.Method) {
		// The signed directory webhook is server-to-server; every other write must not be cross-site.
		if r.URL.Path != "/api/sso/kysignon/sync" && !vaultBrowser && !s.sameSiteRequest(r) {
			s.writeError(w, http.StatusForbidden, "Cross-site request refused")
			return
		}
		// Login predates a session; JSON-only keeps HTML forms from posting it.
		if credentialRoute(r.URL.Path) && !isJSON(r) {
			s.writeError(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
			return
		}
		if !vaultBrowser && s.sessions.SessionToken(r) != "" && !csrfExempt(r.URL.Path) && !s.sessions.ValidateCSRF(r) {
			s.writeError(w, http.StatusForbidden, "Invalid CSRF token")
			return
		}
	}
	if r.Body != nil {
		limit := int64(1 << 20)
		if r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/api/drive/workspaces/") && strings.HasSuffix(r.URL.Path, "/uploads") {
			limit = uploadLimit + 1
		}
		if r.Method == "PUT" && (strings.HasPrefix(r.URL.Path, "/api/vaults/") && strings.Contains(r.URL.Path, "/versions/") ||
			r.URL.Path == "/api/vault-relay/checkpoint") {
			limit = vault.MaxDocumentBytes + 1
		}
		if r.Method == "PUT" && strings.HasPrefix(r.URL.Path, "/api/vault-seen-heads") {
			limit = seenRequestLimit
		}
		if r.Method == "POST" && r.URL.Path == "/api/public/links/upload" {
			limit = uploadLimit + 1
		}
		if r.Method == "PUT" && (path.Dir(r.URL.Path) == "/api/drive/upload-sessions" || path.Dir(r.URL.Path) == "/api/vault-uploads" ||
			path.Base(r.URL.Path) == "upload" && path.Dir(path.Dir(r.URL.Path)) == "/api/public-links") {
			limit = chunkLimit + 1
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
	}

	// SCIM middleware; a multi-tenant install has no inbound SCIM, so its mux answers 404.
	if d := s.store.Drive(); strings.HasPrefix(r.URL.Path, "/scim/v2") && (d == nil || !d.Multi()) {
		s.scim.AuthMiddleware(s.mux).ServeHTTP(w, r)
		return
	}

	s.mux.ServeHTTP(w, r)
}

func isUnsafeMethod(method string) bool {
	return method != http.MethodGet && method != http.MethodHead && method != http.MethodOptions
}

// credentialRoute is a pre-session sign-in step that accepts only JSON.
func credentialRoute(path string) bool {
	return path == "/api/auth/login" || path == "/api/sso/route"
}

// guestPath is a guest or public link page (/g/, /s/) or their anonymous API.
func guestPath(p string) bool {
	return p == "/g" || strings.HasPrefix(p, "/g/") || p == "/s" || strings.HasPrefix(p, "/s/") || strings.HasPrefix(p, "/api/public/")
}

// csrfExempt routes never act on a session (the keyring start only mints an authorize URL, so a stale cookie must not block it); /api/public/ and the device token exchange still
// get the same-site check. /api/devices/self takes only a Bearer device token, which a browser
// never sends on its own, so a forged request carries no credential; a stray session cookie
// gets its 401 rather than a CSRF 403. The phone sign-in's routes refuse a session cookie themselves.
func csrfExempt(path string) bool {
	return credentialRoute(path) || path == "/api/sso/kysignon/sync" || path == "/api/sso/kysignon/start" || strings.HasPrefix(path, "/api/sso/kysignon/native/") || strings.HasPrefix(path, "/api/public/") || path == "/api/devices/token" || path == "/api/devices/self"
}

func isJSON(r *http.Request) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mt == "application/json"
}

// sameSiteRequest refuses a write a browser marks as cross-site, or whose Origin is not the
// app's. Non-browser clients send neither header.
func (s *Server) sameSiteRequest(r *http.Request) bool {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origin := r.Header.Get("Origin")
	// Guest pages send no referrer, so their form posts carry Origin: null; the browser's own
	// Sec-Fetch-Site still proves them same-origin. Sandboxed content reports cross-site.
	if origin == "null" && guestPath(r.URL.Path) && r.Header.Get("Sec-Fetch-Site") == "same-origin" {
		return true
	}
	return origin == "" || sameOrigin(origin, s.config.Server.AppURL)
}

func sameOrigin(origin, appURL string) bool {
	a, err := url.Parse(appURL)
	if err != nil || a.Scheme == "" || a.Host == "" {
		return false
	}
	o, err := url.Parse(origin)
	return err == nil && o.Scheme == a.Scheme && o.Host == a.Host
}

func (s *Server) writeJSON(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(data); err != nil {
		log.Printf("response not written: %s", qmark.LogText(err))
	}
}

// audit records rec. The action has already happened, so a failed write is logged, not returned.
func (s *Server) audit(ctx context.Context, rec *store.AuditRecord) {
	if err := s.store.Audit().LogAudit(ctx, rec); err != nil {
		log.Printf("audit %s not recorded: %s", rec.Action, qmark.LogText(err))
	}
}

func (s *Server) writeError(w http.ResponseWriter, status int, message string) {
	s.writeJSON(w, status, map[string]string{"error": message})
}

// writeAuthFailure answers a request whose session check failed: 403 for a valid session this
// route refuses, 401 only when there is no valid session (auth.SignedOut), and 503 when the
// store could not answer, so an outage never signs anyone out. A session whose org is not active
// is valid and kept: 403 org_not_active (writeUnavailable).
func (s *Server) writeAuthFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, auth.ErrExportOnly):
		s.writeError(w, http.StatusForbidden, "Only personal data export is available")
	case errors.Is(err, auth.ErrPasswordChangeRequired):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Change your password before continuing", "code": "password_change_required"})
	case auth.SignedOut(err):
		s.writeError(w, http.StatusUnauthorized, "Authentication required")
	default:
		s.writeUnavailable(w, err)
	}
}

// orgNotActive is the code of a request refused because its org, or the app for this person, is
// not active in KyDrive (drive.ErrOrgNotActive). A client keeps its session, credentials and
// copies, and waits.
const orgNotActive = "org_not_active"

// productName returns the customer-facing brand name for this Drive server.
func (s *Server) productName() string {
	if s.multi() {
		return "Krotri Drive"
	}
	return "KyDrive"
}

// writeUnavailable answers a request the store could not serve while checking who sent it:
// 503, never 401, so a browser keeps its session and a client its credentials and keys. The
// cause is logged, never sent. ErrOrgNotActive, the refusal that ends nothing either, is a 403
// with its own code, except on the routes of pauseIsOutage.
func (s *Server) writeUnavailable(w http.ResponseWriter, err error) {
	if !errors.Is(err, drive.ErrOrgNotActive) {
		log.Printf("[API] store unavailable: %s", qmark.LogText(err))
	} else if _, sync := w.(pausedSync); !sync {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": s.productName() + " is not active for your organization", "code": orgNotActive})
		return
	}
	w.Header().Set("Retry-After", "5")
	// Keep this exact text: desktop (kydrive-desktop core/api/api.go savedNothing) and Android
	// (KyDrive-for-Android Drive.kt) match it verbatim to distinguish retryable 503s.
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "KyDrive is temporarily unavailable; try again", "code": "unavailable"})
}
