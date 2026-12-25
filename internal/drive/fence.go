package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// A hosted PostgreSQL that was restored holds sessions, devices, members and report numbers from
// the backup's time. fence-restored-database (cmd/server/fence.go) ends or closes all of them in one
// transaction (store.FenceRestored) before a server runs on it. This file is what it reads.

// RestoredFenceSetting is the server_settings key of the last restore fenced here (RestoredFence).
const RestoredFenceSetting = "restored_database"

// RestoredFence names one restore of this database, how its need was shown and when it was fenced.
type RestoredFence struct {
	Restore  string    `json:"restore"` // the operator's name for it, as the backup's label
	Reason   string    `json:"reason"`
	Evidence string    `json:"evidence"`
	At       time.Time `json:"at"`
}

// ReadRestoredFence returns the last one, or nil.
func ReadRestoredFence(ctx context.Context, q queryer) (*RestoredFence, error) {
	var v string
	err := q.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key=?`, RestoredFenceSetting).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f RestoredFence
	if err := json.Unmarshal([]byte(v), &f); err != nil {
		return nil, fmt.Errorf("server_settings key %q: %w", RestoredFenceSetting, err)
	}
	return &f, nil
}

// restoredFenceMark is the server_settings key that says that nothing used the database since its last
// fence: its value is that restore. Every start of a server, and every command that opens the
// database as one does, deletes it before anything else (ForgetFenceMark).
const restoredFenceMark = "restored_database_unused"

// ErrFenceUsed refuses the label of an earlier fence: a database fenced for one restore, backed up in
// use and restored again carries that label, and its sessions are old again.
var ErrFenceUsed = errors.New("the database was used after that fence")

// ForgetFenceMark deletes the mark from a database that may still be empty.
func ForgetFenceMark(ctx context.Context, db *sql.DB) error {
	there := `SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE name='server_settings')`
	if qmark.Is(db) {
		there = `SELECT to_regclass('server_settings') IS NOT NULL`
	}
	var ok bool
	if err := db.QueryRowContext(ctx, there).Scan(&ok); err != nil || !ok {
		return err
	}
	_, err := db.ExecContext(ctx, `DELETE FROM server_settings WHERE key=?`, restoredFenceMark)
	return err
}

// FenceStands is nil if the mark of the fence f is there, so that the same restore need not be
// fenced again.
func FenceStands(ctx context.Context, q queryer, f RestoredFence) error {
	var there bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM server_settings WHERE key=? AND value=?)`, restoredFenceMark, f.Restore).Scan(&there)
	if err == nil && !there {
		err = ErrFenceUsed
	}
	return err
}

// RecordRestoredFence stores f and its mark, holds the clean-up of files that no row names, and writes f, with report, to the platform log.
func RecordRestoredFence(ctx context.Context, tx *sql.Tx, f RestoredFence, report string) error {
	v, err := json.Marshal(f)
	if err != nil {
		return err
	}
	for key, value := range map[string]string{RestoredFenceSetting: string(v), restoredFenceMark: f.Restore, filesHeldSetting: f.Restore} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, key, value, f.At.UTC()); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO drive_events(id,user_id,action,resource,created,org_id) VALUES(?,?,?,?,?,NULL)`,
		uuid.NewString(), "system:operator-cli", "platform.restore_fenced", string(v)+" "+report, now())
	return err
}

// AdvanceRestoredReports is AdvanceReportSeqs inside the fence's transaction.
func (s *Store) AdvanceRestoredReports(ctx context.Context, tx *sql.Tx) (int64, error) {
	return advanceReportSeqs(ctx, tx, s.nowTime())
}

// OtherSessions names who else is connected to this PostgreSQL database: user and count, "" for
// nobody. Those of the session named app are left out.
func OtherSessions(ctx context.Context, q RowsQueryer, app string) (string, error) {
	rows, err := q.QueryContext(ctx, `SELECT COALESCE(usename,'?'),COUNT(*) FROM pg_stat_activity
WHERE datname=current_database() AND usesysid IS NOT NULL AND pid<>pg_backend_pid() AND application_name IS DISTINCT FROM ? GROUP BY 1 ORDER BY 1`, app)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var user string
		var n int
		if err := rows.Scan(&user, &n); err != nil {
			return "", err
		}
		out = append(out, fmt.Sprintf("%s (%d)", user, n))
	}
	return strings.Join(out, ", "), rows.Err()
}

// SchemaVersions is the drive schema db has and the one this release knows.
func SchemaVersions(ctx context.Context, db *sql.DB) (have, known int, err error) {
	err = db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM drive_schema`).Scan(&have)
	return have, len(schema), err
}

// CheckRestored refuses, without writing, what opening the database as t under key would refuse: another
// deployment key, staff org or tenancy, and a database that a bulk restore superseded. Opening finds
// that out only once the schema is changed.
func CheckRestored(ctx context.Context, db *sql.DB, key []byte, t Tenancy) error {
	want, err := keyFingerprint(key)
	if err != nil {
		return err
	}
	if err := sameKey(ctx, db, want); err != nil {
		return err
	}
	var mode, staff string
	if err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT value FROM server_settings WHERE key='tenancy_mode'),''),COALESCE((SELECT value FROM server_settings WHERE key='staff_org'),'')`).Scan(&mode, &staff); err != nil {
		return err
	}
	if mode != t.Mode {
		return fmt.Errorf("this database is %s-tenant and this server is configured %s-tenant", mode, t.Mode)
	}
	if staff != t.StaffOrg {
		return fmt.Errorf("this database's staff org is %s, not %s", staff, t.StaffOrg)
	}
	return refuseSuperseded(ctx, db)
}

// restoredTables are the grants a fence ends, by what an operator calls them.
var restoredTables = []struct{ name, table string }{
	{"sessions", "sessions"}, {"computers and phones", "drive_devices WHERE revoked_at=0"}, {"app passwords", "drive_app_passwords"}, {"service tokens", "drive_service_tokens"},
	{"sharing links", "drive_links"}, {"public links", "drive_public_links"}, {"unfinished uploads", "drive_upload_sessions"},
	{"unfinished encrypted uploads", "drive_vault_uploads"}, {"group memberships", "group_members"},
}

// RestoredReport is what a fence would end or close.
type RestoredReport struct {
	Schema, Known int
	Cells         []string // the cells this database served
	Customers     int      // orgs but the staff's, and not deleted
	LastEvent     string   // the newest activity, for comparison with the time of the backup
	Ends          []string // "<count> <what>"
	Folders       int
	Fence         *RestoredFence // the last one
	Used          error          // ErrFenceUsed if the database was used after it
}

// ReadRestoredReport reads it without writing, so that it also works on a read-only session.
func ReadRestoredReport(ctx context.Context, db *sql.DB) (r RestoredReport, err error) {
	if r.Schema, r.Known, err = SchemaVersions(ctx, db); err != nil {
		return r, err
	}
	if r.Cells, err = column(ctx, db, `SELECT cell FROM drive_cells ORDER BY cell`); err != nil {
		return r, err
	}
	if err = db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM drive_orgs WHERE seeded=0 AND status<>'deleted'),(SELECT COUNT(*) FROM drive_vaults),(SELECT COALESCE(MAX(created),'') FROM drive_events)`).
		Scan(&r.Customers, &r.Folders, &r.LastEvent); err != nil {
		return r, err
	}
	for _, t := range restoredTables {
		var n int
		if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+t.table).Scan(&n); err != nil {
			return r, err
		}
		r.Ends = append(r.Ends, fmt.Sprintf("%d %s", n, t.name))
	}
	if r.Fence, err = ReadRestoredFence(ctx, db); err != nil || r.Fence == nil {
		return r, err
	}
	if err = FenceStands(ctx, db, *r.Fence); errors.Is(err, ErrFenceUsed) {
		r.Used, err = err, nil
	}
	return r, err
}

// MaxFenceSkew is how far the clocks a fence goes by may be from this one's: its time decides which
// of the witness's answers are later than the restore, and the new report numbers count from it.
const MaxFenceSkew = 5 * time.Second

// DatabaseSkew is how far the PostgreSQL server's clock is ahead of this one's; 0 on SQLite.
func DatabaseSkew(ctx context.Context, db *sql.DB) (time.Duration, error) {
	if !qmark.Is(db) {
		return 0, nil
	}
	var ms int64
	before := time.Now()
	err := db.QueryRowContext(ctx, `SELECT CAST(EXTRACT(EPOCH FROM clock_timestamp())*1000 AS BIGINT)`).Scan(&ms)
	return skew(before, time.UnixMilli(ms), time.Now()), err
}

// skew is how far another clock is ahead that showed at between before and after.
func skew(before, at, after time.Time) time.Duration {
	switch before = before.Truncate(time.Millisecond); {
	case at.Before(before):
		return at.Sub(before)
	case at.After(after):
		return at.Sub(after)
	}
	return 0
}

// WitnessGroups are the encrypted folders by what the witness says about them, as "<org>/<folder>".
type WitnessGroups struct {
	Agree    int
	Ahead    []string       // it signed a later state than this database has: that is what a restore looks like
	Conflict []string       // it signed another history, or forgot a part it had: something is wrong, but not proof
	Unsure   []string       // it has nothing about the folder, gave no answer, or none that can be checked
	Clock    *time.Duration // how far the witness's clock is ahead of this one's; nil if it signed nothing
}

// CompareWithWitness asks the witness about each folder's members and files. db may be read-only;
// it has this release's schema. A witness ahead proves a restore: a server commits a change before
// any device forwards its receipt. Any other difference has more than one possible cause.
func CompareWithWitness(ctx context.Context, db *sql.DB, in VaultSelfCheckInput) (g WitnessGroups, err error) {
	// A witness as far ahead as it may be has not signed in the future.
	s := &Store{db: db, pg: qmark.Is(db), now: func() time.Time { return time.Now().Add(MaxFenceSkew) }}
	var mu sync.Mutex
	fetch := in.Fetch
	in.Fetch = func(ctx context.Context, log string) (vault.Checkpoint, error) {
		before := time.Now()
		cp, err := fetch(ctx, log)
		after := time.Now()
		if err == nil && vault.VerifyHistoricalCheckpoint(in.Witness, cp, cp.Head) == nil {
			d := skew(before, time.UnixMilli(cp.IssuedMS), after)
			mu.Lock()
			if g.Clock == nil || d.Abs() > g.Clock.Abs() {
				g.Clock = &d
			}
			mu.Unlock()
		}
		return cp, err
	}
	for org, id := "", ""; ; {
		page, err := s.vaultPage(ctx, org, id)
		if err != nil {
			return g, err
		}
		sem := make(chan struct{}, selfCheckParallelism)
		var wg sync.WaitGroup
		for _, v := range page {
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				state, err := s.askWitness(ctx, v[0], v[1], in)
				mu.Lock()
				defer mu.Unlock()
				name := v[0] + "/" + v[1]
				switch {
				case state == witnessAhead:
					g.Ahead = append(g.Ahead, name)
				case state == witnessConflict:
					g.Conflict = append(g.Conflict, name)
				case err != nil || state == witnessSilent:
					g.Unsure = append(g.Unsure, name)
				default:
					g.Agree++
				}
			})
		}
		wg.Wait()
		if err := ctx.Err(); err != nil {
			return g, err
		}
		if len(page) < selfCheckPage {
			return g, nil
		}
		org, id = page[len(page)-1][0], page[len(page)-1][1]
	}
}

type witnessState int

const (
	witnessSilent witnessState = iota // it knows neither the members nor the files
	witnessAgrees
	witnessConflict
	witnessAhead
)

// askWitness compares the folder's member list and its files (checkVaultFeed) with the witness. A
// later signed state of either counts, whatever is wrong with the other.
func (s *Store) askWitness(ctx context.Context, org, id string, in VaultSelfCheckInput) (witnessState, error) {
	members, err := s.membersAtWitness(ctx, org, id, in)
	if err != nil || members == witnessAhead {
		return members, err
	}
	files, err := s.checkVaultFeed(ctx, org, id, in, false)
	switch {
	case err != nil:
		return witnessSilent, err
	case files.later:
		return witnessAhead, nil
	case files.divergent:
		return witnessConflict, nil
	case files.skipped:
		return witnessSilent, nil
	}
	return members, nil
}

func (s *Store) membersAtWitness(ctx context.Context, org, id string, in VaultSelfCheckInput) (witnessState, error) {
	head, _, err := vaultHead(ctx, s.db, org, id)
	if err != nil {
		return witnessSilent, err
	}
	cp, err := in.Fetch(ctx, head.Log)
	switch {
	case errors.Is(err, vault.ErrMissing):
		return witnessSilent, nil // no browser has forwarded a receipt yet, or it lost what it had
	case err != nil:
		return witnessSilent, err
	case cp.Head.Log != head.Log || vault.VerifyCheckpoint(in.Witness, cp, cp.Head, s.nowTime()) != nil:
		return witnessSilent, errCheckpoint
	case cp.Head.Sequence > head.Sequence:
		return witnessAhead, nil
	}
	have := head.Hash
	if cp.Head.Sequence < head.Sequence {
		record, err := vaultRecordAt(ctx, s.db, org, id, cp.Head.Sequence)
		if err != nil {
			return witnessSilent, err
		}
		have = record.Link().Hash()
	}
	if cp.Head.Hash != have {
		return witnessConflict, nil
	}
	return witnessAgrees, nil
}
