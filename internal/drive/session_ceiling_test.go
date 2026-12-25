package drive_test

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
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

// TestLegacyVaultBrowserInvalidatedOnSchema50Upgrade verifies that upgrading from drive schema 49
// to 50 revokes pre-upgrade vault-browser devices and deletes pending vault-browser codes, while
// preserving native device credentials, and that unbound vault-browser credentials are refused in
// approval, redemption, and authentication.
func TestLegacyVaultBrowserInvalidatedOnSchema50Upgrade(t *testing.T) {
	t.Parallel()
	testdb.SQLiteOnly(t, "upgrades from drive schema 49 to 50")
	ctx := context.Background()
	cfg := testdb.Config(t)
	db := testdb.Open(t, cfg)
	if err := migrations.Run(ctx, db, "sqlite"); err != nil {
		t.Fatal(err)
	}
	d, err := drive.OpenAt(ctx, db, testdb.Key, 49)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := db.Exec(`INSERT INTO users(id,username,role,status,sso_provider,created_at,updated_at) VALUES('u1','u1','user','active','local',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	const sessHash = "legacy-browser-session-hash"
	if _, err := db.Exec(`INSERT INTO sessions(token_hash,user_id,user_agent,ip_address,created_at,expires_at) VALUES(?,'u1','browser','127.0.0.1',?,?)`, sessHash, now, now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}

	const (
		legacyVBToken  = drive.DevicePrefix + "legacy-vb-token-schema49"
		legacyVBCode   = "legacy-vb-code-schema49"
		legacyNatToken = drive.DevicePrefix + "legacy-nat-token-schema49"
		legacyNatCode  = "legacy-nat-code-schema49"
	)
	pubB64 := base64.StdEncoding.EncodeToString(devKey)
	if _, err := db.Exec(`INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used,pubkey) VALUES('vb-legacy','u1','Browser',?,?,?,?,?)`,
		drive.VaultBrowserPlatform, drive.TokenHash(legacyVBToken), now.Format(time.RFC3339Nano), now.Unix(), pubB64); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO drive_device_codes(code_hash,user_id,name,platform,challenge,expires) VALUES(?,'u1','Browser',?,?,?)`,
		drive.TokenHash(legacyVBCode), drive.VaultBrowserPlatform, challengeOf(verifier), now.Add(time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used,pubkey) VALUES('nat-legacy','u1','Laptop','linux',?,?,?,?)`,
		drive.TokenHash(legacyNatToken), now.Format(time.RFC3339Nano), now.Unix(), pubB64); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO drive_device_codes(code_hash,user_id,name,platform,challenge,expires) VALUES(?,'u1','Laptop','linux',?,?)`,
		drive.TokenHash(legacyNatCode), challengeOf(verifier), now.Add(time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}

	// Migrate to schema 50 and reopen full store so sign-out runs through EndSession.
	if err := drive.Migrate(ctx, d); err != nil {
		t.Fatalf("migrate to schema 50: %v", err)
	}
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Sign out the approving browser session.
	if err := st.Sessions().EndSession(ctx, sessHash); err != nil {
		t.Fatalf("EndSession: %v", err)
	}

	assertLegacyVaultBrowserDenied(t, ctx, st, now, legacyVBToken, legacyVBCode, legacyNatToken, legacyNatCode)
}

func TestPostgresLegacyVaultBrowserInvalidatedOnSchema50Upgrade(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL upgrade path")
	}
	ctx := context.Background()
	cfg := testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	db := testdb.Open(t, cfg)
	now := time.Now().UTC().Truncate(time.Second)
	const (
		sessHash       = "legacy-pg-browser-session-hash"
		legacyVBToken  = drive.DevicePrefix + "legacy-pg-vb-token-schema49"
		legacyVBCode   = "legacy-pg-vb-code-schema49"
		legacyNatToken = drive.DevicePrefix + "legacy-pg-nat-token-schema49"
		legacyNatCode  = "legacy-pg-nat-code-schema49"
	)
	pubB64 := base64.StdEncoding.EncodeToString(devKey)
	for _, stmt := range []string{
		`DROP INDEX drive_device_codes_session, drive_device_codes_sids, drive_device_codes_user`,
		`DROP INDEX drive_devices_sids`,
		`DROP INDEX drive_devices_session`,
		`ALTER TABLE drive_devices DROP COLUMN sso_sid, DROP COLUMN login_at, DROP COLUMN session_hash, DROP COLUMN hard_expires_at`,
		`ALTER TABLE drive_device_codes DROP COLUMN sso_sid, DROP COLUMN login_at, DROP COLUMN session_hash, DROP COLUMN hard_expires_at`,
		// Schema 52 (the feed log) goes too, so the reopen applies 50 to 53.
		`ALTER TABLE drive_vault_feed DROP COLUMN epoch, DROP COLUMN link_sequence, DROP COLUMN link_previous`,
		`ALTER TABLE drive_vaults DROP COLUMN feed_restored`,
		`ALTER TABLE drive_vault_feed DROP CONSTRAINT drive_vault_feed_kind_check, ADD CONSTRAINT drive_vault_feed_kind_check CHECK(kind IN ('op','version'))`,
		// Schema 53 (storage erasure estimates) goes too, so the reopen applies 50 to 54.
		`ALTER TABLE drive_orgs DROP COLUMN storage_erasure_due, DROP COLUMN purged_at`,
		`ALTER TABLE drive_erasures DROP COLUMN storage_erasure_due, DROP COLUMN erased_at`,
		`DROP TABLE drive_erasure_blobs`,
		`DROP TABLE drive_erasure_staging`,
		`DROP TABLE drive_unresolved_writes`,
		// Schema 54 (write intents) goes too.
		`DROP TABLE drive_vault_intents`,
		`DROP TABLE drive_vault_turns`,
		`DROP TABLE drive_vault_unplaced`,
		// Schema 55 (restore notices) goes too.
		`DROP TABLE drive_vault_restart_reports, drive_vault_notices`,
		`DROP INDEX IF EXISTS drive_vault_feed_restarts`, // dropping the epoch column above already removed it
		// And the self-check's record (schema 56).
		`DROP TABLE drive_vault_selfcheck, drive_vault_window_probes`,
		`DROP INDEX IF EXISTS drive_vaults_feed_fenced`, // dropping feed_restored above already removed it
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for _, stmt := range append(append([]string{}, dropSchema57Postgres...), `DELETE FROM drive_schema WHERE version >= 50`) {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO users(id,username,role,status,sso_provider,created_at,updated_at) VALUES('u1','u1','user','active','local',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO sessions(token_hash,user_id,user_agent,ip_address,created_at,expires_at) VALUES(?,'u1','browser','127.0.0.1',?,?)`, sessHash, now, now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used,pubkey) VALUES('vb-legacy','u1','Browser',?,?,?,?,?)`,
		drive.VaultBrowserPlatform, drive.TokenHash(legacyVBToken), now.Format(time.RFC3339Nano), now.Unix(), pubB64); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO drive_device_codes(code_hash,user_id,name,platform,challenge,expires) VALUES(?,'u1','Browser',?,?,?)`,
		drive.TokenHash(legacyVBCode), drive.VaultBrowserPlatform, challengeOf(verifier), now.Add(time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used,pubkey) VALUES('nat-legacy','u1','Laptop','linux',?,?,?,?)`,
		drive.TokenHash(legacyNatToken), now.Format(time.RFC3339Nano), now.Unix(), pubB64); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO drive_device_codes(code_hash,user_id,name,platform,challenge,expires) VALUES(?,'u1','Laptop','linux',?,?)`,
		drive.TokenHash(legacyNatCode), challengeOf(verifier), now.Add(time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}

	// Reopening migrates PostgreSQL from schema 49 to 50.
	upgraded, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatalf("reopen at schema 49: %v", err)
	}
	defer upgraded.Close()

	if err := upgraded.Sessions().EndSession(ctx, sessHash); err != nil {
		t.Fatalf("EndSession: %v", err)
	}

	assertLegacyVaultBrowserDenied(t, ctx, upgraded, now, legacyVBToken, legacyVBCode, legacyNatToken, legacyNatCode)
}

func assertLegacyVaultBrowserDenied(t *testing.T, ctx context.Context, st store.Store, now time.Time, legacyVBToken, legacyVBCode, legacyNatToken, legacyNatCode string) {
	t.Helper()
	d := st.Drive()
	vbCtx := drive.WithVaultBrowserDevice(ctx)

	// 1. Pre-upgrade vault-browser device was revoked during schema-50 migration and denied by DeviceUser.
	if revokedAt, err := drive.QueryInt(ctx, d, `SELECT revoked_at FROM drive_devices WHERE id='vb-legacy'`); err != nil || revokedAt == 0 {
		t.Fatalf("vb-legacy revoked_at=%d err=%v, want > 0", revokedAt, err)
	}
	if _, err := d.DeviceUser(vbCtx, legacyVBToken, anyKey); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("DeviceUser accepted legacy vault-browser token: err=%v, want ErrDenied", err)
	}
	// 2. Pre-upgrade pending vault-browser code was deleted during schema-50 migration and denied by RedeemLink.
	if n, err := drive.QueryInt(ctx, d, `SELECT COUNT(*) FROM drive_device_codes WHERE code_hash=?`, drive.TokenHash(legacyVBCode)); err != nil || n != 0 {
		t.Fatalf("legacy vault-browser code rows=%d err=%v, want 0", n, err)
	}
	if _, _, err := d.RedeemLink(vbCtx, legacyVBCode, verifier, devKey); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("RedeemLink accepted legacy vault-browser code: err=%v, want ErrDenied", err)
	}
	// 3. A pre-upgrade native device stays valid across the upgrade; its pending code, which no
	// sign-in vouches for, is refused.
	if user, err := d.DeviceUser(ctx, legacyNatToken, anyKey); err != nil || user != "u1" {
		t.Fatalf("legacy native device after upgrade: user=%q err=%v", user, err)
	}
	if _, _, err := d.RedeemLink(ctx, legacyNatCode, verifier, devKey); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("legacy native code after upgrade: err=%v, want ErrDenied", err)
	}

	// 4. Runtime enforcement: unbound vault-browser credentials are refused even if unrevoked/present.
	const (
		unboundToken = drive.DevicePrefix + "unbound-vb-runtime"
		unboundCode  = "unbound-vb-code-runtime"
	)
	pubB64 := base64.StdEncoding.EncodeToString(devKey)
	if err := drive.ExecSQL(ctx, d, `INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used,pubkey,session_hash) VALUES('vb-unbound','u1','Browser',?,?,?,?,?,'')`,
		drive.VaultBrowserPlatform, drive.TokenHash(unboundToken), now.Format(time.RFC3339Nano), now.Unix(), pubB64); err != nil {
		t.Fatal(err)
	}
	if _, err := d.DeviceUser(vbCtx, unboundToken, anyKey); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("DeviceUser accepted unbound vault-browser device: err=%v, want ErrDenied", err)
	}
	devs, err := d.Devices(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	for _, dev := range devs {
		if dev.ID == "vb-legacy" || dev.ID == "vb-unbound" {
			t.Fatalf("unbound/revoked vault-browser device %s listed in Devices()", dev.ID)
		}
	}
	if err := drive.ExecSQL(ctx, d, `INSERT INTO drive_device_codes(code_hash,user_id,name,platform,challenge,expires,session_hash) VALUES(?,'u1','Browser',?,?,?,'')`,
		drive.TokenHash(unboundCode), drive.VaultBrowserPlatform, challengeOf(verifier), now.Add(time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := d.RedeemLink(vbCtx, unboundCode, verifier, devKey); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("RedeemLink accepted unbound vault-browser code: err=%v, want ErrDenied", err)
	}
	if used, err := drive.QueryInt(ctx, d, `SELECT used FROM drive_device_codes WHERE code_hash=?`, drive.TokenHash(unboundCode)); err != nil || used != 1 {
		t.Fatalf("unbound vault-browser code not burned on refusal: used=%d err=%v", used, err)
	}
	// ApproveLink without a session binding is also denied for vault-browser.
	if _, err := d.ApproveLink(ctx, "u1", "Browser", drive.VaultBrowserPlatform, challengeOf(verifier), ""); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("ApproveLink accepted unbound vault-browser approval: err=%v, want ErrDenied", err)
	}
	// An unbound device stays refused through a prune.
	if err := d.PruneDevices(ctx, now); err != nil {
		t.Fatal(err)
	}
	if _, err := d.DeviceUser(vbCtx, unboundToken, anyKey); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("DeviceUser accepted unbound vault-browser device after prune: err=%v, want ErrDenied", err)
	}

	// 5. Contrast: a session-bound vault-browser credential succeeds while live and is denied after sign-out.
	const liveSessHash = "bound-browser-session-hash"
	if err := drive.ExecSQL(ctx, d, `INSERT INTO sessions(token_hash,user_id,user_agent,ip_address,created_at,expires_at) VALUES(?,'u1','browser','127.0.0.1',?,?)`, liveSessHash, now, now.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	loginCtx := drive.WithLogin(ctx, drive.Login{TokenHash: liveSessHash, At: now})
	boundCode, err := d.ApproveLink(loginCtx, "u1", "Browser", drive.VaultBrowserPlatform, challengeOf(verifier), "")
	if err != nil {
		t.Fatalf("bound ApproveLink: %v", err)
	}
	boundToken, user, err := d.RedeemLink(vbCtx, boundCode, verifier, devKey)
	if err != nil || user != "u1" {
		t.Fatalf("bound RedeemLink: user=%q err=%v", user, err)
	}
	if got, err := d.DeviceUser(vbCtx, boundToken, anyKey); err != nil || got != "u1" {
		t.Fatalf("bound DeviceUser before logout: user=%q err=%v", got, err)
	}
	if err := st.Sessions().EndSession(ctx, liveSessHash); err != nil {
		t.Fatalf("EndSession bound: %v", err)
	}
	if _, err := d.DeviceUser(vbCtx, boundToken, anyKey); !errors.Is(err, drive.ErrDenied) {
		t.Fatalf("bound DeviceUser after logout: err=%v, want ErrDenied", err)
	}
}
