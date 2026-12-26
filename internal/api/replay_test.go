package api_test

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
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
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

// witnessMarker is a marker path in a new owner-only directory, as the witness requires.
func witnessMarker(t *testing.T) string {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "witness.marker")
}

// A capsule restore takes a vault's log back to before a `remove`. Until a member replays the
// lost record the vault takes no write; the server takes the replay only for a restored
// vault, in order, member-signed, ending at the witness's head; and the removal stays applied.
func TestVaultReplayAfterRestore(t *testing.T) {
	t.Parallel()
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
	witness, err := vault.InitializeWitness(t.Context(), filepath.Join(t.TempDir(), "witness.db"), witnessMarker(t), witnessKey, publisher.Public())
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
		signed, err := vault.Workspace.Sign(r, key)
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
	doc := vaultDocFixture{srv: srv, owner: manager, key: mgrSigning, identity: first, cp: snapshot, db: testdb.Open(t, cfg.Database),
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
	people, err := vault.People.Sign(remove, mgrSigning) // for a folder of the other kind
	if err != nil {
		t.Fatal(err)
	}
	replay(manager, []vault.Record{people}, latest, 400)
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
		if len(log.Records) != 2 || !log.Restored {
			t.Fatalf("staged records were listed: %d, restored=%v", len(log.Records), log.Restored)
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
	// The workspace's groups are the backup's and may still have the removed member, so a manager's
	// browser is told which records came back: it adds nobody whom those took out.
	if _, err := db.ExecContext(t.Context(), `INSERT INTO drive_workspace_vaults(org_id,workspace,vault_id) SELECT org_id,workspace,id FROM drive_vaults WHERE id=?`, create.Vault); err != nil {
		t.Fatal(err)
	}
	var listed struct{ Replayed []int64 }
	json.Unmarshal(request(manager, "GET", path+"/workspace-members", nil, 200).Body.Bytes(), &listed)
	if !slices.Equal(listed.Replayed, []int64{3, 4, 5}) {
		t.Fatalf("records given back: %v", listed.Replayed)
	}
	replay(manager, nil, latest, 409) // and the mark is gone
	var log drive.VaultHistory
	json.Unmarshal(request(manager, "GET", path+"/records", nil, 200).Body.Bytes(), &log)
	if len(log.Records) != 5 || log.Restored {
		t.Fatalf("after the replay: %d records, restored=%v", len(log.Records), log.Restored)
	}
}

// The restore reset marks every vault restored.
func TestRestoreResetMarksVaults(t *testing.T) {
	t.Parallel()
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
	// Both marks: the membership's (ReplayVault) and the feed's fence (ConfirmVaultFeed).
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM drive_vaults WHERE restored=0 OR feed_restored=0`).Scan(&open); err != nil || open != 0 {
		t.Fatalf("%d vaults left writable after a restore: %v", open, err)
	}
}

// A member added beyond the record cap can stage earlier batches without gaining live access.
func TestVaultReplayLateMember(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	publisher, witnessKey := must(hybridsig.Generate()), must(hybridsig.Generate())
	witness := must(vault.InitializeWitness(t.Context(), filepath.Join(t.TempDir(), "witness.db"), witnessMarker(t), witnessKey, publisher.Public()))
	t.Cleanup(func() { witness.Close() })
	cfg.Vault = config.VaultConfig{Publisher: publisher, Witness: witnessKey.Public()}
	srv := api.NewServer(cfg, st)
	f := recoveryFixture{t: t, srv: srv}
	origin := api.DeviceOriginForTest(srv)
	const manager, member = "usr_replaymgr", "usr_replaynew"
	mgr := linkSigned(t, srv, loginAs(t, srv, st, "replaymgr", "user"), origin)
	late := linkSigned(t, srv, loginAs(t, srv, st, "replaynew", "user"), origin)
	mgrKey, lateKey := must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateIdentity())
	mgrSession := must(vaultclient.NewSession(manager, drive.DefaultOrg, mgrKey))
	lateSession := must(vaultclient.NewSession(member, drive.DefaultOrg, lateKey))
	f.do(mgr, "PUT", "/api/vault-keys", mgrKey.PublicKey(), 204)
	f.do(late, "PUT", "/api/vault-keys", lateKey.PublicKey(), 204)

	create := must(mgrSession.CreateVault(vault.Workspace))
	d := st.Drive()
	snapshot := must(d.CommitVaultRecord(t.Context(), manager, create))
	records := []vault.Record{create}
	signing := signingKey(t, mgrKey)
	mgrRecipient := must(age.ParseHybridRecipient(mgrKey.PublicKey().Recipient))
	wrap := func(to age.Recipient, plaintext []byte) []byte {
		var b bytes.Buffer
		w := must(age.Encrypt(&b, to))
		must(w.Write(plaintext))
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	// Keep the generation chain and wraps valid while passing the 256-record cap.
	vaultKey := must(age.Decrypt(bytes.NewReader(create.State.Members[0].Wrap), must(age.ParseHybridIdentity(secretOf(mgrKey)))))
	firstSecret := must(io.ReadAll(vaultKey))
	generationKey := must(age.ParseHybridIdentity(string(firstSecret)))
	index := must(io.ReadAll(must(age.Decrypt(bytes.NewReader(create.State.NameIndex), generationKey))))
	for range vault.MaxReplay {
		next := must(age.GenerateHybridIdentity())
		r := records[len(records)-1]
		r.Sequence, r.Previous, r.Change = r.Sequence+1, r.Link().Hash(), "rotate"
		r.State.Generation++
		r.State.Recipient = next.Recipient().String()
		r.State.Previous = wrap(next.Recipient(), []byte(generationKey.String()))
		r.State.NameIndex = wrap(next.Recipient(), index)
		r.State.Members = slices.Clone(r.State.Members)
		r.State.Members[0].Wrap = wrap(mgrRecipient, []byte(next.String()))
		r = must(vault.Workspace.Sign(r, signing))
		must(d.CommitVaultRecord(t.Context(), manager, r))
		records = append(records, r)
		generationKey = next
	}
	add := records[len(records)-1]
	add.Sequence, add.Previous, add.Change, add.Target = add.Sequence+1, add.Link().Hash(), "add", member
	lateRecipient := must(age.ParseHybridRecipient(lateKey.PublicKey().Recipient))
	add.State.Members = append(slices.Clone(add.State.Members), vault.Member{User: member, Role: vault.Editor,
		Fingerprint: lateKey.PublicKey().Fingerprint(), Wrap: wrap(lateRecipient, []byte(generationKey.String()))})
	add = must(vault.Workspace.Sign(add, signing))
	latest := must(d.CommitVaultRecord(t.Context(), manager, add))
	records = append(records, add)
	for chunk := range slices.Chunk(records, vault.MaxReceipts) {
		receipts := make([]vault.Receipt, 0, len(chunk))
		for _, r := range chunk {
			receipts = append(receipts, must(vault.SignReceipt(publisher, latest.Log, r.Link())))
		}
		must(witness.Advance(t.Context(), latest.Log, receipts))
	}
	cp := rewindVaultForReplay(t, testdb.Open(t, cfg.Database), create.Vault, snapshot, witness)
	if _, err := lateSession.OpenHistory(vaultclient.HistoryInput{Kind: vault.Workspace, FirstOpen: true,
		Invite:  vaultclient.Invitation{Vault: create.Vault, Owner: pin(manager, mgrKey.PublicKey())},
		Records: records, Keys: map[string]vaultclient.MemberKey{manager: mgrKey.PublicKey(), member: lateKey.PublicKey()},
		Checkpoint: cp, WitnessKey: base64.StdEncoding.EncodeToString(witnessKey.Public().Bytes()),
	}); err != nil {
		t.Fatal(err)
	}
	batches := must(lateSession.Replay(snapshot))
	if len(batches) < 2 || batches[len(batches)-1].Membership != nil {
		t.Fatal("the builder did not split history at the request limits")
	}
	for _, batch := range batches[:len(batches)-1] {
		if batch.Membership == nil {
			t.Fatal("the builder omitted membership before the join")
		}
	}

	path := "/api/vaults/" + create.Vault
	absent := batches[0]
	absent.Membership = nil
	f.do(late, "POST", path+"/replay", absent, 404)
	mismatch := batches[0]
	mismatch.Membership = &records[len(records)-2]
	f.do(late, "POST", path+"/replay", mismatch, 400)
	wrongHash := add
	wrongHash.State.Members = slices.Clone(add.State.Members)
	wrongHash.State.Members[len(wrongHash.State.Members)-1].Role = vault.Reader
	mismatch.Membership = &wrongHash
	f.do(late, "POST", path+"/replay", mismatch, 400)

	var result struct {
		vault.Head
		Restored bool
	}
	for _, batch := range batches[:len(batches)-1] {
		f.decode(f.do(late, "POST", path+"/replay", batch, 200), &result)
		if result.Head != snapshot || !result.Restored {
			t.Fatalf("an early batch installed the staged head: %+v", result)
		}
		f.do(late, "GET", path+"/records", nil, 404)
		f.do(late, "POST", path+"/check", map[string]any{"checkpoint": cp, "edit": true}, 404)
	}
	f.decode(f.do(late, "POST", path+"/replay", batches[len(batches)-1], 200), &result)
	if result.Head != latest || result.Restored {
		t.Fatalf("last batch did not install the witnessed head: %+v", result)
	}
	f.do(late, "POST", path+"/check", map[string]any{"checkpoint": cp, "edit": true}, 204)
}

// Model the database the capsule supplies and obtain a checkpoint issued after the reset.
func rewindVaultForReplay(t *testing.T, db *sql.DB, id string, head vault.Head, witness *vault.Witness) vault.Checkpoint {
	t.Helper()
	ctx := t.Context()
	must(db.ExecContext(ctx, `DELETE FROM drive_vault_records WHERE vault_id=? AND sequence>?`, id, head.Sequence))
	restored := time.Now().UnixMilli()
	must(db.ExecContext(ctx, `UPDATE drive_vaults SET sequence=?,hash=?,restored=? WHERE id=?`, head.Sequence, head.Hash, restored, id))
	for {
		cp := must(witness.Current(ctx, head.Log))
		if cp.IssuedMS > restored {
			return cp
		}
		time.Sleep(time.Millisecond)
	}
}

// A surviving device can replay a witnessed rekey from public records after the target is gone.
func TestVaultReplayErasedRekey(t *testing.T) {
	t.Parallel()
	_, st, cfg := setupTestServer(t)
	publisher, witnessKey := must(hybridsig.Generate()), must(hybridsig.Generate())
	witness := must(vault.InitializeWitness(t.Context(), filepath.Join(t.TempDir(), "witness.db"), witnessMarker(t), witnessKey, publisher.Public()))
	t.Cleanup(func() { witness.Close() })
	cfg.Vault = config.VaultConfig{Publisher: publisher, Witness: witnessKey.Public()}
	srv := api.NewServer(cfg, st)
	f := &recoveryFixture{t: t, srv: srv, witness: witness, wkey: base64.StdEncoding.EncodeToString(witnessKey.Public().Bytes())}
	origin := api.DeviceOriginForTest(srv)
	const manager, target, org = "usr_rekeymgr", "usr_rekeytarget", drive.DefaultOrg
	mgr := linkSigned(t, srv, loginAs(t, srv, st, "rekeymgr", "user"), origin)
	member := linkSigned(t, srv, loginAs(t, srv, st, "rekeytarget", "user"), origin)
	mgrKey, initial, old, next := must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateIdentity())
	authority, rotated := must(vaultclient.GenerateRecoveryKey()), must(vaultclient.GenerateRecoveryKey())
	session := must(vaultclient.NewSession(manager, org, mgrKey))
	f.do(mgr, "PUT", "/api/vault-keys", mgrKey.PublicKey(), 204)
	f.do(member, "PUT", "/api/vault-keys", initial.PublicKey(), 204)
	register := must(vaultclient.RegisterRecovery(org, target, initial, authority))
	f.do(member, "POST", "/api/vault-recovery", register, 204)
	era := must(vaultclient.ReplaceIdentity(register.Record, authority, old))
	f.do(member, "POST", "/api/vault-recovery", era, 204)

	create := must(session.CreateVault(vault.Workspace))
	path := "/api/vaults/" + create.Vault
	f.do(mgr, "POST", path+"/records", create, 200)
	owner := pin(manager, mgrKey.PublicKey())
	keys := map[string]vaultclient.MemberKey{manager: mgrKey.PublicKey(), target: old.PublicKey()}
	if err := f.open(session, mgr, create.Vault, owner, keys, nil); err != nil {
		t.Fatal(err)
	}
	add := must(session.ChangeMembership(vaultclient.MembershipChange{Action: "add", Target: pin(target, old.PublicKey()), Key: old.PublicKey()}))
	f.do(mgr, "POST", path+"/records", add, 200)
	if err := f.open(session, mgr, create.Vault, owner, keys, nil); err != nil {
		t.Fatal(err)
	}
	snapshot := f.cp.Head

	rotate := must(vaultclient.RotateRecovery(era.Record, old, authority, rotated))
	f.do(member, "POST", "/api/vault-recovery", rotate, 204)
	replace := must(vaultclient.ReplaceIdentity(rotate.Record, rotated, next))
	f.do(member, "POST", "/api/vault-recovery", replace, 204)
	rekey := must(session.Rekey(pin(target, next.PublicKey()), next.PublicKey(), nil))
	f.do(mgr, "POST", path+"/records", rekey, 200)
	keys[target] = next.PublicKey()
	chains := map[string][]vault.RecoveryRecord{target: {era.Record, rotate.Record, replace.Record}}
	if err := f.open(session, mgr, create.Vault, owner, keys, chains); err != nil {
		t.Fatal(err)
	}
	db := testdb.Open(t, cfg.Database)
	cp := rewindVaultForReplay(t, db, create.Vault, snapshot, witness)
	if _, err := session.OpenHistory(vaultclient.HistoryInput{Kind: vault.Workspace, FirstOpen: true,
		Invite:  vaultclient.Invitation{Vault: create.Vault, Owner: owner},
		Records: []vault.Record{create, add, rekey}, Keys: keys, Recovery: chains,
		Checkpoint: cp, WitnessKey: f.wkey,
	}); err != nil {
		t.Fatal(err)
	}
	batches := must(session.Replay(snapshot))
	if len(batches) != 1 {
		t.Fatalf("replay batches: got %d, want 1", len(batches))
	}
	proof := batches[0].Recovery[rekey.Sequence]
	if len(proof) != 2 || proof[0].Hash() != rotate.Record.Hash() || proof[1].Hash() != replace.Record.Hash() {
		t.Fatal("the replay builder did not choose the shortest rekey authority proof")
	}
	in := batches[0]
	// Supplied proof must not turn a local recovery read error into success.
	must(db.ExecContext(t.Context(), `UPDATE drive_vault_recovery SET body='{' WHERE org_id=? AND user_id=? AND sequence=1`, org, target))
	f.do(mgr, "POST", path+"/replay", in, 503)
	// The restored database has already applied the erasure. Removing the directory key
	// cascades to every public recovery row and the encrypted copy.
	must(db.ExecContext(t.Context(), `DELETE FROM drive_vault_user_keys WHERE org_id=? AND user_id=?`, org, target))
	if err := st.Users().DeleteUser(t.Context(), target); err != nil {
		t.Fatal(err)
	}
	absent := in
	absent.Recovery = nil
	f.do(mgr, "POST", path+"/replay", absent, 409)
	invalidAuthority := rotate.Record
	invalidAuthority.Authority = nil
	for _, proof := range [][]vault.RecoveryRecord{
		{era.Record, replace.Record},
		{replace.Record, rotate.Record, era.Record},
		{era.Record, invalidAuthority, replace.Record},
	} {
		bad := in
		bad.Recovery = map[int64][]vault.RecoveryRecord{rekey.Sequence: proof}
		f.do(mgr, "POST", path+"/replay", bad, 409)
	}
	f.do(mgr, "POST", path+"/replay", in, 200)
	f.do(mgr, "POST", path+"/check", map[string]any{"checkpoint": cp, "edit": true}, 204)
	for _, query := range []string{
		`SELECT COUNT(*) FROM users WHERE id=?`,
		`SELECT COUNT(*) FROM drive_vault_user_keys WHERE user_id=?`,
		`SELECT COUNT(*) FROM drive_vault_recovery WHERE user_id=?`,
	} {
		var count int
		if err := db.QueryRowContext(t.Context(), query, target).Scan(&count); err != nil || count != 0 {
			t.Fatalf("erased state was present after replay (%d): %v", count, err)
		}
	}
}
