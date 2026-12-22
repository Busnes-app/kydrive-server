package backup

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
)

// fenceLease is how long a restore fence binds without renewal. bulk-restore renews it before
// every copy and at its end, migrate-postgres at the start and end of the import; a lease that
// lapses aborts the restore (its copies are hidden) and releases the live cell's erasures.
var fenceLease = 2 * time.Hour

// errFenceLapsed: this restore's fence expired, or another restore holds the cell.
var errFenceLapsed = errors.New("the restore fence lapsed")

// updateFence reads the live cell's fence under a row lock and writes what next returns. On
// PostgreSQL every transaction is serializable, so a concurrent writer can end it with a
// serialization failure or a deadlock: like the store's transactions it is then run again
// (qmark.Retry), which next allows, as it only decides from the fence it is given.
func updateFence(ctx context.Context, live *sql.DB, next func(drive.RestoreFence, time.Time) (drive.RestoreFence, error)) error {
	return qmark.Retry(ctx, func() error { return updateFenceOnce(ctx, live, next) })
}

// fenceError names what failed and the PostgreSQL error code, never the server's message or
// connection details. The code also lets qmark.Retry see a serialization failure.
func fenceError(what string, err error) error {
	if code := qmark.SQLState(err); code != "" {
		return fmt.Errorf("restore fence: %s (SQLSTATE %s)", what, code)
	}
	return errors.New("restore fence: " + what)
}

// testFencePause, set only by tests, runs inside the transaction after its first statement.
var testFencePause func(live *sql.DB)

func updateFenceOnce(ctx context.Context, live *sql.DB, next func(drive.RestoreFence, time.Time) (drive.RestoreFence, error)) error {
	tx, err := live.BeginTx(ctx, nil)
	if err != nil {
		return fenceError("cannot open a transaction on the ledger database", err)
	}
	defer tx.Rollback()
	now := time.Now()
	if _, err := tx.ExecContext(ctx, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,'',?) ON CONFLICT(key) DO NOTHING`, drive.RestoreFenceSetting, now.UTC()); err != nil {
		return fenceError("cannot write the ledger database", err)
	}
	if testFencePause != nil {
		testFencePause(live)
	}
	var v string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM server_settings WHERE key=? FOR UPDATE`, drive.RestoreFenceSetting).Scan(&v); err != nil {
		return fenceError("cannot read the ledger database", err)
	}
	cur, err := drive.ParseRestoreFence(v)
	if err != nil {
		return err
	}
	f, err := next(cur, now)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE server_settings SET value=?,updated_at=? WHERE key=?`, f.String(), now.UTC(), drive.RestoreFenceSetting); err != nil {
		return fenceError("cannot write the ledger database", err)
	}
	if err := tx.Commit(); err != nil {
		return fenceError("cannot commit to the ledger database", err)
	}
	return nil
}

// acquireFence takes the cell's fence for holder: refused while another restore holds it, or
// once a restore was imported (that database is superseded).
func acquireFence(ctx context.Context, live *sql.DB, holder string) error {
	return updateFence(ctx, live, func(cur drive.RestoreFence, now time.Time) (drive.RestoreFence, error) {
		if cur.Imported {
			return cur, errors.New("bulk restore: a restore was already imported from this cell's database; it is superseded")
		}
		if cur.Held(now) && cur.Holder != holder {
			return cur, errors.New("bulk restore: another restore holds this cell's fence")
		}
		return drive.RestoreFence{Holder: holder, Expires: now.Add(fenceLease)}, nil
	})
}

// renewFence extends holder's lease; errFenceLapsed if it is no longer held by holder.
func renewFence(ctx context.Context, live *sql.DB, holder string) error {
	return updateFence(ctx, live, func(cur drive.RestoreFence, now time.Time) (drive.RestoreFence, error) {
		if cur.Holder != holder || cur.Imported || !cur.Held(now) {
			return cur, errFenceLapsed
		}
		cur.Expires = now.Add(fenceLease)
		return cur, nil
	})
}

// markImported records that holder's restore was imported: the fence then binds for good.
func markImported(ctx context.Context, live *sql.DB, holder string) error {
	return updateFence(ctx, live, func(cur drive.RestoreFence, now time.Time) (drive.RestoreFence, error) {
		if cur.Holder != holder || cur.Imported || !cur.Held(now) {
			return cur, errFenceLapsed
		}
		cur.Imported = true
		return cur, nil
	})
}

// ledgerHash names a ledger, so the import can tell it is the one the restore applied last.
func ledgerHash(l *Ledger) string {
	raw, _ := json.Marshal(l)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// BeginImport is migrate-postgres's side of the fence, for an opened directory a bulk-restore
// left (its data directory is dataDir). It renews the restore's fence and checks the live
// ledger is still the one the restore applied last; the erasures the fence holds back are
// applied by the restored cell, which reads KyIdentity's erasures from the start. finish, after
// the import commits, records the restore imported. It returns a nil finish for a data
// directory no bulk-restore left.
func BeginImport(ctx context.Context, dataDir string, live *sql.DB) (finish func(context.Context) error, err error) {
	j, err := readRestoreJournal(filepath.Dir(dataDir))
	if err != nil || j.Fence == "" {
		return nil, err
	}
	if j.Aborted {
		return nil, errors.New("import: this bulk restore was aborted; open the capsule again")
	}
	if !j.Finished {
		return nil, errors.New("import: bulk-restore has not finished on this opened directory; run it again first")
	}
	if live == nil {
		return nil, errors.New("import: set KY_RESTORE_LEDGER_DSN to the cell's live primary: the restore's erasure fence must hold through the import")
	}
	if err := renewFence(ctx, live, j.Fence); err != nil {
		return nil, errors.New("import: the restore fence lapsed; erasures may have resumed. Open the capsule again and rerun bulk-restore")
	}
	l, err := ReadLedger(ctx, live)
	if err != nil {
		return nil, err
	}
	if ledgerHash(l) != j.Ledger {
		return nil, errors.New("import: the erasure ledger changed since bulk-restore finished; run bulk-restore again first")
	}
	return func(ctx context.Context) error {
		if err := markImported(ctx, live, j.Fence); err != nil {
			return errors.New("import: the restore fence lapsed during the import; drop the imported database, open the capsule again and rerun bulk-restore")
		}
		return nil
	}, nil
}
