package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"

	"github.com/Busnes-app/kydrive-server/internal/store/migrations"
)

// SQLStore implements Store on top of database/sql.
type SQLStore struct {
	db                    *sql.DB
	drive                 *drive.Store
	driver                string
	now                   func() time.Time
	afterEndSessionDelete func()
	afterSSOLogoutFence   func()
	users                 *userStore
	sessions              *sessionStore
	groups                *groupStore
	audit                 *auditStore
	settings              *settingsStore
	locks                 *sql.DB // WithReplicaLock's sessions; multi-tenant PostgreSQL only
	lockMu                sync.Mutex
	lockBusy              map[string]bool // replica lock names this process holds or is trying
}

// newSQLStore creates and initializes a SQLStore, running migrations automatically.

func newSQLStore(ctx context.Context, db *sql.DB, driver string, key []byte, tenancy drive.Tenancy) (*SQLStore, error) {
	driver = strings.ToLower(driver)
	if driver == "postgresql" {
		driver = "postgres"
	}

	if err := migrations.Run(ctx, db, driver); err != nil {
		return nil, fmt.Errorf("migration failure on driver %s: %w", driver, err)
	}

	s := &SQLStore{
		db:     db,
		driver: driver,
		now:    time.Now,
	}

	s.users = &userStore{store: s}
	s.sessions = &sessionStore{store: s}
	s.groups = &groupStore{store: s}
	s.audit = &auditStore{store: s}
	s.settings = &settingsStore{store: s}

	var err error
	if s.drive, err = drive.Open(ctx, db, key, tenancy); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *SQLStore) Drive() *drive.Store     { return s.drive }
func (s *SQLStore) Users() UserStore        { return s.users }
func (s *SQLStore) Sessions() SessionStore  { return s.sessions }
func (s *SQLStore) Groups() GroupStore      { return s.groups }
func (s *SQLStore) Audit() AuditStore       { return s.audit }
func (s *SQLStore) Settings() SettingsStore { return s.settings }

func (s *SQLStore) Driver() string                 { return s.driver }
func (s *SQLStore) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }
func (s *SQLStore) Close() error {
	if s.locks != nil {
		return errors.Join(s.locks.Close(), s.db.Close())
	}
	return s.db.Close()
}

// Checkouts is how many times the request pool has been asked for a connection: each
// transaction and each statement outside one (qmark.Checkouts). PostgreSQL only; 0 on SQLite.
func (s *SQLStore) Checkouts() int64 { return qmark.Checkouts(s.db) }

// SetClock replaces the store's and drive store's clock (nil restores time.Now). For tests.
func (s *SQLStore) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	s.now = now
	if s.drive != nil {
		s.drive.SetClock(now)
	}
}

// SetAfterEndSessionDeleteHook installs a callback invoked in EndSession after the fence and
// session deletion commit and before bound vault-browser revocation runs. For tests.
func (s *SQLStore) SetAfterEndSessionDeleteHook(fn func()) {
	s.afterEndSessionDelete = fn
}

// SetAfterSSOLogoutFenceHook installs a callback invoked in EndSSOSession and EndSSOSubject
// after the durable SSO logout fence commits and before session/device revocation runs. For tests.
func (s *SQLStore) SetAfterSSOLogoutFenceHook(fn func()) {
	s.afterSSOLogoutFence = fn
}

// ResetAfterRestore ends restored access grants and turns scheduled deposits off in one
// transaction. Passwords, MFA secrets,
// directory membership and content remain as backed up; operators reconcile those separately.
func (s *SQLStore) ResetAfterRestore(ctx context.Context) error {
	return qmark.Retry(ctx, func() error {
		if s.drive == nil {
			return errors.New("restore reset requires a SQLite drive")
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := s.resetRestored(ctx, tx); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// ErrFenceSessions is a fence refused because someone else is connected to the database.
var ErrFenceSessions = errors.New("the database has other sessions")

func onlySessions(ctx context.Context, q drive.RowsQueryer, app string) error {
	others, err := drive.OtherSessions(ctx, q, app)
	if err == nil && others != "" {
		err = fmt.Errorf("%w: %s", ErrFenceSessions, others)
	}
	return err
}

// FenceRestored is ResetAfterRestore for a restored multi-tenant database, before a server runs on
// it: with the new report numbers and the record of f in the same transaction, so a fence is done or
// not begun. The same restore is fenced once: again, it changes nothing and returns false, or
// drive.ErrFenceUsed if the database was used since. On PostgreSQL it refuses while anybody but the sessions named
// app is connected. A server that starts meanwhile waits for it.
func (s *SQLStore) FenceRestored(ctx context.Context, f drive.RestoredFence, report, app string) (done bool, err error) {
	if s.drive == nil || !s.drive.Multi() {
		return false, errors.New("this fence is for a multi-tenant database; after a capsule restore run restore-reset")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if s.driver == "postgres" {
		// Before the transaction, whose snapshot then shows what the one before it did: another run, or
		// a server's start.
		if err := lockStart(ctx, conn); err != nil {
			return false, err
		}
		defer conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(?)`, startLock)
	}
	err = qmark.Retry(ctx, func() error {
		done = false
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if s.driver == "postgres" {
			if err := onlySessions(ctx, tx, app); err != nil {
				return err
			}
		}
		last, err := drive.ReadRestoredFence(ctx, tx)
		if err != nil {
			return err
		}
		if last != nil && last.Restore == f.Restore {
			return drive.FenceStands(ctx, tx, *last)
		}
		if err := s.resetRestored(ctx, tx); err != nil {
			return err
		}
		orgs, err := s.drive.AdvanceRestoredReports(ctx, tx)
		if err != nil {
			return err
		}
		if err := drive.RecordRestoredFence(ctx, tx, f, fmt.Sprintf("%s report_numbers=%d", report, orgs)); err != nil {
			return err
		}
		done = true
		return tx.Commit()
	})
	return done && err == nil, err
}

// resetRestored is what every restore resets, whichever way it came. What a device must still hear
// is not forgotten: a multi-tenant server reads later who was deleted since the backup, so it keeps
// more (drive.FenceDevices).
func (s *SQLStore) resetRestored(ctx context.Context, tx *sql.Tx) error {
	if s.drive.Multi() {
		if err := drive.FenceDevices(ctx, tx, time.Now()); err != nil {
			return err
		}
		if _, err := drive.FenceAccounts(ctx, tx, time.Now()); err != nil {
			return err
		}
	} else {
		if err := s.drive.KeepFinalWipes(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_devices`); err != nil {
			return err
		}
	}
	for _, table := range []string{
		"sessions", "session_ends", "mfa_challenges", "drive_app_passwords", "drive_device_codes",
		"drive_service_tokens", "drive_link_users", "drive_links", "drive_editor_saves",
		"drive_editor_documents", "drive_editor_sessions", "drive_upload_segments", "drive_upload_sessions", "drive_upload_receipts",
		"drive_vault_upload_segments", "drive_vault_uploads",
		// Public links are bearer grants too; their blobs become orphans the sweep removes.
		"drive_public_link_segments", "drive_public_links",
		// KyPost's upload tickets.
		"drive_peer_tickets",
	} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			return err
		}
	}
	// A restored org mirror is not fresh, however recent the backup: no customer org is
	// served until a poll succeeds.
	// Both lists are read again from the start, so an erasure or a deletion the backup predates is
	// applied again.
	for _, key := range []string{drive.OrgsFreshUntil, ErasedSince, "orgs_since", config.ReplicaConfigSetting} {
		if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM server_settings WHERE key=?`), key); err != nil {
			return err
		}
	}
	// The replay of both feeds from the start must reach their head before any customer
	// org is served (drive.RestoreReplaySetting).
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`),
		drive.RestoreReplaySetting, strconv.FormatInt(time.Now().Unix(), 10), time.Now().UTC()); err != nil {
		return err
	}
	if s.drive.Multi() {
		if err := drive.ForgetGroups(ctx, tx); err != nil {
			return err
		}
	}
	// Restored storage grants are old: KyIdentity may have replaced them since. Every org asks
	// again; a restored sequence answered stale waits for the operator (drive.AdvanceReportSeq).
	if _, err := tx.ExecContext(ctx, `UPDATE drive_orgs SET grant_ceiling=NULL,grant_expires=0,report_inflight=0,report_due=1`); err != nil {
		return err
	}
	if err := drive.KeepUnplaced(ctx, tx, time.Now()); err != nil {
		return err
	}
	// Devices may hold vault records the snapshot lacks: every vault takes no write until a
	// member replays them (drive.ReplayVault), so a removal made since stays in force; and no
	// file or folder write until its feed is confirmed or restarted (drive.ConfirmVaultFeed).
	reset := time.Now().UnixMilli()
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE drive_vaults SET restored=?,feed_restored=?,feed_read=0`), reset, reset); err != nil {
		return err
	}
	// The backup may hold a release that was open then (drive/vault_releases.go).
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE drive_vault_releases SET ended=?,why='restored' WHERE ended=0`), reset); err != nil {
		return err
	}
	// A restored copy must not deposit over the history of the server still in service: scheduled
	// deposits stay off (a stored 0 overrides KY_BACKUP_DEPOSIT_INTERVAL) until an admin turns them on.
	now := time.Now().UTC()
	if _, err := tx.ExecContext(ctx, `INSERT INTO server_settings(key,value,updated_at) VALUES('backup_interval_sec','0',?) ON CONFLICT(key) DO UPDATE SET value='0', updated_at=excluded.updated_at`, now); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.auditSQL(),
		"system", "system.restore_reset", "store", "sessions, MFA challenges, DAV and agent passwords, desktop devices, service tokens, sharing links, editor sessions and unfinished uploads revoked; scheduled deposits turned off", "", now); err != nil {
		return err
	}
	return nil
}

// rebind converts '?' placeholders to '$1, $2, ...' for Postgres

func (s *SQLStore) rebind(query string) string {
	if s.driver != "postgres" {
		return query
	}

	var b strings.Builder
	b.Grow(len(query) + 16)
	paramIdx := 1

	for i := 0; i < len(query); i++ {
		if query[i] == '?' {
			b.WriteByte('$')
			b.WriteString(strconv.Itoa(paramIdx))
			paramIdx++
		} else {
			b.WriteByte(query[i])
		}
	}
	return b.String()
}

// ---------------------------------------------------------------------
// User Store
// ---------------------------------------------------------------------

type userStore struct {
	store *SQLStore
}

// ErrIdentityRoles: on a multi-tenant server KyIdentity alone makes administrators.
var ErrIdentityRoles = errors.New("on a multi-tenant server KyIdentity decides who is an administrator: assign the role kydrive.admin there")

func (u *userStore) multi() bool { return u.store.drive != nil && u.store.drive.Multi() }

// SetTokenRole writes only a change. Its one UPDATE takes the row disabling and erasing take, and
// finds none once either has happened. The database refuses role admin outside the staff org.
func (u *userStore) SetTokenRole(ctx context.Context, id, subject, role string) error {
	return qmark.Retry(ctx, func() error {
		tx, err := u.store.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		now := time.Now().UTC()
		res, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET role=?,updated_at=? WHERE id=? AND sso_subject=? AND sso_provider IN ('scim','kysignon') AND status='active' AND role<>?`), role, now, id, subject, role)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		if _, err = tx.ExecContext(ctx, u.store.auditSQL(), id, "auth.role_from_identity", id, "now "+role, "", now); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// EndLocalAccounts runs at every start: a multi-tenant server signs people in through KyIdentity
// only, and an older release or a restored database may have left accounts with a password.
func (u *userStore) EndLocalAccounts(ctx context.Context) error {
	if !u.multi() {
		return nil
	}
	return qmark.Retry(ctx, func() error {
		tx, err := u.store.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		now := time.Now().UTC()
		rows, err := tx.QueryContext(ctx, u.store.rebind(`UPDATE users SET status='inactive',updated_at=? WHERE sso_provider='local' AND status<>'inactive' RETURNING id`), now)
		if err != nil {
			return err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			if err := u.store.revokeGrants(ctx, tx, id); err != nil {
				return err
			}
			if err := u.store.drive.RevokeUserCredentials(ctx, tx, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, u.store.auditSQL(), id, "auth.local_account_ended", id, "a multi-tenant server has no local accounts", "", now); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
}

// SetDirectoryRole is an explicit operator grant, never inferred from a directory role.
func (u *userStore) SetDirectoryRole(ctx context.Context, subject, role string) error {
	if u.multi() {
		return ErrIdentityRoles
	}
	return qmark.Retry(ctx, func() error {
		if subject == "" || len(subject) > 512 || strings.TrimSpace(subject) != subject || (role != "admin" && role != "user") {
			return fmt.Errorf("exact directory subject and role admin or user required")
		}
		tx, err := u.store.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var count int
		if err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT COUNT(*) FROM users WHERE sso_subject=? AND sso_provider IN ('scim','kysignon') AND status='active'`), subject).Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("expected exactly one active directory account; found %d", count)
		}
		var id, oldRole string
		if err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT id,role FROM users WHERE sso_subject=? AND sso_provider IN ('scim','kysignon') AND status='active'`), subject).Scan(&id, &oldRole); err != nil {
			return err
		}
		now := time.Now().UTC()
		if _, err = tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET role=?,updated_at=? WHERE id=?`), role, now, id); err != nil {
			return err
		}
		if err = u.store.revokeGrants(ctx, tx, id); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, u.store.auditSQL(), id, "auth.directory_role_changed", id, oldRole+" -> "+role+"; sessions revoked", "operator-cli", now); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// RenameLocalAdmin frees a directory username without linking or elevating identities.
func (u *userStore) RenameLocalAdmin(ctx context.Context, oldName, newName string) error {
	return qmark.Retry(ctx, func() error {
		tx, err := u.store.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var exists bool
		if err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT EXISTS(SELECT 1 FROM users WHERE LOWER(username)=LOWER(?))`), newName).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return ErrAlreadyExists
		}
		var id string
		// While case-only clashes remain, the exact spelling picks the account, never chance.
		if err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT id FROM users WHERE LOWER(username)=LOWER(?) AND sso_provider='local' AND role='admin' ORDER BY username = ? DESC, id LIMIT 1`), oldName, oldName).Scan(&id); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		now := time.Now().UTC()
		if _, err = tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET username=?, updated_at=? WHERE id=? AND sso_provider='local' AND role='admin'`), newName, now, id); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, u.store.auditSQL(), id, "auth.local_admin_renamed", id, "local administrator renamed", "operator-cli", now); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// caseVariantFree is true when account $ID may hold username $NAME: no other account holds it in
// another case, unless $ID already holds it that way. Used inside the write itself, so on SQLite
// (the supported store, one writer) a check and the insert or update cannot interleave.
const caseVariantFree = `NOT (EXISTS(SELECT 1 FROM users v WHERE LOWER(v.username)=LOWER(?) AND v.id<>?) AND NOT EXISTS(SELECT 1 FROM users s WHERE s.id=? AND LOWER(s.username)=LOWER(?)))`

// caseVariantTaken refuses giving account id a username another account holds in a different
// case, unless id already holds it that way. Until existing case-only clashes are renamed the
// unique index is absent (migration 8), so this keeps new ones out; nothing is renamed.

func caseVariantTaken(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, rebind func(string) string, name, id string) error {
	var taken bool
	if err := q.QueryRowContext(ctx, rebind(`SELECT EXISTS(SELECT 1 FROM users WHERE LOWER(username)=LOWER(?) AND id<>?) AND NOT EXISTS(SELECT 1 FROM users WHERE id=? AND LOWER(username)=LOWER(?))`), name, id, id, name).Scan(&taken); err != nil {
		return err
	}
	if taken {
		return ErrAlreadyExists
	}
	return nil
}

// freeUsername is the SET clause that takes the username off a row whose person KyIdentity deleted:
// it can be given to somebody new, or to the same person with a new ID. No directory can give the name
// that replaces it (directoryUsername), so nobody can hold it. The old one becomes the display name if
// there was none.
const freeUsername = `username = 'removed:' || id, display_name = CASE WHEN display_name = '' THEN username ELSE display_name END`

// forgetPerson is freeUsername for somebody who was erased: nothing on the row names them any more.
const forgetPerson = `username = 'removed:' || id, display_name = 'a removed account', email = ''`

func (u *userStore) CreateUser(ctx context.Context, user *User) error {
	return u.insertUser(ctx, u.store.db, user)
}

// bootstrapLock serializes CreateFirstUser across PostgreSQL replicas.
const bootstrapLock = `SELECT pg_advisory_xact_lock(hashtext('kydrive bootstrap admin'))`

func (u *userStore) CreateFirstUser(ctx context.Context, user *User) (created bool, err error) {
	err = qmark.Retry(ctx, func() error {
		created = false
		// READ COMMITTED: the count after the lock must see a replica's commit made while this one waited.
		tx, err := u.store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if u.store.driver == "postgres" {
			if _, err = tx.ExecContext(ctx, bootstrapLock); err != nil {
				return err
			}
		}
		var n int
		if err = tx.QueryRowContext(ctx, "SELECT COUNT(1) FROM users").Scan(&n); err != nil || n > 0 {
			return err
		}
		if err = u.insertUser(ctx, tx, user); err != nil {
			return err
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		created = true // only once committed: the caller keeps the password file only then
		return nil
	})
	return created, err
}

func (u *userStore) insertUser(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, user *User) error {
	now := time.Now().UTC()
	if user.CreatedAt.IsZero() {
		user.CreatedAt = now
	}
	if user.UpdatedAt.IsZero() {
		user.UpdatedAt = now
	}
	if user.RecoveryCodesHash == "" {
		user.RecoveryCodesHash = "[]"
	}

	// A local account belongs to the staff org on a multi-tenant drive (LocalOrg).
	q := u.store.rebind(`
INSERT INTO users (
    id, username, email, display_name, password_hash, role, status,
    sso_provider, sso_subject, totp_secret_enc, totp_enabled,
    recovery_codes_hash, must_change_password,
    created_at, updated_at, last_login_at, org_id
) SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ? WHERE ` + caseVariantFree)

	var lastLogin sql.NullTime
	if user.LastLoginAt != nil {
		lastLogin = sql.NullTime{Time: *user.LastLoginAt, Valid: true}
	}

	res, err := db.ExecContext(ctx, q,
		user.ID, user.Username, user.Email, user.DisplayName, user.PasswordHash,
		user.Role, user.Status, user.SSOProvider, user.SSOSubject,
		user.TOTPSecretEnc, user.TOTPEnabled, user.RecoveryCodesHash,
		user.MustChangePassword,
		user.CreatedAt, user.UpdatedAt, lastLogin, u.store.drive.LocalOrg(),
		user.Username, user.ID, user.ID, user.Username,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "duplicate key") {
			return ErrAlreadyExists
		}
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrAlreadyExists
	}
	return nil
}

// userColumns are the users columns userFields scans, in its order, for table alias a.
func userColumns(a string) string {
	return a + `.id, ` + a + `.username, ` + a + `.email, ` + a + `.display_name, ` + a + `.password_hash, ` +
		a + `.role, ` + a + `.status, ` + a + `.sso_provider, ` + a + `.sso_subject, ` +
		a + `.totp_secret_enc, ` + a + `.totp_enabled, ` + a + `.recovery_codes_hash, ` +
		a + `.must_change_password, ` + a + `.totp_last_counter, ` +
		a + `.created_at, ` + a + `.updated_at, ` + a + `.last_login_at`
}

func userFields(user *User, lastLogin *sql.NullTime) []any {
	return []any{
		&user.ID, &user.Username, &user.Email, &user.DisplayName, &user.PasswordHash,
		&user.Role, &user.Status, &user.SSOProvider, &user.SSOSubject,
		&user.TOTPSecretEnc, &user.TOTPEnabled, &user.RecoveryCodesHash,
		&user.MustChangePassword, &user.TOTPLastCounter,
		&user.CreatedAt, &user.UpdatedAt, lastLogin,
	}
}

func (u *userStore) scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var user User
	var lastLogin sql.NullTime

	err := row.Scan(userFields(&user, &lastLogin)...)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if lastLogin.Valid {
		user.LastLoginAt = &lastLogin.Time
	}
	return &user, nil
}

func (u *userStore) GetUserByID(ctx context.Context, id string) (*User, error) {
	q := u.store.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, totp_secret_enc, totp_enabled,
       recovery_codes_hash, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at
FROM users WHERE id = ?
`)
	return u.scanUser(u.store.db.QueryRowContext(ctx, q, id))
}

func (u *userStore) GetUserByUsername(ctx context.Context, username string) (*User, error) {
	q := u.store.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, totp_secret_enc, totp_enabled,
       recovery_codes_hash, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at
FROM users WHERE LOWER(username) = LOWER(?)
ORDER BY username = ? DESC, id LIMIT 1
`)
	// Until case-only clashes are renamed, the exact spelling picks the account, never chance.
	return u.scanUser(u.store.db.QueryRowContext(ctx, q, username, username))
}

func (u *userStore) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	q := u.store.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, totp_secret_enc, totp_enabled,
       recovery_codes_hash, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at
FROM users WHERE LOWER(email) = LOWER(?)
`)
	return u.scanUser(u.store.db.QueryRowContext(ctx, q, email))
}

func (u *userStore) GetUserBySSO(ctx context.Context, provider, subject string) (*User, error) {
	q := u.store.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, totp_secret_enc, totp_enabled,
       recovery_codes_hash, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at
FROM users WHERE sso_provider = ? AND sso_subject = ?
`)
	return u.scanUser(u.store.db.QueryRowContext(ctx, q, provider, subject))
}

func (u *userStore) UpdateUser(ctx context.Context, user *User) error {
	user.UpdatedAt = time.Now().UTC()
	var lastLogin sql.NullTime
	if user.LastLoginAt != nil {
		lastLogin = sql.NullTime{Time: *user.LastLoginAt, Valid: true}
	}

	q := u.store.rebind(`
UPDATE users SET
    username = ?, email = ?, display_name = ?, password_hash = ?,
    role = ?, status = ?, sso_provider = ?, sso_subject = ?,
    totp_secret_enc = ?, totp_enabled = ?, recovery_codes_hash = ?,
    must_change_password = ?, updated_at = ?,
    last_login_at = ?
WHERE id = ? AND ` + caseVariantFree)

	res, err := u.store.db.ExecContext(ctx, q,
		user.Username, user.Email, user.DisplayName, user.PasswordHash,
		user.Role, user.Status, user.SSOProvider, user.SSOSubject,
		user.TOTPSecretEnc, user.TOTPEnabled, user.RecoveryCodesHash,
		user.MustChangePassword, user.UpdatedAt,
		lastLogin, user.ID,
		user.Username, user.ID, user.ID, user.Username,
	)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		// Refused for its name, or no such account.
		if err := caseVariantTaken(ctx, u.store.db, u.store.rebind, user.Username, user.ID); err != nil {
			return err
		}
		return ErrNotFound
	}
	return nil
}

// directoryUsername allows as much as users.username holds. KyIdentity's usernames can be mail addresses,
// which have up to 254 characters.
var directoryUsername = regexp.MustCompile(`^[A-Za-z0-9._@+\-]{1,254}$`)

func (u *userStore) ApplyDirectoryUser(ctx context.Context, d *DirectoryUser) (applied *User, err error) {
	if d.ID != "" && d.Revision != 0 && !d.KeepStatus && !d.Paused {
		// First and by itself, as an event that is not newer changes nothing else.
		if err := u.store.drive.AccessConfirmed(ctx, d.ID, d.Revision); err != nil {
			return nil, err
		}
	}
	err = qmark.Retry(ctx, func() error {
		var e error
		applied, e = func() (*User, error) {
			// Disabling an existing account changes only its status, so it works whatever its username;
			// an edit that leaves the status alone may keep an older username, not give a new one.
			badName := !directoryUsername.MatchString(d.Username)
			if badName && (d.ID == "" || d.Active && !d.KeepStatus) {
				return nil, ErrInvalidUsername
			}
			status := "inactive"
			switch {
			case d.KeepStatus && d.ID != "":
				status = ""
			case d.Active:
				status = "active"
			case d.Paused:
				status = drive.UserPaused
			}
			now := time.Now().UTC()
			tx, err := u.store.db.BeginTx(ctx, nil)
			if err != nil {
				return nil, err
			}
			defer tx.Rollback()
			revision := d.Revision
			if d.ID == "" && d.Provider == "kysignon" {
				switch told, ended, err := u.store.drive.Removal(ctx, tx, d.Subject); {
				case err != nil:
					return nil, err
				case told == 0:
				case told > d.Revision && d.Revision != 0:
					return nil, ErrOlder
				case told == d.Revision, d.Revision == 0 && d.SignedIn.Unix() <= ended.Unix(): // a sign-in's time has whole seconds
					return nil, ErrStale
				case d.Revision == 0:
					// Access is back since: neither that end sent again nor an older one is for this account.
					revision = told + 1
				}
			}
			if d.Active && d.Subject != "" && u.store.drive != nil && u.store.drive.Multi() {
				if erased, err := u.erased(ctx, tx, d.Subject); err != nil {
					return nil, err
				} else if erased {
					return nil, ErrErased
				}
			}
			id := d.ID
			ending := false // d ends an access there was
			if id == "" {
				if d.Provider != "scim" && d.Provider != "kysignon" {
					return nil, fmt.Errorf("unknown directory provider %q", d.Provider)
				}
				id = "usr_" + crypto.RandomHex(12)
				if err = caseVariantTaken(ctx, tx, u.store.rebind, d.Username, id); err != nil {
					return nil, err
				}
				cols, vals, args := "", "", []any{id, d.Username, d.Email, d.DisplayName, status, d.Provider, d.Subject, revision, now, now}
				if d.OrgID != "" {
					cols, vals, args = ", org_id", ", ?", append(args, d.OrgID)
				}
				_, err = tx.ExecContext(ctx, u.store.rebind(`INSERT INTO users (id, username, email, display_name, role, status, sso_provider, sso_subject, recovery_codes_hash, directory_rev, created_at, updated_at`+cols+`) VALUES (?, ?, ?, ?, 'user', ?, ?, ?, '[]', ?, ?, ?`+vals+`)`), args...)
				if err == nil && d.Subject != "" {
					err = u.store.drive.ForgetRemoval(ctx, tx, d.Subject)
				}
			} else {
				set, args := "username = ?, email = ?, display_name = ?, status = ?", []any{d.Username, d.Email, d.DisplayName, status}
				switch status {
				case "active", "":
					if err = caseVariantTaken(ctx, tx, u.store.rebind, d.Username, id); err != nil {
						return nil, err
					}
					if status == "" {
						if badName {
							var same bool
							if err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT EXISTS(SELECT 1 FROM users WHERE id = ? AND username = ?)`), id, d.Username).Scan(&same); err != nil {
								return nil, err
							}
							if !same {
								return nil, ErrInvalidUsername
							}
						}
						set, args = "username = ?, email = ?, display_name = ?", args[:3]
					}
				case drive.UserPaused:
					set, args = "status = CASE WHEN status = 'inactive' THEN status ELSE ? END", []any{status}
				default:
					set, args = "status = ?", []any{status}
					if d.Deleted {
						set += ", " + freeUsername
					}
				}
				set, args = set+", updated_at = ?", append(args, now)
				if d.Revision != 0 {
					set, args = set+", directory_rev = ?", append(args, d.Revision)
				}
				q := "UPDATE users SET " + set + " WHERE id = ? AND sso_provider IN ('scim', 'kysignon')"
				args = append(args, id)
				if d.Revision != 0 {
					q, args = q+" AND directory_rev "+newerThan(d.Active)+" ?", append(args, d.Revision)
				}
				if d.Revision != 0 {
					if err = u.settlePause(ctx, tx, d); err != nil {
						return nil, err
					}
				}
				if status == "inactive" {
					old := drive.ForbiddenWipes
					if d.KeepFiles {
						old = drive.AllWipes
					}
					if err = u.store.drive.DropOldWipes(ctx, tx, id, old); err != nil {
						return nil, err
					}
				}
				if status == "inactive" {
					// After a restore the end that the backup knows of is not this one.
					if ending, err = u.store.drive.Unread(ctx, tx, id); err == nil && !ending {
						err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT EXISTS(SELECT 1 FROM users WHERE id = ? AND status <> 'inactive')`), id).Scan(&ending)
					}
					if err != nil {
						return nil, err
					}
				}
				var res sql.Result
				if res, err = tx.ExecContext(ctx, u.store.rebind(q), args...); err == nil {
					err = u.directoryRowMissing(ctx, tx, res, id, d.Revision)
				}
			}
			if err != nil {
				if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "duplicate key") {
					return nil, ErrAlreadyExists
				}
				return nil, err
			}
			// Disabling ends every credential, not just sessions: re-enabling must not revive a WebDAV
			// password, agent or service token or linked computer minted before (by an intruder, say).
			// A pause is not the person's: what it refuses works again when it is lifted. KyIdentity sends
			// one only to those with an access of their own, so after a restore it has sent them; not
			// those whom the backup has as disabled, whom a pause leaves so.
			read := status == "active" || status == "inactive"
			if status == drive.UserPaused {
				if err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT EXISTS(SELECT 1 FROM users WHERE id = ? AND status = ?)`), id, status).Scan(&read); err != nil {
					return nil, err
				}
			}
			if read {
				if err := u.store.drive.AccessRead(ctx, tx, id); err != nil {
					return nil, err
				}
			}
			if status == "inactive" {
				if err := u.store.revokeGrants(ctx, tx, id); err != nil {
					return nil, err
				}
				if d.KeepFiles {
					err = u.store.drive.RequireSignInAgain(ctx, tx, id)
				} else {
					err = u.store.drive.EndUserAccess(ctx, tx, id, ending)
				}
				if err != nil {
					return nil, err
				}
			}
			if err := tx.Commit(); err != nil {
				return nil, err
			}
			return &User{ID: id}, nil
		}()
		return e
	})
	if err != nil {
		return nil, err
	}
	// Read after the retry: a failed read must not rerun the committed write.
	return u.GetUserByID(ctx, applied.ID)
}

// settlePause refuses an update that would lift a pause of PauseDirectoryUser too soon. Any other
// newer one replaces that pause, so its revision orders what follows.
func (u *userStore) settlePause(ctx context.Context, tx *sql.Tx, d *DirectoryUser) error {
	var newer bool
	if err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT EXISTS(SELECT 1 FROM users WHERE id = ? AND status = ? AND directory_rev `+newerThan(d.Active)+` ?)`), d.ID, drive.UserPaused, d.Revision).Scan(&newer); err != nil || !newer {
		return err
	}
	if d.Active {
		settling, err := u.store.noted(ctx, tx, pauseNote(d.ID))
		if err == nil && settling {
			err = ErrPauseSettling
		}
		return err
	}
	_, err := tx.ExecContext(ctx, u.store.rebind(`DELETE FROM sso_logout_tokens WHERE jti = ?`), pauseNote(d.ID))
	return err
}

func (u *userStore) DirectoryRevision(ctx context.Context, id string) (revision int64, err error) {
	err = u.store.db.QueryRowContext(ctx, u.store.rebind(`SELECT directory_rev FROM users WHERE id = ?`), id).Scan(&revision)
	return revision, err
}

// pauseNote is the sso_logout_tokens entry of an account PauseDirectoryUser paused.
func pauseNote(id string) string { return "pause:" + id }

func (u *userStore) PauseDirectoryUser(ctx context.Context, id string, revision int64) (paused bool, err error) {
	err = u.store.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET status = ?, updated_at = ? WHERE id = ? AND status = 'active' AND directory_rev = ?`), drive.UserPaused, time.Now().UTC(), id, revision)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if paused = n == 1; err != nil || !paused {
			return err
		}
		return u.store.note(ctx, tx, LogoutToken{JTI: pauseNote(id), Expires: u.store.now().Add(PauseSettles)})
	})
	return paused && err == nil, err
}

// note records n until it expires.
func (s *SQLStore) note(ctx context.Context, tx *sql.Tx, n LogoutToken) error {
	_, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO sso_logout_tokens (jti, expires_at) VALUES (?, ?) ON CONFLICT (jti) DO UPDATE SET expires_at = excluded.expires_at`), n.JTI, n.Expires.UTC())
	return err
}

// noted reports whether note n was made and has not expired.
func (s *SQLStore) noted(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, n string) (found bool, err error) {
	err = q.QueryRowContext(ctx, s.rebind(`SELECT EXISTS(SELECT 1 FROM sso_logout_tokens WHERE jti = ? AND expires_at > ?)`), n, s.now().UTC()).Scan(&found)
	return found, err
}

func (s *sessionStore) NoteLogout(ctx context.Context, subject, notice string, until time.Time) error {
	return s.store.inTx(ctx, func(tx *sql.Tx) error {
		return s.store.note(ctx, tx, LogoutToken{JTI: stopNote(subject, notice), Expires: until})
	})
}

func (s *sessionStore) LogoutNoted(ctx context.Context, subject, notice string) (found bool, err error) {
	err = qmark.Retry(ctx, func() error {
		found, err = s.store.noted(ctx, s.store.db, stopNote(subject, notice))
		return err
	})
	return found, err
}

// stopNote is the sso_logout_tokens entry of a stopped org's logout that was carried out.
func stopNote(subject, notice string) string { return "stop:" + subject + ":" + notice }

func (u *userStore) DeleteDirectoryUser(ctx context.Context, id string, revision int64, signed time.Time) error {
	return qmark.Retry(ctx, func() error {
		tx, err := u.store.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// Its row is gone afterwards, and with it the revision that a late update is compared with.
		var subject string
		if err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT COALESCE(sso_subject, '') FROM users WHERE id = ?`), id).Scan(&subject); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err := u.store.drive.DropOldWipes(ctx, tx, id, drive.ForbiddenWipes); err != nil {
			return err
		}
		q, args := `DELETE FROM users WHERE id = ? AND sso_provider IN ('scim', 'kysignon')`, []any{id}
		if revision != 0 {
			q, args = q+" AND directory_rev "+newerThan(false)+" ?", append(args, revision)
		}
		res, err := tx.ExecContext(ctx, u.store.rebind(q), args...)
		if err != nil {
			return err
		}
		if err := u.directoryRowMissing(ctx, tx, res, id, revision); err != nil {
			return err
		}
		if err := u.store.drive.EndDeletedUser(ctx, tx, id); err != nil {
			return err
		}
		if subject != "" && revision != 0 {
			if _, err := u.store.drive.KeepRemoval(ctx, tx, subject, revision, signed); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
}

func (u *userStore) RemoveBeforeCreate(ctx context.Context, subject string, revision int64, signed time.Time) error {
	return qmark.Retry(ctx, func() error {
		tx, err := u.store.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var exists bool
		if err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT EXISTS(SELECT 1 FROM users WHERE sso_subject = ? AND sso_provider IN ('scim', 'kysignon'))`), subject).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return ErrAlreadyExists
		}
		if kept, err := u.store.drive.KeepRemoval(ctx, tx, subject, revision, signed); err != nil {
			return err
		} else if !kept {
			return ErrOlder
		}
		return tx.Commit()
	})
}

// heldErasureKey is the server_settings key that holds an account closed while a bulk
// restore's fence holds back its erasure.
func heldErasureKey(subject string) string { return "held_erasure:" + subject }

// erased reports whether an erasure of subject was read before. One a bulk restore's fence holds
// back counts too (EraseDirectoryUser).
func (u *userStore) erased(ctx context.Context, tx *sql.Tx, subject string) (known bool, err error) {
	err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT EXISTS(SELECT 1 FROM drive_erasures WHERE subject = ?) OR EXISTS(SELECT 1 FROM server_settings WHERE key = ?)`), subject, heldErasureKey(subject)).Scan(&known)
	return known, err
}

func (u *userStore) EraseDirectoryUser(ctx context.Context, subject, org string, revision int64) error {
	return qmark.Retry(ctx, func() error {
		tx, err := u.store.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// A bulk restore's fence: the account is still closed now, but the erasure is left
		// with KyIdentity, for the restored cell to apply (drive/restorefence.go).
		fenced, err := drive.RecordErasureFenced(ctx, tx, u.store.driver == "postgres", time.Now())
		if err != nil {
			return err
		}
		var id, have string
		err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT id, org_id FROM users WHERE sso_subject = ? AND sso_provider = 'kysignon'`), subject).Scan(&id, &have)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return err
		case have != org:
			return ErrOtherOrg
		default:
			if err := u.store.drive.DropOldWipes(ctx, tx, id, drive.ComputerWipes); err != nil {
				return err
			}
			if err := u.store.drive.AccessRead(ctx, tx, id); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET status = 'inactive', `+forgetPerson+`, updated_at = ? WHERE id = ? AND org_id = ?`), time.Now().UTC(), id, org); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE drive_personal_workspaces SET owner_name = '' WHERE owner = ?`), id); err != nil {
				return err
			}
			// Only the account's own recovery key opens this copy; nobody has it any more.
			if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE drive_vault_recovery SET recovery_copy = NULL, keyring_envelope = '' WHERE user_id = ? AND org_id = ?`), id, org); err != nil {
				return err
			}
			// The purge that removes these rows may have to wait; a device needs its row, not its name.
			if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE drive_devices SET name = '' WHERE user_id = ? AND org_id = ?`), id, org); err != nil {
				return err
			}
			if err := u.store.revokeGrants(ctx, tx, id); err != nil {
				return err
			}
			known, err := u.erased(ctx, tx, subject)
			if err != nil {
				return err
			}
			if err := u.store.drive.EraseUserAccess(ctx, tx, id, !known); err != nil {
				return err
			}
		}
		if fenced {
			// Held closed until the erasure is recorded: an active directory update cannot reopen
			// it meanwhile (ApplyDirectoryUser), though nothing counts it as an erasure.
			if _, err := tx.ExecContext(ctx, u.store.rebind(`INSERT INTO server_settings(key, value, updated_at) VALUES(?, ?, ?) ON CONFLICT(key) DO NOTHING`), heldErasureKey(subject), org, time.Now().UTC()); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, u.store.rebind(`INSERT INTO drive_erasures(subject, org_id, revision) VALUES(?, ?, ?) ON CONFLICT(subject) DO NOTHING`), subject, org, revision); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, u.store.rebind(`DELETE FROM server_settings WHERE key = ?`), heldErasureKey(subject)); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, u.store.rebind(`DELETE FROM drive_suite_subjects WHERE subject=? AND org_id=?`), subject, org); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil || !fenced {
			return err
		}
		return drive.ErrRestoreFenced
	})
}

func (u *userStore) RevokeDirectoryCredentials(ctx context.Context, subject string, at time.Time, event string) error {
	const provider = "kysignon"
	done := "reset:" + event
	if known, err := u.store.noted(ctx, u.store.db, done); err != nil || known {
		return err
	}
	// The ID token's iat has whole-second precision, so the cutoff rounds up, as a back-channel logout's
	// does. A callback holding an older one must not sign in after this, one of a first login included.
	cutoff := at.Add(time.Second)
	if err := u.store.fenceSSOSubject(ctx, provider, subject, cutoff, u.store.now().Add(SSOLogoutFence)); err != nil {
		return err
	}
	return u.store.inTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, u.store.rebind(`SELECT id FROM users WHERE sso_subject = ? AND sso_provider IN ('scim', 'kysignon')`), subject)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				break
			}
			ids = append(ids, id)
		}
		if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, id := range ids {
			for _, table := range []string{"sessions", "session_ends"} {
				if _, err := tx.ExecContext(ctx, u.store.rebind(`DELETE FROM `+table+` WHERE user_id = ? AND created_at < ?`), id, cutoff.UTC()); err != nil {
					return err
				}
			}
		}
		if err := u.store.drive.RevokeSSOSubjectGrants(ctx, tx, provider, subject, cutoff); err != nil {
			return err
		}
		if _, err := u.store.drive.RevokeLinkedDevices(ctx, tx, provider, subject, "", cutoff, drive.LinksExpired); err != nil {
			return err
		}
		for _, id := range ids {
			if gone, err := drive.InDeletedOrg(ctx, tx, id); err != nil {
				return err
			} else if gone {
				continue
			}
			if _, err := tx.ExecContext(ctx, u.store.auditSQL(), id, "sso.mfa_reset", "user", "directory MFA reset; sessions, device links and service tokens ended", "", time.Now().UTC()); err != nil {
				return err
			}
		}
		return u.store.note(ctx, tx, LogoutToken{JTI: done, Expires: u.store.now().Add(resetRepeats)})
	})
}

// resetRepeats is how long a two-step reset that was carried out is known by its event's ID. KyIdentity
// signs each delivery anew, so only the ID tells a repeat after a lost answer from another reset.
const resetRepeats = 30 * 24 * time.Hour

// newerThan compares an event's revision to the account's last one. An equal revision is a
// redelivery, so a tie goes to the restrictive event: disabling or deleting applies, enabling does not.

func newerThan(enables bool) string {
	if enables {
		return "<"
	}
	return "<="
}

// directoryRowMissing explains a directory write that touched no row: stale or absent.

func (u *userStore) directoryRowMissing(ctx context.Context, tx *sql.Tx, res sql.Result, id string, revision int64) error {
	n, err := res.RowsAffected()
	if err != nil || n == 1 {
		return err
	}
	var applied int64
	err = tx.QueryRowContext(ctx, u.store.rebind(`SELECT directory_rev FROM users WHERE id = ? AND sso_provider IN ('scim', 'kysignon')`), id).Scan(&applied)
	switch {
	case errors.Is(err, sql.ErrNoRows), err == nil && revision == 0:
		return ErrNotFound
	case err != nil:
		return err
	case applied > revision:
		return ErrOlder
	}
	return ErrStale
}

func (u *userStore) OpenInNewTab(ctx context.Context, userID string) (bool, error) {
	var v bool
	err := u.store.db.QueryRowContext(ctx, u.store.rebind("SELECT open_in_new_tab FROM users WHERE id = ?"), userID).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	return v, err
}

func (u *userStore) SetOpenInNewTab(ctx context.Context, userID string, v bool) error {
	res, err := u.store.db.ExecContext(ctx, u.store.rebind("UPDATE users SET open_in_new_tab = ? WHERE id = ?"), v, userID)
	if err != nil {
		return err
	}
	if rows, err := res.RowsAffected(); err != nil {
		return err
	} else if rows != 1 {
		return ErrNotFound
	}
	return nil
}

func (u *userStore) DeleteUser(ctx context.Context, id string) error {
	return u.store.inTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, u.store.rebind("DELETE FROM users WHERE id = ?"), id)
		if err != nil {
			return err
		}
		if rows, err := res.RowsAffected(); err != nil || rows == 0 {
			return cmp.Or(err, ErrNotFound) // a store error is returned as itself
		}
		return nil
	})
}

func (u *userStore) ListUsers(ctx context.Context, offset, limit int, search string) ([]*User, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	var countQuery, listQuery string
	var countArgs, listArgs []any

	if strings.TrimSpace(search) != "" {
		like := "%" + strings.ToLower(strings.TrimSpace(search)) + "%"
		countQuery = "SELECT COUNT(1) FROM users WHERE LOWER(username) LIKE ? OR LOWER(display_name) LIKE ? OR LOWER(email) LIKE ?"
		countArgs = []any{like, like, like}

		listQuery = `
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, totp_secret_enc, totp_enabled,
       recovery_codes_hash, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at
FROM users
WHERE LOWER(username) LIKE ? OR LOWER(display_name) LIKE ? OR LOWER(email) LIKE ?
ORDER BY created_at DESC LIMIT ? OFFSET ?`
		listArgs = []any{like, like, like, limit, offset}
	} else {
		countQuery = "SELECT COUNT(1) FROM users"
		listQuery = `
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, totp_secret_enc, totp_enabled,
       recovery_codes_hash, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at
FROM users
ORDER BY created_at DESC LIMIT ? OFFSET ?`
		listArgs = []any{limit, offset}
	}

	var total int
	err := u.store.db.QueryRowContext(ctx, u.store.rebind(countQuery), countArgs...).Scan(&total)
	if err != nil {
		return nil, 0, err
	}

	rows, err := u.store.db.QueryContext(ctx, u.store.rebind(listQuery), listArgs...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var users []*User
	for rows.Next() {
		user, err := u.scanUser(rows)
		if err != nil {
			return nil, 0, err
		}
		users = append(users, user)
	}

	return users, total, rows.Err()
}

func (u *userStore) ListDirectoryUsers(ctx context.Context, offset, limit int) ([]*User, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	var total int
	if err := u.store.db.QueryRowContext(ctx, "SELECT COUNT(1) FROM users WHERE sso_provider = 'scim'").Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := u.store.db.QueryContext(ctx, u.store.rebind(`
SELECT id, username, email, display_name, password_hash, role, status,
       sso_provider, sso_subject, totp_secret_enc, totp_enabled,
       recovery_codes_hash, must_change_password,
       totp_last_counter, created_at, updated_at, last_login_at
FROM users WHERE sso_provider = 'scim'
ORDER BY created_at, id LIMIT ? OFFSET ?`), limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var users []*User
	for rows.Next() {
		user, err := u.scanUser(rows)
		if err != nil {
			return nil, 0, err
		}
		users = append(users, user)
	}
	return users, total, rows.Err()
}

func (u *userStore) CountUsers(ctx context.Context) (int, error) {
	var count int
	err := u.store.db.QueryRowContext(ctx, "SELECT COUNT(1) FROM users").Scan(&count)
	return count, err
}

// ---------------------------------------------------------------------
// Session Store
// ---------------------------------------------------------------------

type sessionStore struct {
	store *SQLStore
}

// withPassword serializes credential-derived grants with password replacement.
// Updating the same user row takes a write lock on both supported databases.
func (s *SQLStore) withPassword(ctx context.Context, userID, expectedHash string, apply func(*sql.Tx) error) error {
	return qmark.Retry(ctx, func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		result, err := tx.ExecContext(ctx, s.rebind("UPDATE users SET id = id WHERE id = ? AND password_hash = ? AND status = 'active'"), userID, expectedHash)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrNotFound
		}
		if err := apply(tx); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func (s *SQLStore) inTx(ctx context.Context, apply func(*sql.Tx) error) error {
	return qmark.Retry(ctx, func() error {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := apply(tx); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// revokeGrants ends every credential-derived grant of an account: sessions and MFA challenges.

func (s *SQLStore) revokeGrants(ctx context.Context, tx *sql.Tx, userID string) error {
	for _, table := range []string{"sessions", "session_ends", "mfa_challenges"} {
		if _, err := tx.ExecContext(ctx, s.rebind("DELETE FROM "+table+" WHERE user_id = ?"), userID); err != nil {
			return err
		}
	}
	return nil
}

func (s *sessionStore) CreateSession(ctx context.Context, sess *Session, expectedPasswordHash string, mfaEnabled bool) error {
	err := s.store.withPassword(ctx, sess.UserID, expectedPasswordHash, func(tx *sql.Tx) error {
		// withPassword holds the user row, so an MFA change either lands before this read or waits.
		var enabled bool
		if err := tx.QueryRowContext(ctx, s.store.rebind(`SELECT totp_enabled FROM users WHERE id = ?`), sess.UserID).Scan(&enabled); err != nil {
			return err
		}
		if enabled != mfaEnabled {
			return ErrNotFound
		}
		var stepUp, hardExp, lastActive any
		if !sess.StepUpAt.IsZero() {
			stepUp = sess.StepUpAt.UTC()
		}
		if !sess.HardExpiresAt.IsZero() {
			hardExp = sess.HardExpiresAt.UTC()
		}
		if !sess.LastActiveAt.IsZero() {
			lastActive = sess.LastActiveAt.UTC()
		}
		_, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO sessions (token_hash, user_id, user_agent, ip_address, created_at, expires_at, sso_sid, step_up_at, export_only, hard_expires_at, last_active_at) VALUES (?, ?, '', '', ?, ?, ?, ?, ?, ?, ?)`), sess.TokenHash, sess.UserID, sess.CreatedAt.UTC(), sess.ExpiresAt, sess.SSOSID, stepUp, sess.ExportOnly, hardExp, lastActive)
		return err
	})
	if err != nil {
		return err
	}
	// Check the fences only after the session committed: EndSSOSession and EndSSOSubject
	// commit their fence before deleting, so under read committed one of the two always
	// sees the other.
	var live bool
	if err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT EXISTS (
		SELECT 1 FROM sessions WHERE token_hash = ? AND NOT `+drive.SessionFencedSQL+`
	)`), sess.TokenHash).Scan(&live); err != nil || !live {
		_ = s.DeleteSession(ctx, sess.TokenHash)
		if err != nil {
			return err
		}
		return ErrSSOSessionEnded
	}
	return nil
}

// The reasons EndedSession gives.
const (
	EndExpired  = "expired"  // the sign-in ran out by time
	EndRestored = "restored" // KyIdentity ended it because it was restored from a backup (LogoutToken.Restored)
)

// KeptKeyTTL is how long after its sign-in ended a browser may keep its keyring key to open its own
// copy once more, and so how long EndedSession answers. It is counted from the end and never renewed.
const KeptKeyTTL = 7 * 24 * time.Hour

// SSOLogoutFence outlives the 5-minute login callback window, so a logout or MFA reset that
// lands while the browser is still finishing a login also ends it.
const SSOLogoutFence = 10 * time.Minute

// ssoSubjectUser joins a subject fence f to the accounts u its subject signs in as. Like
// DirectorySubject, a KySignOn subject also names the SCIM account with that subject.
const ssoSubjectUser = `u.sso_subject = f.subject AND (u.sso_provider = f.provider OR (f.provider = 'kysignon' AND u.sso_provider = 'scim'))`

// A logout only inserts its fence and ends its own sessions, codes and devices. Expired fences
// are reconciled and removed together by drive.PruneDevices.
func (s *sessionStore) EndSSOSession(ctx context.Context, sid, org string, fenceUntil time.Time, token LogoutToken) (int, error) {
	if err := s.store.fenceSSOSession(ctx, sid, org, fenceUntil); err != nil {
		return 0, err
	}
	if hook := s.store.afterSSOLogoutFence; hook != nil {
		hook()
	}
	if org == "" {
		return 0, s.deleteSessions(ctx, token, func(tx *sql.Tx) error {
			return s.store.drive.RevokeSSOSIDGrants(ctx, tx, sid, "")
		}, `sso_sid = ?`, sid)
	}
	var other int
	if err := qmark.Retry(ctx, func() error {
		return s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT COUNT(*) FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.sso_sid = ? AND u.org_id <> ?`), sid, org).Scan(&other)
	}); err != nil {
		return 0, err
	}
	return other, s.deleteSessions(ctx, token, func(tx *sql.Tx) error {
		return s.store.drive.RevokeSSOSIDGrants(ctx, tx, sid, org)
	}, `sso_sid = ? AND user_id IN (SELECT id FROM users WHERE org_id = ?)`, sid, org)
}

func (s *sessionStore) EndExportSignIns(ctx context.Context, sid, subject, org string, cutoff, fenceUntil time.Time) (ended int64, err error) {
	if sid == "" {
		err = s.store.fenceSSOSubject(ctx, drive.ExportFence("", org), subject, cutoff, fenceUntil)
	} else {
		err = s.store.fenceSSOSession(ctx, drive.ExportFence(sid, org), org, fenceUntil)
	}
	if err != nil {
		return 0, err
	}
	if hook := s.store.afterSSOLogoutFence; hook != nil {
		hook()
	}
	err = s.store.inTx(ctx, func(tx *sql.Tx) error {
		if sid == "" {
			ended, err = drive.EndExportSubject(ctx, tx, subject, org, cutoff)
		} else {
			ended, err = drive.EndExportSID(ctx, tx, sid, org)
		}
		return err
	})
	return ended, err
}

// spendLogoutToken records token's jti until it expires, or answers ErrLogoutTokenSpent.
func (s *sessionStore) spendLogoutToken(ctx context.Context, tx *sql.Tx, token LogoutToken) error {
	if token.JTI == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM sso_logout_tokens WHERE expires_at <= ?`), s.store.now().UTC()); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO sso_logout_tokens (jti, expires_at) VALUES (?, ?) ON CONFLICT (jti) DO NOTHING`), token.JTI, token.Expires.UTC())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return ErrLogoutTokenSpent
	}
	return nil
}

// fenceSSOSession commits a fence refusing the sign-in sid in org until fenceUntil.
func (s *SQLStore) fenceSSOSession(ctx context.Context, sid, org string, fenceUntil time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO sso_logouts (sid, org_id, expires_at) VALUES (?, ?, ?)
ON CONFLICT (sid, org_id) DO UPDATE SET expires_at = excluded.expires_at`), sid, org, fenceUntil.UTC())
		return err
	})
}

// fenceSSOSubject commits a fence refusing the subject's logins issued before cutoff until
// fenceUntil. Callers commit it before deleting sessions; see CreateSession.

func (s *SQLStore) fenceSSOSubject(ctx context.Context, provider, subject string, cutoff, fenceUntil time.Time) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		// Keyed by subject, not user, so it also fences a first login that is still provisioning.
		_, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO sso_subject_logouts (provider, subject, cutoff, expires_at) VALUES (?, ?, ?, ?)
ON CONFLICT (provider, subject) DO UPDATE SET cutoff = excluded.cutoff, expires_at = excluded.expires_at WHERE sso_subject_logouts.cutoff < excluded.cutoff`), provider, subject, cutoff.UTC(), fenceUntil.UTC())
		return err
	})
}

func (s *sessionStore) EndSSOSubject(ctx context.Context, provider, subject string, cutoff, fenceUntil time.Time, token LogoutToken) error {
	if err := s.store.fenceSSOSubject(ctx, provider, subject, cutoff, fenceUntil); err != nil {
		return err
	}
	if hook := s.store.afterSSOLogoutFence; hook != nil {
		hook()
	}
	subjectUsers := `SELECT u.id FROM users u, sso_subject_logouts f WHERE f.provider = ? AND f.subject = ? AND ` + ssoSubjectUser
	return s.deleteSessions(ctx, token, func(tx *sql.Tx) error {
		return s.store.drive.RevokeSSOSubjectGrants(ctx, tx, provider, subject, cutoff)
	}, `created_at < ? AND user_id IN (`+subjectUsers+`)`, cutoff.UTC(), provider, subject)
}

func (s *sessionStore) EndLinkedDevices(ctx context.Context, provider, subject, org string, cutoff time.Time, end drive.LinksEnd, token LogoutToken) (other int, err error) {
	err = s.store.inTx(ctx, func(tx *sql.Tx) error {
		if err := s.spendLogoutToken(ctx, tx, token); err != nil {
			return err
		}
		var err error
		if other, err = s.store.drive.RevokeLinkedDevices(ctx, tx, provider, subject, org, cutoff, end); err != nil || token.Restored {
			return err
		}
		_, err = tx.ExecContext(ctx, s.store.rebind(`DELETE FROM session_ends WHERE created_at < ? AND user_id IN (SELECT id FROM users WHERE sso_subject = ? AND sso_provider IN ('scim', 'kysignon') AND (? = '' OR org_id = ?))`), cutoff.UTC(), subject, org, org)
		return err
	})
	return other, err
}

// deleteSessions spends token, deletes the sessions matching where, and what is kept of those that
// ended before (session_ends has the same columns), and runs extra in one transaction. With
// token.Restored it notes why they end instead, and what is kept stays.
func (s *sessionStore) deleteSessions(ctx context.Context, token LogoutToken, extra func(*sql.Tx) error, where string, args ...any) error {
	return s.store.inTx(ctx, func(tx *sql.Tx) error {
		if err := s.spendLogoutToken(ctx, tx, token); err != nil {
			return err
		}
		tables := []string{"sessions", "session_ends"} // in this order, see noteEnds
		if token.Restored {
			tables = tables[:1]
			if err := s.noteEnds(ctx, tx, EndRestored, s.store.now(), where, args...); err != nil {
				return err
			}
		}
		for _, table := range tables {
			if _, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM `+table+` WHERE `+where), args...); err != nil {
				return err
			}
		}
		if extra != nil {
			return extra(tx)
		}
		return nil
	})
}

func (u *userStore) CompletePasswordChange(ctx context.Context, userID, oldHash, newHash, ip string) error {
	return u.store.withPassword(ctx, userID, oldHash, func(tx *sql.Tx) error {
		now := time.Now().UTC()
		details := "changed by its owner; sessions, device links and service tokens ended"
		var forced bool
		if err := tx.QueryRowContext(ctx, u.store.rebind(`SELECT must_change_password FROM users WHERE id = ?`), userID).Scan(&forced); err != nil {
			return err
		}
		if forced {
			details = "forced replacement; sessions, device links and service tokens ended"
		}
		result, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET password_hash = ?, must_change_password = ?, updated_at = ? WHERE id = ? AND sso_provider = 'local'`), newHash, false, now, userID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrNotFound
		}
		return u.revokePasswordGrants(ctx, tx, userID, details, now)
	})
}

// ResetAdminPassword is the operator recovery path, including disabled local accounts.
func (u *userStore) ResetAdminPassword(ctx context.Context, userID, newHash string) error {
	if u.multi() {
		return ErrIdentityRoles
	}
	return qmark.Retry(ctx, func() error {
		tx, err := u.store.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		now := time.Now().UTC()
		result, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET password_hash = ?, must_change_password = ?, status = 'active', role = 'admin', updated_at = ? WHERE id = ? AND sso_provider = 'local'`), newHash, true, now, userID)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrNotFound
		}
		if err := u.revokePasswordGrants(ctx, tx, userID, "operator reset; sessions, device links and service tokens ended", now); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func (u *userStore) revokePasswordGrants(ctx context.Context, tx *sql.Tx, userID, details string, now time.Time) error {
	if err := u.store.revokeGrants(ctx, tx, userID); err != nil {
		return err
	}
	if err := u.store.drive.RequireSignInAgain(ctx, tx, userID); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, u.store.auditSQL(), userID, "auth.password_changed", "user", details, "", now)
	return err
}

// sessionColumns are the sessions columns sessionScan reads, in its order.
const sessionColumns = `sessions.token_hash, sessions.user_id, sessions.user_agent, sessions.ip_address, sessions.created_at, sessions.expires_at, sessions.sso_sid, sessions.step_up_at, sessions.step_up_action, sessions.bound_step_up_at, sessions.export_only, sessions.hard_expires_at, sessions.last_active_at`

// sessionScan is the scan destinations of sessionColumns; done fills the nullable times in.
func sessionScan(sess *Session) (fields []any, done func()) {
	var stepUp, bound, hardExp, lastActive sql.NullTime
	return []any{
		&sess.TokenHash, &sess.UserID, &sess.UserAgent, &sess.IPAddress,
		&sess.CreatedAt, &sess.ExpiresAt, &sess.SSOSID, &stepUp, &sess.StepUpAction, &bound, &sess.ExportOnly,
		&hardExp, &lastActive,
	}, func() {
		sess.StepUpAt, sess.BoundStepUpAt = stepUp.Time, bound.Time
		sess.HardExpiresAt = hardExp.Time
		sess.LastActiveAt = lastActive.Time
	}
}

// expired deletes a session past its expiry or hard deadline and returns ErrSessionExpired.
func (s *sessionStore) expired(ctx context.Context, sess *Session) error {
	now := s.store.now().UTC()
	if !now.Before(sess.ExpiresAt) || (!sess.HardExpiresAt.IsZero() && !now.Before(sess.HardExpiresAt)) {
		// The hourly sweep removes a row this delete misses.
		end := sess.ExpiresAt
		if !sess.HardExpiresAt.IsZero() && sess.HardExpiresAt.Before(end) {
			end = sess.HardExpiresAt
		}
		return errors.Join(ErrSessionExpired, s.ExpireSession(ctx, sess.TokenHash, end))
	}
	return nil
}

func (s *sessionStore) GetSession(ctx context.Context, tokenHash string) (*Session, error) {
	q := s.store.rebind(`SELECT ` + sessionColumns + ` FROM sessions WHERE token_hash = ? AND NOT ` + drive.SessionFencedSQL)
	var sess Session
	fields, done := sessionScan(&sess)
	err := s.store.db.QueryRowContext(ctx, q, tokenHash).Scan(fields...)
	done()
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if err := s.expired(ctx, &sess); err != nil {
		return nil, err
	}
	return &sess, nil
}

// Authenticate reads a live session, its account, whether the account may use it (an
// active principal, or for an export-only session drive's export principal) and whether it is
// a dedicated installer administrator, in one statement: one pool connection, and one
// snapshot, so a password change or revocation that committed before it is seen whole (it
// clears the flag and deletes the sessions together).
func (s *sessionStore) Authenticate(ctx context.Context, tokenHash string) (Authenticated, error) {
	active, export, bar := `au.status='active'`, `0=1`, `0`
	if s.store.drive != nil {
		active, export, bar = drive.ActivePrincipalSQL("sessions.user_id"), drive.ExportPrincipalSQL("sessions.user_id"), drive.UserBarSQL("sessions.user_id")
	}
	// Not rebound: drive's SQL is written for qmark, which numbers the placeholder itself.
	q := `SELECT ` + sessionColumns + `, ` + userColumns("au") +
		`, CASE WHEN sessions.export_only THEN ` + export + ` ELSE ` + active + ` END, ` + bar + `, ` +
		s.store.installerAdminSQL("sessions.user_id") + `, ` + installerUnreadableSQL +
		` FROM sessions JOIN users au ON au.id = sessions.user_id WHERE sessions.token_hash = ? AND NOT ` + drive.SessionFencedSQL
	var sess Session
	var user User
	var lastLogin sql.NullTime
	var ok, installer bool
	var barred drive.Bar
	var unreadable sql.NullString
	fields, done := sessionScan(&sess)
	fields = append(append(fields, userFields(&user, &lastLogin)...), &ok, &barred, &installer, &unreadable)
	err := s.store.db.QueryRowContext(ctx, q, tokenHash).Scan(fields...)
	done()
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return Authenticated{}, ErrNotFound
		}
		return Authenticated{}, err
	}
	if lastLogin.Valid {
		user.LastLoginAt = &lastLogin.Time
	}
	if err := s.expired(ctx, &sess); err != nil {
		return Authenticated{}, err
	}
	a := Authenticated{Session: &sess, User: &user, Active: ok && user.Status == "active", Bar: barred, Installer: installer}
	if unreadable.Valid {
		a.InstallerErr = &InstallerRecordError{Key: unreadable.String}
	}
	return a, nil
}

func (s *sessionStore) TouchSession(ctx context.Context, tokenHash string, activeAt, expiresAt, hardExpiresAt time.Time) error {
	now := s.store.now().UTC()
	var hard any
	if !hardExpiresAt.IsZero() {
		hard = hardExpiresAt.UTC()
	}
	res, err := s.store.db.ExecContext(ctx, s.store.rebind(`
UPDATE sessions
SET last_active_at = ?, expires_at = ?, hard_expires_at = COALESCE(hard_expires_at, ?)
WHERE token_hash = ? AND expires_at > ? AND (hard_expires_at IS NULL OR (hard_expires_at > ? AND ? <= hard_expires_at))
`), activeAt.UTC(), expiresAt.UTC(), hard, tokenHash, now, now, expiresAt.UTC())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrNotFound
	}
	return nil
}

func (s *sessionStore) StepUp(ctx context.Context, tokenHash string, at time.Time, action string) error {
	// Truncate to microseconds (PostgreSQL TIMESTAMPTZ resolution) and strip any monotonic
	// clock reading so SQLite's string comparison matches SpendStepUp's cutoff exactly.
	stamp := at.UTC().Truncate(time.Microsecond)
	now := s.store.now().UTC().Truncate(time.Microsecond)
	query := s.store.rebind(`UPDATE sessions SET step_up_at = ? WHERE token_hash = ? AND expires_at > ? AND (hard_expires_at IS NULL OR hard_expires_at > ?)`)
	args := []any{stamp, tokenHash, now, now}
	if action != "" {
		query = s.store.rebind(`UPDATE sessions SET bound_step_up_at = ?, step_up_action = ? WHERE token_hash = ? AND expires_at > ? AND (hard_expires_at IS NULL OR hard_expires_at > ?)`)
		args = []any{stamp, action, tokenHash, now, now}
	}
	res, err := s.store.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrNotFound
	}
	return nil
}

func (s *sessionStore) SpendStepUp(ctx context.Context, tokenHash, action string, since time.Time) (bool, error) {
	cutoff := since.UTC().Truncate(time.Microsecond)
	now := s.store.now().UTC().Truncate(time.Microsecond)
	res, err := s.store.db.ExecContext(ctx, s.store.rebind(`UPDATE sessions SET bound_step_up_at = NULL, step_up_action = '' WHERE token_hash = ? AND step_up_action = ? AND step_up_action <> '' AND bound_step_up_at >= ? AND expires_at > ? AND (hard_expires_at IS NULL OR hard_expires_at > ?)`), tokenHash, action, cutoff, now, now)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *sessionStore) SetKeyringBinding(ctx context.Context, tokenHash, binding string, delivered bool, until time.Time) error {
	res, err := s.store.db.ExecContext(ctx, s.store.rebind(`UPDATE sessions SET keyring_binding = ?, keyring_binding_until = ?, keyring_delivered = ?, keyring_approve_until = 0 WHERE token_hash = ?`), binding, until.Unix(), delivered, tokenHash)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrNotFound
	}
	return nil
}

func (s *sessionStore) ClaimKeyringBinding(ctx context.Context, tokenHash string, now time.Time) (string, error) {
	var binding string
	var delivered bool
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT keyring_binding, keyring_delivered FROM sessions WHERE token_hash = ?`), tokenHash).Scan(&binding, &delivered)
	if errorsIs(err, sql.ErrNoRows) || err == nil && binding == "" {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	approve := int64(0)
	if delivered {
		approve = now.Add(KeyringApproveWindow).Unix()
	}
	// Matching the binding just read, unexpired, makes this statement the single winner of a race.
	res, err := s.store.db.ExecContext(ctx, s.store.rebind(`UPDATE sessions SET keyring_binding = '', keyring_binding_until = 0, keyring_delivered = false, keyring_approve_until = ? WHERE token_hash = ? AND keyring_binding = ? AND keyring_binding_until > ?`), approve, tokenHash, binding, now.Unix())
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n != 1 {
		return "", ErrNotFound
	}
	return binding, nil
}

func (s *sessionStore) SpendKeyringApprove(ctx context.Context, tokenHash string, now time.Time) (int64, error) {
	var until int64
	err := s.store.db.QueryRowContext(ctx, s.store.rebind(`SELECT keyring_approve_until FROM sessions WHERE token_hash = ?`), tokenHash).Scan(&until)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && until <= now.Unix()) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	res, err := s.store.db.ExecContext(ctx, s.store.rebind(`UPDATE sessions SET keyring_approve_until = 0 WHERE token_hash = ? AND keyring_approve_until = ?`), tokenHash, until)
	if err != nil {
		return 0, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return 0, err
	}
	return until, nil
}

// RefundKeyringApprove puts a spent window back, with its original end, when the approval it
// was spent on failed. A window that was meanwhile replaced (or is spent again) is left alone.
func (s *sessionStore) RefundKeyringApprove(ctx context.Context, tokenHash string, until int64, now time.Time) error {
	if until <= now.Unix() {
		return nil
	}
	_, err := s.store.db.ExecContext(ctx, s.store.rebind(`UPDATE sessions SET keyring_approve_until = ? WHERE token_hash = ? AND keyring_approve_until = 0`), until, tokenHash)
	return err
}

func (s *sessionStore) DeleteSession(ctx context.Context, tokenHash string) error {
	q := s.store.rebind("DELETE FROM sessions WHERE token_hash = ?")
	_, err := s.store.db.ExecContext(ctx, q, tokenHash)
	return err
}

// EndSession is sign-out: it persists a session_logouts fence and deletes the session in one
// transaction first, so bound vault-browser devices are rejected immediately even during a
// concurrent request or if the follow-up device revocation is interrupted or cancelled.
func (s *sessionStore) EndSession(ctx context.Context, tokenHash string) error {
	now := s.store.now().UTC()
	fenceTTL := 91 * 24 * time.Hour
	if s.store.drive != nil && s.store.drive.Multi() {
		fenceTTL = drive.HostedVaultBrowserHard + time.Hour
	}
	if err := s.store.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO session_logouts (token_hash, expires_at) VALUES (?, ?) ON CONFLICT (token_hash) DO UPDATE SET expires_at = excluded.expires_at`), tokenHash, now.Add(fenceTTL)); err != nil {
			return err
		}
		for _, table := range []string{"sessions", "session_ends"} {
			if _, err := tx.ExecContext(ctx, s.store.rebind("DELETE FROM "+table+" WHERE token_hash = ?"), tokenHash); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	if hook := s.store.afterEndSessionDelete; hook != nil {
		hook()
	}
	return s.store.inTx(ctx, func(tx *sql.Tx) error {
		return s.store.drive.RevokeSessionGrants(ctx, tx, tokenHash)
	})
}

func (s *sessionStore) DeleteUserSessions(ctx context.Context, userID string) error {
	return s.store.inTx(ctx, func(tx *sql.Tx) error {
		for _, table := range []string{"sessions", "session_ends"} {
			if _, err := tx.ExecContext(ctx, s.store.rebind("DELETE FROM "+table+" WHERE user_id = ?"), userID); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *sessionStore) CleanExpiredSessions(ctx context.Context) error {
	now := s.store.now().UTC()
	if err := s.expire(ctx, now, `expires_at <= ? OR (hard_expires_at IS NOT NULL AND hard_expires_at <= ?)`, now, now); err != nil {
		return err
	}
	_, err := s.store.db.ExecContext(ctx, s.store.rebind(`DELETE FROM session_ends WHERE ended_at <= ?`), now.Add(-KeptKeyTTL))
	return err
}

func (s *sessionStore) ExpireSession(ctx context.Context, tokenHash string, end time.Time) error {
	return s.expire(ctx, end, `token_hash = ?`, tokenHash)
}

// expire deletes the sessions matching where, all past their time. On a multi-tenant store it notes
// that this is why each ended, and when it did (at, or when its own time was up if that was before),
// not when that was seen. One that a logout has fenced is left to that logout, which knows whether to
// note its end, or to the prune (drive.ReconcileLogoutFences).
func (s *sessionStore) expire(ctx context.Context, at time.Time, where string, args ...any) error {
	where = `(` + where + `) AND NOT ` + drive.SessionFencedSQL
	return s.store.inTx(ctx, func(tx *sql.Tx) error {
		if err := s.noteEnds(ctx, tx, EndExpired, at, where, args...); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, s.store.rebind(`DELETE FROM sessions WHERE `+where), args...)
		return err
	})
}

// noteEnds notes for EndedSession, on a multi-tenant store, why the sessions matching where end: at at, or
// when their own time was up if that was before. Export-only sign-ins leave no note, and an earlier note
// stays as it is. The caller deletes the sessions in the same transaction. Their rows are locked first, so
// of this and a logout that deletes sessions and then notes, either this one finds no session or the
// logout finds the note.
func (s *sessionStore) noteEnds(ctx context.Context, tx *sql.Tx, reason string, at time.Time, where string, args ...any) error {
	if s.store.drive == nil || !s.store.drive.Multi() {
		return nil
	}
	lock := ""
	if s.store.driver == "postgres" {
		lock = " FOR UPDATE OF sessions"
	}
	const own = `CASE WHEN hard_expires_at IS NOT NULL AND hard_expires_at < expires_at THEN hard_expires_at ELSE expires_at END`
	_, err := tx.ExecContext(ctx, s.store.rebind(`INSERT INTO session_ends (token_hash, user_id, sso_sid, created_at, reason, ended_at)
SELECT token_hash, user_id, sso_sid, created_at, '`+reason+`', CASE WHEN `+own+` < ? THEN `+own+` ELSE ? END
FROM sessions WHERE (`+where+`) AND NOT export_only`+lock+` ON CONFLICT (token_hash) DO NOTHING`), append([]any{at.UTC(), at.UTC()}, args...)...)
	return err
}

func (s *sessionStore) DropEnd(ctx context.Context, tokenHash string) error {
	_, err := s.store.db.ExecContext(ctx, s.store.rebind(`DELETE FROM session_ends WHERE token_hash = ?`), tokenHash)
	return err
}

func (s *sessionStore) DropEnds(ctx context.Context, sid, subject, org string, cutoff time.Time) error {
	query, args := `DELETE FROM session_ends WHERE sso_sid = ? AND user_id IN (SELECT id FROM users WHERE org_id = ?)`, []any{sid, org}
	if sid == "" {
		query, args = `DELETE FROM session_ends WHERE created_at < ? AND user_id IN (SELECT id FROM users WHERE sso_subject = ? AND org_id = ?)`, []any{cutoff.UTC(), subject, org}
	}
	_, err := s.store.db.ExecContext(ctx, s.store.rebind(query), args...)
	return err
}

func (s *sessionStore) EndedSession(ctx context.Context, tokenHash string) (reason string, at time.Time, err error) {
	if s.store.drive == nil || !s.store.drive.Multi() {
		return "", time.Time{}, ErrNotFound
	}
	var active bool
	var bar drive.Bar
	// Not rebound, like Authenticate.
	err = s.store.db.QueryRowContext(ctx, `SELECT e.reason, e.ended_at, `+drive.ActivePrincipalSQL("e.user_id")+`, `+drive.UserBarSQL("e.user_id")+` FROM session_ends e WHERE e.token_hash = ? AND e.ended_at > ?`,
		tokenHash, s.store.now().UTC().Add(-KeptKeyTTL)).Scan(&reason, &at, &active, &bar)
	if errorsIs(err, sql.ErrNoRows) {
		return "", time.Time{}, ErrNotFound
	}
	if err != nil {
		return "", time.Time{}, err
	}
	if !active {
		if bar == drive.HeldByCell { // says nothing about the person: ask again
			return "", time.Time{}, ErrHeld
		}
		return "", time.Time{}, ErrNotFound
	}
	return reason, at.UTC(), nil
}

func (s *sessionStore) CleanExpiredMFAChallenges(ctx context.Context) error {
	_, err := s.store.db.ExecContext(ctx, s.store.rebind("DELETE FROM mfa_challenges WHERE expires_at < ?"), time.Now().UTC())
	return err
}

func (s *sessionStore) CreateMFAChallenge(ctx context.Context, challenge *MFAChallenge, expectedPasswordHash string) error {
	return s.store.withPassword(ctx, challenge.UserID, expectedPasswordHash, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, s.store.rebind("INSERT INTO mfa_challenges (token_hash, user_id, expires_at, password_hash) VALUES (?, ?, ?, ?)"), challenge.TokenHash, challenge.UserID, challenge.ExpiresAt, expectedPasswordHash)
		return err
	})
}

func (s *sessionStore) ConsumeMFAChallenge(ctx context.Context, tokenHash string) (user, hash string, err error) {
	err = qmark.Retry(ctx, func() error {
		var e error
		user, hash, e = func() (string, string, error) {
			tx, err := s.store.db.BeginTx(ctx, nil)
			if err != nil {
				return "", "", err
			}
			defer tx.Rollback()
			q := s.store.rebind("SELECT user_id, expires_at, password_hash FROM mfa_challenges WHERE token_hash = ?")
			var userID, passwordHash string
			var expiresAt time.Time
			if err := tx.QueryRowContext(ctx, q, tokenHash).Scan(&userID, &expiresAt, &passwordHash); err != nil {
				if errorsIs(err, sql.ErrNoRows) {
					return "", "", ErrNotFound
				}
				return "", "", err
			}
			if !time.Now().UTC().Before(expiresAt) {
				return "", "", ErrSessionExpired
			}
			deleteQ := s.store.rebind("DELETE FROM mfa_challenges WHERE token_hash = ?")
			res, err := tx.ExecContext(ctx, deleteQ, tokenHash)
			if err != nil {
				return "", "", err
			}
			rows, err := res.RowsAffected()
			if err != nil {
				return "", "", err
			}
			if rows != 1 {
				return "", "", ErrNotFound
			}
			if err := tx.Commit(); err != nil {
				return "", "", err
			}
			return userID, passwordHash, nil
		}()
		return e
	})
	return user, hash, err
}

// ---------------------------------------------------------------------
// Group Store
// ---------------------------------------------------------------------

type groupStore struct {
	store *SQLStore
}

func (g *groupStore) CreateGroup(ctx context.Context, group *Group) error {
	now := time.Now().UTC()
	if group.CreatedAt.IsZero() {
		group.CreatedAt = now
	}
	if group.UpdatedAt.IsZero() {
		group.UpdatedAt = now
	}

	q := g.store.rebind(`
INSERT INTO groups (id, display_name, external_id, created_at, updated_at)
VALUES (?, ?, ?, ?, ?)
`)
	_, err := g.store.db.ExecContext(ctx, q, group.ID, group.DisplayName, group.ExternalID, group.CreatedAt, group.UpdatedAt)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "duplicate key") {
			return ErrAlreadyExists
		}
		return err
	}
	return nil
}

func (g *groupStore) GetGroupByID(ctx context.Context, id string) (*Group, error) {
	q := g.store.rebind("SELECT id, display_name, external_id, created_at, updated_at FROM groups WHERE id = ?")
	var grp Group
	err := g.store.db.QueryRowContext(ctx, q, id).Scan(&grp.ID, &grp.DisplayName, &grp.ExternalID, &grp.CreatedAt, &grp.UpdatedAt)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}

	members, err := g.getMembers(ctx, grp.ID)
	if err != nil {
		return nil, err
	}
	grp.Members = members
	return &grp, nil
}

func (g *groupStore) GetGroupByName(ctx context.Context, name string) (*Group, error) {
	q := g.store.rebind("SELECT id, display_name, external_id, created_at, updated_at FROM groups WHERE LOWER(display_name) = LOWER(?)")
	var grp Group
	err := g.store.db.QueryRowContext(ctx, q, name).Scan(&grp.ID, &grp.DisplayName, &grp.ExternalID, &grp.CreatedAt, &grp.UpdatedAt)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	members, err := g.getMembers(ctx, grp.ID)
	if err != nil {
		return nil, err
	}
	grp.Members = members
	return &grp, nil
}

func (g *groupStore) getMembers(ctx context.Context, groupID string) ([]string, error) {
	q := g.store.rebind("SELECT user_id FROM group_members WHERE group_id = ?")
	rows, err := g.store.db.QueryContext(ctx, q, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var members []string
	for rows.Next() {
		var uid string
		if err := rows.Scan(&uid); err != nil {
			return nil, err
		}
		members = append(members, uid)
	}
	return members, rows.Err()
}

func (g *groupStore) UpdateGroup(ctx context.Context, group *Group) error {
	group.UpdatedAt = time.Now().UTC()
	q := g.store.rebind("UPDATE groups SET display_name = ?, external_id = ?, updated_at = ? WHERE id = ?")
	res, err := g.store.db.ExecContext(ctx, q, group.DisplayName, group.ExternalID, group.UpdatedAt, group.ID)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

func (g *groupStore) DeleteGroup(ctx context.Context, id string) error {
	q := g.store.rebind("DELETE FROM groups WHERE id = ?")
	res, err := g.store.db.ExecContext(ctx, q, id)
	if err != nil {
		return err
	}
	rows, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

func (g *groupStore) ListGroups(ctx context.Context, offset, limit int) ([]*Group, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	var count int
	err := g.store.db.QueryRowContext(ctx, "SELECT COUNT(1) FROM groups").Scan(&count)
	if err != nil {
		return nil, 0, err
	}

	q := g.store.rebind("SELECT id, display_name, external_id, created_at, updated_at FROM groups ORDER BY display_name ASC LIMIT ? OFFSET ?")
	rows, err := g.store.db.QueryContext(ctx, q, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var groups []*Group
	for rows.Next() {
		var grp Group
		if err := rows.Scan(&grp.ID, &grp.DisplayName, &grp.ExternalID, &grp.CreatedAt, &grp.UpdatedAt); err != nil {
			return nil, 0, err
		}
		groups = append(groups, &grp)
	}

	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	rows.Close()
	for _, grp := range groups {
		if grp.Members, err = g.getMembers(ctx, grp.ID); err != nil {
			return nil, 0, err
		}
	}

	return groups, count, rows.Err()
}

func (g *groupStore) AddGroupMember(ctx context.Context, groupID, userID string) error {
	q := g.store.rebind("INSERT INTO group_members (group_id, user_id) VALUES (?, ?) ON CONFLICT DO NOTHING")
	_, err := g.store.db.ExecContext(ctx, q, groupID, userID)
	return err
}

func (g *groupStore) RemoveGroupMember(ctx context.Context, groupID, userID string) error {
	q := g.store.rebind("DELETE FROM group_members WHERE group_id = ? AND user_id = ?")
	_, err := g.store.db.ExecContext(ctx, q, groupID, userID)
	return err
}

func (g *groupStore) GetUserGroups(ctx context.Context, userID string) ([]*Group, error) {
	q := g.store.rebind(`
SELECT g.id, g.display_name, g.external_id, g.created_at, g.updated_at
FROM groups g
JOIN group_members gm ON g.id = gm.group_id
WHERE gm.user_id = ?
ORDER BY g.display_name ASC
`)
	rows, err := g.store.db.QueryContext(ctx, q, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var groups []*Group
	for rows.Next() {
		var grp Group
		if err := rows.Scan(&grp.ID, &grp.DisplayName, &grp.ExternalID, &grp.CreatedAt, &grp.UpdatedAt); err != nil {
			return nil, err
		}
		groups = append(groups, &grp)
	}
	return groups, rows.Err()
}

// ---------------------------------------------------------------------
// Audit Store
// ---------------------------------------------------------------------

type auditStore struct {
	store *SQLStore
}

func (a *auditStore) LogAudit(ctx context.Context, r *AuditRecord) error {
	if r.CreatedAt.IsZero() {
		r.CreatedAt = time.Now().UTC()
	}
	q := a.store.auditSQL()
	_, err := a.store.db.ExecContext(ctx, q, r.UserID, r.Action, r.Resource, r.Details, r.IPAddress, r.CreatedAt)
	return err
}

func (a *auditStore) ListAuditRecords(ctx context.Context, offset, limit int) ([]*AuditRecord, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	var count int
	err := a.store.db.QueryRowContext(ctx, "SELECT COUNT(1) FROM audit_records").Scan(&count)
	if err != nil {
		return nil, 0, err
	}

	q := a.store.rebind(`
SELECT id, user_id, action, resource, details, ip_address, created_at
FROM audit_records
ORDER BY created_at DESC LIMIT ? OFFSET ?
`)
	rows, err := a.store.db.QueryContext(ctx, q, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var records []*AuditRecord
	for rows.Next() {
		var r AuditRecord
		if err := rows.Scan(&r.ID, &r.UserID, &r.Action, &r.Resource, &r.Details, &r.IPAddress, &r.CreatedAt); err != nil {
			return nil, 0, err
		}
		records = append(records, &r)
	}
	return records, count, rows.Err()
}

// ---------------------------------------------------------------------
// Settings Store
// ---------------------------------------------------------------------

type settingsStore struct {
	store *SQLStore
}

func (s *settingsStore) GetSetting(ctx context.Context, key string) (string, error) {
	q := s.store.rebind("SELECT value FROM server_settings WHERE key = ?")
	var val string
	err := s.store.db.QueryRowContext(ctx, q, key).Scan(&val)
	if err != nil {
		if errorsIs(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", err
	}
	return val, nil
}

func (s *settingsStore) SetSetting(ctx context.Context, key, val string) error {
	now := time.Now().UTC()
	q := s.store.rebind(`
INSERT INTO server_settings (key, value, updated_at)
VALUES (?, ?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at
`)
	_, err := s.store.db.ExecContext(ctx, q, key, val, now)
	return err
}

func (s *settingsStore) DeleteSetting(ctx context.Context, key string) error {
	_, err := s.store.db.ExecContext(ctx, s.store.rebind(`DELETE FROM server_settings WHERE key = ?`), key)
	return err
}

func (s *settingsStore) GetAllSettings(ctx context.Context) (map[string]string, error) {
	rows, err := s.store.db.QueryContext(ctx, "SELECT key, value FROM server_settings")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	settings := make(map[string]string)
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		if k != config.ReplicaConfigSetting {
			settings[k] = v
		}
	}
	return settings, rows.Err()
}

func errorsIs(err, target error) bool {
	if err == nil || target == nil {
		return err == target
	}
	return err == target || strings.Contains(err.Error(), target.Error())
}

// ReplaceGroup applies directory attributes and the entire membership set atomically.
func (g *groupStore) ReplaceGroup(ctx context.Context, group *Group, create bool) error {
	var now time.Time
	err := qmark.Retry(ctx, func() error {
		now = time.Now().UTC()
		tx, err := g.store.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if create {
			_, err = tx.ExecContext(ctx, g.store.rebind("INSERT INTO groups(id,display_name,external_id,created_at,updated_at) VALUES(?,?,?,?,?)"), group.ID, group.DisplayName, group.ExternalID, now, now)
		} else {
			var res sql.Result
			res, err = tx.ExecContext(ctx, g.store.rebind("UPDATE groups SET display_name=?,updated_at=? WHERE id=? AND external_id=?"), group.DisplayName, now, group.ID, group.ExternalID)
			if err == nil {
				var n int64
				if n, err = res.RowsAffected(); err == nil && n != 1 {
					return ErrNotFound
				}
			}
		}
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, g.store.rebind("DELETE FROM group_members WHERE group_id=?"), group.ID); err != nil {
			return err
		}
		for _, id := range group.Members {
			if _, err = tx.ExecContext(ctx, g.store.rebind("INSERT INTO group_members(group_id,user_id) VALUES(?,?) ON CONFLICT DO NOTHING"), group.ID, id); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, g.store.auditSQL(), "scim", "scim.group.replaced", group.ID, "membership applied atomically", "", now); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err == nil {
		if create {
			group.CreatedAt = now
		}
		group.UpdatedAt = now
	}
	return err
}
func (g *groupStore) GetGroupByExternalID(ctx context.Context, id string) (*Group, error) {
	var groupID string
	err := g.store.db.QueryRowContext(ctx, g.store.rebind("SELECT id FROM groups WHERE external_id=?"), id).Scan(&groupID)
	if errorsIs(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return g.GetGroupByID(ctx, groupID)
}

// auditSQL inserts one audit row (user_id, action, resource, details, ip_address, created_at)
// in the org of the account it names, or none for a platform row.

func (s *SQLStore) auditSQL() string {
	// ?1 is cast so PostgreSQL deduces one type for its two uses.
	return `INSERT INTO audit_records(user_id,action,resource,details,ip_address,created_at,org_id) VALUES(CAST(?1 AS TEXT),?2,?3,?4,?5,?6,` + drive.UserOrgSQL("CAST(?1 AS TEXT)") + `)`
}
