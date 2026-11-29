package api_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// A capsule restore takes a vault's log back to before a `remove`. Until a member replays the
// lost record the vault takes no write; the server takes the replay only for a restored
// vault, in order, member-signed, ending at the witness's head; and the removal stays applied.
func TestVaultReplayAfterRestore(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	gen := func() *hybridsig.PrivateKey {
		key, err := hybridsig.Generate()
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	ident := func() *age.HybridIdentity {
		id, err := age.GenerateHybridIdentity()
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	publisher, witnessKey := gen(), gen()
	witness, err := vault.InitializeWitness(t.Context(), filepath.Join(t.TempDir(), "witness.db"), witnessKey, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer witness.Close()
	cfg.Vault = config.VaultConfig{Publisher: publisher, Witness: witnessKey.Public(), Gateway: testGatewayPublic()}
	srv = api.NewServer(cfg, st)
	origin := api.DeviceOriginForTest(srv)
	manager := linkSigned(t, srv, loginAs(t, srv, st, "rmgr", "user"), origin)
	member := linkSigned(t, srv, loginAs(t, srv, st, "rnew", "user"), origin)
	outsider := linkSigned(t, srv, loginAs(t, srv, st, "routsider", "user"), origin)
	request := func(device *signer, method, path string, payload any, want int) *httptest.ResponseRecorder {
		t.Helper()
		data, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		w := serve(srv, device.request(method, path, data))
		if w.Code != want {
			t.Fatalf("%s %s: status %d, want %d (%s)", method, path, w.Code, want, w.Body)
		}
		return w
	}
	wrap := func(to age.Recipient, data string) []byte {
		var out bytes.Buffer
		w, err := age.Encrypt(&out, to)
		if err == nil {
			_, err = w.Write([]byte(data))
		}
		if err == nil {
			err = w.Close()
		}
		if err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	sign := func(r vault.Record, key *hybridsig.PrivateKey) vault.Record {
		signed, err := r.Sign(key)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	mgrSigning, memberSigning := gen(), gen()
	mgrID, memberID, first, second := ident(), ident(), ident(), ident()
	mgrKey := drive.VaultKey{Recipient: mgrID.Recipient().String(), Signing: mgrSigning.Public().Bytes()}
	memberKey := drive.VaultKey{Recipient: memberID.Recipient().String(), Signing: memberSigning.Public().Bytes()}
	request(manager, "PUT", "/api/vault-keys", mgrKey, 204)
	request(member, "PUT", "/api/vault-keys", memberKey, 204)

	create := sign(vault.Record{Org: drive.DefaultOrg, Vault: uuid.NewString(), Sequence: 1, Change: "create", Signer: "usr_rmgr",
		State: vault.State{Generation: 1, Recipient: first.Recipient().String(), NameIndex: wrap(first.Recipient(), "index"),
			Members: []vault.Member{{User: "usr_rmgr", Fingerprint: mgrKey.Fingerprint(), Role: vault.Manager, Wrap: wrap(mgrID.Recipient(), first.String())}}}}, mgrSigning)
	add := create
	add.Sequence, add.Previous, add.Change, add.Target = 2, create.Link().Hash(), "add", "usr_rnew"
	add.State.Members = append(slices.Clone(create.State.Members), vault.Member{User: "usr_rnew", Fingerprint: memberKey.Fingerprint(), Role: vault.Editor, Wrap: wrap(memberID.Recipient(), first.String())})
	add = sign(add, mgrSigning)
	remove := add
	remove.Sequence, remove.Previous, remove.Change, remove.Target = 3, add.Link().Hash(), "remove", "usr_rnew"
	remove.State = vault.State{Generation: 2, Recipient: second.Recipient().String(), Previous: wrap(second.Recipient(), first.String()),
		NameIndex: wrap(second.Recipient(), "index"), Members: []vault.Member{{User: "usr_rmgr", Fingerprint: mgrKey.Fingerprint(), Role: vault.Manager, Wrap: wrap(mgrID.Recipient(), second.String())}}}
	remove = sign(remove, mgrSigning)

	path := "/api/vaults/" + create.Vault
	var receipts []vault.Receipt
	for _, r := range []vault.Record{create, add} {
		var receipt vault.Receipt
		json.Unmarshal(request(manager, "POST", path+"/records", r, 200).Body.Bytes(), &receipt)
		receipts = append(receipts, receipt)
	}
	advance := func(receipts ...vault.Receipt) vault.Checkpoint {
		t.Helper()
		body, _ := json.Marshal(receipts)
		w := httptest.NewRecorder()
		witness.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/v1/logs/"+receipts[0].Log, bytes.NewReader(body)))
		var cp vault.Checkpoint
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &cp) != nil {
			t.Fatalf("advance: %d %s", w.Code, w.Body)
		}
		return cp
	}
	snapshot := advance(receipts...) // the head the backup holds
	check := func(device *signer, cp vault.Checkpoint, edit bool, want int) {
		t.Helper()
		request(device, "POST", path+"/check", map[string]any{"checkpoint": cp, "edit": edit}, want)
	}
	check(manager, snapshot, true, 204)
	// A document with an open editor at the snapshot's head.
	doc := vaultDocFixture{srv: srv, owner: manager, key: mgrSigning, identity: first, cp: snapshot,
		doc: vault.Document{Org: create.Org, Vault: create.Vault, File: uuid.NewString(), Generation: 1, Head: snapshot.Head, Signer: create.Signer}}
	doc.expectPublish(t, wrap(first.Recipient(), "export 1"), 1, 204)
	room := "0b000000000000000000000000000000"
	binding, bound, err := doc.bind(1, []string{room}, []vault.EditorGrant{
		{User: create.Signer, Role: vault.Manager, Wrapped: wrap(mgrID.Recipient(), "edit capability")},
		{User: "usr_rnew", Role: vault.Editor, Wrapped: wrap(memberID.Recipient(), "edit capability")},
	})
	if err != nil || bound.Code != 204 {
		t.Fatalf("bind: %v %v", bound, err)
	}
	doc.binding = binding.ID()
	lease, code := doc.lease(manager, true)
	if code != 200 || vaultRelayFixtureCheck(srv, lease, room, true) != 204 {
		t.Fatalf("editor lease %d", code)
	}
	replay := func(device *signer, records []vault.Record, cp vault.Checkpoint, want int) {
		t.Helper()
		request(device, "POST", path+"/replay", vault.Replay{Records: records, Keys: []vault.Key{mgrKey}, Checkpoint: cp}, want)
	}
	replay(manager, nil, snapshot, 409)  // not restored: nothing to replay
	replay(outsider, nil, snapshot, 404) // and a non-member learns nothing

	// Three records the backup will lose: the remove, then two rotations.
	fourth, fifth := ident(), ident()
	rotate := remove
	rotate.Sequence, rotate.Previous, rotate.Change, rotate.Target = 4, remove.Link().Hash(), "rotate", ""
	rotate.State = vault.State{Generation: 3, Recipient: fourth.Recipient().String(), Previous: wrap(fourth.Recipient(), second.String()),
		NameIndex: wrap(fourth.Recipient(), "index"), Members: []vault.Member{{User: "usr_rmgr", Fingerprint: mgrKey.Fingerprint(), Role: vault.Manager, Wrap: wrap(mgrID.Recipient(), fourth.String())}}}
	rotate = sign(rotate, mgrSigning)
	rotate2 := rotate
	rotate2.Sequence, rotate2.Previous = 5, rotate.Link().Hash()
	rotate2.State = vault.State{Generation: 4, Recipient: fifth.Recipient().String(), Previous: wrap(fifth.Recipient(), fourth.String()),
		NameIndex: wrap(fifth.Recipient(), "index"), Members: []vault.Member{{User: "usr_rmgr", Fingerprint: mgrKey.Fingerprint(), Role: vault.Manager, Wrap: wrap(mgrID.Recipient(), fifth.String())}}}
	rotate2 = sign(rotate2, mgrSigning)
	var lost []vault.Receipt
	for _, r := range []vault.Record{remove, rotate, rotate2} {
		var receipt vault.Receipt
		json.Unmarshal(request(manager, "POST", path+"/records", r, 200).Body.Bytes(), &receipt)
		lost = append(lost, receipt)
	}
	latest := advance(lost...)

	// The restore: the capsule's log ends before the remove, and the reset marks the vault.
	db := testdb.Open(t, cfg.Database)
	for _, q := range []string{
		`DELETE FROM drive_vault_records WHERE vault_id='` + create.Vault + `' AND sequence>=3`,
		`UPDATE drive_vaults SET sequence=2,hash='` + snapshot.Head.Hash + `',restored=` + strconv.FormatInt(latest.IssuedMS, 10) + ` WHERE id='` + create.Vault + `'`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(q, err)
		}
	}
	fresh := latest
	for fresh.IssuedMS <= latest.IssuedMS {
		time.Sleep(time.Millisecond)
		if fresh, err = witness.Current(t.Context(), latest.Head.Log); err != nil {
			t.Fatal(err)
		}
	}
	// Issued before the restore, latest is no proof of the head now, even naming it.
	replay(manager, []vault.Record{remove}, latest, 409)
	latest = fresh

	// Read-only until replayed, even with a checkpoint naming the restored head.
	check(manager, snapshot, false, 204)
	check(manager, snapshot, true, 409)
	request(manager, "POST", path+"/records", remove, 409)
	doc.expectPublish(t, wrap(first.Recipient(), "export 2"), 2, 409)
	if vaultRelayFixtureCheck(srv, lease, room, true) != 403 {
		t.Fatal("the relay forwarded edits to a restored vault")
	}
	if got, err := doc.fetch(manager, "latest", 200); err != nil || string(got) != "export 1" {
		t.Fatalf("a restored vault is not readable: %v", err)
	}

	replay(outsider, []vault.Record{remove}, latest, 404)
	forged := remove
	forged.State.NameIndex = wrap(second.Recipient(), "the server's index")
	replay(manager, []vault.Record{forged}, latest, 400)
	unsigned := remove
	unsigned.Signature = sign(remove, memberSigning).Signature
	replay(manager, []vault.Record{unsigned}, latest, 400)
	replay(manager, []vault.Record{rotate2}, latest, 409)     // a gap
	replay(manager, []vault.Record{add, remove}, latest, 409) // rewrites the snapshot's own record
	// Dropping the lost records does not reach the witness's head.
	replay(manager, nil, latest, 409)
	replay(manager, nil, snapshot, 409)
	fork := add
	fork.Sequence, fork.Previous, fork.Change, fork.Target = 3, add.Link().Hash(), "rotate", ""
	third := ident()
	fork.State.Generation, fork.State.Recipient = 2, third.Recipient().String()
	fork.State.Previous, fork.State.NameIndex = wrap(third.Recipient(), first.String()), wrap(third.Recipient(), "index")
	fork.State.Members = slices.Clone(add.State.Members)
	fork.State.Members[0].Wrap, fork.State.Members[1].Wrap = wrap(mgrID.Recipient(), third.String()), wrap(memberID.Recipient(), third.String())
	fork = sign(fork, mgrSigning)
	// The member the lost records removed cannot replay without them.
	replay(member, nil, snapshot, 409)

	type replayed struct {
		vault.Head
		Restored bool `json:"restored"`
	}
	batch := func(records []vault.Record, cp vault.Checkpoint) replayed {
		t.Helper()
		var got replayed
		json.Unmarshal(request(manager, "POST", path+"/replay", vault.Replay{Records: records, Keys: []vault.Key{}, Checkpoint: cp}, 200).Body.Bytes(), &got)
		return got
	}
	// A manager's self-rekey without the recovery chain that moves their pin is refused.
	sixth, newSigning := ident(), gen()
	newKey := drive.VaultKey{Recipient: mgrID.Recipient().String(), Signing: newSigning.Public().Bytes()}
	rekey := add
	rekey.Sequence, rekey.Previous, rekey.Change, rekey.Target = 3, add.Link().Hash(), "rekey", "usr_rmgr"
	rekey.State.Generation, rekey.State.Recipient = 2, sixth.Recipient().String()
	rekey.State.Previous, rekey.State.NameIndex = wrap(sixth.Recipient(), first.String()), wrap(sixth.Recipient(), "index")
	rekey.State.Members = slices.Clone(add.State.Members)
	rekey.State.Members[0].Fingerprint = newKey.Fingerprint()
	rekey.State.Members[0].Wrap, rekey.State.Members[1].Wrap = wrap(mgrID.Recipient(), sixth.String()), wrap(memberID.Recipient(), sixth.String())
	request(manager, "POST", path+"/replay", vault.Replay{Records: []vault.Record{sign(rekey, newSigning)}, Keys: []vault.Key{newKey}, Checkpoint: latest}, 409)

	// Batches are staged past the head, where nothing reads them: until the staged log
	// reaches the witness's head, access stays the restored log's, whatever is staged.
	staged := func(records ...vault.Record) {
		t.Helper()
		if got := batch(records, latest); !got.Restored || got.Head != snapshot.Head {
			t.Fatalf("staged batch moved the head: %+v", got)
		}
		check(manager, snapshot, true, 409)
		if _, err := doc.fetch(member, "latest", 200); err != nil {
			t.Fatal("staging changed a member's access:", err)
		}
		var log drive.VaultHistory
		json.Unmarshal(request(manager, "GET", path+"/records?after=0", nil, 200).Body.Bytes(), &log)
		if len(log.Records) != 2 {
			t.Fatalf("staged records were listed: %d", len(log.Records))
		}
	}
	staged(fork)
	staged(remove, rotate)
	// The removed member can only restage an older branch, which changes nobody's access...
	request(member, "POST", path+"/replay", vault.Replay{Records: []vault.Record{fork}, Keys: []vault.Key{}, Checkpoint: latest}, 200)
	staged(fork)
	// ...and the true records replace it again over several batches.
	staged(remove)
	staged(rotate)
	forkTop := rotate2
	forkTop.State.NameIndex = wrap(fifth.Recipient(), "another index")
	replay(manager, []vault.Record{sign(forkTop, mgrSigning)}, latest, 409) // a fork at the witness's sequence
	if got := batch([]vault.Record{rotate2}, latest); got.Restored || got.Head != latest.Head {
		t.Fatalf("replayed head %+v, witness %+v", got, latest.Head)
	}
	check(manager, latest, true, 204)
	check(member, latest, false, 404) // the removal stays applied
	replay(manager, nil, latest, 409) // and the mark is gone
}

// The restore reset marks every vault restored.
func TestRestoreResetMarksVaults(t *testing.T) {
	_, st, cfg := setupTestServer(t)
	db := testdb.Open(t, cfg.Database)
	for _, q := range []string{
		`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES('` + drive.DefaultOrg + `','` + uuid.NewString() + `','log-a',1,'head')`,
		`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES('` + drive.DefaultOrg + `','` + uuid.NewString() + `','log-b',1,'head')`,
	} {
		if _, err := db.ExecContext(t.Context(), q); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.ResetAfterRestore(t.Context()); err != nil {
		t.Fatal(err)
	}
	var open int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM drive_vaults WHERE restored=0`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("%d vaults left writable after a restore: %v", open, err)
	}
}
