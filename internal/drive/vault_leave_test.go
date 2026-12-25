package drive_test

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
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
	noErr(t, "clean up", o.d.DropGoneKeys(o.ctx))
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

// vaultPeople are accounts of one organization, each with an enrolled key, and what their clients do
// with nothing but the server's answers.
type vaultPeople struct {
	*orgs
	org     string
	witness *hybridsig.PrivateKey
	id      map[string]*vaultclient.Identity
}

func newVaultPeople(t *testing.T, people ...string) *vaultPeople {
	t.Helper()
	p := &vaultPeople{orgs: poolOrgs(t), org: uuid.NewString(), witness: recoveryMust(hybridsig.Generate()), id: map[string]*vaultclient.Identity{}} // clients refuse any other form of an org's ID
	p.exec(t, `INSERT INTO drive_orgs(id,status) VALUES(?,'active')`, p.org)
	noErr(t, "org key", drive.CreateOrgKey(p.ctx, p.d, p.org))
	grant(t, p.db, p.org, 1<<40)
	for _, user := range people {
		p.exec(t, `INSERT INTO users(id,username,email,display_name,role,status,sso_provider,sso_subject,created_at,updated_at,org_id) VALUES(?,?,?,?,'user','active','kysignon',?,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,?)`, user, user, user+"@local.test", user, "sub-"+user, p.org)
		p.id[user] = recoveryMust(vaultclient.GenerateIdentity())
		noErr(t, "enrol "+user, p.d.EnrollVaultKey(p.ctx, user, drive.VaultKey(p.id[user].PublicKey())))
	}
	return p
}

func (p *vaultPeople) pin(user string) vaultclient.MemberPin {
	return vaultclient.MemberPin{User: user, Fingerprint: p.id[user].PublicKey().Fingerprint()}
}

// open is what the client of user, with the identity me, does with a vault it opens for the first time.
func (p *vaultPeople) open(user, id string, me *vaultclient.Identity, founder vaultclient.MemberPin) (*vaultclient.Session, error) {
	history, err := p.d.VaultRecords(p.ctx, user, id, 0)
	if err != nil {
		return nil, err
	}
	in := vaultclient.HistoryInput{Kind: vault.Workspace, FirstOpen: true, Invite: vaultclient.Invitation{Vault: id, Owner: founder}, Records: history.Records,
		Keys: map[string]vaultclient.MemberKey{}, Recovery: map[string][]vaultclient.RecoveryRecord{},
		WitnessKey: base64.StdEncoding.EncodeToString(p.witness.Public().Bytes()),
		Checkpoint: recoveryMust(vault.SignCheckpoint(p.witness, history.Head, time.Now(), 0))}
	for _, r := range history.Records {
		for _, m := range r.State.Members {
			key, err := p.d.VaultUserKey(p.ctx, user, m.User)
			if err != nil {
				return nil, fmt.Errorf("key of %s: %w", m.User, err)
			}
			if in.Keys[m.User] = vaultclient.MemberKey(key); key.Fingerprint() != m.Fingerprint && in.Recovery[m.User] == nil {
				if in.Recovery[m.User], _, err = p.d.VaultRecoveryHistory(p.ctx, user, m.User, m.Fingerprint, 0); err != nil {
					return nil, fmt.Errorf("chain of %s: %w", m.User, err)
				}
			}
		}
	}
	s := recoveryMust(vaultclient.NewSession(user, p.org, me))
	_, err = s.OpenHistory(in)
	return s, err
}

func (p *vaultPeople) commit(t *testing.T, user string, r vault.Record, err error) {
	t.Helper()
	noErr(t, "sign", err)
	_, err = p.d.CommitVaultRecord(p.ctx, user, r)
	noErr(t, r.Change+" by "+user, err)
}

func (p *vaultPeople) refused(t *testing.T, why, user string, r vault.Record, err error) {
	t.Helper()
	noErr(t, "sign", err)
	if _, err := p.d.CommitVaultRecord(p.ctx, user, r); !errors.Is(err, vault.ErrConflict) {
		t.Fatalf("%s: %v, want a conflict", why, err)
	}
}

func (p *vaultPeople) add(t *testing.T, s *vaultclient.Session, by, user, role string) {
	t.Helper()
	r, err := s.ChangeMembership(vaultclient.MembershipChange{Action: "add", Target: p.pin(user), Key: p.id[user].PublicKey(), Role: role})
	p.commit(t, by, r, err)
}

// create makes a vault of user's, with the members the others are added as.
func (p *vaultPeople) create(t *testing.T, user string, others ...[2]string) string {
	t.Helper()
	r, err := recoveryMust(vaultclient.NewSession(user, p.org, p.id[user])).CreateVault(vault.Workspace)
	p.commit(t, user, r, err)
	for _, m := range others {
		p.add(t, recoveryMust(p.open(user, r.Vault, p.id[user], p.pin(user))), user, m[0], m[1])
	}
	return r.Vault
}

// replaceKey gives user another key by their recovery key.
func (p *vaultPeople) replaceKey(t *testing.T, user string) *vaultclient.Identity {
	t.Helper()
	recovery := recoveryMust(vaultclient.GenerateRecoveryKey())
	registered := recoveryMust(vaultclient.RegisterRecovery(p.org, user, p.id[user], recovery))
	noErr(t, "register", p.d.CommitVaultRecovery(p.ctx, user, drive.VaultRecovery{Record: registered.Record, Copy: registered.Copy, Envelope: append([]byte{1}, make([]byte, 40)...)}))
	replaced := recoveryMust(vaultclient.GenerateIdentity())
	replacement := recoveryMust(vaultclient.ReplaceIdentity(registered.Record, recovery, replaced))
	noErr(t, "replace", p.d.CommitVaultRecovery(p.ctx, user, drive.VaultRecovery{Record: replacement.Record, Copy: replacement.Copy, Envelope: append([]byte{1}, make([]byte, 40)...)}))
	return replaced
}

func (p *vaultPeople) keys(t *testing.T, user string) int {
	t.Helper()
	return p.count(t, `SELECT COUNT(*) FROM drive_vault_user_keys WHERE user_id=?`, user)
}

// Erasing an account leaves the folders it was in open for the others: whoever opens one checks
// the whole signed history, and so needs the public key, and the replacement chain, of everyone
// it ever named. The encrypted recovery copy goes at once, the public part with the last vault
// that names them.
func TestEraseKeepsAMembersPublicKeys(t *testing.T) {
	t.Parallel()
	p := newVaultPeople(t, "m_0", "m_1", "m_2", "m_3", "m_4", "m_5", "__1")
	o, org, witness, id, open := p.orgs, p.org, p.witness, p.id, p.open
	pin := func(user string, key *vaultclient.Identity) vaultclient.MemberPin {
		return vaultclient.MemberPin{User: user, Fingerprint: key.PublicKey().Fingerprint()}
	}
	commit := func(user string, r vault.Record, err error) { t.Helper(); p.commit(t, user, r, err) }
	add := func(s *vaultclient.Session, by, user, role string) { t.Helper(); p.add(t, s, by, user, role) }

	// The founder m_1 replaces their key, and m_2, a second manager, puts the new one in.
	founder := pin("m_1", id["m_1"])
	create := func() string { return p.create(t, "m_1") }
	shared, second := create(), create()
	add(recoveryMust(open("m_1", shared, id["m_1"], founder)), "m_1", "m_2", vault.Manager)
	add(recoveryMust(open("m_1", shared, id["m_1"], founder)), "m_1", "m_3", vault.Reader)
	add(recoveryMust(open("m_1", shared, id["m_1"], founder)), "m_1", "m_4", vault.Editor)
	add(recoveryMust(open("m_1", second, id["m_1"], founder)), "m_1", "m_0", vault.Reader)
	replaced := p.replaceKey(t, "m_1")
	r, err := recoveryMust(open("m_2", shared, id["m_2"], founder)).Rekey(pin("m_1", replaced), replaced.PublicKey(), nil)
	commit("m_2", r, err)

	// No vault names __1, though as a LIKE pattern that ID would match m_1.
	o.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-__1',?,1),('sub-m_1',?,2),('sub-m_3',?,3)`, org, org, org)
	spent := func(user string) int {
		return o.count(t, `SELECT COALESCE(SUM(items),0) FROM drive_vault_usage WHERE org_id=? AND user_id=?`, org, user)
	}
	before := spent("")
	if spent("m_1") == 0 {
		t.Fatal("m_1 signed records and spent nothing")
	}
	keys := func(user string) int {
		return o.count(t, `SELECT COUNT(*) FROM drive_vault_user_keys WHERE user_id=?`, user)
	}
	_, err = o.d.EraseMembers(o.ctx)
	noErr(t, "erase m_1", err)
	if keys("__1") != 0 {
		t.Fatal("the key of an erased account no vault names is still here")
	}
	if o.count(t, `SELECT COUNT(*) FROM users WHERE id='m_1'`) != 0 || keys("m_1") != 1 {
		t.Fatalf("m_1 not erased, or without a public key: %d", keys("m_1"))
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_vault_recovery WHERE user_id='m_1' AND (recovery_copy IS NOT NULL OR keyring_envelope<>'')`); n != 0 {
		t.Fatal("an erased member's encrypted recovery copy is still here")
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='member.erased' AND resource LIKE 'm_1 % vault_key=kept'`); n != 1 {
		t.Fatal("the erasure does not say that the public key is kept")
	}
	if spent("m_1") != 0 || spent("") != before {
		t.Fatalf("after the erasure: %d of m_1's allowance and %d of the org's, want 0 and %d", spent("m_1"), spent(""), before)
	}
	s, err := open("m_2", shared, id["m_2"], founder)
	noErr(t, "m_2 opens the shared vault after m_1's erasure", err)
	_, err = open("m_0", second, id["m_0"], founder)
	noErr(t, "m_0 opens the other one", err)

	// m_1 and m_3 are gone. No new vault key is wrapped for them: they come out first, one by one.
	refused := func(why string, c vaultclient.MembershipChange) {
		t.Helper()
		r, err := recoveryMust(open("m_2", shared, id["m_2"], founder)).ChangeMembership(c)
		noErr(t, "sign", err)
		if _, err := o.d.CommitVaultRecord(o.ctx, "m_2", r); !errors.Is(err, vault.ErrConflict) {
			t.Fatalf("%s: %v, want a conflict", why, err)
		}
	}
	demote := vaultclient.MembershipChange{Action: "role", Target: pin("m_4", id["m_4"]), Role: vault.Reader}
	refused("a new role with two gone members", demote)
	refused("a removal of somebody else", vaultclient.MembershipChange{Action: "remove", Target: pin("m_4", id["m_4"])})
	r, err = s.ChangeMembership(vaultclient.MembershipChange{Action: "remove", Target: pin("m_1", replaced)})
	commit("m_2", r, err)
	refused("a new role with one gone member", demote)
	for _, c := range []vaultclient.MembershipChange{{Action: "remove", Target: pin("m_3", id["m_3"])}, demote} {
		r, err = recoveryMust(open("m_2", shared, id["m_2"], founder)).ChangeMembership(c)
		commit("m_2", r, err)
	}

	// m_2 goes on managing it: m_0 comes in. Their history still names m_1.
	add(recoveryMust(open("m_2", shared, id["m_2"], founder)), "m_2", "m_0", vault.Editor)
	_, err = open("m_0", shared, id["m_0"], founder)
	noErr(t, "a newcomer opens it", err)

	// While a vault waits for its history after a restore, it may name anybody.
	restored := time.Now().Add(-time.Minute).UnixMilli()
	o.exec(t, `UPDATE drive_vaults SET restored=? WHERE id=?`, restored, shared)
	o.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-m_5',?,4)`, org)
	_, err = o.d.EraseMembers(o.ctx)
	noErr(t, "erase m_5", err)
	if keys("m_5") != 1 {
		t.Fatal("a key was deleted while a vault's history was not known")
	}
	history, err := o.d.VaultRecords(o.ctx, "m_2", shared, 0)
	noErr(t, "history", err)
	_, still, err := o.d.ReplayVault(o.ctx, "m_2", shared, vault.Replay{Checkpoint: recoveryMust(vault.SignCheckpoint(witness, history.Head, time.Now(), 0))}, witness.Public(), time.Now)
	if err != nil || still {
		t.Fatalf("replay: %v %v", still, err)
	}
	noErr(t, "clean up", o.d.DropGoneKeys(o.ctx))
	if keys("m_5") != 0 || keys("m_1") != 1 || keys("m_3") != 1 {
		t.Fatalf("after the replay: %d %d %d keys, want 0 1 1", keys("m_5"), keys("m_1"), keys("m_3"))
	}

	// The public key goes with the last vault that names them, not before.
	for i, v := range []string{second, shared} {
		o.exec(t, `INSERT INTO drive_workspaces(id,name,quota,org_id,deleted_at) VALUES(?,?,1,?,'2020-01-01T00:00:00Z')`, "gone-"+v, "gone-"+v, org)
		o.exec(t, `INSERT INTO drive_workspace_vaults(workspace,org_id,vault_id) VALUES(?,?,?)`, "gone-"+v, org, v)
		_, err := o.d.PurgeDeletedWorkspaces(o.ctx, time.Now(), 1)
		noErr(t, "purge", err)
		noErr(t, "clean up", o.d.DropGoneKeys(o.ctx))
		if o.count(t, `SELECT COUNT(*) FROM drive_vaults WHERE id=?`, v) != 0 {
			t.Fatal("vault not purged")
		}
		if got, want := keys("m_1")+keys("m_3"), 2-2*i; got != want {
			t.Fatalf("after purging vault %d: %d keys of the erased members, want %d", i+1, got, want)
		}
	}
	if keys("m_0") != 1 || keys("m_2") != 1 {
		t.Fatal("a member with an account lost their key")
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_vault_recovery WHERE user_id='m_1'`); n != 0 {
		t.Fatal("the erased member's replacement chain outlived their key")
	}
}

// The only manager replaces their account key while an erased person is still a member. Their new key
// goes in although the vault key is wrapped for the erased one too: nothing else could take anybody
// out any more. With a manager who can do that the record is refused as before.
func TestAManagersNewKeyGoesInBesideAnErasedMember(t *testing.T) {
	t.Parallel()
	p := newVaultPeople(t, "m_1", "m_2", "m_3", "m_4")
	founder, id := p.pin("m_1"), p.create(t, "m_1", [2]string{"m_2", vault.Editor}, [2]string{"m_3", vault.Reader})
	replaced := p.replaceKey(t, "m_1")
	for name, c := range map[string]struct {
		set     string // what happened to m_2, a manager too
		refused bool
	}{
		"another manager can act":             {"", true},
		"the other one's app is turned off":   {`UPDATE users SET status='paused' WHERE id='m_2'`, false},
		"the other one is disabled":           {`UPDATE users SET status='inactive' WHERE id='m_2'`, false},
		"the other one is to be erased":       {`INSERT INTO drive_erasures(subject,org_id,revision) SELECT 'sub-m_2',org_id,1 FROM users WHERE id='m_2'`, false},
		"the other one has no such key":       {`UPDATE drive_vault_user_keys SET body=(SELECT body FROM drive_vault_user_keys WHERE user_id='m_4') WHERE user_id='m_2'`, false},
		"the other one enrolled no key again": {`DELETE FROM drive_vault_user_keys WHERE user_id='m_2'`, false},
	} {
		t.Run(name, func(t *testing.T) {
			var state vault.State
			for _, m := range []string{"m_1", "m_2", "m_3"} {
				role := vault.Manager
				if m == "m_3" {
					role = vault.Reader
				}
				state.Members = append(state.Members, vault.Member{User: m, Role: role, Fingerprint: p.id[m].PublicKey().Fingerprint()})
			}
			state.Generation = 1
			before := vault.Record{Org: p.org, Vault: uuid.NewString(), Sequence: 1, Signer: "m_1", State: state}
			after := before
			after.State.Members = slices.Clone(state.Members)
			after.Change, after.Target, after.State.Generation = "rekey", "m_1", 2
			after.State.Members[0].Fingerprint = replaced.PublicKey().Fingerprint()
			err := drive.NoKeyForTheGone(p.ctx, p.d, before, after, `INSERT INTO drive_erasures(subject,org_id,revision) SELECT 'sub-m_3',org_id,1 FROM users WHERE id='m_3'`, c.set)
			if c.refused != errors.Is(err, vault.ErrConflict) || !c.refused && err != nil {
				t.Fatal(err)
			}
			// Another member's new key is no way back in for the manager.
			after.Target = "m_2"
			if err := drive.NoKeyForTheGone(p.ctx, p.d, before, after, `INSERT INTO drive_erasures(subject,org_id,revision) SELECT 'sub-m_3',org_id,1 FROM users WHERE id='m_3'`, c.set); !errors.Is(err, vault.ErrConflict) {
				t.Fatalf("a new key for somebody else: %v", err)
			}
		})
	}

	// To the end, with one manager: in, the erased one out, and the folder works.
	again := func(me *vaultclient.Identity) *vaultclient.Session {
		return recoveryMust(p.open("m_1", id, me, founder))
	}
	p.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-m_3',?,1)`, p.org)
	newPin := vaultclient.MemberPin{User: "m_1", Fingerprint: replaced.PublicKey().Fingerprint()}
	r, err := again(p.id["m_1"]).Rekey(newPin, replaced.PublicKey(), replaced)
	p.commit(t, "m_1", r, err)
	demote := vaultclient.MembershipChange{Action: "role", Target: p.pin("m_2"), Role: vault.Reader}
	r, err = again(replaced).ChangeMembership(demote)
	p.refused(t, "a new role with a gone member", "m_1", r, err)
	r, err = again(replaced).ChangeMembership(vaultclient.MembershipChange{Action: "remove", Target: p.pin("m_3")})
	p.commit(t, "m_1", r, err)
	r, err = again(replaced).ChangeMembership(demote)
	p.commit(t, "m_1", r, err)
	_, err = p.open("m_2", id, p.id["m_2"], founder)
	noErr(t, "the other member opens it", err)
}

// While somebody erased is a member, a new vault key for nobody's sake and one for another member's
// replaced key are refused; with somebody whose app is turned off both go in.
func TestNewKeysWithAGoneOrAPausedMember(t *testing.T) {
	t.Parallel()
	p := newVaultPeople(t, "m_1", "m_2", "m_3")
	id := p.create(t, "m_1", [2]string{"m_2", vault.Editor}, [2]string{"m_3", vault.Reader})
	founder, me := p.pin("m_1"), p.id["m_1"]
	replaced := p.replaceKey(t, "m_2")
	_, ml, ed := me.Secrets()
	key := recoveryMust(hybridsig.FromSeeds(ml, ed))
	rotate := func() vault.Record {
		s := recoveryMust(p.open("m_1", id, me, founder))
		r := recoveryMust(s.ChangeMembership(vaultclient.MembershipChange{Action: "role", Target: p.pin("m_3"), Role: vault.Editor}))
		for i := range r.State.Members {
			if r.State.Members[i].User == "m_3" {
				r.State.Members[i].Role = vault.Reader
			}
		}
		r.Change, r.Target, r.Signature = "rotate", "", nil
		return recoveryMust(vault.Workspace.Sign(r, key))
	}
	rekey := func() vault.Record {
		return recoveryMust(recoveryMust(p.open("m_1", id, me, founder)).Rekey(vaultclient.MemberPin{User: "m_2", Fingerprint: replaced.PublicKey().Fingerprint()}, replaced.PublicKey(), nil))
	}
	p.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-m_3',?,1)`, p.org)
	p.refused(t, "rotate with a gone member", "m_1", rotate(), nil)
	p.refused(t, "rekey with a gone member", "m_1", rekey(), nil)
	p.exec(t, `DELETE FROM drive_erasures`)
	p.exec(t, `UPDATE users SET status=? WHERE id='m_3'`, drive.UserPaused)
	p.commit(t, "m_1", rotate(), nil)
	p.commit(t, "m_1", rekey(), nil)
}

// A public key goes once nothing names it: also when the vault that kept it was waiting for its history
// after a restore and is dropped instead, never while another one waits, and in its own organization only.
func TestGoneKeysAfterAWaitingVaultIsDropped(t *testing.T) {
	t.Parallel()
	p := newVaultPeople(t, "m_1", "m_2", "m_3")
	other := uuid.NewString()
	p.exec(t, `INSERT INTO drive_orgs(id,status) VALUES(?,'active')`, other)
	named, waits, alsoWaits := p.create(t, "m_1", [2]string{"m_2", vault.Reader}), p.create(t, "m_1"), p.create(t, "m_1")
	// The other organization has a key of somebody gone whom nothing names, and nobody asked about it.
	p.exec(t, `INSERT INTO drive_vault_user_keys(org_id,user_id,body) SELECT ?,'left',body FROM drive_vault_user_keys WHERE user_id='m_1'`, other)
	p.exec(t, `UPDATE drive_vaults SET restored=1 WHERE id IN (?,?)`, waits, alsoWaits)
	for i, user := range []string{"m_2", "m_3"} {
		p.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES(?,?,?)`, "sub-"+user, p.org, i+1)
	}
	_, err := p.d.EraseMembers(p.ctx)
	noErr(t, "erase", err)
	drop := func(id string) {
		t.Helper()
		p.exec(t, `INSERT INTO drive_workspaces(id,name,quota,org_id,deleted_at) VALUES(?,?,1,?,'2020-01-01T00:00:00Z')`, "gone-"+id, "gone-"+id, p.org)
		p.exec(t, `INSERT INTO drive_workspace_vaults(workspace,org_id,vault_id) VALUES(?,?,?)`, "gone-"+id, p.org, id)
		_, err := p.d.PurgeDeletedWorkspaces(p.ctx, time.Now(), 1)
		noErr(t, "purge", err)
		noErr(t, "clean up", p.d.DropGoneKeys(p.ctx))
	}
	for i, c := range []struct {
		drop string
		want [3]int // the keys of m_2, m_3 and the other organization's
	}{{waits, [3]int{1, 1, 1}}, {alsoWaits, [3]int{1, 0, 1}}, {named, [3]int{0, 0, 1}}} {
		drop(c.drop)
		if got := [3]int{p.keys(t, "m_2"), p.keys(t, "m_3"), p.keys(t, "left")}; got != c.want {
			t.Fatalf("after vault %d: %v, want %v", i+1, got, c.want)
		}
	}
	if p.keys(t, "m_1") != 1 {
		t.Fatal("somebody with an account lost their key")
	}
	if n := p.count(t, `SELECT COUNT(*) FROM server_settings WHERE key LIKE 'vault_keys_gone:%'`); n != 0 {
		t.Fatalf("%d organizations are looked at for ever", n)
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
