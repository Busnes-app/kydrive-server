package main

import (
	"database/sql"
	"errors"
	"os"

	"github.com/Busnes-app/kydrive-server/internal/qmark"
)

// restoreLedger opens the cell's live database, which KY_RESTORE_LEDGER_DSN names (a password
// never goes in an argument): bulk-restore takes the erasure fence there and reads the erasure
// ledger from it, and migrate-postgres holds that fence through an import. It must be the
// primary (backup.ReadLedger checks). required refuses an unset DSN; otherwise it returns nil.
func restoreLedger(required bool) (*sql.DB, error) {
	dsn := os.Getenv("KY_RESTORE_LEDGER_DSN")
	if dsn == "" {
		if required {
			return nil, errors.New("set KY_RESTORE_LEDGER_DSN to the cell's live KyDrive PostgreSQL primary: bulk-restore holds its erasure fence and applies its erasures before it writes anything")
		}
		return nil, nil
	}
	db, err := qmark.Open(dsn)
	if err != nil {
		return nil, errors.New("cannot open the erasure ledger database") // its error can quote the DSN
	}
	return db, nil
}
