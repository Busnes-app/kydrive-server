package drive

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"
)

// The restore fence (server_settings key RestoreFenceSetting) is held by a hosted bulk-restore
// on the cell's live database from before it reads the erasure ledger until its capsule is
// imported, or its lease expires. While it is held, the live cell completes no erasure the
// restore could miss: it records no new member erasure (drive_erasures; the account itself is
// closed at once, and the erasure stays with KyIdentity, whose feed the restored cell reads
// again from the start before it serves any org); it carries out no member erasure or org purge;
// and it reconciles no unresolved write (the restore's copies are recorded there too). An org
// deletion is still recorded at once, so the org is served no more; only its purge waits, and
// the restore, which reads the ledger again, leaves the org out. Once a restore is imported the
// fence stays (state imported): the live database is superseded, serves no org at all
// (orgServing) and is not opened again (open). If a lease lapses first, everything resumes,
// and the restore's copies, unreferenced on the live cell, are hidden by ReconcileWrites before
// any storage date in their org.
//
// The member-erasure recorder locks drive_erasures (ROW EXCLUSIVE, PostgreSQL) before it reads
// the fence, and the restore locks drive_erasures and drive_orgs (SHARE) to read the ledger
// after taking the fence, so every erasure and deletion is either recorded before the
// restore's read or refused (an erasure) or seen by a later read (a deletion).

// RestoreFenceSetting is the server_settings key of the restore fence: "<holder> <expires Unix
// ms> <held|imported>".
const RestoreFenceSetting = "restore_fence"

// ErrRestoreFenced refuses a change a bulk-restore holds the live cell's fence against.
var ErrRestoreFenced = errors.New("a bulk restore holds this cell's erasure fence")

// RestoreFence is a parsed fence.
type RestoreFence struct {
	Holder   string
	Expires  time.Time
	Imported bool
}

// Held reports whether the fence binds at now.
func (f RestoreFence) Held(now time.Time) bool {
	return f.Holder != "" && (f.Imported || now.Before(f.Expires))
}

func (f RestoreFence) String() string {
	state := "held"
	if f.Imported {
		state = "imported"
	}
	return f.Holder + " " + strconv.FormatInt(f.Expires.UnixMilli(), 10) + " " + state
}

// ParseRestoreFence parses a fence value; an empty one is no fence.
func ParseRestoreFence(v string) (RestoreFence, error) {
	if v == "" {
		return RestoreFence{}, nil
	}
	parts := strings.Fields(v)
	if len(parts) != 3 || parts[0] == "" || (parts[2] != "held" && parts[2] != "imported") {
		return RestoreFence{}, errors.New("malformed restore fence")
	}
	ms, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return RestoreFence{}, errors.New("malformed restore fence")
	}
	return RestoreFence{Holder: parts[0], Expires: time.UnixMilli(ms), Imported: parts[2] == "imported"}, nil
}

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ReadRestoreFence reads the fence through q (a transaction, to decide inside it).
func ReadRestoreFence(ctx context.Context, q queryRower) (RestoreFence, error) {
	var v string
	err := q.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key=?`, RestoreFenceSetting).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return RestoreFence{}, nil
	}
	if err != nil {
		return RestoreFence{}, err
	}
	return ParseRestoreFence(v)
}

// restoreFenced reports whether the fence binds now, read through q.
func (s *Store) restoreFenced(ctx context.Context, q queryRower) (bool, error) {
	f, err := ReadRestoreFence(ctx, q)
	return err == nil && f.Held(s.now()), err
}

// lockForRecord takes, on PostgreSQL, the lock a recorder of table holds before it reads the
// fence, so a restore's ledger read (SHARE) waits for it or it sees the fence.
func lockForRecord(ctx context.Context, tx *sql.Tx, pg bool, table string) error {
	if !pg {
		return nil // SQLite serialises writers; hosted cells are PostgreSQL
	}
	_, err := tx.ExecContext(ctx, `LOCK TABLE `+table+` IN ROW EXCLUSIVE MODE`)
	return err
}

// RecordErasureFenced is for the recorder of member erasures (store.EraseDirectoryUser): in
// its transaction, it locks drive_erasures and reports whether the fence binds, in which case
// the erasure must not be recorded.
func RecordErasureFenced(ctx context.Context, tx *sql.Tx, pg bool, now time.Time) (bool, error) {
	if err := lockForRecord(ctx, tx, pg, "drive_erasures"); err != nil {
		return false, err
	}
	f, err := ReadRestoreFence(ctx, tx)
	return err == nil && f.Held(now), err
}
