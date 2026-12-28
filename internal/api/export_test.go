package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// IssueSessionForTest issues an active, stepped-up session cookie directly through the server's
// session manager without running /api/auth/login (and its Argon2id verification). Test-only.
func IssueSessionForTest(s *Server, ctx context.Context, user *store.User) (*http.Cookie, error) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	if _, _, err := s.sessions.IssueSession(ctx, w, r, user); err != nil {
		return nil, err
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == auth.SessionCookieName {
			return c, nil
		}
	}
	return nil, errors.New("no session cookie issued")
}

// SignCSRFForTest sets the CSRF header that the request's own session cookie earns. Test-only.
func SignCSRFForTest(s *Server, r *http.Request) {
	r.Header.Set(auth.HeaderCSRF, s.sessions.CSRFToken(s.sessions.SessionToken(r)))
}

// SetSeenRefreshTimingForTest sets how long a seen-heads token refresh waits for another's lock
// and for KyIdentity's answer, until t's cleanup. Test-only; not for parallel tests.
func SetSeenRefreshTimingForTest(t interface{ Cleanup(func()) }, wait, call time.Duration) {
	w, c := seenRefreshWait, seenRefreshTimeout
	seenRefreshWait, seenRefreshTimeout = wait, call
	t.Cleanup(func() { seenRefreshWait, seenRefreshTimeout = w, c })
}

// SetSeenRefreshPauseForTest sets how long nothing is refreshed after KyIdentity refused KyDrive's
// client or limited its rate, until t's cleanup. Test-only; not for parallel tests.
func SetSeenRefreshPauseForTest(t interface{ Cleanup(func()) }, d time.Duration) {
	old := seenRefreshPause
	seenRefreshPause = d
	t.Cleanup(func() { seenRefreshPause = old })
}

// SetSeenWaitLeftForTest makes the sign-in's wait on s end in d and returns when it would have.
func SetSeenWaitLeftForTest(s *Server, session string, d time.Duration) time.Time {
	s.seen.mu.Lock()
	defer s.seen.mu.Unlock()
	old := s.seen.waits[session]
	s.seen.waits[session] = time.Now().Add(d)
	return old
}

// PauseSeenForTest pauses all of s's refreshes, as a refused client does.
func PauseSeenForTest(s *Server) { s.seen.pause() }

// WaitSeenForTest makes the sign-in wait for d on s, as KyIdentity's 503 does, and reports whether
// it is to be logged.
func WaitSeenForTest(s *Server, session string, d time.Duration) bool {
	_, report := s.seen.wait(session, d)
	return report
}

// SeenWaitsForTest is how many sign-ins s holds a wait for, and whether session is one.
func SeenWaitsForTest(s *Server, session string) (int, bool) {
	s.seen.mu.Lock()
	defer s.seen.mu.Unlock()
	_, ok := s.seen.waits[session]
	return len(s.seen.waits), ok
}

const SeenWaitsMaxForTest = seenWaitsMax

// DeviceOriginForTest is the origin devices sign (devicesig.go). Test-only.
func DeviceOriginForTest(s *Server) string { return canonicalOrigin(s.config.Server.AppURL) }

// SetRecoveryClientForTest replaces the KyRecovery pairing client. Test-only: this file is not
// part of the package build.
func SetRecoveryClientForTest(s *Server, p recoveryClient) { s.recovery = p }

// SetStoreForTest replaces the handlers' store, so a test can break one write. Test-only.
func SetStoreForTest(s *Server, st store.Store) { s.store = st }

// SetMaxExportForTest replaces the personal export cap. Test-only.
func SetMaxExportForTest(s *Server, n int64) { s.maxExport = n }

// AttemptsCapForTest is the limiter's hard bound on distinct keys.
const AttemptsCapForTest = attemptsCap

// AttemptKeysForTest returns the limiter's live keys. Test-only: this file is not part of the
// package build.
func AttemptKeysForTest(s *Server) []string {
	s.attemptsMu.Lock()
	defer s.attemptsMu.Unlock()
	keys := make([]string, 0, len(s.attempts))
	for k := range s.attempts {
		keys = append(keys, k)
	}
	return keys
}

// LimiterAddrForTest is the limiter's key part for a client at ip (an iphash bucket token).
func LimiterAddrForTest(s *Server, ip string) string { return s.ipHasher.HashBucket(ip) }

// AllowAttemptForTest drives the limiter directly so a test can fill it without paying for
// 10 000 HTTP requests. Test-only.
func AllowAttemptForTest(s *Server, key string, limit int, window time.Duration) bool {
	return s.allowAttempt(key, limit, window)
}

// ResetAttemptForTest models eviction of one live counter without changing production policy.
func ResetAttemptForTest(s *Server, key string) { s.resetAttempts(key) }

// RegisterDetachedForTest registers one detached handler and returns its unregister func, so a
// test can drive the counter without an HTTP request. Test-only.
func RegisterDetachedForTest(s *Server) func() {
	s.detached.add()
	return s.detached.done
}

// SetClockForTest replaces the server's, session manager's, and store's clock (step-up,
// rate-limit windows, session and device lifetimes), so a test can age a token deterministically.
func SetClockForTest(s *Server, now func() time.Time) {
	s.now = now
	s.sessions.SetClock(now)
	if sqlSt, ok := s.store.(*store.SQLStore); ok {
		sqlSt.SetClock(now)
	}
}

// SetAfterEndSessionDeleteForTest installs a hook run in EndSession right after the logout fence
// and session deletion commit and before bound vault-browser revocation executes. Test-only.
func SetAfterEndSessionDeleteForTest(s *Server, fn func()) {
	if sqlSt, ok := s.store.(*store.SQLStore); ok {
		sqlSt.SetAfterEndSessionDeleteHook(fn)
	}
}

// SetAfterSSOLogoutFenceForTest installs a hook run in EndSSOSession/EndSSOSubject right after
// the durable SSO logout fence commits and before session/device revocation executes. Test-only.
func SetAfterSSOLogoutFenceForTest(s *Server, fn func()) {
	if sqlSt, ok := s.store.(*store.SQLStore); ok {
		sqlSt.SetAfterSSOLogoutFenceHook(fn)
	}
}

// OfficeBudgetForTest is the shared office budget per per-IP limit.
const OfficeBudgetForTest = officeBudget

// SetKyPostForTest pairs KyPost (source "environment" or "kyidentity"); an empty url unpairs.
func SetKyPostForTest(s *Server, url string, secret []byte, source string) {
	if url == "" {
		s.kypost.set(nil, "no_peer")
		return
	}
	s.kypost.set(&kypostPeer{URL: url, Secret: secret, Source: source}, "")
}

// ResolveKyPostForTest runs one KyIdentity lookup.
func ResolveKyPostForTest(s *Server, ctx context.Context) bool { return s.resolveKyPost(ctx) }

// SyncSuiteGroupsForTest runs one suite group pass.
func SyncSuiteGroupsForTest(s *Server, ctx context.Context) { s.syncSuiteGroups(ctx) }

// ReportStorageForTest runs one full storage report pass.
func ReportStorageForTest(s *Server, ctx context.Context) error { return s.reportStorage(ctx, true) }

// ReportStorageTickForTest runs the storage report pass RunStoragePool makes on its tick i.
func ReportStorageTickForTest(s *Server, ctx context.Context, i int) error {
	return s.reportStorage(ctx, i%storageFullEvery == 0)
}

// PollOrgsForTest runs one /api/suite/orgs poll.
func PollOrgsForTest(s *Server, ctx context.Context) error { return s.pollOrgs(ctx) }

// OrgsPassForTest runs the first pass of a server's worker that polls the orgs.
func OrgsPassForTest(s *Server, ctx context.Context) { s.orgsPass(ctx, time.Now(), new(time.Time)) }

// SweepOrphansForTest is the hourly clean-up of files that no row names.
func SweepOrphansForTest(s *Server, ctx context.Context) { s.sweepOrphans(ctx) }

// AlertUnreadForTest is what follows each org poll; last is when it last said anything.
func AlertUnreadForTest(s *Server, ctx context.Context, last *time.Time) { s.alertUnread(ctx, last) }

// RunSuiteOrgsForTest is RunSuiteOrgs with a poll every interval.
func RunSuiteOrgsForTest(s *Server, ctx context.Context, every time.Duration) {
	s.runSuiteOrgs(ctx, every)
}

// PurgeLifecycleForTest runs the org purge and erasures that follow each org poll.
func PurgeLifecycleForTest(s *Server, ctx context.Context) { s.purgeLifecycle(ctx) }

// KyPostReplayForTest is s's KyPost replay guard.
func KyPostReplayForTest(s *Server) syncauth.Replay { return s.kypost.replay }

// AllowLeasedForTest takes one token of a fleet-wide window. Test-only.
func AllowLeasedForTest(s *Server, key string, limit int, window time.Duration) bool {
	return s.allowLeased(key, limit, window)
}

// SetVaultBudgetForTest replaces the vault routes' request budgets and clears any cached leases. Test-only.
func SetVaultBudgetForTest(s *Server, b VaultBudget) {
	s.vaultBudget = b
	s.attemptsMu.Lock()
	clear(s.leases)
	s.attemptsMu.Unlock()
}

// SetWitnessTimeoutForTest shortens the witness relay's timeout until the returned undo.
func SetWitnessTimeoutForTest(d time.Duration) func() {
	old := witnessClient.Timeout
	witnessClient.Timeout = d
	return func() { witnessClient.Timeout = old }
}

// SetHostedPlaintextForTest lets a multi-tenant test reach the plaintext routes hosted
// refuses (hosted_plaintext.go), to exercise the storage paths they share with vaults.
func SetHostedPlaintextForTest(s *Server, on bool) { s.plaintextForTest.Store(on) }

// DriveCompletionErrorForTest writes a drive completion error through completionErr + driveError.
func DriveCompletionErrorForTest(s *Server, w http.ResponseWriter, err error) {
	s.driveError(w, completionErr(err))
}

// VaultCompletionErrorForTest writes a vault completion error through completionErr + vaultError.
func VaultCompletionErrorForTest(s *Server, w http.ResponseWriter, err error) {
	s.vaultError(w, completionErr(err))
}

// ErrChunkLimitForTest exposes errChunkLimit for completion error mapping tests.
var ErrChunkLimitForTest = errChunkLimit

// DeliverRestartReportsForTest runs one delivery pass of the restart report job. Test-only.
func DeliverRestartReportsForTest(s *Server, ctx context.Context) error {
	return s.deliverRestartReports(ctx)
}

// VaultSelfCheckPassForTest runs one divergence self-check pass after a sweep whose result was
// previous. Test-only.
func VaultSelfCheckPassForTest(s *Server, ctx context.Context, previous drive.VaultSelfCheck) drive.VaultSelfCheck {
	return s.vaultSelfCheckPass(ctx, previous)
}

// SetVaultSelfCheckDeadlineForTest shortens the sweep deadline until the returned undo.
func SetVaultSelfCheckDeadlineForTest(d time.Duration) (undo func()) {
	old := vaultSelfCheckDeadline
	vaultSelfCheckDeadline = d
	return func() { vaultSelfCheckDeadline = old }
}

// SetStatementLimitForTest ends each database statement of s's requests after d.
func SetStatementLimitForTest(s *Server, d time.Duration) { s.statementLimit = d }
