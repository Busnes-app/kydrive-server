package drive_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

// A restore lost keys, and their replacements, of members who were erased since. Nobody could open the
// folder for the first time any more, until a member whose device still holds them gives them back.
func TestLostKeysOfGoneMembersComeBack(t *testing.T) {
	t.Parallel()
	p := newVaultPeople(t, "m_1", "m_2", "m_3", "m_4", "m_5")
	founder := p.pin("m_1")
	id := p.create(t, "m_1", [2]string{"m_2", vault.Editor}, [2]string{"m_3", vault.Reader}, [2]string{"m_4", vault.Reader})
	first := vault.Key(p.id["m_3"].PublicKey())
	replaced := p.replaceKey(t, "m_3")
	r, err := recoveryMust(p.open("m_1", id, p.id["m_1"], founder)).Rekey(vaultclient.MemberPin{User: "m_3", Fingerprint: replaced.PublicKey().Fingerprint()}, replaced.PublicKey(), nil)
	p.commit(t, "m_1", r, err)
	chain, _, err := p.d.VaultRecoveryHistory(p.ctx, "m_2", "m_3", first.Fingerprint(), 0)
	noErr(t, "chain", err)
	if len(chain) != 2 {
		t.Fatalf("%d records", len(chain))
	}
	m3 := drive.GivenKey{User: "m_3", Key: vault.Key(replaced.PublicKey()), Chain: chain}
	m4 := drive.GivenKey{User: "m_4", Key: vault.Key(p.id["m_4"].PublicKey())}
	give := func(keys ...drive.GivenKey) {
		t.Helper()
		noErr(t, "give", p.d.GiveVaultKeys(p.ctx, "m_2", id, keys))
	}
	opens := func(want bool, when string) {
		t.Helper()
		if _, err := p.open("m_2", id, p.id["m_2"], founder); (err == nil) != want {
			t.Fatalf("%s: %v, want it to open: %v", when, err, want)
		}
	}
	lose := func(user string) { p.exec(t, `DELETE FROM drive_vault_user_keys WHERE user_id=?`, user) }

	// With an account they enroll it again themselves.
	lose("m_4")
	give(m4)
	if p.keys(t, "m_4") != 0 {
		t.Fatal("the key of somebody with an account was stored")
	}
	noErr(t, "enroll", p.d.EnrollVaultKey(p.ctx, "m_4", drive.VaultKey(m4.Key)))

	p.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-m_3',?,1),('sub-m_4',?,2)`, p.org, p.org)
	_, err = p.d.EraseMembers(p.ctx)
	noErr(t, "erase", err)
	opens(true, "before")

	old := string(recoveryMust(json.Marshal(first)))
	sizes := func() string {
		return p.str(t, `SELECT COALESCE(MIN(CASE WHEN sequence=1 THEN chain_bytes END),0)||' '||COALESCE(MAX(CASE WHEN sequence=2 THEN chain_bytes END),0) FROM drive_vault_recovery WHERE user_id='m_3'`)
	}
	whole := sizes()
	for name, sql := range map[string][]string{
		"both keys":                  {`DELETE FROM drive_vault_user_keys WHERE user_id IN ('m_3','m_4')`},
		"the replacement":            {`DELETE FROM drive_vault_recovery WHERE user_id='m_3' AND sequence=2`, `UPDATE drive_vault_user_keys SET body='` + old + `' WHERE user_id='m_3'`},
		"the whole chain":            {`DELETE FROM drive_vault_recovery WHERE user_id='m_3'`, `UPDATE drive_vault_user_keys SET body='` + old + `' WHERE user_id='m_3'`},
		"what was before":            {`DELETE FROM drive_vault_recovery WHERE user_id='m_3' AND sequence=1`},
		"the chain, but not the key": {`DELETE FROM drive_vault_recovery WHERE user_id='m_3'`},
	} {
		for _, q := range sql {
			p.exec(t, q)
		}
		opens(false, name)
		give(m3, m4)
		opens(true, name)
		if n := p.count(t, `SELECT COUNT(*) FROM drive_vault_recovery WHERE user_id='m_3' AND recovery_copy IS NULL AND keyring_envelope=''`); n != 2 {
			t.Fatalf("%s: %d records without a copy, want 2", name, n)
		}
		if got := sizes(); got != whole {
			t.Fatalf("%s: chain sizes %s, want %s", name, got, whole)
		}
	}
	events := `SELECT COUNT(*) FROM drive_events WHERE action='vault.keys_given'`
	n := p.count(t, events)
	give(m3, m4)
	if p.count(t, events) != n {
		t.Fatal("keys that are here were stored again")
	}

	// Only what the folder's history names, or a signed chain leads to from there.
	lose("m_3")
	lose("m_4")
	other := vault.Key(p.id["m_5"].PublicKey())
	forged := append([]vault.RecoveryRecord{}, chain...)
	forged[1].Key = other
	for name, g := range map[string]drive.GivenKey{
		"another key":                {User: "m_4", Key: other},
		"somebody else's key":        {User: "m_4", Key: first},
		"never a member":             {User: "m_9", Key: other},
		"a chain to another key":     {User: "m_3", Key: other, Chain: chain},
		"a forged chain":             {User: "m_3", Key: other, Chain: forged},
		"a chain with a gap":         {User: "m_3", Key: m3.Key, Chain: []vault.RecoveryRecord{chain[0], chain[0], chain[1]}},
		"somebody else's chain":      {User: "m_4", Key: m3.Key, Chain: chain},
		"no key":                     {User: "m_4"},
		"an older key alone":         {User: "m_3", Key: first},
		"the end of a chain alone":   {User: "m_3", Key: m3.Key, Chain: chain[1:]},
		"a chain nothing here names": {User: "m_5", Key: m3.Key, Chain: chain},
	} {
		give(g)
		if p.keys(t, "m_3")+p.keys(t, "m_4")+p.keys(t, "m_9") != 0 {
			t.Fatalf("%s was stored", name)
		}
	}
	for name, c := range map[string]struct {
		user string
		keys []drive.GivenKey
		want error
	}{
		"not a member": {"m_5", []drive.GivenKey{m4}, vault.ErrMissing},
		"nothing":      {"m_2", nil, vault.ErrInvalid},
		"twice one":    {"m_2", []drive.GivenKey{m4, m3, m4}, vault.ErrInvalid},
		"too many":     {"m_2", make([]drive.GivenKey, drive.MaxGivenKeys+1), vault.ErrInvalid},
	} {
		if err := p.d.GiveVaultKeys(p.ctx, c.user, id, c.keys); !errors.Is(err, c.want) {
			t.Fatalf("%s: %v, want %v", name, err, c.want)
		}
	}
	// A folder that waits for its history can't say whose a key is.
	p.exec(t, `UPDATE drive_vaults SET restored=? WHERE id=?`, time.Now().UnixMilli(), id)
	if err := p.d.GiveVaultKeys(p.ctx, "m_2", id, []drive.GivenKey{m4}); !errors.Is(err, vault.ErrRestored) {
		t.Fatalf("a restored folder: %v", err)
	}
	p.exec(t, `UPDATE drive_vaults SET restored=0 WHERE id=?`, id)
	give(m3, m4)
	opens(true, "at last")
}

// Every record repeats all members, so what only a manager's word brought back names nobody in the
// records after it either.
func TestKeysOnAManagersWordStayOut(t *testing.T) {
	t.Parallel()
	p := newVaultPeople(t, "m_1", "m_2", "m_3", "m_4", "m_5", "m_6")
	founder := p.pin("m_1")
	id := p.create(t, "m_1", [2]string{"m_2", vault.Editor}, [2]string{"m_3", vault.Reader}, [2]string{"m_4", vault.Reader})
	first := vault.Key(p.id["m_3"].PublicKey())
	replaced := p.replaceKey(t, "m_3")
	r, err := recoveryMust(p.open("m_1", id, p.id["m_1"], founder)).Rekey(vaultclient.MemberPin{User: "m_3", Fingerprint: replaced.PublicKey().Fingerprint()}, replaced.PublicKey(), nil)
	p.commit(t, "m_1", r, err)
	// m_5 stands for somebody whose key the manager made up.
	p.id["m_5"] = p.replaceKey(t, "m_5")
	planted, _, err := p.d.VaultRecoveryHistory(p.ctx, "m_2", "m_5", "", 0)
	noErr(t, "chain", err)
	s := recoveryMust(p.open("m_1", id, p.id["m_1"], founder))
	p.add(t, s, "m_1", "m_5", vault.Reader)
	word := p.count(t, `SELECT MAX(sequence) FROM drive_vault_records WHERE vault_id=?`, id)
	p.exec(t, `UPDATE drive_vault_records SET replayed=2 WHERE vault_id=? AND sequence=?`, id, word)

	// An ordinary record after it: the server takes it, though nobody has the key of m_5 any more.
	next, err := recoveryMust(p.open("m_1", id, p.id["m_1"], founder)).ChangeMembership(vaultclient.MembershipChange{Action: "add", Target: p.pin("m_6"), Key: p.id["m_6"].PublicKey(), Role: vault.Reader})
	p.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-m_3',?,1),('sub-m_4',?,2),('sub-m_5',?,3)`, p.org, p.org, p.org)
	p.exec(t, `DELETE FROM drive_vault_recovery`)
	p.exec(t, `DELETE FROM drive_vault_user_keys WHERE user_id IN ('m_3','m_4','m_5')`)
	p.commit(t, "m_1", next, err)
	if n := p.count(t, `SELECT COUNT(*) FROM drive_vault_records WHERE vault_id=? AND sequence>? AND replayed=0`, id, word); n != 1 {
		t.Fatalf("%d ordinary records after it", n)
	}

	key := vault.Key(p.id["m_5"].PublicKey())
	noErr(t, "alone", p.d.GiveVaultKeys(p.ctx, "m_1", id, []drive.GivenKey{{User: "m_5", Key: key}}))
	noErr(t, "with its chain", p.d.GiveVaultKeys(p.ctx, "m_1", id, []drive.GivenKey{{User: "m_5", Key: key, Chain: planted}}))
	if p.keys(t, "m_5") != 0 || p.count(t, `SELECT COUNT(*) FROM drive_vault_recovery`) != 0 {
		t.Fatal("a key was stored that only a manager's word named")
	}
	// What was named before it still counts, and stays the newest though that record went back to an older key.
	now := vault.Key(replaced.PublicKey())
	p.exec(t, `UPDATE drive_vault_records SET body=REPLACE(body,?,?) WHERE vault_id=? AND sequence>=?`, now.Fingerprint(), first.Fingerprint(), id, word)
	noErr(t, "an older key", p.d.GiveVaultKeys(p.ctx, "m_2", id, []drive.GivenKey{{User: "m_3", Key: first}}))
	if p.keys(t, "m_3") != 0 {
		t.Fatal("a manager's word made an older key the newest")
	}
	noErr(t, "keys from before", p.d.GiveVaultKeys(p.ctx, "m_2", id, []drive.GivenKey{{User: "m_3", Key: now}, {User: "m_4", Key: vault.Key(p.id["m_4"].PublicKey())}}))
	if p.keys(t, "m_3") != 1 || p.keys(t, "m_4") != 1 {
		t.Fatal("a key named before it did not come back")
	}
}

// The public recovery records of somebody who is gone come back in parts, from different devices, and
// what is stored first never keeps the true chain out.
func TestGivenChainsJoinOnlyWhatFits(t *testing.T) {
	t.Parallel()
	p := newVaultPeople(t, "m_1", "m_2", "m_3", "m_4", "m_6", "m_7")
	// m_3 replaced their key before the folder took them in, so its records name only the new one.
	before := vault.Key(p.id["m_3"].PublicKey())
	p.id["m_3"] = p.replaceKey(t, "m_3")
	id := p.create(t, "m_1", [2]string{"m_2", vault.Editor}, [2]string{"m_3", vault.Reader}, [2]string{"m_4", vault.Reader}, [2]string{"m_7", vault.Reader})
	now := vault.Key(p.id["m_3"].PublicKey())
	chain, _, err := p.d.VaultRecoveryHistory(p.ctx, "m_2", "m_3", "", 0)
	noErr(t, "chain", err)
	other := p.replaceKey(t, "m_6") // in no folder, and gone too
	stranger, _, err := p.d.VaultRecoveryHistory(p.ctx, "m_2", "m_6", "", 0)
	noErr(t, "another chain", err)
	p.exec(t, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES('sub-m_3',?,1),('sub-m_6',?,2)`, p.org, p.org)
	p.exec(t, `UPDATE users SET status='disabled' WHERE id='m_4'`)
	p.exec(t, `INSERT INTO users(id,username,email,role,status,sso_provider,sso_subject,created_at,updated_at,org_id) VALUES('m_b','m_b','m_b@local.test','user','active','kysignon','sub-m_b',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'org-b')`)
	if err := p.d.GiveVaultKeys(p.ctx, "m_b", id, []drive.GivenKey{{User: "m_3", Key: now}}); !errors.Is(err, vault.ErrMissing) {
		t.Fatalf("somebody of another organization: %v", err)
	}
	give := func(g drive.GivenKey) {
		t.Helper()
		noErr(t, "give", p.d.GiveVaultKeys(p.ctx, "m_2", id, []drive.GivenKey{g}))
	}
	key := func(user string) string {
		return p.str(t, `SELECT COALESCE(MAX(body),'') FROM drive_vault_user_keys WHERE user_id=?`, user)
	}
	body := func(k vault.Key) string { return string(recoveryMust(json.Marshal(k))) }
	rows := func() int { return p.count(t, `SELECT COUNT(*) FROM drive_vault_recovery WHERE user_id='m_3'`) }
	enrolled := func(k vault.Key) {
		p.exec(t, `INSERT INTO drive_vault_user_keys(org_id,user_id,body) VALUES(?,'m_3',?)`, p.org, body(k))
	}
	lose := func() {
		p.exec(t, `DELETE FROM drive_vault_user_keys WHERE user_id IN ('m_3','m_4','m_6','m_7')`)
	}
	whole := drive.GivenKey{User: "m_3", Key: now, Chain: chain}

	// The server is back at the key from before, with its record or without one.
	for _, records := range []int{0, 1} {
		lose()
		enrolled(before)
		if records == 1 {
			p.exec(t, `INSERT INTO drive_vault_recovery(org_id,user_id,sequence,body,key_fingerprint,chain_bytes) VALUES(?,'m_3',1,?,?,1)`, p.org, string(recoveryMust(json.Marshal(chain[0]))), before.Fingerprint())
		}
		give(whole)
		if key("m_3") != body(now) || rows() != 2 {
			t.Fatalf("back at the older key with %d records: %d records, key %s", records, rows(), key("m_3"))
		}
	}

	// A record alone, whose authority somebody altered. The true chain has to fit later.
	altered := chain[1]
	altered.Authority = append([]byte{}, chain[1].Authority...)
	altered.Authority[7] ^= 1
	lose()
	give(drive.GivenKey{User: "m_3", Key: now, Chain: []vault.RecoveryRecord{altered}})
	if rows() != 0 {
		t.Fatal("a later record was stored though nothing vouches for it")
	}
	give(drive.GivenKey{User: "m_3", Key: now}) // the key alone, from a browser that never had the chain
	give(whole)
	if key("m_3") != body(now) || rows() != 2 {
		t.Fatal("the chain did not join the key")
	}

	// Next to the first record it fits, or is refused.
	first := func() {
		lose()
		enrolled(before)
		p.exec(t, `INSERT INTO drive_vault_recovery(org_id,user_id,sequence,body,key_fingerprint) VALUES(?,'m_3',1,?,?)`, p.org, string(recoveryMust(json.Marshal(chain[0]))), before.Fingerprint())
	}
	first()
	give(drive.GivenKey{User: "m_3", Key: now, Chain: []vault.RecoveryRecord{altered}})
	if rows() != 1 || key("m_3") != body(before) {
		t.Fatal("an altered record joined")
	}
	give(drive.GivenKey{User: "m_3", Key: now, Chain: chain[1:]})
	if rows() != 2 || key("m_3") != body(now) {
		t.Fatal("the next record did not join")
	}
	// And in front of the second, which has to name it.
	p.exec(t, `DELETE FROM drive_vault_recovery WHERE user_id='m_3' AND sequence=1`)
	give(drive.GivenKey{User: "m_3", Key: before, Chain: chain[:1]})
	if rows() != 1 {
		t.Fatal("a chain was stored that leads to no key the folder names")
	}

	// A full chain takes no more.
	p.exec(t, `UPDATE drive_vault_recovery SET chain_bytes=? WHERE user_id='m_3'`, drive.MaxRecoveryChainBytes)
	give(whole)
	if rows() != 2 {
		t.Fatal("what a record counted from was not put right") // it counts again from the first record
	}

	// Who isn't gone, or isn't named, gets nothing.
	lose()
	give(drive.GivenKey{User: "m_4", Key: vault.Key(p.id["m_4"].PublicKey())})
	give(drive.GivenKey{User: "m_7", Key: vault.Key(p.id["m_7"].PublicKey())})
	give(drive.GivenKey{User: "m_6", Key: vault.Key(other.PublicKey()), Chain: stranger})
	if p.keys(t, "m_4")+p.keys(t, "m_6")+p.keys(t, "m_7") != 0 {
		t.Fatal("a key was stored of somebody who has an account, or whom no record names")
	}

	// A record that only a manager's word brought back after the witness lost heads too names nobody.
	p.exec(t, `UPDATE drive_vault_records SET replayed=2 WHERE vault_id=? AND sequence>1`, id)
	give(whole)
	if p.keys(t, "m_3") != 0 {
		t.Fatal("a key was stored on a manager's word")
	}
	p.exec(t, `UPDATE drive_vault_records SET replayed=1 WHERE vault_id=? AND sequence>1`, id)
	give(whole)
	if p.keys(t, "m_3") != 1 {
		t.Fatal("a record that a member gave back and the witness knows names nobody")
	}

	// What changed while the signatures were checked counts: the account, the member and the folder.
	lose()
	stored := func(want error) {
		t.Helper()
		if err := drive.StoreGivenKeys(p.ctx, p.d, "m_2", p.org, id, whole, drive.GivenKey{User: "m_4", Key: vault.Key(p.id["m_4"].PublicKey())}); !errors.Is(err, want) {
			t.Fatalf("%v, want %v", err, want)
		}
	}
	p.exec(t, `UPDATE drive_vaults SET restored=1 WHERE id=?`, id)
	stored(vault.ErrRestored)
	p.exec(t, `UPDATE drive_vaults SET restored=0 WHERE id=?`, id)
	p.exec(t, `UPDATE users SET status='disabled' WHERE id='m_2'`)
	stored(vault.ErrDenied)
	p.exec(t, `UPDATE users SET status='active' WHERE id='m_2'`)
	stored(nil)
	if p.keys(t, "m_3") != 1 || p.keys(t, "m_4") != 0 {
		t.Fatal("not only the key of the member who is gone was stored")
	}
}
