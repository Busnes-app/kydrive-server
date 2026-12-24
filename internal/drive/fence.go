package drive

import (
	"cmp"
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

// ErrFenceUsed refuses the label of an earlier fence: a database fenced for one restore, backed up in
// use and restored again carries that label, and its sessions are old again.
var ErrFenceUsed = errors.New("the database was used after that fence")

// FenceStands is nil while nothing happened to this database since its fence f, so that the same
// restore need not be fenced again. A fence leaves no session, live link or service token, and the
// lists of KyIdentity to be read from the start.
func FenceStands(ctx context.Context, q queryer, f RestoredFence) error {
	var sessions, links, tokens, reading int
	var last string
	if err := q.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM sessions),(SELECT COUNT(*) FROM drive_devices WHERE revoked_at=0),(SELECT COUNT(*) FROM drive_service_tokens),
(SELECT COUNT(*) FROM server_settings WHERE key=?),(SELECT COALESCE(MAX(created),'') FROM drive_events WHERE action NOT LIKE 'platform.%')`, RestoreReplaySetting).
		Scan(&sessions, &links, &tokens, &reading, &last); err != nil {
		return err
	}
	at, err := time.Parse(time.RFC3339Nano, last)
	if err != nil && last != "" {
		return err
	}
	if sessions+links+tokens > 0 || reading == 0 || at.After(f.At) {
		return fmt.Errorf("%w: sessions %d, linked devices %d, service tokens %d, newest activity %s", ErrFenceUsed, sessions, links, tokens, cmp.Or(last, "none"))
	}
	return nil
}

// RecordRestoredFence stores f and writes it, with report, to the platform log.
func RecordRestoredFence(ctx context.Context, tx *sql.Tx, f RestoredFence, report string) error {
	v, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`, RestoredFenceSetting, string(v), f.At.UTC()); err != nil {
		return err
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
func OtherSessions(ctx context.Context, tx *sql.Tx, app string) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT COALESCE(usename,'?'),COUNT(*) FROM pg_stat_activity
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

// restoredTables are the grants a fence ends, by what an operator calls them.
var restoredTables = []struct{ name, table string }{
	{"sessions", "sessions"}, {"computers and phones", "drive_devices WHERE revoked_at=0"}, {"service tokens", "drive_service_tokens"},
	{"sharing links", "drive_links"}, {"public links", "drive_public_links"}, {"unfinished uploads", "drive_upload_sessions"},
	{"unfinished encrypted uploads", "drive_vault_uploads"},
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

// WitnessGroups are the encrypted folders by what the witness says about them, as "<org>/<folder>".
type WitnessGroups struct {
	Agree  int
	Ahead  []string // the witness has seen something this database lacks
	Unsure []string // no answer, or none that can be checked
}

// CompareWithWitness asks the witness about each folder's members and files. db may be read-only;
// it has this release's schema. A witness ahead proves a restore: a server commits a change before
// any device forwards its receipt.
func CompareWithWitness(ctx context.Context, db *sql.DB, in VaultSelfCheckInput) (g WitnessGroups, err error) {
	s := &Store{db: db, pg: qmark.Is(db), now: time.Now}
	var mu sync.Mutex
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
				ahead, err := s.witnessAhead(ctx, v[0], v[1], in)
				mu.Lock()
				defer mu.Unlock()
				switch name := v[0] + "/" + v[1]; {
				case err != nil:
					g.Unsure = append(g.Unsure, name)
				case ahead:
					g.Ahead = append(g.Ahead, name)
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

// witnessAhead reports whether the witness's member list is another or newer than the folder's, or
// its files are (checkVaultFeed).
func (s *Store) witnessAhead(ctx context.Context, org, id string, in VaultSelfCheckInput) (bool, error) {
	head, _, err := vaultHead(ctx, s.db, org, id)
	if err != nil {
		return false, err
	}
	cp, err := in.Fetch(ctx, head.Log)
	switch {
	case errors.Is(err, vault.ErrMissing): // it never got a receipt
	case err != nil:
		return false, err
	case cp.Head.Log != head.Log || vault.VerifyCheckpoint(in.Witness, cp, cp.Head, s.nowTime()) != nil:
		return false, errCheckpoint
	case cp.Head.Sequence > head.Sequence || cp.Head.Sequence == head.Sequence && cp.Head.Hash != head.Hash:
		return true, nil
	}
	v, err := s.checkVaultFeed(ctx, org, id, in, false)
	return v.divergent, err
}
