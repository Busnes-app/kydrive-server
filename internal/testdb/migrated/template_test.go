package migrated_test

import (
	"database/sql"
	"errors"
	"reflect"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/testdb/migrated"
)

func TestSQLiteTemplateMatchesFreshStoreAndIsIsolated(t *testing.T) {
	t.Setenv("KY_TEST_POSTGRES_DSN", "")
	const staff = "5ea1f000-0000-4000-8000-000000000001"
	for _, tenancy := range []drive.Tenancy{{Mode: drive.TenancySingle}, {Mode: drive.TenancyMulti, StaffOrg: staff}} {
		t.Run(tenancy.Mode, func(t *testing.T) {
			clone := migrated.New(tenancy)
			a, b := testdb.Open(t, clone(t)), testdb.Open(t, clone(t))
			fresh := testdb.Config(t)
			fresh.Tenancy, fresh.StaffOrg = tenancy.Mode, tenancy.StaffOrg
			st, err := store.Open(t.Context(), fresh, testdb.Key)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			if got, want := catalogue(t, a), catalogue(t, testdb.Open(t, fresh)); !reflect.DeepEqual(got, want) {
				t.Fatalf("copied schema has %d entries, fresh schema has %d; catalogues must match", len(got), len(want))
			}
			if _, err := a.Exec(`INSERT INTO server_settings(key,value,updated_at) VALUES('test-only','a',CURRENT_TIMESTAMP)`); err != nil {
				t.Fatal(err)
			}
			var value string
			if err := b.QueryRow(`SELECT value FROM server_settings WHERE key='test-only'`).Scan(&value); !errors.Is(err, sql.ErrNoRows) {
				t.Fatalf("second fixture saw first fixture's change: %q, %v", value, err)
			}
		})
	}
}

func catalogue(t *testing.T, db *sql.DB) map[string]string {
	t.Helper()
	rows, err := db.Query(`SELECT name,sql FROM sqlite_schema WHERE sql IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	entries := map[string]string{}
	for rows.Next() {
		var name, ddl string
		if err := rows.Scan(&name, &ddl); err != nil {
			t.Fatal(err)
		}
		entries[name] = ddl
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return entries
}
