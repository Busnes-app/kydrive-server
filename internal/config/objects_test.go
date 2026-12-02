package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCellsAndObjectConfiguration(t *testing.T) {
	for _, raw := range []string{"", ",", "e2e-1,", "e2e-1,e2e-1", "../other", "US-east", "x", "us_east", strings.Repeat("e2e-1,", 33)} {
		if _, err := ParseCells(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
	cells, err := ParseCells(" e2e-2 , e2e-1 ")
	if err != nil || strings.Join(cells, ",") != "e2e-1,e2e-2" {
		t.Fatal(cells, err)
	}
	t.Setenv("KY_CELLS", "e2e-1")
	if _, _, err := hostedStorage(false); err == nil {
		t.Fatal("single mode accepted cells")
	}
	t.Setenv("KY_CELLS", "")
	t.Setenv("KYDRIVE_S3_PREFIX", "kydrive")
	if _, _, err := hostedStorage(false); err == nil {
		t.Fatal("single mode accepted KYDRIVE_S3_PREFIX")
	}
	os.Unsetenv("KYDRIVE_S3_PREFIX") // restored by the Setenv above
	t.Setenv("KYDRIVE_S3_HEDGE_DELAY", "0")
	if _, _, err := hostedStorage(false); err == nil {
		t.Fatal("single mode accepted KYDRIVE_S3_HEDGE_DELAY")
	}
	t.Setenv("KYDRIVE_S3_HEDGE_DELAY", "")
	t.Setenv("KY_CELLS", "e2e-1")
	if !multiTenantBuild {
		return
	}
	t.Setenv("KY_DB_DRIVER", "postgres")
	t.Setenv("KYDRIVE_S3_ENDPOINT", "https://objects.e2e.test")
	t.Setenv("KYDRIVE_S3_BUCKET", "drive-test")
	t.Setenv("KYDRIVE_S3_ACCESS_KEY", "test-key")
	t.Setenv("KYDRIVE_S3_SECRET_KEY", "")
	file := filepath.Join(t.TempDir(), "s3-secret")
	if err := os.WriteFile(file, []byte("NeverEchoThisSecret\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KYDRIVE_S3_SECRET_KEY_FILE", file)
	_, o, err := hostedStorage(true)
	if err != nil {
		t.Fatal(err)
	}
	if o.Prefix != "kydrive" || o.HedgeDelay != 800*time.Millisecond {
		t.Fatalf("defaults: prefix=%q hedge delay=%s", o.Prefix, o.HedgeDelay)
	}
	for raw, want := range map[string]time.Duration{"0": 0, "1200ms": 1200 * time.Millisecond} {
		t.Setenv("KYDRIVE_S3_HEDGE_DELAY", raw)
		if _, o, err := hostedStorage(true); err != nil || o.HedgeDelay != want {
			t.Fatalf("hedge delay %q: got %s, %v", raw, o.HedgeDelay, err)
		}
	}
	for _, bad := range []string{"-1ms", "bad"} {
		t.Setenv("KYDRIVE_S3_HEDGE_DELAY", bad)
		if _, _, err := hostedStorage(true); err == nil || !strings.Contains(err.Error(), "KYDRIVE_S3_HEDGE_DELAY") {
			t.Fatalf("hedge delay %q: got %v", bad, err)
		}
	}
	t.Setenv("KYDRIVE_S3_HEDGE_DELAY", "")
	t.Setenv("KYDRIVE_S3_PREFIX", "drive-eu")
	if _, o, err := hostedStorage(true); err != nil || o.Prefix != "drive-eu" {
		t.Fatal("set prefix", o.Prefix, err)
	}
	for _, bad := range []string{"", "/kydrive", "kydrive/", "ky/drive", "..", "ky..drive", "KyDrive"} {
		t.Setenv("KYDRIVE_S3_PREFIX", bad)
		if _, _, err := hostedStorage(true); err == nil || !strings.Contains(err.Error(), "KYDRIVE_S3_PREFIX") {
			t.Errorf("KYDRIVE_S3_PREFIX=%q: %v", bad, err)
		}
	}
	os.Unsetenv("KYDRIVE_S3_PREFIX")
	raw, _ := json.Marshal(o)
	if strings.Contains(string(raw), "NeverEchoThisSecret") {
		t.Fatal("serialized secret")
	}
	for _, endpoint := range []string{"https://user:NeverEchoThisSecret@objects.e2e.test", "https://objects.e2e.test/path", "https://objects.e2e.test#fragment", "http://objects.e2e.test"} {
		t.Setenv("KYDRIVE_S3_ENDPOINT", endpoint)
		if _, _, err := hostedStorage(true); err == nil || strings.Contains(err.Error(), "NeverEchoThisSecret") {
			t.Fatal("endpoint refusal", err)
		}
	}
}
