package main

import (
	"context"
	"database/sql"
	"errors"
	"os"

	"github.com/Busnes-app/kydrive-server/internal/backup"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
)

// restoreLedger opens the cell's live database, which KY_RESTORE_LEDGER_DSN names (a password
// never goes in an argument), for bulk-restore to read the erasure ledger from: first, before
// each copy and inside each repoint. It must be the primary (backup.ReadLedger checks).
// bulk-restore refuses without it, so it never brings back data erased since the capsule.
func restoreLedger() (backup.LedgerReader, *sql.DB, error) {
	dsn := os.Getenv("KY_RESTORE_LEDGER_DSN")
	if dsn == "" {
		return nil, nil, errors.New("set KY_RESTORE_LEDGER_DSN to the cell's live KyDrive PostgreSQL primary: bulk-restore applies its erasures before it writes anything")
	}
	db, err := qmark.Open(dsn)
	if err != nil {
		return nil, nil, errors.New("cannot open the erasure ledger database") // its error can quote the DSN
	}
	return func(ctx context.Context) (*backup.Ledger, error) { return backup.ReadLedger(ctx, db) }, db, nil
}
