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
	t.Parallel()
	o := multiTenant(t)
	o.d.SetVaultMeter(drive.VaultMeter{Items: 20, Bytes: 1 << 20, UserItems: 20, UserBytes: 1 << 20, Transitions: 1000, Bindings: 1000})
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
		err := drive.ChargeVault(o.ctx, o.d, org, vaults[org], org[4:]+"1", "transition", 2, 100)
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
	if err := o.db.QueryRow(`SELECT (SELECT items FROM drive_vault_usage WHERE org_id='org-a' AND pool='' AND user_id=''),(SELECT items FROM drive_vault_usage WHERE org_id='org-b' AND pool='' AND user_id='')`).Scan(&itemsA, &itemsB); err != nil {
		t.Fatal(err)
	}
	if itemsA != 20 || itemsB != 20 {
		t.Fatalf("charged A %d, B %d; want 20 each (a refusal is not charged)", itemsA, itemsB)
	}
	t.Logf("org B write before org A was spent %v, slowest after %v", before, slowest)
}

// Each vault has an hourly rate per kind, apart from the org's allowance.
func TestVaultMeterRatesPerVault(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	o.d.SetVaultMeter(drive.VaultMeter{Items: 1000, Bytes: 1 << 20, UserItems: 1000, UserBytes: 1 << 20, Transitions: 3, Bindings: 1})
	one, two := uuid.NewString(), uuid.NewString()
	for _, id := range []string{one, two} {
		if _, err := o.db.Exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES('org-a',?,?,1,'hash')`, id, id); err != nil {
			t.Fatal(err)
		}
	}
	for range 3 {
		if err := drive.ChargeVault(o.ctx, o.d, "org-a", one, "a1", "transition", 1, 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := drive.ChargeVault(o.ctx, o.d, "org-a", one, "a1", "transition", 1, 1); !errors.Is(err, drive.ErrQuota) {
		t.Fatalf("fourth transition this hour: %v", err)
	}
	if err := drive.ChargeVault(o.ctx, o.d, "org-a", one, "a1", "binding", 1, 1); err != nil {
		t.Fatalf("a binding has its own rate: %v", err)
	}
	if err := drive.ChargeVault(o.ctx, o.d, "org-a", one, "a1", "binding", 1, 1); !errors.Is(err, drive.ErrQuota) {
		t.Fatalf("second binding this hour: %v", err)
	}
	if err := drive.ChargeVault(o.ctx, o.d, "org-a", two, "a1", "transition", 1, 1); err != nil {
		t.Fatalf("another vault has its own rate: %v", err)
	}
	// An hour on, the window starts again.
	if _, err := o.db.Exec(`UPDATE drive_vault_rates SET since=since-3600 WHERE vault_id=?`, one); err != nil {
		t.Fatal(err)
	}
	if err := drive.ChargeVault(o.ctx, o.d, "org-a", one, "a1", "transition", 1, 1); err != nil {
		t.Fatalf("next hour: %v", err)
	}
}

// One member cannot spend the org's allowance, even across vaults they create themselves, and
// a spent allowance never stops key maintenance or revocation.
func TestVaultMeterCapsAMember(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	o.d.SetVaultMeter(drive.VaultMeter{Items: 10, Bytes: 1 << 20, UserItems: 6, UserBytes: 1 << 20, Transitions: 1000, Bindings: 1000})
	vaultOf := func() string {
		id := uuid.NewString()
		if _, err := o.db.Exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES('org-a',?,?,1,'hash')`, id, id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	charge := func(user, kind string) error {
		return drive.ChargeVault(o.ctx, o.d, "org-a", vaultOf(), user, kind, 2, 10)
	}
	for i := range 3 {
		if err := charge("a1", "transition"); err != nil {
			t.Fatalf("a1 write %d: %v", i+1, err)
		}
	}
	if err := charge("a1", "binding"); !errors.Is(err, drive.ErrQuota) {
		t.Fatalf("a1 past their share in a fresh vault: %v, want ErrQuota", err)
	}
	if err := charge("a2", "transition"); err != nil {
		t.Fatalf("a2 after a1 spent their share: %v", err)
	}
	if err := charge("a2", "transition"); err != nil {
		t.Fatalf("a2's second write: %v", err)
	}
	if err := charge("a2", "transition"); !errors.Is(err, drive.ErrQuota) {
		t.Fatalf("past the org allowance: %v, want ErrQuota", err)
	}
	for _, kind := range []string{"keys", "revocation"} {
		if err := charge("a1", kind); err != nil {
			t.Fatalf("%s with the allowance spent: %v", kind, err)
		}
	}
}

// Key maintenance has its own allowance: a member re-keying past their share is refused, and
// re-keying never spends the allowance other members' ordinary writes use. Revocations always
// commit and spend neither.
func TestVaultKeyMaintenanceHasItsOwnAllowance(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	o.d.SetVaultMeter(drive.VaultMeter{Items: 10, Bytes: 1 << 20, UserItems: 6, UserBytes: 1 << 20, Transitions: 1000, Bindings: 1000})
	id := uuid.NewString()
	if _, err := o.db.Exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES('org-a',?,?,1,'hash')`, id, id); err != nil {
		t.Fatal(err)
	}
	charge := func(user, kind string) error { return drive.ChargeVault(o.ctx, o.d, "org-a", id, user, kind, 2, 10) }
	for i := range 3 {
		if err := charge("a1", "keys"); err != nil {
			t.Fatalf("a1 re-key %d: %v", i+1, err)
		}
	}
	if err := charge("a1", "keys"); !errors.Is(err, drive.ErrQuota) {
		t.Fatalf("a1 re-keying past their share: %v, want ErrQuota", err)
	}
	for range 10 {
		if err := charge("a1", "revocation"); err != nil {
			t.Fatalf("revocation: %v", err)
		}
	}
	for i := range 3 {
		if err := charge("a2", "transition"); err != nil {
			t.Fatalf("a2 write %d after a1's re-keying and revocations: %v", i+1, err)
		}
	}
}

func TestVaultMeterUsageSurvivesVaultButNotOrgDeletion(t *testing.T) {
	t.Parallel()
	o := multiTenant(t)
	org, id := uuid.NewString(), uuid.NewString()
	if _, err := o.db.Exec(`INSERT INTO drive_orgs(id,status) VALUES(?,'active')`, org); err != nil {
		t.Fatal(err)
	}
	if _, err := o.db.Exec(`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES(?,?,?,1,'hash')`, org, id, id); err != nil {
		t.Fatal(err)
	}
	if err := drive.ChargeVault(o.ctx, o.d, org, id, "member", "transition", 2, 10); err != nil {
		t.Fatal(err)
	}
	usage := func(want int) {
		t.Helper()
		var n int
		if err := o.db.QueryRow(`SELECT COUNT(*) FROM drive_vault_usage WHERE org_id=?`, org).Scan(&n); err != nil || n != want {
			t.Fatalf("usage rows = %d, %v; want %d", n, err, want)
		}
	}
	if _, err := o.db.Exec(`DELETE FROM drive_vaults WHERE org_id=? AND id=?`, org, id); err != nil {
		t.Fatal(err)
	}
	usage(2) // The org and member charges are lifetime, not tied to one vault.
	if _, err := o.db.Exec(`DELETE FROM drive_orgs WHERE id=?`, org); err != nil {
		t.Fatalf("delete org row: %v", err)
	}
	usage(0)
}
