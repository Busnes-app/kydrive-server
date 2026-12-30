package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"syscall/js"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

// call goes through the kyDriveVault global, as the web app does.
func call(t *testing.T, action string, input any, out any) string {
	t.Helper()
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var result struct {
		Value json.RawMessage `json:"value"`
		Error string          `json:"error"`
	}
	if err := json.Unmarshal([]byte(js.Global().Call("kyDriveVault", action, string(body)).String()), &result); err != nil {
		t.Fatal(err)
	}
	if result.Error == "" && out != nil {
		if err := json.Unmarshal(result.Value, out); err != nil {
			t.Fatal(err)
		}
	}
	return result.Error
}

func must(t *testing.T, action string, input any, out any) {
	t.Helper()
	if e := call(t, action, input, out); e != "" {
		t.Fatalf("%s: %s", action, e)
	}
}

// transfer goes through kyDriveVaultBytes.
func transfer(action string, handle any, p any) ([]byte, string) {
	if b, ok := p.([]byte); ok {
		array := js.Global().Get("Uint8Array").New(len(b))
		js.CopyBytesToJS(array, b)
		p = array
	}
	r := js.Global().Call("kyDriveVaultBytes", action, handle, p)
	if e := r.Get("error"); !e.IsUndefined() {
		return nil, e.String()
	}
	out := make([]byte, r.Get("bytes").Length())
	js.CopyBytesToGo(out, r.Get("bytes"))
	return out, ""
}

func link(t *testing.T, b *browser, a account) {
	t.Helper()
	if _, err := b.invoke("device", nil); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(a)
	if _, err := b.invoke("link", raw); err != nil {
		t.Fatal(err)
	}
}

func TestBrowserVaultActions(t *testing.T) {
	b := &browser{}
	register(b)
	acct := account{Token: "kyd_test", User: "usr_a", Org: uuid.NewString()}
	link(t, b, acct)
	var sealedKey []byte
	must(t, "createKey", "correct horse battery", &sealedKey)
	var pin vaultclient.MemberPin
	var key vaultclient.MemberKey
	must(t, "identity", nil, &pin)
	must(t, "publicKey", nil, &key)
	var create, people vault.Record
	for _, in := range []map[string]any{{}, {"Kind": ""}, {"Kind": "group"}} {
		if e := call(t, "createVault", in, nil); e == "" {
			t.Fatalf("made a vault from %v", in)
		}
	}
	must(t, "createVault", map[string]any{"Kind": vault.People}, &people)
	must(t, "createVault", map[string]any{"Kind": vault.Workspace}, &create)
	witness, _ := hybridsig.Generate()
	head := vault.Head{Log: create.Link().Hash(), Sequence: 1, Hash: create.Link().Hash()}
	cp := vault.Checkpoint{Head: head, IssuedMS: time.Now().UnixMilli()}
	msg, _ := json.Marshal(struct {
		Head     vault.Head `json:"head"`
		IssuedMS int64      `json:"issued_ms"`
	}{cp.Head, cp.IssuedMS})
	cp.Signature, _ = witness.Sign("kydrive-vault-checkpoint-v1", msg)
	must(t, "openVault", vaultclient.HistoryInput{Kind: vault.Workspace, FirstOpen: true, Invite: vaultclient.Invitation{Vault: create.Vault, Owner: pin}, Records: []vault.Record{create},
		Keys: map[string]vaultclient.MemberKey{"usr_a": key}, Checkpoint: cp, WitnessKey: base64.StdEncoding.EncodeToString(witness.Public().Bytes())}, nil)
	// The web vaults' JSON reaches the pin checks: no pin needs FirstOpen, and a pin the history
	// does not reach is a rollback, refused also by the Session's own floor.
	history := map[string]any{"Kind": vault.Workspace, "Invite": vaultclient.Invitation{Vault: create.Vault, Owner: pin}, "Records": []vault.Record{create},
		"Keys": map[string]vaultclient.MemberKey{"usr_a": key}, "Checkpoint": cp, "WitnessKey": base64.StdEncoding.EncodeToString(witness.Public().Bytes())}
	if e := call(t, "verifyHistory", history, nil); !strings.Contains(e, "FirstOpen") {
		t.Fatalf("verified without a pin or FirstOpen: %q", e)
	}
	history["Pin"] = vault.Head{Log: head.Log, Sequence: 2, Hash: head.Hash}
	if e := call(t, "openVault", history, nil); !strings.Contains(e, "rolled back") {
		t.Fatalf("opened behind its pin: %q", e)
	}
	history["Pin"] = head
	// The page says what it opens the vault as; without that, or as the other kind, nothing opens.
	for _, kind := range []any{nil, "", "group", vault.People} {
		history["Kind"] = kind
		for _, action := range []string{"verifyHistory", "openVault"} {
			if e := call(t, action, history, nil); e == "" {
				t.Fatalf("%s took a workspace's vault as %v", action, kind)
			}
		}
	}
	history["Kind"] = vault.Workspace
	must(t, "openVault", history, nil)
	var kind vault.Kind
	if must(t, "vaultKind", nil, &kind); kind != vault.Workspace {
		t.Fatalf("a workspace's vault is of kind %q", kind)
	}
	key1 := map[string]vaultclient.MemberKey{"usr_a": key}
	folder := map[string]any{"Kind": vault.People, "FirstOpen": true, "Invite": vaultclient.Invitation{Vault: people.Vault, Owner: pin}, "Records": []vault.Record{people}, "Keys": key1}
	must(t, "verifyHistory", folder, nil)
	folder["Kind"] = vault.Workspace
	if e := call(t, "verifyHistory", folder, nil); e == "" {
		t.Fatal("a folder that people share passed as a workspace")
	}

	// confirm checks the verified feed against a witness checkpoint of its head, as the web
	// vault does after reading the feed; nothing is listed or signed on an unconfirmed tree.
	sign := func(h vault.Head) vault.Checkpoint {
		c := vault.Checkpoint{Head: h, IssuedMS: time.Now().UnixMilli()}
		m, _ := json.Marshal(struct {
			Head     vault.Head `json:"head"`
			IssuedMS int64      `json:"issued_ms"`
		}{c.Head, c.IssuedMS})
		c.Signature, _ = witness.Sign("kydrive-vault-checkpoint-v1", m)
		return c
	}
	var feedPin *vault.Head
	confirm := func() {
		t.Helper()
		var feed struct {
			Head   vault.Head `json:"head"`
			Logs   []string   `json:"logs"`
			Epoch  int64      `json:"epoch"`
			Epochs []int64    `json:"epochs"`
		}
		must(t, "treeFeed", nil, &feed)
		var next string
		must(t, "treeFeedLog", map[string]int64{"Epoch": 1}, &next)
		if len(feed.Logs) != 2 || feed.Logs[0] != feed.Head.Log || feed.Logs[1] != next || feed.Epoch != 0 || len(feed.Epochs) != 1 || feed.Epochs[0] != 0 {
			t.Fatalf("treeFeed returned %+v", feed)
		}
		ahead := feed.Head
		ahead.Sequence++
		if e := call(t, "treeCheckFeed", vaultclient.FeedCheck{Pin: feedPin, FirstOpen: feedPin == nil, Checkpoints: []vault.Checkpoint{sign(ahead)}, NextUnknown: true}, nil); e == "" {
			t.Fatal("a feed behind the witness was confirmed")
		}
		seen := feed.Head
		seen.Sequence++
		if e := call(t, "treeCheckFeed", vaultclient.FeedCheck{Pin: &seen, Checkpoints: []vault.Checkpoint{sign(feed.Head)}, NextUnknown: true}, nil); e != vaultclient.ErrFeedRolledBack.Error() {
			t.Fatalf("a feed older than this device saw: %q", e)
		}
		var confirmed vault.Head
		must(t, "treeCheckFeed", vaultclient.FeedCheck{Pin: feedPin, FirstOpen: feedPin == nil, Checkpoints: []vault.Checkpoint{sign(feed.Head)}, NextUnknown: true}, &confirmed)
		feedPin = &confirmed
	}

	// Tree: create a file, then a version, and list it with its opened name.
	file := uuid.NewString()
	if e := call(t, "treeList", map[string]string{"Parent": ""}, nil); e == "" {
		t.Fatal("listed a tree before treeReset")
	}
	must(t, "treeReset", map[string]string{"Vault": create.Vault}, nil)
	if e := call(t, "treeChange", vaultclient.TreeChange{Action: vault.Create, Kind: vault.FileItem, Item: file, Name: "notes.txt"}, nil); e == "" {
		t.Fatal("signed on an unconfirmed tree")
	}
	confirm()
	var op vault.Deletion
	must(t, "treeChange", vaultclient.TreeChange{Action: vault.Create, Kind: vault.FileItem, Item: file, Name: "notes.txt"}, &op)
	var verified struct {
		Head   vault.TreeHead `json:"head"`
		Cursor int64          `json:"cursor"`
	}
	must(t, "treeVerify", map[string]any{"Entries": []vault.FeedEntry{{Seq: 1, Op: &op}}}, &verified)
	if verified.Cursor != 1 || verified.Head.Sequence != 1 || verified.Head.Hash != op.Hash() {
		t.Fatalf("treeVerify returned %+v", verified)
	}

	// Seal through handles and the byte path.
	body := bytes.Repeat([]byte("0123456789abcdef"), 9000)
	var handle int
	must(t, "sealBegin", map[string]any{"File": file, "Number": 1}, &handle)
	var ciphertext []byte
	for i := 0; i < len(body); i += 50000 {
		out, e := transfer("sealWrite", handle, body[i:min(i+50000, len(body))])
		if e != "" {
			t.Fatal(e)
		}
		ciphertext = append(ciphertext, out...)
	}
	if _, e := transfer("openWrite", handle, []byte("x")); e == "" {
		t.Fatal("wrote ciphertext to a sealing handle")
	}
	var sealed struct {
		Manifest vault.Revision `json:"manifest"`
		Tail     []byte         `json:"tail"`
	}
	must(t, "sealEnd", map[string]int{"Handle": handle}, &sealed)
	ciphertext = append(ciphertext, sealed.Tail...)
	if sealed.Manifest.Size != int64(len(ciphertext)) || sealed.Manifest.Digest != vault.Digest(ciphertext) {
		t.Fatal("the manifest does not cover the ciphertext")
	}
	if e := call(t, "sealEnd", map[string]int{"Handle": handle}, nil); e == "" {
		t.Fatal("ended a freed handle")
	}
	if e := call(t, "signRevision", sealed.Manifest, nil); e == "" {
		t.Fatal("signed a version on an unconfirmed tree")
	}
	confirm()
	draft, signed := sealed.Manifest, struct{ Manifest vault.Revision }{}
	must(t, "signRevision", draft, &signed)
	rekeyed := struct{ Rekeyed bool }{}
	otherKey := draft
	otherKey.Generation++
	if must(t, "signRevision", otherKey, &rekeyed); !rekeyed.Rekeyed || draft.Signature != nil || signed.Manifest.After != feedPin.Hash {
		t.Fatalf("signed %+v for the head %+v; another key: %v", signed.Manifest, feedPin, rekeyed)
	}
	sealed.Manifest = signed.Manifest
	must(t, "treeVerify", map[string]any{"Entries": []vault.FeedEntry{{Seq: 2, Revision: &sealed.Manifest}}}, &verified)
	if e := call(t, "signRevision", draft, nil); e == "" {
		t.Fatal("signed a number that is taken")
	}

	var items []treeEntry
	// Nothing found the files older: the check is only not done.
	if e := call(t, "treeList", map[string]string{"Parent": ""}, &items); e != errUnchecked.Error() {
		t.Fatalf("listed an unconfirmed tree: %q", e)
	}
	if e := call(t, "treeHolds", sealed.Manifest, nil); e == "" {
		t.Fatal("told a version of an unconfirmed tree")
	}
	if e := call(t, "treeVersions", map[string]string{"File": file}, nil); e == "" {
		t.Fatal("listed the versions of an unconfirmed tree")
	}
	if e := call(t, "treeHoldsOp", op, nil); e == "" {
		t.Fatal("told a statement of an unconfirmed tree")
	}
	confirm()
	// The version itself, however often it was signed, not another one with its number.
	var held, other1, next bool
	changed, later := sealed.Manifest, sealed.Manifest
	changed.Digest, later.Number = vault.Digest([]byte("other")), 2
	must(t, "treeHolds", draft, &held)
	must(t, "treeHolds", changed, &other1)
	must(t, "treeHolds", later, &next)
	if !held || other1 || next {
		t.Fatalf("treeHolds answered %v, %v, %v", held, other1, next)
	}
	var listed, none []treeVersion
	must(t, "treeVersions", map[string]string{"File": file}, &listed)
	must(t, "treeVersions", map[string]string{"File": uuid.NewString()}, &none)
	if len(listed) != 1 || listed[0] != (treeVersion{1, int64(len(body))}) || none == nil || len(none) != 0 {
		t.Fatalf("treeVersions answered %+v and %+v", listed, none)
	}
	// The statement itself, not another one that says the same.
	var said, unsaid bool
	must(t, "treeHoldsOp", op, &said)
	var twin vault.Deletion
	must(t, "treeChange", vaultclient.TreeChange{Action: vault.Move, Kind: vault.FileItem, Item: file, Name: "notes.txt"}, &twin)
	must(t, "treeHoldsOp", twin, &unsaid)
	if !said || unsaid {
		t.Fatalf("treeHoldsOp answered %v, %v", said, unsaid)
	}
	// A note for this browser itself: only the vault and browser it was made for open it.
	var sealedNote []byte
	var note string
	at := func(vaultID, device string) map[string]any {
		return map[string]any{"Vault": vaultID, "Device": device, "Note": "a place", "Sealed": sealedNote}
	}
	must(t, "localSeal", at(create.Vault, "this browser"), &sealedNote)
	must(t, "localOpen", at(create.Vault, "this browser"), &note)
	if note != "a place" || bytes.Contains(sealedNote, []byte(note)) {
		t.Fatalf("localOpen gave %q for %q", note, sealedNote)
	}
	if e := call(t, "localOpen", at(create.Vault, "another"), nil); e == "" {
		t.Fatal("opened another browser's note")
	}
	must(t, "treeList", map[string]string{"Parent": ""}, &items)
	if len(items) != 1 || items[0].Size == nil || *items[0].Size != int64(len(body)) {
		t.Fatalf("treeList sized a file of %d bytes as %+v", len(body), items)
	}
	// An intent is made for the head the change was signed for, and names what it changes.
	ls, _ := fakeStorage("")
	page := js.Global().Get("localStorage")
	js.Global().Set("localStorage", ls)
	defer js.Global().Set("localStorage", page)
	var made struct{ ID, Intent string }
	must(t, "intentCreate", map[string]any{"Vault": create.Vault, "Op": twin}, &made)
	if intent, err := vaultclient.DecodeIntent(create.Vault, made.ID, []byte(made.Intent)); err != nil || intent.Item != file || intent.Base != *feedPin {
		t.Fatalf("intent %+v, %v", intent, err)
	}
	if e := call(t, "intentCreate", map[string]any{"Vault": create.Vault, "Op": op}, nil); e == "" {
		t.Fatal("made an intent for a change signed for another head")
	}

	items[0].Size = nil
	if items[0] != (treeEntry{ID: file, Kind: vault.FileItem, State: "live", Latest: 1, Name: "notes.txt"}) {
		t.Fatalf("treeList returned %+v", items)
	}

	// A member-signed create whose sealed name does not open is listed, flagged.
	_, ml, ed := b.identity.Secrets()
	signing, _ := hybridsig.FromSeeds(ml, ed)
	other := uuid.NewString()
	must(t, "treeChange", vaultclient.TreeChange{Action: vault.Create, Kind: vault.FileItem, Item: other, Name: "other"}, &op)
	op.Name[0] ^= 1
	op, _ = op.Sign(signing)
	must(t, "treeVerify", map[string]any{"Entries": []vault.FeedEntry{{Seq: 3, Op: &op}}}, &verified)
	confirm()
	must(t, "treeList", map[string]string{"Parent": ""}, &items)
	if len(items) != 2 || items[0].ID != other || !items[0].NameError || items[0].Name != "" || items[0].Size != nil {
		t.Fatalf("an unopened name was not flagged: %+v", items)
	}

	// Open through handles; tampering fails at the end and frees the handle.
	open := func(ciphertext []byte) ([]byte, string) {
		var h int
		must(t, "openBegin", map[string]any{"File": file, "Number": 1, "Manifest": sealed.Manifest}, &h)
		var plain []byte
		for i := 0; i < len(ciphertext); i += 70000 {
			out, e := transfer("openWrite", h, ciphertext[i:min(i+70000, len(ciphertext))])
			if e != "" {
				return nil, e
			}
			plain = append(plain, out...)
		}
		var last []byte
		if e := call(t, "openEnd", map[string]int{"Handle": h}, &last); e != "" {
			return nil, e
		}
		return append(plain, last...), ""
	}
	if plain, e := open(ciphertext); e != "" || !bytes.Equal(plain, body) {
		t.Fatalf("round trip: %q", e)
	}
	if _, e := open(ciphertext[:len(ciphertext)-1]); e == "" {
		t.Fatal("a truncated revision opened")
	}
	// Only the manifest the verified tree records for that number opens (no rollback).
	if e := call(t, "openBegin", map[string]any{"File": file, "Number": 2, "Manifest": sealed.Manifest}, nil); e == "" {
		t.Fatal("opened a revision number the tree does not record")
	}
	// A validly signed revision 1 the tree never verified (another sealing) does not open either.
	var h2 int
	must(t, "sealBegin", map[string]any{"File": file, "Number": 1}, &h2)
	if _, e := transfer("sealWrite", h2, []byte("an older or forked body")); e != "" {
		t.Fatal(e)
	}
	var unverified struct {
		Manifest vault.Revision `json:"manifest"`
	}
	must(t, "sealEnd", map[string]int{"Handle": h2}, &unverified)
	if e := call(t, "openBegin", map[string]any{"File": file, "Number": 1, "Manifest": unverified.Manifest}, nil); e == "" {
		t.Fatal("opened a signed manifest that differs from the verified one")
	}
	if len(b.streams) != 0 {
		t.Fatalf("%d handles left open", len(b.streams))
	}
	// An abandoned stream is closed and its handle freed.
	var abandoned int
	must(t, "openBegin", map[string]any{"File": file, "Number": 1, "Manifest": sealed.Manifest}, &abandoned)
	must(t, "streamClose", map[string]int{"Handle": abandoned}, nil)
	if _, e := transfer("openWrite", abandoned, ciphertext[:10]); e == "" || len(b.streams) != 0 {
		t.Fatal("streamClose left the handle open")
	}

	// Bad calls and the handle cap.
	if _, e := transfer("sealWrite", 1, "text"); e == "" {
		t.Fatal("took a string")
	}
	for i := 1; i <= maxStreams; i++ {
		must(t, "sealBegin", map[string]any{"File": file, "Number": 2}, &handle)
		if handle != i {
			t.Fatalf("handle %d, want %d", handle, i)
		}
	}
	if e := call(t, "sealBegin", map[string]any{"File": file, "Number": 2}, nil); e == "" {
		t.Fatal("opened more than the handle cap")
	}
	if _, e := transfer("sealWrite", 3, []byte("x")); e != "" {
		t.Fatal(e)
	}
	// What was verified of a feed stays for the next opening of the same vault, and for no other.
	kept := uuid.NewString()
	for _, next := range []string{kept, uuid.NewString()} {
		b.kept, b.treeVault = vaultclient.NewTree(kept), kept
		must(t, "closeVault", map[string]string{"Keep": next}, nil)
		if (b.kept != nil) != (next == kept) || b.tree != nil {
			t.Fatalf("closed for %v: kept %v", next == kept, b.kept != nil)
		}
	}
	must(t, "closeVault", nil, nil)
	if b.kept != nil {
		t.Fatal("closeVault left the feed")
	}
	if _, e := transfer("sealWrite", 3, []byte("x")); e == "" || len(b.streams) != 0 {
		t.Fatal("closeVault left handles open")
	}

	// Recovery: create on this browser, restore on a newly linked one.
	var recovery, again struct {
		Recovery string                     `json:"recovery"`
		Upload   vaultclient.RecoveryUpload `json:"upload"`
		Sealed   []byte                     `json:"sealed"`
	}
	must(t, "recoveryCreate", nil, &recovery)
	// The sealed copy, kept while the registration is in flight, gives back the same key and
	// registration; it is not readable without the account key.
	if len(recovery.Sealed) == 0 || bytes.Contains(recovery.Sealed, []byte(recovery.Recovery)) {
		t.Fatal("recoveryCreate returned no sealed copy, or a readable one")
	}
	must(t, "recoveryCreate", map[string]any{"Sealed": recovery.Sealed}, &again)
	if again.Recovery != recovery.Recovery || again.Upload.Record.Hash() != recovery.Upload.Record.Hash() {
		t.Fatal("the pending recovery did not resume as the same registration")
	}
	tampered := bytes.Clone(recovery.Sealed)
	tampered[len(tampered)-1] ^= 1
	if e := call(t, "recoveryCreate", map[string]any{"Sealed": tampered}, nil); e == "" {
		t.Fatal("resumed a tampered pending recovery")
	}
	// A rotation follows that registration with a new recovery key, and resumes like it.
	rotated, resumed := again, again
	must(t, "recoveryCreate", map[string]any{"Sealed": recovery.Sealed, "Rotate": true}, &rotated)
	must(t, "recoveryCreate", map[string]any{"Sealed": rotated.Sealed}, &resumed)
	if err := vault.VerifyRecovery(&recovery.Upload.Record, rotated.Upload.Record); err != nil || rotated.Upload.Record.Change != "rotate" || rotated.Recovery == recovery.Recovery {
		t.Fatalf("the rotation does not follow the registration: %v", err)
	}
	if resumed.Recovery != rotated.Recovery || resumed.Upload.Record.Hash() != rotated.Upload.Record.Hash() {
		t.Fatal("the pending rotation did not resume as the same record")
	}
	if key, err := vaultclient.ParseRecoveryKey(rotated.Recovery); err != nil {
		t.Fatal(err)
	} else if _, err := vaultclient.OpenRecovery(rotated.Upload, key); err != nil {
		t.Fatalf("the new recovery key does not open the rotated copy: %v", err)
	}
	if call(t, "recoveryCreate", map[string]any{"Rotate": true}, nil) == "" || call(t, "recoveryCreate", map[string]any{"Sealed": tampered, "Rotate": true}, nil) == "" {
		t.Fatal("rotated without a pending recovery that opens")
	}
	restore := func(b2 *browser, text string) error {
		raw, _ := json.Marshal(map[string]any{"Recovery": text, "Upload": recovery.Upload, "Passphrase": "another good passphrase"})
		_, err := b2.invoke("recoveryRestore", raw)
		return err
	}
	stranger := &browser{}
	link(t, stranger, account{Token: "kyd_x", User: "usr_b", Org: acct.Org})
	if restore(stranger, recovery.Recovery) == nil {
		t.Fatal("restored another account's copy")
	}
	other2, _ := vaultclient.GenerateRecoveryKey()
	b2 := &browser{}
	link(t, b2, acct)
	if restore(b2, other2.String()) == nil {
		t.Fatal("restored with the wrong recovery key")
	}
	raw, _ := json.Marshal(map[string]any{"Recovery": recovery.Recovery, "Upload": recovery.Upload, "Passphrase": "another good passphrase"})
	restored, err := b2.invoke("recoveryRestore", raw)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(map[string]any{"Passphrase": "another good passphrase", "Sealed": restored})
	if user, err := (&browser{}).invoke("unlock", raw); err != nil || user != "usr_a" {
		t.Fatalf("the restored key did not unlock: %v", err)
	}
	if b2.identity.PublicKey().Fingerprint() != pin.Fingerprint {
		t.Fatal("restored a different identity")
	}

	// Sign-out locks: no signing, no key, no vault until the passphrase unlocks it again.
	must(t, "lock", nil, nil)
	if call(t, "sign", map[string]any{"Origin": "https://drive.example", "Method": "GET", "Path": "/api/x"}, nil) == "" ||
		call(t, "publicKey", nil, nil) == "" || call(t, "recoveryCreate", nil, nil) == "" || b.device != nil || b.identity != nil {
		t.Fatal("the locked browser still signs or holds a key")
	}
	must(t, "unlock", map[string]any{"Passphrase": "correct horse battery", "Sealed": sealedKey}, nil)
	must(t, "sign", map[string]any{"Origin": "https://drive.example", "Method": "GET", "Path": "/api/x"}, nil)
}

// Public links work on a page with no account and no vault: the share page has neither.
// TestKeepKey links a browser again to a server that forgot it and keeps the account's key.
func TestKeepKey(t *testing.T) {
	b := &browser{}
	register(b)
	const pass = "correct horse battery"
	acct := account{Token: "kyd_old", User: "usr_a", Org: uuid.NewString()}
	link(t, b, acct)
	var old, kept []byte
	must(t, "createKey", pass, &old)
	var before, after vaultclient.MemberKey
	must(t, "publicKey", nil, &before)
	keep := map[string]any{"Passphrase": pass, "Sealed": old}
	if e := call(t, "keepKey", keep, nil); !strings.Contains(e, "Link your browser first") {
		t.Fatalf("kept a key over the open one: %q", e)
	}
	relink := func(a account) {
		t.Helper()
		must(t, "lock", nil, nil)
		link(t, b, a)
	}
	for _, other := range []account{{Token: "kyd_new", User: "usr_b", Org: acct.Org}, {Token: "kyd_new", User: acct.User, Org: uuid.NewString()}} {
		relink(other)
		if e := call(t, "keepKey", keep, nil); !strings.Contains(e, "another account") {
			t.Fatalf("kept the key of another account: %q", e)
		}
	}
	acct.Token = "kyd_new"
	relink(acct)
	if e := call(t, "keepKey", map[string]any{"Passphrase": pass + "!", "Sealed": old}, nil); !strings.Contains(e, "Could not unlock") {
		t.Fatalf("a wrong passphrase: %q", e)
	}
	must(t, "keepKey", keep, &kept)
	// The kept key is open at once, not only after the next unlock.
	must(t, "publicKey", nil, &after)
	if !reflect.DeepEqual(after, before) {
		t.Fatal("another key is open after keepKey")
	}
	device := b.device
	must(t, "lock", nil, nil)
	must(t, "unlock", map[string]any{"Passphrase": pass, "Sealed": kept}, nil)
	must(t, "publicKey", nil, &after)
	if after.Recipient != before.Recipient || !reflect.DeepEqual(after, before) {
		t.Fatal("the kept key differs")
	}
	if b.account.Token != "kyd_new" || !reflect.DeepEqual(b.device, device) {
		t.Fatal("the kept key was not sealed with the new link")
	}
}

// A people folder is made with its name, its name reads before it is opened, and nobody gets in
// without the key a manager was shown.
func TestPeopleFolderActions(t *testing.T) {
	b := &browser{}
	register(b)
	if e := call(t, "createPeopleFolder", map[string]string{"Name": "Trip"}, nil); e == "" {
		t.Fatal("made a folder without a key")
	}
	link(t, b, account{Token: "kyd_test", User: "usr_a", Org: uuid.NewString()})
	must(t, "createKey", "correct horse battery", nil)
	var pin vaultclient.MemberPin
	var key vaultclient.MemberKey
	must(t, "identity", nil, &pin)
	must(t, "publicKey", nil, &key)
	type made struct {
		Record vault.Record     `json:"record"`
		Name   vault.FolderName `json:"name"`
	}
	folder := func(name string) (m made, history map[string]any) {
		must(t, "createPeopleFolder", map[string]string{"Name": name}, &m)
		return m, map[string]any{"Kind": vault.People, "Invite": vaultclient.Invitation{Vault: m.Record.Vault, Owner: pin}, "Records": []vault.Record{m.Record},
			"Keys": map[string]vaultclient.MemberKey{"usr_a": key}, "FirstOpen": true, "Name": m.Name}
	}
	trip, history := folder("Trip")
	if e := call(t, "createPeopleFolder", map[string]string{"Name": "a/b"}, nil); e == "" {
		t.Error("took a name with a slash")
	}
	var name string
	must(t, "folderName", history, &name)
	if name != "Trip" {
		t.Errorf("the name of a folder that is not open: %q", name)
	}
	witness, _ := hybridsig.Generate()
	head := vault.Head{Log: trip.Record.Link().Hash(), Sequence: 1, Hash: trip.Record.Link().Hash()}
	cp, err := vault.SignCheckpoint(witness, head, time.Now(), 0)
	if err != nil {
		t.Fatal(err)
	}
	history["Checkpoint"], history["WitnessKey"] = cp, base64.StdEncoding.EncodeToString(witness.Public().Bytes())
	must(t, "openVault", history, nil)
	var kind string
	must(t, "vaultKind", nil, &kind)
	if kind != string(vault.People) {
		t.Errorf("opened as %q", kind)
	}
	// Another folder's name reads beside it, and the open one stays open.
	_, other := folder("Budget")
	must(t, "folderName", other, &name)
	if name != "Budget" {
		t.Errorf("another folder's name: %q", name)
	}
	var renamed vault.FolderName
	must(t, "renamePeopleFolder", map[string]string{"Name": "Trip 2"}, &renamed)
	history["Name"] = renamed
	must(t, "folderName", history, &name)
	if name != "Trip 2" || renamed.Vault != trip.Record.Vault {
		t.Errorf("renamed %s to %q", renamed.Vault, name)
	}
	ben, err := vaultclient.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	add := vaultclient.MembershipChange{Action: "add", Target: vaultclient.MemberPin{User: "usr_b", Fingerprint: ben.PublicKey().Fingerprint()}, Key: ben.PublicKey(), Role: vault.Editor}
	if e := call(t, "changeMembership", add, nil); e == "" {
		t.Error("let somebody in without a click")
	}
	add.Clicked = add.Target.Fingerprint
	must(t, "changeMembership", add, nil)
}

// TestBrowserReplay gives a restored server back the record past its head.
func TestBrowserReplay(t *testing.T) {
	b := &browser{}
	register(b)
	link(t, b, account{Token: "kyd_test", User: "usr_a", Org: uuid.NewString()})
	must(t, "createKey", "correct horse battery", nil)
	var pin vaultclient.MemberPin
	var key vaultclient.MemberKey
	must(t, "identity", nil, &pin)
	must(t, "publicKey", nil, &key)
	member, err := vaultclient.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	var create, add vault.Record
	must(t, "createVault", map[string]any{"Kind": vault.Workspace}, &create)
	witness, _ := hybridsig.Generate()
	open := func(records ...vault.Record) vault.Head {
		t.Helper()
		in := vaultclient.HistoryInput{Kind: vault.Workspace, FirstOpen: true, Invite: vaultclient.Invitation{Vault: create.Vault, Owner: pin}, Records: records,
			Keys:       map[string]vaultclient.MemberKey{"usr_a": key, "usr_b": member.PublicKey()},
			WitnessKey: base64.StdEncoding.EncodeToString(witness.Public().Bytes())}
		var head vault.Head
		must(t, "verifyHistory", in, &head)
		in.Checkpoint = vault.Checkpoint{Head: head, IssuedMS: time.Now().UnixMilli()}
		msg, _ := json.Marshal(struct {
			Head     vault.Head `json:"head"`
			IssuedMS int64      `json:"issued_ms"`
		}{head, in.Checkpoint.IssuedMS})
		in.Checkpoint.Signature, _ = witness.Sign("kydrive-vault-checkpoint-v1", msg)
		must(t, "openVault", in, nil)
		return head
	}
	backup := open(create)
	must(t, "changeMembership", vaultclient.MembershipChange{Action: "add", Target: vaultclient.MemberPin{User: "usr_b", Fingerprint: member.PublicKey().Fingerprint()}, Key: member.PublicKey(), Role: vault.Editor}, &add)
	head := open(create, add)
	var batches []vaultclient.Replay
	must(t, "replay", backup, &batches)
	if len(batches) != 1 || len(batches[0].Records) != 1 || batches[0].Records[0].Link().Hash() != add.Link().Hash() || batches[0].Checkpoint.Head != head {
		t.Fatalf("replay gave %+v", batches)
	}
	fork := backup
	fork.Hash = strings.Repeat("0", 64)
	if e := call(t, "replay", fork, nil); !strings.Contains(e, "not a prefix") {
		t.Fatalf("replayed to another log: %q", e)
	}
}

func TestBrowserLinkActions(t *testing.T) {
	b := &browser{}
	register(b)
	body := bytes.Repeat([]byte("public link body "), 20000)
	var begun struct {
		Handle int
		Key    string
	}
	must(t, "linkSealBegin", map[string]string{"Name": "report.pdf"}, &begun)
	if begun.Handle < 1 || !strings.HasPrefix(begun.Key, "AGE-SECRET-KEY-PQ-1") {
		t.Fatalf("linkSealBegin gave %+v", begun)
	}
	// A link handle takes no revision bytes, and the other way round.
	if _, e := transfer("sealWrite", begun.Handle, []byte("x")); e == "" {
		t.Fatal("sealWrite took a link handle")
	}
	must(t, "linkSealBegin", map[string]string{"Name": "report.pdf"}, &begun)
	var ciphertext []byte
	for i := 0; i < len(body); i += 50000 {
		out, e := transfer("linkSealWrite", begun.Handle, body[i:min(i+50000, len(body))])
		if e != "" {
			t.Fatal(e)
		}
		ciphertext = append(ciphertext, out...)
	}
	var sealed struct{ Tail []byte }
	must(t, "linkSealEnd", map[string]int{"Handle": begun.Handle}, &sealed)
	ciphertext = append(ciphertext, sealed.Tail...)
	if bytes.Contains(ciphertext, []byte(begun.Key)) || bytes.Contains(ciphertext, []byte("report.pdf")) || bytes.Contains(ciphertext, body[:64]) {
		t.Fatal("the ciphertext carries the key, the name or the plaintext")
	}

	open := func(key string, ct []byte) (string, []byte, string) {
		var h int
		if e := call(t, "linkOpenBegin", map[string]string{"Key": key}, &h); e != "" {
			return "", nil, e
		}
		var plain []byte
		for i := 0; i < len(ct); i += 70000 {
			out, e := transfer("linkOpenWrite", h, ct[i:min(i+70000, len(ct))])
			if e != "" {
				return "", nil, e
			}
			plain = append(plain, out...)
		}
		var end struct {
			Name string
			Tail []byte
		}
		if e := call(t, "linkOpenEnd", map[string]int{"Handle": h}, &end); e != "" {
			return "", nil, e
		}
		return end.Name, append(plain, end.Tail...), ""
	}
	name, plain, e := open(begun.Key, ciphertext)
	if e != "" || name != "report.pdf" || !bytes.Equal(plain, body) {
		t.Fatalf("opened %q, %d bytes: %s", name, len(plain), e)
	}
	var otherKey struct{ Key string }
	must(t, "linkSealBegin", map[string]string{"Name": "x"}, &otherKey)
	if _, _, e := open(otherKey.Key, ciphertext); e == "" {
		t.Fatal("a wrong key opened the link")
	}
	if _, _, e := open(begun.Key, ciphertext[:len(ciphertext)-100]); e == "" {
		t.Fatal("a truncated link opened")
	}
	if e := call(t, "linkSealBegin", map[string]string{"Name": "a/b"}, nil); e == "" {
		t.Fatal("an invalid name was sealed")
	}
	if e := call(t, "linkOpenBegin", map[string]string{"Key": "nope"}, nil); e == "" {
		t.Fatal("an invalid key was accepted")
	}
	// Failed or ended streams freed their handles; the abandoned ones still count to the cap.
	b.closeStreams()
	for i := 1; i <= maxStreams; i++ {
		must(t, "linkOpenBegin", map[string]string{"Key": begun.Key}, nil)
	}
	if e := call(t, "linkSealBegin", map[string]string{"Name": "n"}, nil); e == "" {
		t.Fatal("more than maxStreams handles")
	}
}

// TestSafetyNumberSharedVectors runs ky-primitives' frozen vectors (a checked copy) through the
// kyDriveVault global.
func TestSafetyNumberSharedVectors(t *testing.T) {
	register(&browser{})
	raw, err := os.ReadFile("testdata/safety-number.json")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Numbers, Invalid []struct{ Note, App, A, B, Digits string }
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	ran := 0
	for _, c := range v.Numbers {
		if c.App != "kydrive" {
			continue
		}
		for _, ab := range [][2]string{{c.A, c.B}, {c.B, c.A}} {
			var got string
			must(t, "safetyNumber", map[string]string{"A": ab[0], "B": ab[1]}, &got)
			if got != c.Digits {
				t.Errorf("%s: got %s, want %s", c.Note, got, c.Digits)
			}
			ran++
		}
	}
	// The action always uses the kydrive label, so only the fingerprint cases apply.
	for _, c := range v.Invalid {
		if len(c.A) == 64 && len(c.B) == 64 && c.A != c.B {
			continue
		}
		if e := call(t, "safetyNumber", map[string]string{"A": c.A, "B": c.B}, nil); e == "" {
			t.Errorf("%s: accepted", c.Note)
		}
		ran++
	}
	if e := call(t, "safetyNumber", map[string]string{"A": strings.Repeat("zz", 32), "B": v.Numbers[0].B}, nil); e == "" {
		t.Error("non-hex fingerprint accepted")
	}
	if ran < 8 {
		t.Fatalf("only %d vectors ran", ran)
	}
}

// The keyring handoff's X-Wing pair runs in this WebAssembly: a packet sealed to the generated
// public key opens only with its seed, the exact info and AAD, and nothing else.
func TestXWingForKeyringHandoff(t *testing.T) {
	var pair struct{ Seed, PublicKey []byte }
	must(t, "xwingGenerate", nil, &pair)
	pub, err := xwing.ParsePublicKey(pair.PublicKey)
	if err != nil || len(pair.Seed) != xwing.SeedBytes {
		t.Fatalf("generated pair: %v", err)
	}
	info, aad, subkey := []byte("kyidentity/keyring-handoff/2\x00ctx"), []byte("transcript"), bytes.Repeat([]byte{9}, 32)
	packet, err := xwing.Seal(pub, info, aad, subkey)
	if err != nil {
		t.Fatal(err)
	}
	var opened []byte
	must(t, "xwingOpen", map[string][]byte{"Seed": pair.Seed, "Info": info, "AAD": aad, "Packet": packet}, &opened)
	if !bytes.Equal(opened, subkey) {
		t.Fatal("the handoff packet did not open")
	}
	for name, in := range map[string]map[string][]byte{
		"another aad":  {"Seed": pair.Seed, "Info": info, "AAD": []byte("other"), "Packet": packet},
		"another info": {"Seed": pair.Seed, "Info": []byte("kyidentity/keyring-handoff/2\x00other"), "AAD": aad, "Packet": packet},
		"another seed": {"Seed": bytes.Repeat([]byte{1}, 32), "Info": info, "AAD": aad, "Packet": packet},
	} {
		if call(t, "xwingOpen", in, nil) == "" {
			t.Fatalf("%s opened the packet", name)
		}
	}
}
