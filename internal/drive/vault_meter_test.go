package drive_test

import (
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/google/uuid"
)

// Org A spending its whole vault metadata allowance neither refuses nor slows org B, and a
// refused write is not charged (DB-H2).
func TestVaultMeterIsPerOrg(t *testing.T) {
	o := multiTenant(t)
	o.d.SetVaultMeter(drive.VaultMeter{Items: 20, Bytes: 1 << 20, Transitions: 1000, Bindings: 1000})
	vaults := map[string]string{}
	for _, org := range []string{"org-a", "org-b"} {
		id := uuid.NewString()
		if _, err := o.db.Exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES(?,?,?,1,'hash')`, org, id, id); err != nil {
			t.Fatal(err)
		}
		vaults[org] = id
	}
	charge := func(org string) (time.Duration, error) {
		began := time.Now()
		err := drive.ChargeVault(o.ctx, o.d, org, vaults[org], "transition", 2, 100)
		return time.Since(began), err
	}
	before, err := charge("org-b")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		if _, err := charge("org-a"); err != nil {
			t.Fatalf("org A write %d: %v", i+1, err)
		}
	}
	if _, err := charge("org-a"); !errors.Is(err, drive.ErrQuota) {
		t.Fatalf("org A past its allowance: %v, want ErrQuota", err)
	}
	var slowest time.Duration
	for i := range 9 {
		took, err := charge("org-b")
		if err != nil {
			t.Fatalf("org B write %d after org A was spent: %v", i+2, err)
		}
		slowest = max(slowest, took)
	}
	var itemsA, itemsB int64
	if err := o.db.QueryRow(`SELECT (SELECT items FROM drive_vault_usage WHERE org_id='org-a'),(SELECT items FROM drive_vault_usage WHERE org_id='org-b')`).Scan(&itemsA, &itemsB); err != nil {
		t.Fatal(err)
	}
	if itemsA != 20 || itemsB != 20 {
		t.Fatalf("charged A %d, B %d; want 20 each (a refusal is not charged)", itemsA, itemsB)
	}
	t.Logf("org B write before org A was spent %v, slowest after %v", before, slowest)
}

// Each vault has an hourly rate per kind, apart from the org's allowance.
func TestVaultMeterRatesPerVault(t *testing.T) {
	o := multiTenant(t)
	o.d.SetVaultMeter(drive.VaultMeter{Items: 1000, Bytes: 1 << 20, Transitions: 3, Bindings: 1})
	one, two := uuid.NewString(), uuid.NewString()
	for _, id := range []string{one, two} {
		if _, err := o.db.Exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES('org-a',?,?,1,'hash')`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		if err := drive.ChargeVault(o.ctx, o.d, "org-a", one, "transition", 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := drive.ChargeVault(o.ctx, o.d, "org-a", one, "transition", 1, 1); !errors.Is(err, drive.ErrQuota) {
		t.Fatalf("fourth transition this hour: %v", err)
	}
	if err := drive.ChargeVault(o.ctx, o.d, "org-a", one, "binding", 1, 1); err != nil {
		t.Fatalf("a binding has its own rate: %v", err)
	}
	if err := drive.ChargeVault(o.ctx, o.d, "org-a", one, "binding", 1, 1); !errors.Is(err, drive.ErrQuota) {
		t.Fatalf("second binding this hour: %v", err)
	}
	if err := drive.ChargeVault(o.ctx, o.d, "org-a", two, "transition", 1, 1); err != nil {
		t.Fatalf("another vault has its own rate: %v", err)
	}
	// An hour on, the window starts again.
	if _, err := o.db.Exec(`UPDATE drive_vault_rates SET since=since-3600 WHERE vault_id=?`, one); err != nil {
		t.Fatal(err)
	}
	if err := drive.ChargeVault(o.ctx, o.d, "org-a", one, "transition", 1, 1); err != nil {
		t.Fatalf("next hour: %v", err)
	}
}
