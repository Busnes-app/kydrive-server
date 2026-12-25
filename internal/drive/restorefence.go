package drive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	sqlitedriver "modernc.org/sqlite"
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

// ErrMalformedRestoreFence is a fence value that was read and is not well-formed.
var ErrMalformedRestoreFence = errors.New("malformed restore fence")

// A fence value is well-formed when it is empty (no fence) or exactly "<holder> <expires>
// <state>": holder lowercase letters, digits and hyphens (a restore's UUID), expires 1 to 18
// decimal digits (Unix ms), state held or imported, one space between each. ParseRestoreFence
// and fenceServes are this one definition in Go and in SQL; a cell serves only with no fence
// or a well-formed held one (TestRestoreFenceDefinitionsAgree).
var fenceForm = regexp.MustCompile(`^([a-z0-9-]+) ([0-9]{1,18}) (held|imported)$`)

// ParseRestoreFence parses a fence value; an empty one is no fence. Anything else not
// well-formed is ErrMalformedRestoreFence.
func ParseRestoreFence(v string) (RestoreFence, error) {
	if v == "" {
		return RestoreFence{}, nil
	}
	m := fenceForm.FindStringSubmatch(v)
	if m == nil {
		return RestoreFence{}, ErrMalformedRestoreFence
	}
	ms, err := strconv.ParseInt(m[2], 10, 64) // 18 digits always fit
	if err != nil {
		return RestoreFence{}, ErrMalformedRestoreFence
	}
	return RestoreFence{Holder: m[1], Expires: time.UnixMilli(ms), Imported: m[3] == "imported"}, nil
}

// fenceServes is SQL true when fence value v (an SQL expression, never NULL) lets the cell
// serve: empty, or well-formed and held. It uses only replace and LIKE, alike on SQLite and
// PostgreSQL: removing every allowed character must leave exactly the two separating spaces,
// and removing the digits must leave the second space right after the first.
func fenceServes(v string) string {
	strip := func(v, chars string) string {
		for _, c := range chars {
			v = `replace(` + v + `,'` + string(c) + `','')`
		}
		return v
	}
	// Bytewise on both: "C" is PostgreSQL's, and SQLite's is registered below, so a column or
	// database collation that ignores case or accents never changes the answer.
	v = `(` + v + ` COLLATE "C")`
	digits := strip(v, "0123456789")
	return `(` + v + `='' OR (` + strip(digits, "abcdefghijklmnopqrstuvwxyz-") + `='  ' AND ` + v + ` LIKE '% held' AND ` + v + ` NOT LIKE ' %' AND ` + v + ` NOT LIKE '%  %' AND ` +
		digits + ` LIKE '%  held' AND ` + v + ` NOT LIKE '% ___________________% held'))`
}

// SQLite has no "C" collation of its own; this one is bytewise, as SQLite's BINARY and
// PostgreSQL's "C", for every connection opened after init.
func init() { sqlitedriver.MustRegisterCollationUtf8("C", strings.Compare) }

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

// refuseSuperseded refuses a database that a bulk restore superseded: it is never served again. A
// fence that cannot be read or parsed may be one that says so, so it refuses too.
func refuseSuperseded(ctx context.Context, q queryRower) error {
	f, err := ReadRestoreFence(ctx, q)
	if errors.Is(err, ErrMalformedRestoreFence) {
		return fmt.Errorf("drive: the restore fence (server_settings key %q) is malformed. "+
			"If a bulk restore of this cell was imported, this database is superseded: serve the restored one. "+
			"If none was imported and none is running, delete that server_settings row and start again", RestoreFenceSetting)
	}
	if err != nil {
		return fmt.Errorf("drive: cannot read the restore fence (server_settings key %q): %w; try again, and check the database", RestoreFenceSetting, err)
	}
	if f.Imported {
		return errors.New("drive: a bulk restore superseded this database; serve the restored one")
	}
	return nil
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
