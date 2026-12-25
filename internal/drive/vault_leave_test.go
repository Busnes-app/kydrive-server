package drive_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// plantVault inserts a vault charged to workspace whose head names members, as a committed
// membership record leaves it; members are user, role pairs.
func plantVault(t *testing.T, db *sql.DB, org, workspace string, members ...[2]string) string {
	t.Helper()
	id := uuid.NewString()
	var state vault.State
	for _, m := range members {
		state.Members = append(state.Members, vault.Member{User: m[0], Role: m[1]})
	}
	body, err := json.Marshal(vault.Record{Org: org, Vault: id, Sequence: 1, Signer: members[0][0], State: state})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,workspace) VALUES(?,?,?,1,'h',?)`, []any{org, id, "log-" + id, workspace}},
		{`INSERT INTO drive_vault_records(org_id,vault_id,sequence,body) VALUES(?,?,1,?)`, []any{org, id, string(body)}},
	} {
		if _, err := db.Exec(q.sql, q.args...); err != nil {
			t.Fatal(q.sql, err)
		}
	}
	return id
}

// F9: erasing a vault's founder leaves the vault working for the remaining members, charged
// to one of them, and takes the founder's vault keys, recovery copies and uploads, and the
// vaults only they were in.
func TestEraseKeepsFoundedVaults(t *testing.T) {
	t.Parallel()
	for _, stopped := range []bool{false, true} {
		t.Run(fmt.Sprintf("stopped %v", stopped), func(t *testing.T) { eraseKeepsFoundedVaults(t, stopped) })
	}
}

func eraseKeepsFoundedVaults(t *testing.T, stopped bool) {
	t.Parallel()
	o, _, _, _, _ := eraseFixture(t)
	mine := o.str(t, `SELECT workspace FROM drive_personal_workspaces WHERE owner='a1'`)
	shared := plantVault(t, o.db, "org-a", mine, [2]string{"a1", vault.Manager}, [2]string{"a2", vault.Editor})
	solo := plantVault(t, o.db, "org-a", mine, [2]string{"a1", vault.Manager})
	soloBlob := uuid.NewString()
	o.exec(t, `INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest) VALUES('org-a',?,?,1,?,'d',4,'{}')`, solo, uuid.NewString(), soloBlob)
	o.exec(t, `INSERT INTO drive_vault_user_keys(org_id,user_id,body) VALUES('org-a','a1','k1'),('org-a','a2','k2')`)
	o.exec(t, `INSERT INTO drive_vault_recovery(org_id,user_id,sequence,body) VALUES('org-a','a1',1,'r1')`)
	o.exec(t, `INSERT INTO drive_vault_uploads(id,org_id,vault_id,file_id,revision,owner,device,manifest,size,expires) VALUES(?,'org-a',?,?,1,'a1','dev','{}',4,4102444800)`, uuid.NewString(), shared, uuid.NewString())

	if stopped {
		o.exec(t, `UPDATE drive_orgs SET status='suspended',enabled=0 WHERE id='org-a'`)
		o.exec(t, `UPDATE users SET status='paused' WHERE id='a2'`)
	}
	blobs, err := o.d.EraseMembers(o.ctx)
	noErr(t, "erase", err)
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='a1'`) != 0 {
		t.Fatal("a1 not erased")
	}
	heir := o.str(t, `SELECT workspace FROM drive_personal_workspaces WHERE owner='a2'`)
	if got := o.str(t, `SELECT workspace FROM drive_vaults WHERE id=?`, shared); got != heir {
		t.Fatalf("shared vault charged to %q, want a2's My files %q", got, heir)
	}
	o.exec(t, `UPDATE drive_orgs SET status='active',enabled=1 WHERE id='org-a'`)
	o.exec(t, `UPDATE users SET status='active' WHERE id='a2'`)
	noErr(t, "a remaining member's upload fits", drive.VaultFits(o.ctx, o.d, "org-a", shared, 1))
	if o.count(t, `SELECT COUNT(*) FROM drive_vaults WHERE id=?`, solo) != 0 {
		t.Fatal("a vault only the erased member was in survived")
	}
	if !slices.Contains(blobs, drive.OrgBlob{Org: "org-a", ID: soloBlob}) {
		t.Fatalf("blobs %v miss the sole-member vault's", blobs)
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_erasure_blobs WHERE subject='sub-a1' AND blob=?`, soloBlob) != 1 {
		t.Fatal("the sole-member vault's blob is not on record")
	}
	if o.count(t, `SELECT COUNT(*) FROM drive_vault_user_keys WHERE user_id='a2'`) != 1 {
		t.Fatal("erasing a1 took a2's vault key")
	}
	// a2, the last member with an account, is erased too: the shared vault goes with them.
	o.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a2' WHERE id='a2'`)
	o.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-a2','org-a',2)`)
	_, err = o.d.EraseMembers(o.ctx)
	noErr(t, "erase a2", err)
	if o.count(t, `SELECT COUNT(*) FROM drive_vaults WHERE id=?`, shared) != 0 {
		t.Fatal("a vault whose members are all erased survived")
	}
	for q, want := range map[string]int{
		`SELECT COUNT(*) FROM drive_vault_user_keys WHERE user_id='a1'`: 0,
		`SELECT COUNT(*) FROM drive_vault_recovery WHERE user_id='a1'`:  0,
		`SELECT COUNT(*) FROM drive_vault_uploads WHERE owner='a1'`:     0,
	} {
		if n := o.count(t, q); n != want {
			t.Errorf("%s = %d, want %d", q, n, want)
		}
	}
}

// F9: a hosted vault is charged to its org's pool by org_id, even when the My files it was
// charged to is gone and nobody active can take the charge.
func TestHostedVaultFitsTheOrgPool(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	id := plantVault(t, o.db, "org-a", uuid.NewString(), [2]string{"a-gone", vault.Manager})
	noErr(t, "within the grant", drive.VaultFits(o.ctx, o.d, "org-a", id, 1))
	o.exec(t, `UPDATE drive_orgs SET grant_ceiling=NULL,grant_expires=0 WHERE id='org-a'`)
	wantWaiting(t, "no grant yet", drive.VaultFits(o.ctx, o.d, "org-a", id, 1))
	// Its trash still ages out under the drive-wide trash age.
	file := uuid.NewString()
	o.exec(t, `INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,state,at,statement) VALUES('org-a',?,?,'trashed',?,'{}')`, id, file, time.Now().Add(-48*time.Hour).Unix())
	_, err := o.d.ApplyVaultRetention(o.ctx, time.Now(), 1)
	noErr(t, "vault retention", err)
	if o.str(t, `SELECT state FROM drive_vault_file_states WHERE file_id=?`, file) != "purged" {
		t.Fatal("a trashed file of a vault without a workspace never expires")
	}
}

// F9, single-tenant: a vault whose charged My files is gone moves to its strongest remaining
// active member's, then works again.
func TestVaultRehomesWhenItsWorkspaceIsGone(t *testing.T) {
	t.Parallel()
	ctx, cfg := context.Background(), testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, u := range []string{"stranger", "worker"} {
		if err := st.Users().CreateUser(ctx, &store.User{ID: u, Username: u, Role: "user", Status: "active", SSOProvider: "scim"}); err != nil {
			t.Fatal(err)
		}
	}
	d, db := st.Drive(), testdb.Open(t, cfg)
	// By role, worker (editor) takes it before stranger (reader); gone has no account.
	id := plantVault(t, db, drive.DefaultOrg, uuid.NewString(), [2]string{"gone", vault.Manager}, [2]string{"stranger", vault.Reader}, [2]string{"worker", vault.Editor})
	if err := drive.VaultFits(ctx, d, drive.DefaultOrg, id, 1); err != nil {
		t.Fatal(err)
	}
	var got, want string
	if err := db.QueryRow(`SELECT workspace FROM drive_vaults WHERE id=?`, id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT workspace FROM drive_personal_workspaces WHERE owner='worker'`).Scan(&want); err != nil || got != want {
		t.Fatalf("vault charged to %q, want worker's My files %q (%v)", got, want, err)
	}
}

// Single-tenant: a vault without a recorded workspace is charged to its founder's My files, also
// while the founder is paused, since a move is for good. It moves when their account has ended,
// and never to somebody paused.
func TestPausedFounderKeepsTheVaultCharge(t *testing.T) {
	t.Parallel()
	ctx, cfg := context.Background(), testdb.Config(t)
	st, err := store.Open(ctx, cfg, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	d, db := st.Drive(), testdb.Open(t, cfg)
	for status, owner := range map[string]string{"active": "founder", drive.UserPaused: "founder", "inactive": "worker"} {
		name := func(u string) string { return u + "-" + status }
		for u, s := range map[string]string{"founder": status, "heir": drive.UserPaused, "worker": "active"} {
			if err := st.Users().CreateUser(ctx, &store.User{ID: name(u), Username: name(u), Role: "user", Status: s, SSOProvider: "scim"}); err != nil {
				t.Fatal(err)
			}
		}
		id := plantVault(t, db, drive.DefaultOrg, "", [2]string{name("founder"), vault.Manager}, [2]string{name("heir"), vault.Manager}, [2]string{name("worker"), vault.Reader})
		for range 2 { // recorded by the first write, read by the second
			if err := drive.VaultFits(ctx, d, drive.DefaultOrg, id, 1); err != nil {
				t.Fatalf("%s founder: %v", status, err)
			}
			var got string
			if err := db.QueryRow(`SELECT p.owner FROM drive_vaults v JOIN drive_personal_workspaces p ON p.workspace=v.workspace WHERE v.id=?`, id).Scan(&got); err != nil || got != name(owner) {
				t.Fatalf("%s founder: charged to %q, want %q (%v)", status, got, name(owner), err)
			}
		}
	}
}
