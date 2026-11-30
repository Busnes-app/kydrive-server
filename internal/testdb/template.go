package testdb

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store/migrations"
	_ "modernc.org/sqlite"
)

// Migrated clones the single-tenant SQLite template or returns an empty PostgreSQL schema.
// Open the returned database with Key.
var Migrated = NewTemplate(drive.Tenancy{Mode: drive.TenancySingle})

// NewTemplate creates a fixture function for a fixed tenancy. Keep it at package scope so
// the SQLite template is migrated once. PostgreSQL schemas are still migrated by each caller.
func NewTemplate(tenancy drive.Tenancy) func(*testing.T) config.DatabaseConfig {
	load := sync.OnceValues(func() ([]byte, error) { return migrateTemplate(tenancy) })
	return func(t *testing.T) config.DatabaseConfig {
		t.Helper()
		cfg := Config(t)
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
	db, err := openSQLite(path)
	if err != nil {
		return nil, err
	}
	ctx := context.Background()
	if err = migrations.Run(ctx, db, "sqlite"); err == nil {
		_, err = drive.Open(ctx, db, Key, tenancy)
	}
	if err := errors.Join(err, db.Close()); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}
