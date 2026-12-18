package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
)

// The exported file plays through the reference client as read back from disk.
func TestExportPlays(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixtures.json")
	if err := export(path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var f vaulttest.Fixtures
	if err := json.Unmarshal(data, &f); err != nil || f.Version != vaulttest.FixturesVersion || len(f.Scenarios) == 0 {
		t.Fatalf("version %d, %d scenarios: %v", f.Version, len(f.Scenarios), err)
	}
	vaulttest.Run(t, f.Scenarios, func(t *testing.T, cfg vaulttest.Config) vaulttest.Device {
		return vaulttest.NewReference(cfg, vaulttest.NewMemoryStorage())
	})
}
