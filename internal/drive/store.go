package drive

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/google/uuid"
)

var (
	ErrDenied   = errors.New("drive access denied")
	ErrConflict = errors.New("revision conflict")
	ErrQuota    = errors.New("workspace quota exceeded")
	ErrInvalid  = errors.New("invalid drive input")
	// ErrTooLarge is a body over the upload limit; it is also ErrQuota.
	ErrTooLarge = fmt.Errorf("%w: upload limit", ErrQuota)
	// errNameTaken is a new file's name already held by a live file or folder.
	errNameTaken = fmt.Errorf("%w: name or file exists", ErrConflict)
)

type Store struct {
	db         *sql.DB
	pg         bool // opened by qmark: PostgreSQL
	key        []byte
	names      names // the deployment key's: single-tenant names
	tenancy    Tenancy
	orgKeys    orgKeys
	deviceKeys lruCache[deviceKeyCacheKey, *DeviceKey]
	storage    ObjectStorage // org purge and member erasure object storage (SetObjectStorage)
	retention  time.Duration // how long hidden objects stay in storage (SetObjectStorage)
	admission  Admission
	meter      VaultMeter
	now        func() time.Time
	// afterRedeem runs once a device redemption has committed, before the approving sign-in is
	// checked again (SetAfterRedeemHook). For tests.
	afterRedeem func()
	// txTimeout: the server is PostgreSQL 17 or later, which has transaction_timeout
	// (freezeTimeouts). Read once at open; a server is not downgraded under a running store.
	txTimeout bool
	// pause runs at named points between two reads that must agree (SetPauseHook): between
	// OpenPublicLink's read and its counting transaction ("public-open"), inside the snapshots
	// of SharedWithMe and People before their hold is read ("shared", "people"), and after the
	// one read of Standing and OrgStanding ("standing", "org-standing"), where a split read
	// would put its second half. For tests.
	pause atomic.Pointer[func(at string)]
	// settleFor replaces the constant. For tests.
	settleFor time.Duration
}

func (s *Store) pauseAt(at string) {
	if f := s.pause.Load(); f != nil {
		(*f)(at)
	}
}

// SetPauseHook runs f at the store's named pause points (Store.pause); nil removes it. For
// tests.
func (s *Store) SetPauseHook(f func(at string)) {
	if f == nil {
		s.pause.Store(nil)
		return
	}
	s.pause.Store(&f)
}

// SetAfterRedeemHook installs a callback invoked once a device redemption has committed and
// before its approving sign-in is checked again. For tests.
func (s *Store) SetAfterRedeemHook(fn func()) {
	s.afterRedeem = fn
}

// SetClock replaces the store's clock (nil restores time.Now). For tests.
func (s *Store) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	s.now = now
}

func (s *Store) nowTime() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

type Workspace struct {
	Kind         string `json:"kind"`
	ID           string `json:"id"`
	Name         string `json:"name"`
	Quota        int64  `json:"quota"`
	Used         int64  `json:"used"`
	Role         string `json:"role"`
	TrashDays    int    `json:"trash_days"`
	KeepVersions int    `json:"keep_versions"`
	EditorsShare bool   `json:"editors_share"`
	Items        int64  `json:"items"`           // files and folders, trashed ones included; 0 deletes at once
	Head         int64  `json:"head"`            // newest change seq; unchanged means nothing to fetch
	Vault        string `json:"vault,omitempty"` // the vault bound to it (vault_workspace.go)
}
type Grant struct {
	GroupID string `json:"group_id"`
	Name    string `json:"name"`
	Role    string `json:"role"`
}
type Folder struct {
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
	Parent    string `json:"parent"`
	Name      string `json:"name"`
	Trashed   bool   `json:"trashed"`
}
type File struct {
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
	Parent    string `json:"parent"`
	Name      string `json:"name"`
	Revision  int64  `json:"revision"`
	Trashed   bool   `json:"trashed"`
	Size      int64  `json:"size"`
	Digest    string `json:"digest"`
	Blob      string `json:"-"`
	Sealed    bool   `json:"-"`
	Modified  string `json:"modified"` // when the current version was created
	Mtime     string `json:"mtime"`    // the client's modification time, else Modified
}
type Version struct {
	FileID   string `json:"file_id"`
	Revision int64  `json:"revision"`
	Blob     string `json:"-"`
	Digest   string `json:"digest"`
	Size     int64  `json:"size"`
	Created  string `json:"created"`
	Mtime    string `json:"mtime"` // optional client modification time, RFC 3339
	Sealed   bool   `json:"-"`
}
type Event struct {
	ID       string `json:"id"`
	User     string `json:"user"`
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Created  string `json:"created"`
}

// New opens a single-tenant drive store. key is the deployment key; names are sealed under
// keys derived from it.
func New(ctx context.Context, db *sql.DB, key []byte) (*Store, error) {
	return Open(ctx, db, key, Tenancy{Mode: TenancySingle})
}

// Open is New in tenancy t.
func Open(ctx context.Context, db *sql.DB, key []byte, t Tenancy) (*Store, error) {
	return open(ctx, db, key, len(schema), t)
}

// open migrates to schema version, which only upgrade tests set below the latest.
func open(ctx context.Context, db *sql.DB, key []byte, version int, t Tenancy) (*Store, error) {
	if err := t.check(); err != nil {
		return nil, err
	}
	n, err := newNames(key)
	if err != nil {
		return nil, err
	}
	pg := qmark.Is(db)
	if pg && version != len(schema) {
		return nil, errors.New("drive: a PostgreSQL drive starts at the latest schema")
	}
	if t.Mode == TenancyMulti {
		if err = refuseBeforeOrgKeys(ctx, db, pg); err != nil {
			return nil, err
		}
	}
	if !pg {
		_, err = db.ExecContext(ctx, `
 CREATE UNIQUE INDEX IF NOT EXISTS drive_scim_subject ON users(sso_subject) WHERE sso_provider='scim' AND sso_subject!='';
 CREATE UNIQUE INDEX IF NOT EXISTS drive_group_external ON groups(external_id) WHERE external_id!='';
 CREATE TABLE IF NOT EXISTS drive_service_tokens(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,workspace TEXT NOT NULL,name TEXT NOT NULL,role TEXT NOT NULL,token_hash TEXT NOT NULL UNIQUE,expires BIGINT NOT NULL,revoked BOOLEAN NOT NULL DEFAULT false);
 CREATE TABLE IF NOT EXISTS drive_workspaces(id TEXT PRIMARY KEY,name TEXT NOT NULL,quota BIGINT NOT NULL CHECK(quota>0));
 CREATE TABLE IF NOT EXISTS drive_personal_workspaces(workspace TEXT PRIMARY KEY REFERENCES drive_workspaces(id),owner TEXT NOT NULL UNIQUE);
 CREATE TABLE IF NOT EXISTS drive_grants(workspace TEXT NOT NULL REFERENCES drive_workspaces(id),group_id TEXT NOT NULL REFERENCES groups(id) ON DELETE CASCADE,role TEXT NOT NULL CHECK(role IN ('reader','editor','manager')),PRIMARY KEY(workspace,group_id));
 CREATE TABLE IF NOT EXISTS drive_folders(id TEXT PRIMARY KEY,workspace TEXT NOT NULL REFERENCES drive_workspaces(id),parent TEXT NOT NULL,name TEXT NOT NULL,UNIQUE(workspace,parent,name));
 CREATE TABLE IF NOT EXISTS drive_files(id TEXT PRIMARY KEY,workspace TEXT NOT NULL REFERENCES drive_workspaces(id),parent TEXT NOT NULL,name TEXT NOT NULL,revision BIGINT NOT NULL,trashed BOOLEAN NOT NULL DEFAULT false);
 CREATE UNIQUE INDEX IF NOT EXISTS drive_live_names ON drive_files(workspace,parent,name) WHERE trashed=false;
 CREATE TABLE IF NOT EXISTS drive_versions(file_id TEXT NOT NULL REFERENCES drive_files(id),revision BIGINT NOT NULL,blob TEXT NOT NULL,digest TEXT NOT NULL,size BIGINT NOT NULL CHECK(size>=0),created TEXT NOT NULL,PRIMARY KEY(file_id,revision));
 CREATE TABLE IF NOT EXISTS drive_events(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,action TEXT NOT NULL,resource TEXT NOT NULL,created TEXT NOT NULL);
 CREATE TABLE IF NOT EXISTS drive_editor_sessions(id TEXT PRIMARY KEY,file_id TEXT NOT NULL REFERENCES drive_files(id),revision BIGINT NOT NULL,user_id TEXT NOT NULL,token_hash TEXT NOT NULL,expires BIGINT NOT NULL,revoked BOOLEAN NOT NULL DEFAULT false,drop_done BOOLEAN NOT NULL DEFAULT false,editable BOOLEAN NOT NULL DEFAULT true);
 CREATE TABLE IF NOT EXISTS drive_editor_documents(key TEXT PRIMARY KEY,file_id TEXT NOT NULL,base_revision BIGINT NOT NULL,current_revision BIGINT NOT NULL,closed BOOLEAN NOT NULL DEFAULT false);
 CREATE TABLE IF NOT EXISTS drive_editor_saves(key TEXT NOT NULL,digest TEXT NOT NULL,revision BIGINT NOT NULL,PRIMARY KEY(key,digest));
 CREATE INDEX IF NOT EXISTS drive_editor_expiry ON drive_editor_sessions(expires);
 `)
	}
	if err != nil {
		return nil, err
	}
	if err = checkKey(ctx, db, key); err != nil {
		return nil, err
	}
	if err = recordTenancy(ctx, db, t); err != nil {
		return nil, err
	}
	s := &Store{db: db, pg: pg, key: key, names: n, tenancy: t, admission: DefaultAdmission, meter: DefaultVaultMeter, now: time.Now}
	if pg {
		var server int
		if err = db.QueryRowContext(ctx, `SELECT CAST(current_setting('server_version_num') AS INTEGER)`).Scan(&server); err != nil {
			return nil, err
		}
		s.txTimeout = server >= 170000
	}
	if err = s.migrateTo(ctx, version); err != nil {
		return nil, err
	}
	if err = s.seedStaffOrg(ctx); err != nil {
		return nil, err
	}
	if t.Mode == TenancyMulti {
		// A database a bulk restore superseded is never served again (restorefence.go). A fence
		// that cannot be read or parsed may be one that says so, so it refuses too.
		f, err := ReadRestoreFence(ctx, db)
		if errors.Is(err, ErrMalformedRestoreFence) {
			return nil, fmt.Errorf("drive: the restore fence (server_settings key %q) is malformed. "+
				"If a bulk restore of this cell was imported, this database is superseded: serve the restored one. "+
				"If none was imported and none is running, delete that server_settings row and start again", RestoreFenceSetting)
		}
		if err != nil {
			return nil, fmt.Errorf("drive: cannot read the restore fence (server_settings key %q): %w; try again, and check the database", RestoreFenceSetting, err)
		}
		if f.Imported {
			return nil, errors.New("drive: a bulk restore superseded this database; serve the restored one")
		}
	}
	return s, nil
}

func ValidName(name string) bool {
	if name == "" || len(name) > 255 || strings.TrimSpace(name) != name || name == "." || name == ".." {
		return false
	}
	for _, r := range name {
		if r == '/' || r == '\\' || unicode.IsControl(r) || unicode.In(r, unicode.Cf) {
			return false
		}
	}
	return true
}

// Mtime normalizes an RFC 3339 client mtime to UTC. "" stays "" (absent). Times before 1970 or
// more than a day ahead are ErrInvalid.
func Mtime(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil || t.Before(time.Unix(0, 0)) || t.After(time.Now().Add(24*time.Hour)) {
		return "", fmt.Errorf("%w: mtime", ErrInvalid)
	}
	return t.UTC().Format(time.RFC3339Nano), nil
}
func Rank(role string) int {
	switch role {
	case "reader":
		return 1
	case "editor":
		return 2
	case "manager":
		return 3
	}
	return 0
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func authorize(ctx context.Context, q queryer, user, workspace string, need int) error {
	if isPeer(ctx) {
		return ErrDenied
	}
	if a, ok := ctx.Value(serviceAccessKey{}).(ServiceAccess); ok && (a.Workspace != workspace || a.Rank < need) {
		return ErrDenied
	}
	// The bar is read in the same statement, so a refusal it causes is never ErrDenied: a
	// linked computer drops its copy of a workspace on that.
	var rank int
	var bar Bar
	err := q.QueryRowContext(ctx, `SELECT `+rankSQL("q.u", "q.w")+`,`+userBar("q.u")+` FROM (SELECT CAST(? AS TEXT) AS u, CAST(? AS TEXT) AS w) q`, user, workspace).Scan(&rank, &bar)
	if err != nil {
		return err
	}
	if rank < need {
		return bar.Or(ErrDenied)
	}
	return nil
}
func admin(ctx context.Context, q queryer, user string) error {
	if _, ok := ctx.Value(serviceAccessKey{}).(ServiceAccess); ok || narrowed(ctx) {
		return ErrDenied
	}
	var n int
	var bar Bar
	err := q.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM users u WHERE u.id=q.u AND u.role='admin' AND `+activePrincipal("u.id")+` AND `+staffSQL("u.id")+`),`+userBar("q.u")+` FROM (SELECT CAST(? AS TEXT) AS u) q`, user).Scan(&n, &bar)
	if err != nil {
		return err
	}
	if n != 1 {
		return bar.Or(ErrDenied)
	}
	return nil
}

type confirmedKey struct{}

// WithConfirmation marks a request whose session was confirmed in the last five minutes (the API's
// step-up).
func WithConfirmation(ctx context.Context) context.Context {
	return context.WithValue(ctx, confirmedKey{}, true)
}

// ErrUnconfirmed refuses an administrator's change without WithConfirmation.
var ErrUnconfirmed = errors.New("drive: an administrator's change needs a confirmation")

// confirmed follows admin or adminIn before anything changes. On a multi-tenant drive the stored role
// is only as fresh as the last sign-in or confirmation, so it is enough for reading alone
// (TestAdministratorChangesAskForConfirmation).
func (s *Store) confirmed(ctx context.Context) error {
	if s.Multi() && ctx.Value(confirmedKey{}) == nil {
		return ErrUnconfirmed
	}
	return nil
}

// event records an action in the actor's org, or in the org staff act in (WithOrg).
func event(ctx context.Context, tx *sql.Tx, user, action, resource string) error {
	org, _ := ctx.Value(orgKey{}).(string)
	_, err := tx.ExecContext(ctx, `INSERT INTO drive_events(id,user_id,action,resource,created,org_id) VALUES(?,?,?,?,?,COALESCE(NULLIF(?,''),`+userOrg("?")+`))`, uuid.NewString(), user, action, resource, time.Now().UTC().Format(time.RFC3339Nano), org, user)
	return err
}

// transaction runs f in one transaction. SQLite has one writer; on PostgreSQL every transaction
// is serializable (qmark.Open), so f sees the same guarantee, and qmark.Retry reruns f on a
// serialization failure or deadlock, which f must allow: it only reads and writes the database.
func (s *Store) transaction(ctx context.Context, f func(*sql.Tx) error) error {
	return qmark.Retry(ctx, func() error { return s.transactionOnce(ctx, f) })
}

// patience is how long one pass of background work keeps trying what PostgreSQL refuses.
const patience = time.Minute

// patientTransaction is transaction for background work, which can wait out a long transaction
// of somebody else (qmark.RetryUntil). One until serves a whole pass, so many refused steps
// hold up the next pass no longer than one.
func (s *Store) patientTransaction(ctx context.Context, until time.Time, f func(*sql.Tx) error) error {
	return qmark.RetryUntil(ctx, until, func() error { return s.transactionOnce(ctx, f) })
}

// attempt runs f, a step tx goes on from if it fails (to try another name). PostgreSQL ends a
// transaction at its first error, so there f runs inside a savepoint; SQLite undoes just the
// failed statement.
func (s *Store) attempt(ctx context.Context, tx *sql.Tx, f func() error) error {
	if !s.pg {
		return f()
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT attempt`); err != nil {
		return err
	}
	if err := f(); err != nil {
		if _, rerr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT attempt`); rerr != nil {
			return errors.Join(err, rerr)
		}
		return err
	}
	_, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT attempt`)
	return err
}

func (s *Store) transactionOnce(ctx context.Context, f func(*sql.Tx) error) error {
	return s.beginTxOnce(ctx, nil, f)
}

func (s *Store) beginTxOnce(ctx context.Context, opts *sql.TxOptions, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = f(tx); err != nil {
		return asDenied(err)
	}
	return s.commitErr(tx.Commit())
}

// readCommittedTransaction runs f in a READ COMMITTED transaction on PostgreSQL (retried on
// deadlock via qmark.Retry) and a standard transaction on SQLite. Use only for paths that
// explicitly lock their target rows (FOR UPDATE / FOR SHARE / advisory locks) and do not rely
// on PostgreSQL SSI predicate locking.
func (s *Store) readCommittedTransaction(ctx context.Context, f func(*sql.Tx) error) error {
	if !s.pg {
		return s.transaction(ctx, f)
	}
	opts := &sql.TxOptions{Isolation: sql.LevelReadCommitted}
	return qmark.Retry(ctx, func() error { return s.beginTxOnce(ctx, opts, f) })
}

// readTransaction runs a pure read-only snapshot transaction. On PostgreSQL it uses
// REPEATABLE READ READ ONLY so readers see one consistent snapshot without taking
// SERIALIZABLE SIREAD predicate locks or aborting against concurrent writers.
//
// This is safe for change-cursor readers (Changes and Snapshot) because every
// PostgreSQL insert into drive_changes fires the BEFORE INSERT trigger
// drive_changes_in_order (schema_postgres.go), which takes the transaction-scoped
// advisory lock pg_advisory_xact_lock(hashtextextended('kydrive changes '||NEW.workspace, 0))
// before assigning NEW.seq via nextval and holds it until commit or rollback. Because
// PostgreSQL makes a transaction's commit visible before releasing transaction locks,
// rows for any single workspace commit strictly in seq order, so a REPEATABLE READ
// snapshot can never observe a higher seq while a lower seq in the same workspace is
// still uncommitted. SQLite's single writer enforces the same commit order.
func (s *Store) readTransaction(ctx context.Context, f func(*sql.Tx) error) error {
	opts := &sql.TxOptions{ReadOnly: true}
	if s.pg {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = f(tx); err != nil {
		return asDenied(err)
	}
	return tx.Commit()
}
func (s *Store) Authorize(ctx context.Context, user, workspace string, need int) error {
	return authorize(ctx, s.db, user, workspace, need)
}

// Workspaces lists what user may see, or with administration every workspace of the org the
// administrator acts in. Its reads share one read transaction: one pool connection.
func (s *Store) Workspaces(ctx context.Context, user string, administration bool) ([]Workspace, error) {
	if isPeer(ctx) {
		return nil, ErrDenied
	}
	var out []Workspace
	err := s.readTransaction(ctx, func(tx *sql.Tx) error {
		out = []Workspace{}
		org, err := adminOrg(ctx, tx, user) // the administrator's selected org, else the user's own
		if err != nil {
			return err
		}
		if administration {
			if err := admin(ctx, tx, user); err != nil {
				return err
			}
		}
		rows, err := tx.QueryContext(ctx, `SELECT w.id,w.name,w.quota,w.trash_days,w.keep_versions,w.editors_share,CASE WHEN p.workspace IS NULL THEN 'shared' ELSE 'personal' END,`+workspaceUsed+`,COALESCE((SELECT MAX(seq) FROM drive_changes c WHERE c.workspace=w.id),0),(SELECT COUNT(*) FROM drive_files f WHERE f.workspace=w.id)+(SELECT COUNT(*) FROM drive_folders d WHERE d.workspace=w.id),COALESCE((SELECT wv.vault_id FROM drive_workspace_vaults wv WHERE wv.workspace=w.id AND wv.org_id=w.org_id),''),`+rankSQL("q.u", "w.id")+` FROM (SELECT CAST(? AS TEXT) AS u) q, drive_workspaces w LEFT JOIN drive_personal_workspaces p ON p.workspace=w.id WHERE (p.workspace IS NULL OR p.owner=q.u) AND w.deleted_at='' AND w.org_id=? AND `+activePrincipal("q.u")+` ORDER BY w.name`, user, org)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var w Workspace
			var rank int
			if err = rows.Scan(&w.ID, &w.Name, &w.Quota, &w.TrashDays, &w.KeepVersions, &w.EditorsShare, &w.Kind, &w.Used, &w.Head, &w.Items, &w.Vault, &rank); err != nil {
				return err
			}
			w.Role = []string{"", "reader", "editor", "manager"}[rank]
			if a, ok := ctx.Value(serviceAccessKey{}).(ServiceAccess); ok && a.Workspace != w.ID {
				continue
			}
			if rank > 0 || administration {
				out = append(out, w)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(out) == 0 {
			// A barred account lists nothing, and a linked computer drops what a list leaves out.
			return barredOr(ctx, tx, user, nil)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// EnsurePersonalWorkspace creates one private workspace per immutable account ID.
// Ownership is retained when the directory account is removed; another account cannot inherit it.
func (s *Store) EnsurePersonalWorkspace(ctx context.Context, user string) (string, error) {
	if _, service := ctx.Value(serviceAccessKey{}).(ServiceAccess); service || isPeer(ctx) {
		return "", ErrDenied
	}
	var id string
	err := s.transaction(ctx, func(tx *sql.Tx) (err error) {
		id, err = ensurePersonal(ctx, tx, user)
		return
	})
	return id, err
}

// ensurePersonal records the owner's name so a deleted account's workspace stays labelled.
func ensurePersonal(ctx context.Context, tx *sql.Tx, user string) (string, error) {
	return ensurePersonalIf(ctx, tx, user, activePrincipal("u.id"))
}

// ensurePersonalIf is ensurePersonal for a user u who passes test, a principal test on u.id.
func ensurePersonalIf(ctx context.Context, tx *sql.Tx, user, test string) (string, error) {
	var name string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(u.display_name,''),u.username) FROM users u WHERE u.id=? AND `+test, user).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", barredOr(ctx, tx, user, ErrDenied)
	}
	if err != nil {
		return "", err
	}
	var id string
	err = tx.QueryRowContext(ctx, `SELECT workspace FROM drive_personal_workspaces WHERE owner=?`, user).Scan(&id)
	if err != sql.ErrNoRows {
		return id, err
	}
	id = uuid.NewString()
	if _, err = tx.ExecContext(ctx, `INSERT INTO drive_workspaces(id,name,quota,org_id) VALUES(?,?,?,`+userOrg("?")+`)`, id, "My files", personalQuota, user); err != nil {
		return "", err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO drive_personal_workspaces(workspace,owner,owner_name) VALUES(?,?,?)`, id, user, name); err != nil {
		return "", err
	}
	return id, event(ctx, tx, user, "workspace.personal_created", id)
}

func (s *Store) CreateWorkspace(ctx context.Context, user, name string, quota int64) (Workspace, error) {
	w := Workspace{ID: uuid.NewString(), Name: name, Quota: quota, Kind: "shared"}
	if err := s.singleTenant(); err != nil {
		return w, err
	}
	if !ValidName(name) || quota < 1 {
		return w, ErrInvalid
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := admin(ctx, tx, user); err != nil {
			return err
		}
		var org sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT `+userOrg("?"), user).Scan(&org); err != nil {
			return err
		}
		if err := nameFree(ctx, tx, org.String, name, ""); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_workspaces(id,name,quota,org_id) VALUES(?,?,?,`+userOrg("?")+`)`, w.ID, name, quota, user); err != nil {
			return err
		}
		return event(ctx, tx, user, "workspace.created", w.ID)
	})
	return w, err
}
func sharedWorkspace(ctx context.Context, q queryer, workspace string) error {
	var shared int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_workspaces w LEFT JOIN drive_personal_workspaces p ON p.workspace=w.id WHERE w.id=? AND p.workspace IS NULL AND w.deleted_at=''`, workspace).Scan(&shared); err != nil {
		return err
	}
	if shared != 1 {
		return ErrDenied
	}
	return nil
}

func (s *Store) AuthorizeSharedManager(ctx context.Context, user, workspace string) error {
	if narrowed(ctx) {
		return ErrDenied
	}
	if err := sharedWorkspace(ctx, s.db, workspace); err != nil {
		return err
	}
	return authorize(ctx, s.db, user, workspace, 3)
}

func (s *Store) Grants(ctx context.Context, user, workspace string) ([]Grant, error) {
	if err := sharedWorkspace(ctx, s.db, workspace); err != nil {
		return nil, err
	}
	if err := adminIn(ctx, s.db, user, workspace); err != nil {
		if err = authorize(ctx, s.db, user, workspace, 3); err != nil {
			return nil, err
		}
	}
	rows, err := s.db.QueryContext(ctx, `SELECT g.group_id,i.display_name,g.role FROM drive_grants g JOIN groups i ON i.id=g.group_id WHERE workspace=? ORDER BY i.display_name`, workspace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Grant{}
	for rows.Next() {
		var g Grant
		if err = rows.Scan(&g.GroupID, &g.Name, &g.Role); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}
func (s *Store) Grant(ctx context.Context, user, workspace, group, role string) error {
	if narrowed(ctx) {
		return ErrDenied
	}
	if role != "" && Rank(role) == 0 {
		return ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if err := sharedWorkspace(ctx, tx, workspace); err != nil {
			return err
		}
		// A manager has the right of their own and is asked for no confirmation.
		if err := authorize(ctx, tx, user, workspace, 3); errors.Is(err, ErrDenied) {
			if err := adminIn(ctx, tx, user, workspace); err != nil {
				return err
			}
			if err := s.confirmed(ctx); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if s.Multi() && role != "editor" {
			var managed bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_suite_groups WHERE workspace=? AND grp=?)`, workspace, group).Scan(&managed); err != nil {
				return err
			}
			if managed {
				return ErrDenied
			}
		}
		if role == "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM drive_grants WHERE workspace=? AND group_id=?`, workspace, group); err != nil {
				return err
			}
		} else {
			var known int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM groups WHERE id=? AND org_id=`+workspaceOrg("?"), group, workspace).Scan(&known); err != nil {
				return err
			}
			if known != 1 {
				return ErrInvalid // no such group in the workspace's org
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO drive_grants VALUES(?,?,?) ON CONFLICT(workspace,group_id) DO UPDATE SET role=excluded.role`, workspace, group, role); err != nil {
				return err
			}
		}
		return event(ctx, tx, user, "workspace.permission_changed", workspace+":"+group)
	})
}
func (s *Store) Quota(ctx context.Context, user, workspace string, quota int64) error {
	if err := s.singleTenant(); err != nil {
		return err
	}
	if quota < 1 {
		return ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if err := admin(ctx, tx, user); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE drive_workspaces SET quota=? WHERE id=?`, quota, workspace)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n != 1 {
			return cmp.Or(err, ErrInvalid)
		}
		return event(ctx, tx, user, "workspace.quota_changed", workspace)
	})
}
func parentOK(ctx context.Context, q queryer, workspace, parent string) error {
	if parent == "" {
		return nil
	}
	var n int
	err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_folders WHERE id=? AND workspace=? AND trashed=false`, parent, workspace).Scan(&n)
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrInvalid
	}
	return nil
}
func (s *Store) AddFolder(ctx context.Context, user, workspace, parent, name string) (Folder, error) {
	f := Folder{ID: uuid.NewString(), Workspace: workspace, Parent: parent, Name: name}
	if !ValidName(name) {
		return f, ErrInvalid
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := authorizeItem(ctx, tx, user, workspace, parent, "", 2); err != nil {
			return err
		}
		return s.addFolder(ctx, tx, user, f)
	})
	return f, err
}

// addFolder creates f once the caller has authorized it.
func (s *Store) addFolder(ctx context.Context, tx *sql.Tx, user string, f Folder) error {
	if err := plaintextOK(ctx, tx, f.Workspace); err != nil {
		return err
	}
	if err := parentOK(ctx, tx, f.Workspace, f.Parent); err != nil {
		return err
	}
	stored, mac, err := s.sealName(ctx, tx, "drive_folders", f.ID, f.Workspace, f.Name)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO drive_folders(id,workspace,parent,name,name_hmac) VALUES(?,?,?,?,?)`, f.ID, f.Workspace, f.Parent, stored, mac); err != nil {
		return restoreErr(err)
	}
	if err := change(ctx, tx, f.Workspace, "folder", f.ID); err != nil {
		return err
	}
	return event(ctx, tx, user, "folder.created", f.ID)
}

// authorizedRead authorizes user for workspace at need and runs read, in one read
// transaction: one pool connection, and a snapshot that dates from the authorization. Access
// removed before it starts is refused; a read already past it may finish.
func (s *Store) authorizedRead(ctx context.Context, user, workspace string, need int, read func(*sql.Tx) error) error {
	return s.readTransaction(ctx, func(tx *sql.Tx) error {
		if err := authorize(ctx, tx, user, workspace, need); err != nil {
			return err
		}
		return read(tx)
	})
}

// Folders lists a workspace's folders, authorized and read in one read transaction.
func (s *Store) Folders(ctx context.Context, user, workspace string, trashed bool) ([]Folder, error) {
	var out []Folder
	err := s.authorizedRead(ctx, user, workspace, 1, func(tx *sql.Tx) (err error) {
		out, err = s.queryFolders(ctx, tx, `workspace=? AND trashed=?`, workspace, trashed)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

const fileColumns = `f.id,f.workspace,f.parent,f.name,f.revision,f.trashed,v.size,v.digest,v.blob,v.sealed,v.created,` + versionMtime

// versionMtime reads a version's mtime, falling back to its creation time.
const versionMtime = `CASE v.mtime WHEN '' THEN v.created ELSE v.mtime END`

// scanFile reads fileColumns, the name still sealed: openFiles decrypts it.
func scanFile(row interface{ Scan(...any) error }) (File, error) {
	var f File
	err := row.Scan(&f.ID, &f.Workspace, &f.Parent, &f.Name, &f.Revision, &f.Trashed, &f.Size, &f.Digest, &f.Blob, &f.Sealed, &f.Modified, &f.Mtime)
	if errors.Is(err, sql.ErrNoRows) {
		return f, ErrDenied
	}
	return f, err
}

// openFiles decrypts the names scanFile read, through q once their rows are closed.
func (s *Store) openFiles(ctx context.Context, q queryer, files []File) error {
	n := s.wsNames(ctx, q)
	for i, f := range files {
		var err error
		if files[i].Name, err = n.open("drive_files", f.ID, f.Workspace, f.Name); err != nil {
			return err
		}
	}
	return nil
}

// scanOpenFile is one file of fileColumns from row, read through q, name decrypted.
func (s *Store) scanOpenFile(ctx context.Context, q queryer, row interface{ Scan(...any) error }) (File, error) {
	f, err := scanFile(row)
	if err != nil {
		return f, err
	}
	one := []File{f}
	err = s.openFiles(ctx, q, one)
	return one[0], err
}
func (s *Store) File(ctx context.Context, user, id string, need int) (File, error) {
	f, err := s.scanOpenFile(ctx, s.db, s.db.QueryRowContext(ctx, `SELECT `+fileColumns+` FROM (SELECT CAST(? AS TEXT) AS u) q JOIN drive_files f ON f.id=? JOIN drive_versions v ON v.file_id=f.id AND v.revision=f.revision WHERE `+sameOrg("q.u", "f.workspace"), user, id))
	if err != nil {
		return f, err
	}
	err = authorizeItem(ctx, s.db, user, f.Workspace, f.Parent, f.ID, need)
	return f, err
}

// Files lists a workspace's files, authorized and read in one read transaction.
func (s *Store) Files(ctx context.Context, user, workspace string, trashed bool) ([]File, error) {
	var out []File
	err := s.authorizedRead(ctx, user, workspace, 1, func(tx *sql.Tx) (err error) {
		out, err = s.queryFiles(ctx, tx, `f.workspace=? AND f.trashed=?`, workspace, trashed)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Publish makes a durably stored immutable blob visible. Caller owns that blob until success.
func (s *Store) Publish(ctx context.Context, user string, f File, v Version, expected int64) (File, error) {
	return s.publish(ctx, user, f, v, expected, "")
}

func (s *Store) publish(ctx context.Context, user string, f File, v Version, expected int64, session string) (File, error) {
	if !ValidName(f.Name) || v.Size < 0 || len(v.Digest) != 64 || v.Blob == "" {
		return f, ErrInvalid
	}
	var err error
	if v.Mtime, err = Mtime(v.Mtime); err != nil {
		return f, err
	}
	if f.ID == "" {
		f.ID = uuid.NewString()
	}
	v.FileID = f.ID
	v.Revision = expected + 1
	v.Created = time.Now().UTC().Format(time.RFC3339Nano)
	// An unknown workspace takes no turn; the transaction refuses it as before.
	var org sql.NullString
	if s.pg && s.Multi() && s.db.QueryRowContext(ctx, `SELECT org_id FROM drive_workspaces WHERE id=?`, f.Workspace).Scan(&org) == nil && org.Valid {
		release, err := orgTurn(ctx, org.String)
		if err != nil {
			return f, err
		}
		defer release()
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if session != "" {
			if s.pg && v.Size > 0 {
				// Acquire the quota advisory lock before deleting the upload reservation so
				// trigger updates to drive_org_usage_buckets always follow the quota lock.
				if err := lockWorkspaceQuotaScope(ctx, tx, f.Workspace); err != nil {
					return err
				}
			}
			// Replace the reservation with retained bytes atomically. The normal authorization
			// and grant checks still run; any refusal rolls the session and its segments back.
			// The receipt answers a repeated completion (completedUpload).
			if _, err := tx.ExecContext(ctx, `DELETE FROM drive_upload_segments WHERE session=?`, session); err != nil {
				return err
			}
			n, err := rowsAffected(tx.ExecContext(ctx, `DELETE FROM drive_upload_sessions WHERE id=? AND owner=? AND workspace=? AND received=size AND size=? AND completing>=?`, session, user, f.Workspace, v.Size, time.Now().Add(-completionClaim).Unix()))
			if err != nil || n != 1 {
				return cmp.Or(err, ErrConflict)
			}
			name, _, err := s.sealName(ctx, tx, "drive_upload_receipts", session, f.Workspace, f.Name)
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO drive_upload_receipts(session,owner,workspace,parent,name,file,revision,saved) VALUES(?,?,?,?,?,?,?,?)`, session, user, f.Workspace, f.Parent, name, f.ID, v.Revision, time.Now().Unix()); err != nil {
				return err
			}
		}
		return s.publishTX(ctx, tx, user, f, v, expected)
	})
	if err = s.settle(ctx, err, s.versionSaved(f.Workspace, v, session)); err != nil {
		return f, err
	}
	f.Revision = v.Revision
	f.Size = v.Size
	f.Digest = v.Digest
	f.Blob = v.Blob
	f.Sealed = v.Sealed
	f.Modified = v.Created
	f.Mtime = cmp.Or(v.Mtime, v.Created)
	return f, nil
}
func (s *Store) Versions(ctx context.Context, user, id string) ([]Version, error) {
	if _, err := s.File(ctx, user, id, 1); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT file_id,revision,blob,digest,size,created,sealed,`+versionMtime+` FROM drive_versions v WHERE file_id=? ORDER BY revision DESC`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Version{}
	for rows.Next() {
		var v Version
		if err = rows.Scan(&v.FileID, &v.Revision, &v.Blob, &v.Digest, &v.Size, &v.Created, &v.Sealed, &v.Mtime); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) SetTrash(ctx context.Context, user, id string, expected int64, trash bool) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var workspace string
		if err := tx.QueryRowContext(ctx, `SELECT workspace FROM drive_files WHERE id=?`, id).Scan(&workspace); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrDenied
			}
			return err
		}
		return setTrash(ctx, tx, user, id, workspace, expected, trash)
	})
}

// setTrash changes the file only while it is still in the workspace just authorized.
func setTrash(ctx context.Context, tx *sql.Tx, user, id, workspace string, expected int64, trash bool) error {
	var parent string
	if err := tx.QueryRowContext(ctx, `SELECT parent FROM drive_files WHERE id=?`, id).Scan(&parent); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		}
		return err
	}
	// Authorized through the parent without the file's own share, as a rename is: a file shared
	// on its own stays where its owner put it.
	if err := authorizeItem(ctx, tx, user, workspace, parent, "", 2); err != nil {
		return err
	}
	if !trash && parent != "" {
		// A file whose folder is still in the trash comes back at the workspace root.
		var live int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_folders WHERE id=? AND trashed=false`, parent).Scan(&live); err != nil {
			return err
		}
		if live == 0 {
			if err := authorizeItem(ctx, tx, user, workspace, "", "", 2); err != nil {
				return err
			}
		}
	}
	query := `UPDATE drive_files SET trashed=true,trashed_at=?,trash_batch=? WHERE id=? AND workspace=? AND revision=? AND trashed=false`
	args := []any{now(), uuid.NewString(), id, workspace, expected}
	if !trash {
		// A file whose folder is still in the trash comes back at the workspace root.
		query = `UPDATE drive_files SET trashed=false,trashed_at='',trash_batch='',parent=CASE WHEN parent='' OR EXISTS(SELECT 1 FROM drive_folders d WHERE d.id=drive_files.parent AND d.trashed=false) THEN parent ELSE '' END WHERE id=? AND workspace=? AND revision=? AND trashed=true`
		args = []any{id, workspace, expected}
	}
	res, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return restoreErr(err)
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return cmp.Or(err, ErrConflict)
	}
	if err := change(ctx, tx, workspace, "file", id); err != nil {
		return err
	}
	return event(ctx, tx, user, "file.trash_changed", id)
}
func (s *Store) RestoreVersion(ctx context.Context, user, id string, revision, expected int64) (File, error) {
	f, err := s.File(ctx, user, id, 2)
	if err != nil {
		return f, err
	}
	if f.Trashed {
		return f, ErrConflict
	}
	v := Version{FileID: id, Revision: expected + 1, Created: now()}
	// Read the old version inside the publish transaction: a purge cannot slip in between.
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT blob,digest,size,sealed FROM drive_versions WHERE file_id=? AND revision=?`, id, revision).Scan(&v.Blob, &v.Digest, &v.Size, &v.Sealed); err != nil {
			if err == sql.ErrNoRows {
				return ErrInvalid
			}
			return err
		}
		return s.publishTX(ctx, tx, user, f, v, expected)
	})
	if err != nil {
		return f, err
	}
	f.Revision, f.Size, f.Digest, f.Blob, f.Sealed, f.Modified, f.Mtime = v.Revision, v.Size, v.Digest, v.Blob, v.Sealed, v.Created, v.Created
	return f, nil
}
func (s *Store) Events(ctx context.Context, user string) ([]Event, error) {
	if err := admin(ctx, s.db, user); err != nil {
		return nil, err
	}
	org, err := adminOrg(ctx, s.db, user)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,user_id,action,resource,created FROM drive_events WHERE org_id=? ORDER BY created DESC LIMIT 200`, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		if err = rows.Scan(&e.ID, &e.User, &e.Action, &e.Resource, &e.Created); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) publishTX(ctx context.Context, tx *sql.Tx, user string, f File, v Version, expected int64) error {
	if expected == 0 {
		ctx = peerOp(ctx, peerAdd)
	}
	if err := authorizeItem(ctx, tx, user, f.Workspace, f.Parent, f.ID, 2); err != nil {
		return err
	}
	if err := parentOK(ctx, tx, f.Workspace, f.Parent); err != nil {
		return err
	}
	if err := s.fits(ctx, tx, f.Workspace, v.Size); err != nil {
		return err
	}
	if expected == 0 {
		stored, mac, err := s.sealName(ctx, tx, "drive_files", f.ID, f.Workspace, f.Name)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_files(id,workspace,parent,name,name_hmac,revision) VALUES(?,?,?,?,?,?)`, f.ID, f.Workspace, f.Parent, stored, mac, 1); err != nil {
			if uniqueViolation(err) {
				return errNameTaken
			}
			return err
		}
	} else {
		res, err := tx.ExecContext(ctx, `UPDATE drive_files SET revision=revision+1 WHERE id=? AND workspace=? AND parent=? AND revision=? AND trashed=false`, f.ID, f.Workspace, f.Parent, expected)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n != 1 {
			return cmp.Or(err, ErrConflict)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO drive_versions(file_id,revision,blob,digest,size,created,sealed,mtime) VALUES(?,?,?,?,?,?,?,?)`, v.FileID, v.Revision, v.Blob, v.Digest, v.Size, v.Created, v.Sealed, v.Mtime); err != nil {
		return err
	}
	if err := change(ctx, tx, f.Workspace, "file", f.ID); err != nil {
		return err
	}
	return event(ctx, tx, user, "file.version_created", f.ID)
}

// usedBytes is a workspace's quota usage: the plaintext size of every version row, the same
// rows a purge deletes, plus the ciphertext of the vaults charged to it and, for a My files,
// its owner's unreleased public links. Indexed by drive_files_workspace. ?1 is the workspace, so callers bind it once.
const usedBytes = `SELECT COALESCE((SELECT SUM(v.size) FROM drive_versions v JOIN drive_files f ON f.id=v.file_id WHERE f.workspace=?1),0)+` + vaultBytes + `+
(SELECT COALESCE(SUM(pl.size),0) FROM drive_public_links pl JOIN drive_personal_workspaces pw ON pw.owner=pl.owner JOIN drive_workspaces pww ON pww.id=pw.workspace AND pww.org_id=pl.org_id WHERE pw.workspace=?1 AND pl.released=0)`

// workspaceUsed is usedBytes as an expression of the workspace row w, for listings.
var workspaceUsed = "(" + strings.ReplaceAll(strings.TrimPrefix(usedBytes, "SELECT "), "?1", "w.id") + ")"

// vaultBytes is the ciphertext charged to workspace ?1: vault versions, live editor
// checkpoints, the reserved size of every open vault upload session and the CryptPad history
// of each room of its bindings: measured, plus admitted since (decision 9A).
const vaultBytes = `(SELECT COALESCE(SUM(vv.size),0) FROM drive_vault_versions vv JOIN drive_vaults va ON va.org_id=vv.org_id AND va.id=vv.vault_id WHERE va.workspace=?1)+
(SELECT COALESCE(SUM(x.checkpoint_size),0) FROM drive_vault_editor_blobs x JOIN drive_vault_bindings b USING(binding_id) JOIN drive_vaults va ON va.org_id=b.org_id AND va.id=b.vault_id WHERE va.workspace=?1 AND ` + liveCheckpointCharge + `)+
(SELECT COALESCE(SUM(u.size),0) FROM drive_vault_uploads u JOIN drive_vaults va ON va.org_id=u.org_id AND va.id=u.vault_id WHERE va.workspace=?1)+
(SELECT COALESCE(SUM(r.history_bytes+r.history_pending),0) FROM drive_vault_rooms r JOIN drive_vault_bindings b USING(binding_id) JOIN drive_vaults va ON va.org_id=b.org_id AND va.id=b.vault_id WHERE va.workspace=?1)`

// fits returns ErrQuota unless workspace can take extra more bytes of retained versions: its
// quota, or in multi-tenant mode its org's pool grant (pool.go).
func (s *Store) fits(ctx context.Context, q execQueryer, workspace string, extra int64) error {
	if err := plaintextOK(ctx, q, workspace); err != nil {
		return err
	}
	return quotaFits(ctx, q, workspace, extra, true, s.pg, false, true)
}

// moveFits checks bytes moving into workspace from another workspace of the same org: its
// quota in single-tenant mode, nothing in multi-tenant mode (the org's net change is 0).
func (s *Store) moveFits(ctx context.Context, q execQueryer, workspace string, extra int64) error {
	if err := plaintextOK(ctx, q, workspace); err != nil {
		return err
	}
	return quotaFits(ctx, q, workspace, extra, false, s.pg, false, true)
}

func uniqueViolation(err error) bool {
	return err != nil && (strings.Contains(err.Error(), "UNIQUE constraint failed") || strings.Contains(err.Error(), "(SQLSTATE 23505)"))
}
