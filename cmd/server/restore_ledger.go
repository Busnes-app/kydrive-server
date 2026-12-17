package main

import (
	"context"
	"errors"
	"os"

	"github.com/Busnes-app/kydrive-server/internal/backup"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
)

// restoreLedger reads the cell's erasure ledger from its live database, which
// KY_RESTORE_LEDGER_DSN names (read only; a password never goes in an argument).
// bulk-restore refuses without it, so it never brings back data erased since the capsule.
func restoreLedger(ctx context.Context) (*backup.Ledger, error) {
	dsn := os.Getenv("KY_RESTORE_LEDGER_DSN")
	if dsn == "" {
		return nil, errors.New("set KY_RESTORE_LEDGER_DSN to the cell's live KyDrive PostgreSQL database: bulk-restore applies its erasures before it writes anything")
	}
	db, err := qmark.Open(dsn)
	if err != nil {
		return nil, errors.New("cannot open the erasure ledger database") // its error can quote the DSN
	}
	defer db.Close()
	return backup.ReadLedger(ctx, db)
}
