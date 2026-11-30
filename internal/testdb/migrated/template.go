// Package migrated supplies isolated, fully migrated SQLite fixtures.
package migrated

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store/migrations"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	_ "modernc.org/sqlite"
)

// Single clones the single-tenant SQLite template or returns an empty PostgreSQL schema.
// Open the returned database with testdb.Key.
var Single = New(drive.Tenancy{Mode: drive.TenancySingle})

// New creates a fixture function for a fixed tenancy. Keep it at package scope so
// the SQLite template is migrated once. PostgreSQL schemas are still migrated by each caller.
func New(tenancy drive.Tenancy) func(*testing.T) config.DatabaseConfig {
	load := sync.OnceValues(func() ([]byte, error) { return migrateTemplate(tenancy) })
	return func(t *testing.T) config.DatabaseConfig {
		t.Helper()
		cfg := testdb.Config(t)
		cfg.Tenancy, cfg.StaffOrg, cfg.Cells = tenancy.Mode, tenancy.StaffOrg, tenancy.Cells
		if cfg.Driver == "sqlite" {
			data, err := load()
			if err != nil {
				t.Fatalf("migrate SQLite test template: %v", err)
			}
			if err := os.WriteFile(cfg.DSN, data, 0600); err != nil {
				t.Fatalf("copy SQLite test template: %v", err)
			}
		}
		return cfg
	}
}

func migrateTemplate(tenancy drive.Tenancy) ([]byte, error) {
	dir, err := os.MkdirTemp("", "drive-db-template-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "template.db")
	// Use a rollback journal so the closed database is a self-contained file.
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(ON)&_pragma=journal_mode(DELETE)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	ctx := context.Background()
	if err = migrations.Run(ctx, db, "sqlite"); err == nil {
		_, err = drive.Open(ctx, db, testdb.Key, tenancy)
	}
	if err := errors.Join(err, db.Close()); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}
