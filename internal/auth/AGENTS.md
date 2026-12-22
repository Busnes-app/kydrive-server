# Auth

## Purpose
Manages local password authentication, password policies, session token lifecycle, and anti-abuse CAPTCHA (Proof-of-Work default). There is no local MFA: two-factor sign-in is KyIdentity's, and the `users` TOTP/recovery-code columns are kept unused.

## Ownership
Owns session issuance and verification and client-side PoW verification.

## Local Contracts
- `RequestNetwork` reports `ClientIP`, whether the transport peer is trusted and the nearest proxy's forwarded scheme. Untrusted peers cannot supply either address or scheme; `/healthz` uses this for installer G11 verification.
- Sessions for `must_change_password` users authenticate only GET `/api/auth/me` and POST `/api/auth/change-password` or `/api/auth/logout`; private settings and product actions fail closed. Session issuance is bound to the verified password hash and serialized with replacement.
- Passwords require at least 12 characters (`ValidatePassword`).
- Expired sessions and MFA challenges are deleted hourly by `cmd/server` (`CleanExpiredSessions`, `CleanExpiredMFAChallenges`).
- Active sessions are stored with SHA-256 hashed tokens and verified only from the secure HttpOnly / SameSite session cookie; a session token in an `Authorization` header authenticates nothing.
- In hosted multi-tenant mode (`store.Drive().Multi()`), web sessions enforce a 24 h absolute ceiling (`HostedSessionAbsoluteTTL`, `sessions.hard_expires_at`) and 8 h sliding idle timeout (`HostedSessionIdleTTL`, `sessions.last_active_at`, 5-minute touch interval `HostedSessionTouchInterval`, migration 18), with both session and CSRF cookie `Expires` ≤ 24 h (1 h for `export_only`). Single-tenant installs keep the fixed `SessionTTL` (7 d) with no idle timeout.
- Nothing reads HTTP Basic credentials. Device tokens (`kyd_`, `drive.DeviceUser`) are Bearer credentials for `/api/drive/*` only, signed per request when the device enrolled a key (`internal/api/devicesig.go`), never a session.
- Session authentication rejects inactive accounts and deletes their presented session.
- `Authenticate` (and `AuthenticateRequest`, its user and session) reads the session (with its logout fences), the account, whether it may use the session (`activePrincipal`, or `ExportPrincipal` for an export-only session) and the installer-administrator answer in one statement, `Sessions().Authenticate`: one pool connection and one snapshot, so a password change or revocation that committed before it is seen whole and no second session read is needed. Nothing is cached: revocation, a disabled account, an org disabled, suspended or past its mirror freshness, a fenced sign-in and a newly recorded installer administrator take effect on the very next request (`internal/api` `TestAccessChangesRefuseTheNextRequest`, `TestInstallerSeparationReadsWithTheSession`). Expired or refused sessions are deleted by separate writes; the 5-minute touch is the only other write.
- The promise: a change committed before a request starts is always honoured; a request already past the step that reads it may finish. A session revoked after authentication stops the next request, not the one in flight; access removed before a listing's transaction is refused by that listing (`TestChangesBetweenAuthenticationAndTheListing`, `internal/drive` `TestListingHonoursAccessRemovedBeforeItStarts`).
- An outage never reads as signed out. `SignedOut(err)` is true only for "no valid session" (`store.ErrNotFound`: no cookie, no such session, refused account; `store.ErrSessionExpired`). `Restricted(err)` is a valid session the route refuses (`ErrExportOnly`, `ErrPasswordChangeRequired`). Any other `Authenticate` error is the store failing, and callers answer 503 (`internal/api` `writeAuthFailure`, `writeUnavailable`), never 401 or `authenticated:false`. `RevokeSession` clears the cookies only after `EndSession` committed; on failure it returns the error with the cookies untouched.
- Multi-tenant export-only sessions (`IssueExportSession`, `sessions.export_only`) last at most one hour, retain the verified `sid`/`iat` binding and authenticate only GET `/api/export`, GET `/api/auth/me` and POST `/api/auth/logout`. Every request rechecks an active account and fresh, enabled `deletion_scheduled` org through `drive.ExportPrincipal`; any lifecycle change deletes the presented session. They cannot step up or mint credentials.
- Sessions carry `step_up_at` (migration 10), when the user last re-proved who they are; `IssueSession` (a password sign-in) sets it to now, `IssueSSOSession` leaves it empty, and `Sessions().StepUp` records a later proof (`internal/api` `step_up.go`).
- `IssueSSOSession` stores the provider's `sid` and dates the session by the ID token's `iat`, so back-channel logout by `sid` or by subject can end it; it fails with `store.ErrSSOSessionEnded` when that login was already ended. `IssueSession` is the same with no `sid`, dated now.
- PoW solutions must carry unexpired server-signed challenge metadata and are single-use: `PoWSpent` keeps verified salts in memory until their challenge expires, like the login limiter; in multi-tenant PostgreSQL its `Spend` hook records them in `store.Shared` instead, so every replica sees a salt spent. `KY_CAPTCHA_POW_DIFFICULTY` (default 100000) is the challenge's `maxnumber`; the browser searches linearly with WebCrypto, about 50 000 SHA-256 calls on average, roughly 0.25-1 s.
- The CSRF token is `HMAC-SHA256(KY_SESSION_SECRET, "ky-csrf:" + session token)`, set as a readable cookie at issuance and re-set by `/api/auth/me`; `ValidateCSRF` recomputes it from the session cookie and compares the header, so a planted CSRF cookie is worthless. With `CookieSecure` and no `KY_COOKIE_DOMAIN`, both cookies carry the `__Host-` prefix.
- `ClientIP` is the one client-address helper for rate limiting and `/healthz` network checks. Active sessions do not persist `ip_address` or `user_agent` (both columns are written empty for zero-downtime rollout). `X-Forwarded-For` is honoured only when the peer is in `KY_TRUSTED_PROXIES`, walking the chain from the right past trusted hops; `X-Real-IP` is ignored. Each entry may be a bare IP or `ip:port` (Azure App Service/Application Gateway append the port); anything else ends the walk and falls back to the peer.

## Verification
- `go test -v ./internal/auth/...`

## Child DOX Index
None.
