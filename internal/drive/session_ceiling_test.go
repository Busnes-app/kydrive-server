package drive_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store/migrations"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// TestLegacyServiceTokenExpiryClampedOnSchema50Upgrade verifies that upgrading from drive schema 49
// to 50 clamps any unrevoked service token with expires <= 0 or expires > now+90d to now+90d.
func TestLegacyServiceTokenExpiryClampedOnSchema50Upgrade(t *testing.T) {
	t.Parallel()
	testdb.SQLiteOnly(t, "upgrades from drive schema 49 to 50")
	ctx := context.Background()
	db := testdb.Open(t, testdb.Config(t))
	if err := migrations.Run(ctx, db, "sqlite"); err != nil {
		t.Fatal(err)
	}
	d, err := drive.OpenAt(ctx, db, testdb.Key, 49)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := db.Exec(`INSERT INTO users(id,username,role,status,sso_provider,created_at,updated_at) VALUES('u1','u1','admin','active','local',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	w, err := d.CreateWorkspace(ctx, "u1", "Team", 1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO groups(id,display_name,external_id,created_at,updated_at) VALUES('g1','G1','',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO group_members(group_id,user_id) VALUES('g1','u1')`); err != nil {
		t.Fatal(err)
	}
	if err := d.Grant(ctx, "u1", w.ID, "g1", "manager"); err != nil {
		t.Fatal(err)
	}
	idFar, err := d.CreateServiceToken(ctx, "u1", w.ID, "Far", "reader", strings.Repeat("f", 64))
	if err != nil {
		t.Fatal(err)
	}
	idZero, err := d.CreateServiceToken(ctx, "u1", w.ID, "Zero", "reader", strings.Repeat("0", 64))
	if err != nil {
		t.Fatal(err)
	}
	idNormal, err := d.CreateServiceToken(ctx, "u1", w.ID, "Normal", "reader", strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	far := now.Add(365 * 24 * time.Hour).Unix()
	short := now.Add(10 * 24 * time.Hour).Unix()
	if _, err := db.Exec(`UPDATE drive_service_tokens SET expires=? WHERE id=?`, far, idFar); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE drive_service_tokens SET expires=0 WHERE id=?`, idZero); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE drive_service_tokens SET expires=? WHERE id=?`, short, idNormal); err != nil {
		t.Fatal(err)
	}
	if err := drive.Migrate(ctx, d); err != nil {
		t.Fatalf("migrate to schema 50: %v", err)
	}
	capUpper := time.Now().Add(drive.ServiceTokenMaxTTL + time.Minute).Unix()
	capLower := time.Now().Add(drive.ServiceTokenMaxTTL - time.Minute).Unix()
	for _, id := range []string{idFar, idZero} {
		var exp int64
		if err := db.QueryRow(`SELECT expires FROM drive_service_tokens WHERE id=?`, id).Scan(&exp); err != nil {
			t.Fatal(err)
		}
		if exp < capLower || exp > capUpper {
			t.Fatalf("token %s expires=%d, want in [%d, %d]", id, exp, capLower, capUpper)
		}
	}
	var gotShort int64
	if err := db.QueryRow(`SELECT expires FROM drive_service_tokens WHERE id=?`, idNormal).Scan(&gotShort); err != nil {
		t.Fatal(err)
	}
	if gotShort != short {
		t.Fatalf("shorter existing token was altered: got %d, want %d", gotShort, short)
	}
}
