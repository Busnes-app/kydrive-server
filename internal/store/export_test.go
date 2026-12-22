package store

import (
	"context"
	"time"
)

var (
	MigrationTables = migrationTables
	SchemaTables    = schemaTables
	SharedTables    = sharedTables
	OpenedTables    = openedTables
	CopiedTables    = copiedTables
	SnapshotHook    = &snapshotHook
)

// RequestPoolInUse is how many request-pool connections st has checked out.
func RequestPoolInUse(st Store) int { return st.(*SQLStore).db.Stats().InUse }

// PoolLimits are st's request-pool and replica-lock-pool connection limits (0: no lock pool).
func PoolLimits(st Store) (requests, locks int) {
	s := st.(*SQLStore)
	if s.locks != nil {
		locks = s.locks.Stats().MaxOpenConnections
	}
	return s.db.Stats().MaxOpenConnections, locks
}

// Sleep holds one request-pool connection for d.
func Sleep(ctx context.Context, st Store, d time.Duration) error {
	_, err := st.(*SQLStore).db.ExecContext(ctx, `SELECT pg_sleep(?)`, d.Seconds())
	return err
}
