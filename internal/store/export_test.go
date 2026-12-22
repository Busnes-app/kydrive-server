package store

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
