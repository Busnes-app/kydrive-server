package migrations

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"
)

// Migration represents an incremental schema change step.
type Migration struct {
	Version  int
	Name     string
	SQLite   string
	Postgres string
	// Check runs in the migration transaction before the DDL and refuses unsafe data.
	Check func(context.Context, *sql.Tx) error
}

var registry = []Migration{
	{
		Version: 1,
		Name:    "initial_schema",
		SQLite: `
CREATE TABLE IF NOT EXISTS users (
    id TEXT PRIMARY KEY,
    username TEXT NOT NULL UNIQUE,
    email TEXT NOT NULL DEFAULT '',
    display_name TEXT NOT NULL DEFAULT '',
    password_hash TEXT NOT NULL DEFAULT '',
    role TEXT NOT NULL DEFAULT 'user',
    status TEXT NOT NULL DEFAULT 'active',
    sso_provider TEXT NOT NULL DEFAULT 'local',
    sso_subject TEXT NOT NULL DEFAULT '',
    totp_secret_enc TEXT NOT NULL DEFAULT '',
    totp_enabled INTEGER NOT NULL DEFAULT 0,
    recovery_codes_hash TEXT NOT NULL DEFAULT '[]',
    push_device_id TEXT NOT NULL DEFAULT '',
    must_change_password INTEGER NOT NULL DEFAULT 0,
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL,
    last_login_at DATETIME
);

CREATE INDEX IF NOT EXISTS idx_users_username ON users(username);
CREATE INDEX IF NOT EXISTS idx_users_email ON users(email);
CREATE INDEX IF NOT EXISTS idx_users_sso ON users(sso_provider, sso_subject);

CREATE TABLE IF NOT EXISTS sessions (
    token_hash TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    user_agent TEXT NOT NULL DEFAULT '',
    ip_address TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL,
    expires_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_user_id ON sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_sessions_expires_at ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS device_pairings (
    secret TEXT PRIMARY KEY,
    code TEXT NOT NULL UNIQUE,
    user_id TEXT NOT NULL DEFAULT '',
    device_name TEXT NOT NULL DEFAULT '',
    platform TEXT NOT NULL DEFAULT '',
    push_token TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'pending',
    created_at DATETIME NOT NULL,
    expires_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pairings_code ON device_pairings(code);
CREATE INDEX IF NOT EXISTS idx_pairings_expires ON device_pairings(expires_at);

CREATE TABLE IF NOT EXISTS groups (
    id TEXT PRIMARY KEY,
    display_name TEXT NOT NULL UNIQUE,
    external_id TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL
);

CREATE TABLE IF NOT EXISTS group_members (
    group_id TEXT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    PRIMARY KEY (group_id, user_id)
);

CREATE TABLE IF NOT EXISTS audit_records (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    user_id TEXT NOT NULL DEFAULT '',
    action TEXT NOT NULL,
    resource TEXT NOT NULL DEFAULT '',
    details TEXT NOT NULL DEFAULT '',
    ip_address TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_user_created ON audit_records(user_id, created_at);

CREATE TABLE IF NOT EXISTS server_settings (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL DEFAULT '',
    updated_at DATETIME NOT NULL
);
`,
		Postgres: `
CREATE TABLE IF NOT EXISTS users (
    id VARCHAR(64) PRIMARY KEY,
    username VARCHAR(128) NOT NULL UNIQUE,
    email VARCHAR(255) NOT NULL DEFAULT '',
    display_name VARCHAR(255) NOT NULL DEFAULT '',
    password_hash TEXT NOT NULL DEFAULT '',
    role VARCHAR(32) NOT NULL DEFAULT 'user',
    status VARCHAR(32) NOT NULL DEFAULT 'active',
    sso_provider VARCHAR(32) NOT NULL DEFAULT 'local',
    sso_subject VARCHAR(255) NOT NULL DEFAULT '',
    totp_secret_enc TEXT NOT NULL DEFAULT '',
    totp_enabled BOOLEAN NOT NULL DEFAULT FALSE,
    recovery_codes_hash TEXT NOT NULL DEFAULT '[]',
    push_device_id VARCHAR(255) NOT NULL DEFAULT '',
    must_change_password BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    last_login_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_users_username ON users(username);
CREATE INDEX IF NOT EXISTS idx_users_email ON users(email);
CREATE INDEX IF NOT EXISTS idx_users_sso ON users(sso_provider, sso_subject);

CREATE TABLE IF NOT EXISTS sessions (
    token_hash VARCHAR(64) PRIMARY KEY,
    user_id VARCHAR(64) NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    user_agent TEXT NOT NULL DEFAULT '',
    ip_address VARCHAR(64) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_user_id ON sessions(user_id);
CREATE INDEX IF NOT EXISTS idx_sessions_expires_at ON sessions(expires_at);

CREATE TABLE IF NOT EXISTS device_pairings (
    secret VARCHAR(64) PRIMARY KEY,
    code VARCHAR(16) NOT NULL UNIQUE,
    user_id VARCHAR(64) NOT NULL DEFAULT '',
    device_name VARCHAR(255) NOT NULL DEFAULT '',
    platform VARCHAR(32) NOT NULL DEFAULT '',
    push_token TEXT NOT NULL DEFAULT '',
    status VARCHAR(32) NOT NULL DEFAULT 'pending',
    created_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_pairings_code ON device_pairings(code);
CREATE INDEX IF NOT EXISTS idx_pairings_expires ON device_pairings(expires_at);

CREATE TABLE IF NOT EXISTS groups (
    id VARCHAR(64) PRIMARY KEY,
    display_name VARCHAR(255) NOT NULL UNIQUE,
    external_id VARCHAR(255) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE IF NOT EXISTS group_members (
    group_id VARCHAR(64) NOT NULL REFERENCES groups(id) ON DELETE CASCADE,
    user_id VARCHAR(64) NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    PRIMARY KEY (group_id, user_id)
);

CREATE TABLE IF NOT EXISTS audit_records (
    id BIGSERIAL PRIMARY KEY,
    user_id VARCHAR(64) NOT NULL DEFAULT '',
    action VARCHAR(64) NOT NULL,
    resource VARCHAR(255) NOT NULL DEFAULT '',
    details TEXT NOT NULL DEFAULT '',
    ip_address VARCHAR(64) NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_audit_user_created ON audit_records(user_id, created_at);

CREATE TABLE IF NOT EXISTS server_settings (
    key VARCHAR(128) PRIMARY KEY,
    value TEXT NOT NULL DEFAULT '',
    updated_at TIMESTAMPTZ NOT NULL
);
`,
	},
	{
		Version: 2,
		Name:    "one_time_auth_challenges",
		SQLite: `
CREATE TABLE IF NOT EXISTS mfa_challenges (
    token_hash TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_mfa_challenges_expires ON mfa_challenges(expires_at);
`,
		Postgres: `
CREATE TABLE IF NOT EXISTS mfa_challenges (
    token_hash VARCHAR(64) PRIMARY KEY,
    user_id VARCHAR(64) NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_mfa_challenges_expires ON mfa_challenges(expires_at);
`,
	},
	{
		Version:  3,
		Name:     "totp_last_counter",
		SQLite:   `ALTER TABLE users ADD COLUMN totp_last_counter INTEGER NOT NULL DEFAULT 0;`,
		Postgres: `ALTER TABLE users ADD COLUMN IF NOT EXISTS totp_last_counter BIGINT NOT NULL DEFAULT 0;`,
	},
	{
		Version: 4,
		Name:    "mfa_credential_snapshot",
		SQLite: `DELETE FROM mfa_challenges;
ALTER TABLE mfa_challenges ADD COLUMN password_hash TEXT NOT NULL DEFAULT '';`,
		Postgres: `DELETE FROM mfa_challenges;
ALTER TABLE mfa_challenges ADD COLUMN password_hash TEXT NOT NULL DEFAULT '';`,
	},
	{
		Version:  5,
		Name:     "open_in_new_tab",
		SQLite:   `ALTER TABLE users ADD COLUMN open_in_new_tab BOOLEAN NOT NULL DEFAULT 1;`,
		Postgres: `ALTER TABLE users ADD COLUMN IF NOT EXISTS open_in_new_tab BOOLEAN NOT NULL DEFAULT TRUE;`,
	},
	{
		Version: 6,
		Name:    "drop_device_pairing",
		SQLite: `DROP INDEX IF EXISTS idx_pairings_code;
DROP INDEX IF EXISTS idx_pairings_expires;
DROP TABLE IF EXISTS device_pairings;
ALTER TABLE users DROP COLUMN push_device_id;`,
		Postgres: `DROP INDEX IF EXISTS idx_pairings_code;
DROP INDEX IF EXISTS idx_pairings_expires;
DROP TABLE IF EXISTS device_pairings;
ALTER TABLE users DROP COLUMN IF EXISTS push_device_id;`,
	},
	{
		Version:  7,
		Name:     "directory_event_time",
		SQLite:   `ALTER TABLE users ADD COLUMN directory_ts INTEGER NOT NULL DEFAULT 0;`,
		Postgres: `ALTER TABLE users ADD COLUMN IF NOT EXISTS directory_ts BIGINT NOT NULL DEFAULT 0;`,
	},
	{
		Version:  8,
		Name:     "username_case_insensitive_unique",
		SQLite:   `CREATE UNIQUE INDEX idx_users_username_lower ON users(LOWER(username));`,
		Postgres: `CREATE UNIQUE INDEX idx_users_username_lower ON users(LOWER(username));`,
		Check:    deferIndexWhileCaseDuplicates,
	},
	{
		// sso_sid ties a session to the identity provider's login. sso_logouts fences a sid,
		// and sso_subject_logouts a subject's logins issued before cutoff, that back-channel
		// logout ended, so a callback still in flight cannot revive them.
		Version: 9,
		Name:    "backchannel_logout",
		SQLite: `ALTER TABLE sessions ADD COLUMN sso_sid TEXT NOT NULL DEFAULT '';
CREATE INDEX idx_sessions_sso_sid ON sessions(sso_sid) WHERE sso_sid <> '';
CREATE TABLE sso_logouts (
    sid TEXT PRIMARY KEY,
    expires_at DATETIME NOT NULL
);
CREATE TABLE sso_subject_logouts (
    provider TEXT NOT NULL,
    subject TEXT NOT NULL,
    cutoff DATETIME NOT NULL,
    expires_at DATETIME NOT NULL,
    PRIMARY KEY (provider, subject)
);
` + endUnboundSSOLogins,
		Postgres: `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS sso_sid TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS idx_sessions_sso_sid ON sessions(sso_sid) WHERE sso_sid <> '';
CREATE TABLE IF NOT EXISTS sso_logouts (
    sid TEXT PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE TABLE IF NOT EXISTS sso_subject_logouts (
    provider TEXT NOT NULL,
    subject TEXT NOT NULL,
    cutoff TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (provider, subject)
);
` + endUnboundSSOLogins,
	},
	{
		// step_up_at is when the session's user last re-proved who they are (password or a
		// KyIdentity sign-in with max_age=0); minting a session-outliving credential needs it recent.
		Version:  10,
		Name:     "session_step_up",
		SQLite:   `ALTER TABLE sessions ADD COLUMN step_up_at DATETIME;`,
		Postgres: `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS step_up_at TIMESTAMPTZ;`,
	},
	{
		// The directory webhook now orders events by KyIdentity's per-account revision, not by
		// unix seconds. Old values came from a body format no longer accepted, so they restart.
		Version: 11,
		Name:    "directory_revision",
		SQLite: `ALTER TABLE users RENAME COLUMN directory_ts TO directory_rev;
UPDATE users SET directory_rev = 0;`,
		Postgres: `ALTER TABLE users RENAME COLUMN directory_ts TO directory_rev;
UPDATE users SET directory_rev = 0;`,
	},
	{
		// Back-channel logout tokens already spent, by jti, until each token expires.
		Version:  12,
		Name:     "logout_token_ledger",
		SQLite:   `CREATE TABLE IF NOT EXISTS sso_logout_tokens (jti TEXT PRIMARY KEY, expires_at DATETIME NOT NULL);`,
		Postgres: `CREATE TABLE IF NOT EXISTS sso_logout_tokens (jti TEXT PRIMARY KEY, expires_at TIMESTAMPTZ NOT NULL);`,
	},
	{
		Version:  13,
		Name:     "export_only_session",
		SQLite:   `ALTER TABLE sessions ADD COLUMN export_only BOOLEAN NOT NULL DEFAULT false;`,
		Postgres: `ALTER TABLE sessions ADD COLUMN export_only BOOLEAN NOT NULL DEFAULT false;`,
	},
	{
		// The state replicas share (store.Shared): rate-limit windows, spent one-time keys and
		// conversion tickets, each with an indexed expiry in database milliseconds. SQLite keeps
		// these in memory.
		Version: 14,
		Name:    "shared_state",
		Postgres: `CREATE TABLE IF NOT EXISTS shared_windows (key TEXT PRIMARY KEY, hits BIGINT NOT NULL, expires_at BIGINT NOT NULL);
CREATE INDEX IF NOT EXISTS shared_windows_expiry ON shared_windows(expires_at);
CREATE TABLE IF NOT EXISTS shared_spent (kind TEXT NOT NULL, id TEXT NOT NULL, expires_at BIGINT NOT NULL, PRIMARY KEY (kind, id));
CREATE INDEX IF NOT EXISTS shared_spent_expiry ON shared_spent(expires_at);
CREATE TABLE IF NOT EXISTS shared_tickets (id TEXT PRIMARY KEY, blob TEXT NOT NULL, sealed BOOLEAN NOT NULL, size BIGINT NOT NULL, digest TEXT NOT NULL, name TEXT NOT NULL, expires_at BIGINT NOT NULL);
CREATE INDEX IF NOT EXISTS shared_tickets_expiry ON shared_tickets(expires_at);`,
	},
	{
		// The replicas' WebDAV lock table (store.DavLocks). held_until marks a lock one
		// request holds; both times are database milliseconds. SQLite keeps x/net's memory table.
		Version: 15,
		Name:    "shared_dav_locks",
		Postgres: `CREATE TABLE IF NOT EXISTS shared_dav_locks (token TEXT PRIMARY KEY, root TEXT NOT NULL, zero_depth BOOLEAN NOT NULL, owner_xml TEXT NOT NULL, expires_at BIGINT NOT NULL, held_until BIGINT NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS shared_dav_locks_root ON shared_dav_locks(root);
CREATE INDEX IF NOT EXISTS shared_dav_locks_expiry ON shared_dav_locks(expires_at);`,
	},
	{
		// Lock rows now hold keyed hashes of names, and owner_xml holds the root and owner
		// sealed (internal/dav requestLocks). Rows from before go; clients lock again.
		Version:  16,
		Name:     "shared_dav_locks_hashed",
		Postgres: `DELETE FROM shared_dav_locks;`,
	},
	{
		// Keyring handoff (docs/KEYRING.md in KyIdentity): the single-use binding a keyring sign-in
		// leaves on its session, and the single-use flag that lets the first browser link skip
		// step-up. Unix seconds; empty or zero means none.
		Version: 17,
		Name:    "session_keyring_binding",
		SQLite: `ALTER TABLE sessions ADD COLUMN keyring_binding TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN keyring_binding_until BIGINT NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN keyring_delivered BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE sessions ADD COLUMN keyring_approve_until BIGINT NOT NULL DEFAULT 0;`,
		Postgres: `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS keyring_binding TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS keyring_binding_until BIGINT NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS keyring_delivered BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS keyring_approve_until BIGINT NOT NULL DEFAULT 0;`,
	},
	{
		// A step-up for one action (a wipe, a device approval) is kept apart from the general
		// step_up_at: step_up_action names the action and bound_step_up_at dates it; spending it
		// empties both. Sessions from before have none.
		Version: 18,
		Name:    "session_step_up_action",
		SQLite: `ALTER TABLE sessions ADD COLUMN step_up_action TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN bound_step_up_at DATETIME;`,
		Postgres: `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS step_up_action TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS bound_step_up_at TIMESTAMPTZ;`,
	},
	{
		// Hosted multi-tenant session ceilings: sliding idle activity, absolute hard expiry,
		// and session_logouts fence so sign-out blocks bound vault-browser devices before
		// session deletion and survives interrupted/cancelled device revocation.
		// Scope SID fences to the logout's org. Existing fences have no recorded
		// org and retain their original unscoped meaning until pruned.
		Version: 19,
		Name:    "session_idle_and_hard_expiry",
		SQLite: `ALTER TABLE sessions ADD COLUMN hard_expires_at DATETIME;
ALTER TABLE sessions ADD COLUMN last_active_at DATETIME;
CREATE TABLE session_logouts (
    token_hash TEXT PRIMARY KEY,
    expires_at DATETIME NOT NULL
);
CREATE INDEX idx_session_logouts_expires ON session_logouts(expires_at);
CREATE TABLE scoped_sso_logouts (
    sid TEXT NOT NULL,
    expires_at DATETIME NOT NULL,
    org_id TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (sid, org_id)
);
INSERT INTO scoped_sso_logouts (sid, expires_at) SELECT sid, expires_at FROM sso_logouts;
DROP TABLE sso_logouts;
ALTER TABLE scoped_sso_logouts RENAME TO sso_logouts;`,
		Postgres: `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS hard_expires_at TIMESTAMPTZ;
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS last_active_at TIMESTAMPTZ;
CREATE TABLE IF NOT EXISTS session_logouts (
    token_hash TEXT PRIMARY KEY,
    expires_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_session_logouts_expires ON session_logouts(expires_at);
ALTER TABLE sso_logouts ADD COLUMN org_id TEXT NOT NULL DEFAULT '';
ALTER TABLE sso_logouts DROP CONSTRAINT sso_logouts_pkey, ADD PRIMARY KEY (sid, org_id);`,
	},
	{
		// Expired SSO logout fences are reconciled and pruned by expiry in bounded batches, and a
		// subject logout finds its accounts by subject.
		Version: 20,
		Name:    "sso_logout_fence_expiry_indexes",
		SQLite: `CREATE INDEX idx_sso_logouts_expires ON sso_logouts(expires_at);
CREATE INDEX idx_sso_subject_logouts_expires ON sso_subject_logouts(expires_at);
CREATE INDEX idx_users_sso_subject ON users(sso_subject);`,
		Postgres: `CREATE INDEX IF NOT EXISTS idx_sso_logouts_expires ON sso_logouts(expires_at);
CREATE INDEX IF NOT EXISTS idx_sso_subject_logouts_expires ON sso_subject_logouts(expires_at);
CREATE INDEX IF NOT EXISTS idx_users_sso_subject ON users(sso_subject);`,
	},
	{
		// identity_tokens is the KyIdentity access and refresh token of an SSO sign-in, sealed
		// under the deployment key (internal/api seenTokens), for the seen-heads relay.
		Version:  21,
		Name:     "session_identity_tokens",
		SQLite:   `ALTER TABLE sessions ADD COLUMN identity_tokens TEXT NOT NULL DEFAULT '';`,
		Postgres: `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS identity_tokens TEXT NOT NULL DEFAULT '';`,
	},
	{
		// The write-ahead claim on a sign-in's token refresh (drive.Store.RefreshLoginTokens):
		// identity_refresh_state is 'in_flight' from before KyIdentity sees the refresh token until
		// the result is stored, identity_refresh_attempt counts claims, and identity_refresh_at
		// dates the last one (Unix milliseconds). A claim never completed means a new sign-in.
		Version: 22,
		Name:    "session_identity_refresh_claim",
		SQLite: `ALTER TABLE sessions ADD COLUMN identity_refresh_state TEXT NOT NULL DEFAULT 'idle';
ALTER TABLE sessions ADD COLUMN identity_refresh_attempt BIGINT NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN identity_refresh_at BIGINT NOT NULL DEFAULT 0;`,
		Postgres: `ALTER TABLE sessions ADD COLUMN IF NOT EXISTS identity_refresh_state TEXT NOT NULL DEFAULT 'idle';
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS identity_refresh_attempt BIGINT NOT NULL DEFAULT 0;
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS identity_refresh_at BIGINT NOT NULL DEFAULT 0;`,
	},
	{
		// Per-address limiter keys are now rotating keyed hashes (api limiterAddr). This purges
		// the windows earlier versions keyed on a raw client address: every per-address bucket
		// and the per-account login windows, keeping the address-free office budgets. A purged
		// window starts again empty, which a limiter tolerates. SQLite keeps windows in memory.
		Version:  23,
		Name:     "purge_address_limiter_keys",
		Postgres: `DELETE FROM shared_windows WHERE split_part(key, ':', 1) IN ('login', 'login-user', 'password-change', 'keyring-start', 'kypost-signed', 'ticket-upload', 'device-token', 'guest', 'guest-upload', 'public-link', 'vault-relay', 'vault-gateway', 'sso-route', 'tls-pin') AND key NOT LIKE '%:office';`,
	},
	{
		// A directory's username can be a mail address, up to 254 characters. SQLite has no limit.
		Version:  24,
		Name:     "longer_usernames",
		Postgres: `ALTER TABLE users ALTER COLUMN username TYPE VARCHAR(254);`,
	},
	{
		// Why and when a hosted browser sign-in ended (store.EndedSession), for as long as its browser
		// may keep the keyring key it had. sso_sid and created_at let a later logout find the row. Named
		// by the session's token hash, which signs nobody in: the session itself is gone.
		Version: 25,
		Name:    "session_ends",
		SQLite: `CREATE TABLE session_ends (
    token_hash TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    sso_sid TEXT NOT NULL DEFAULT '',
    created_at DATETIME NOT NULL,
    reason TEXT NOT NULL,
    ended_at DATETIME NOT NULL
);
CREATE INDEX idx_session_ends_user ON session_ends(user_id);
CREATE INDEX idx_session_ends_sid ON session_ends(sso_sid);
CREATE INDEX idx_session_ends_ended ON session_ends(ended_at);`,
		Postgres: `CREATE TABLE IF NOT EXISTS session_ends (
    token_hash TEXT PRIMARY KEY,
    user_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    sso_sid TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL,
    reason TEXT NOT NULL,
    ended_at TIMESTAMPTZ NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_session_ends_user ON session_ends(user_id);
CREATE INDEX IF NOT EXISTS idx_session_ends_sid ON session_ends(sso_sid);
CREATE INDEX IF NOT EXISTS idx_session_ends_ended ON session_ends(ended_at);`,
	},
}

// endUnboundSSOLogins ends, once in migration 9, the SSO sessions and MFA challenges of
// directory accounts issued before sessions carried a sid: no logout could reach them. Drive
// schema 17 does the same for editor sessions.
const endUnboundSSOLogins = `DELETE FROM sessions WHERE sso_sid = '' AND user_id IN (SELECT id FROM users WHERE sso_provider <> 'local');
DELETE FROM mfa_challenges WHERE user_id IN (SELECT id FROM users WHERE sso_provider <> 'local');`

// errSkipDDL from a Check records the migration without running its DDL.
var errSkipDDL = errors.New("skip migration DDL")

const usernameIndex = `CREATE UNIQUE INDEX IF NOT EXISTS idx_users_username_lower ON users(LOWER(username))`

// caseDuplicateUsernameCount counts accounts whose usernames differ from another only by case.
func caseDuplicateUsernameCount(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (int, error) {
	var count int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE LOWER(username) IN (SELECT LOWER(username) FROM users GROUP BY LOWER(username) HAVING COUNT(*) > 1)`).Scan(&count)
	return count, err
}

// deferIndexWhileCaseDuplicates never stops an upgrade: which account keeps a name is an
// operator decision, so while names clash the index waits (ensureUsernameIndex) and the store
// refuses new case variants; nothing is renamed.
func deferIndexWhileCaseDuplicates(ctx context.Context, tx *sql.Tx) error {
	count, err := caseDuplicateUsernameCount(ctx, tx)
	if err == nil && count > 0 {
		err = errSkipDDL
	}
	return err
}

// ensureUsernameIndex creates the case-insensitive username index once no names clash, and
// otherwise logs the clash count at every start until an operator renames them.
func ensureUsernameIndex(ctx context.Context, db *sql.DB) error {
	count, err := caseDuplicateUsernameCount(ctx, db)
	if err != nil {
		return err
	}
	if count > 0 {
		log.Printf("%d accounts have usernames that differ only by case; new case variants are refused, and the case-insensitive username index is created once all but one of each are renamed (rename-local-admin or the directory)", count)
		return nil
	}
	_, err = db.ExecContext(ctx, usernameIndex)
	return err
}

// Run executes all pending migrations for the specified database driver.
func Run(ctx context.Context, db *sql.DB, driver string) error {
	if err := run(ctx, db, driver, registry); err != nil {
		return err
	}
	return ensureUsernameIndex(ctx, db)
}

func run(ctx context.Context, db *sql.DB, driver string, registry []Migration) error {
	driver = strings.ToLower(driver)
	if driver == "postgresql" {
		driver = "postgres"
	}

	// Create schema_migrations table
	initTableQuery := `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version INTEGER PRIMARY KEY,
    name TEXT NOT NULL,
    applied_at DATETIME NOT NULL
);`
	if driver == "postgres" {
		initTableQuery = `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version INTEGER PRIMARY KEY,
    name VARCHAR(255) NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL
);`
	}

	if _, err := db.ExecContext(ctx, initTableQuery); err != nil {
		return fmt.Errorf("failed to init schema_migrations: %w", err)
	}

	for _, m := range registry {
		if err := apply(ctx, db, driver, m); err != nil {
			return err
		}
	}
	return nil
}

// migrationLock is the Postgres advisory lock key serializing concurrent runners.
const migrationLock = 0x6b7964726976

// apply runs m unless it is recorded. The check and the change share one transaction that
// first excludes other runners, so two processes starting together apply m once.
func apply(ctx context.Context, db *sql.DB, driver string, m Migration) (err error) {
	lock := "DELETE FROM schema_migrations WHERE version < 0" // takes SQLite's write lock
	applied := "SELECT COUNT(1) FROM schema_migrations WHERE version = ?"
	record := "INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)"
	ddl := m.SQLite
	if driver == "postgres" {
		lock = fmt.Sprintf("SELECT pg_advisory_xact_lock(%d)", migrationLock)
		applied = "SELECT COUNT(1) FROM schema_migrations WHERE version = $1"
		record = "INSERT INTO schema_migrations (version, name, applied_at) VALUES ($1, $2, $3)"
		ddl = m.Postgres
	}
	// READ COMMITTED: the check after the lock must see what another runner committed while
	// this one waited, and a serializable snapshot would date from the lock statement.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return fmt.Errorf("failed to begin migration tx for v%d: %w", m.Version, err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, ignoreDone(tx.Rollback()))
		}
	}()
	if _, err = tx.ExecContext(ctx, lock); err != nil {
		return fmt.Errorf("failed to lock migrations for v%d: %w", m.Version, err)
	}
	var exists int
	if err = tx.QueryRowContext(ctx, applied, m.Version).Scan(&exists); err != nil {
		return fmt.Errorf("failed to check migration version %d: %w", m.Version, err)
	}
	if exists > 0 {
		return tx.Commit()
	}
	if m.Check != nil {
		if err = m.Check(ctx, tx); errors.Is(err, errSkipDDL) {
			ddl, err = "", nil
		} else if err != nil {
			return fmt.Errorf("migration v%d (%s) refused: %w", m.Version, m.Name, err)
		}
	}
	if ddl != "" {
		if _, err = tx.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("failed executing migration v%d (%s): %w", m.Version, m.Name, err)
		}
	}
	if _, err = tx.ExecContext(ctx, record, m.Version, m.Name, time.Now().UTC()); err != nil {
		return fmt.Errorf("failed to record migration v%d: %w", m.Version, err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit migration v%d: %w", m.Version, err)
	}
	return nil
}

func ignoreDone(err error) error {
	if errors.Is(err, sql.ErrTxDone) {
		return nil
	}
	return err
}
