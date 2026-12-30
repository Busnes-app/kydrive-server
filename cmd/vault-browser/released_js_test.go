package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"syscall/js"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
	"github.com/google/uuid"
)

func ok[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

// A workspace served as before the witness's newest member change opens to read through the
// released actions, stores nothing, and leaves the ordinary actions closed.
func TestReleasedInTheBrowser(t *testing.T) {
	ls := js.Global().Get("localStorage")
	if ls.IsUndefined() || ls.IsNull() {
		if os.Getenv("KYDRIVE_REQUIRE_BROWSER_STORAGE") != "" {
			t.Fatal("no localStorage")
		}
		t.Skip("needs browser storage")
	}
	id := ok[*vaultclient.Identity](t)(vaultclient.GenerateIdentity())
	org, user, now := uuid.NewString(), "usr_a", time.Now()
	author := ok[*vaultclient.Session](t)(vaultclient.NewSession(user, org, id))
	witness, seen := ok[*hybridsig.PrivateKey](t)(hybridsig.Generate()), ok[*hybridsig.PrivateKey](t)(hybridsig.Generate())
	encoded := func(k *hybridsig.PrivateKey) string { return base64.StdEncoding.EncodeToString(k.Public().Bytes()) }
	sign := func(h vault.Head) vault.Checkpoint {
		return ok[vault.Checkpoint](t)(vault.SignCheckpoint(witness, h, now, 0))
	}
	first := ok[vault.Record](t)(author.CreateVault(vault.Workspace))
	log := first.Link().Hash()
	keys := map[string]vaultclient.MemberKey{user: id.PublicKey()}
	invite := vaultclient.Invitation{Vault: first.Vault, Owner: vaultclient.MemberPin{User: user, Fingerprint: id.PublicKey().Fingerprint()}}
	if _, err := author.OpenHistory(vaultclient.HistoryInput{Kind: vault.Workspace, Invite: invite, Records: []vault.Record{first}, Keys: keys,
		Checkpoint: sign(vault.Head{Log: log, Sequence: 1, Hash: log}), WitnessKey: encoded(witness), FirstOpen: true}); err != nil {
		t.Fatal(err)
	}
	tree, file := vaultclient.NewTree(first.Vault), uuid.NewString()
	op := ok[vault.Deletion](t)(author.SignTreeChange(tree, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FileItem, Item: file, Name: "plan.txt"}))
	entries := []vault.FeedEntry{{Seq: 1, Op: &op}}
	if err := author.VerifyFeed(tree, entries); err != nil {
		t.Fatal(err)
	}
	s := ok[vaultclient.SealedRevision](t)(author.SealRevision(vaultclient.RevisionInput{File: file, Number: 1, Body: []byte("the plan")}))
	rev := ok[vault.Revision](t)(author.SignRevision(tree, s.Manifest))
	entries = append(entries, vault.FeedEntry{Seq: 2, Revision: &rev})
	if err := author.VerifyFeed(tree, entries[1:]); err != nil {
		t.Fatal(err)
	}
	feed := ok[vault.Head](t)(author.FeedHead(tree))
	sealedFeed := func() []byte {
		tree := vaultclient.NewTree(first.Vault)
		tree.Storable()
		if err := author.VerifyFeed(tree, entries); err != nil {
			t.Fatal(err)
		}
		if _, err := author.CheckFeed(tree, vaultclient.FeedCheck{FirstOpen: true, Checkpoints: []vault.Checkpoint{sign(feed)}, NextUnknown: true}); err != nil {
			t.Fatal(err)
		}
		return ok[[]byte](t)(author.SealFeed(first.Vault, "00000000-0000-4000-8000-000000000001", tree))
	}()
	other := ok[*vaultclient.Identity](t)(vaultclient.GenerateIdentity())
	otherKey := other.PublicKey()
	second := ok[vault.Record](t)(author.ChangeMembership(vaultclient.MembershipChange{Action: "add", Role: "reader", Key: otherKey,
		Target: vaultclient.MemberPin{User: "usr_b", Fingerprint: otherKey.Fingerprint()}}))
	newest := vault.Head{Log: log, Sequence: 2, Hash: second.Link().Hash()}

	b := &browser{account: account{Token: "kyd_test", User: user, Org: org}, identity: id, vault: ok[*vaultclient.Session](t)(vaultclient.NewSession(user, org, id))}
	register(b)
	current = nil
	seenML, seenEd := seen.Seeds()
	transport := func(records []vault.Record, membership, feed vault.Head) js.Value {
		tr := ok[*vaulttest.ServedTransport](t)(vaulttest.NewServedTransport(vaulttest.Served{Membership: records, MembershipCheckpoint: sign(membership), Feed: entries,
			Checkpoints: map[string]vault.Checkpoint{feed.Log: sign(feed)}, Seen: &vaulttest.SeenServed{WitnessML: seenML, WitnessEd: seenEd}}))
		obj, release := served(tr)
		t.Cleanup(release)
		return obj
	}
	config := vaulttest.Config{Device: "00000000-0000-4000-8000-000000000001", Kind: vault.Workspace, Invite: invite, Keys: keys, WitnessKey: encoded(witness), SeenWitnessKey: encoded(seen)}
	run := func(action string, obj js.Value, held []vault.Record) string {
		t.Helper()
		in := ok[[]byte](t)(json.Marshal(map[string]any{"Config": config, "Held": held}))
		v := ok[js.Value](t)(await(js.Global().Call("kyDriveVaultAsync", action, string(in), obj)))
		var out struct{ Error string }
		if err := json.Unmarshal([]byte(v.String()), &out); err != nil {
			t.Fatal(err)
		}
		return out.Error
	}
	ls.Call("clear")
	defer ls.Call("clear")
	pin := ok[[]byte](t)(json.Marshal(newest))
	ls.Call("setItem", "kydrive-vault-head:"+user+":"+first.Vault, string(pin))

	restored := transport([]vault.Record{first}, newest, feed)
	asked := false
	known := js.FuncOf(func(js.Value, []js.Value) any {
		asked = true
		array := js.Global().Get("Uint8Array").New(len(sealedFeed))
		js.CopyBytesToJS(array, sealedFeed)
		return js.Global().Get("Promise").Call("resolve", array)
	})
	defer known.Release()
	restored.Set("knownFeed", known)
	if e := run("rollbackOpen", restored, nil); e == "" && b.tree.Confirmed() {
		t.Fatal("the ordinary open showed the older members")
	}
	if e := call(t, "releasedList", map[string]string{}, nil); e == "" {
		t.Fatal("listed before the open")
	}
	open := func() {
		t.Helper()
		if e := run("releasedOpen", restored, []vault.Record{first, second}); e != "" {
			t.Fatal(e)
		}
	}
	open()
	if !asked {
		t.Fatal("the feed this browser stored was not asked for")
	}
	var items []treeEntry
	must(t, "releasedList", map[string]string{"Parent": ""}, &items)
	if len(items) != 1 || items[0].Name != "plan.txt" || items[0].Size == nil || *items[0].Size != 8 {
		t.Fatalf("it lists %+v", items)
	}
	read := vaultclient.RevisionRead{File: file, Number: 1, Manifest: rev}
	begin := func() (h int) { t.Helper(); must(t, "releasedOpenBegin", read, &h); return h }
	h := begin()
	plain, e := transfer("openWrite", h, s.Body)
	if e != "" {
		t.Fatal(e)
	}
	var tail []byte
	must(t, "openEnd", map[string]int{"Handle": h}, &tail)
	if plain = append(plain, tail...); !bytes.Equal(plain, []byte("the plan")) {
		t.Fatalf("read %q", plain)
	}
	// Nothing else reads or signs through it, and nothing was stored.
	for action, in := range map[string]any{"treeList": map[string]string{}, "openBegin": read, "signRevision": rev, "sealBegin": vaultclient.RevisionInput{File: file, Number: 2},
		"treeChange": vaultclient.TreeChange{Action: vaultclient.Trash, Kind: vaultclient.FileItem, Item: file}} {
		if e := call(t, action, in, nil); e == "" {
			t.Errorf("%s worked on a released workspace", action)
		}
	}
	if n := ls.Get("length").Int(); n != 1 || ls.Call("getItem", "kydrive-vault-head:"+user+":"+first.Vault).String() != string(pin) {
		t.Fatalf("it left %d entries in the browser's storage", n)
	}
	if e := run("rollbackOpen", restored, nil); e == "" && b.tree.Confirmed() {
		t.Fatal("the ordinary open showed the older members after the release")
	}
	// Every way of closing it ends a running file too.
	for _, closing := range []string{"releasedClose", "closeVault", "lock"} {
		open()
		h := begin()
		if closing == "lock" { // it forgets the account: last
			defer func() { *b = browser{} }()
		}
		must(t, closing, map[string]string{}, nil)
		if _, e := transfer("openWrite", h, s.Body); e == "" || b.released != nil || len(b.streams) != 0 {
			t.Fatalf("after %s the file still opens", closing)
		}
		if e := call(t, "releasedList", map[string]string{}, nil); e == "" {
			t.Fatalf("after %s it still lists", closing)
		}
		if closing == "closeVault" {
			b.vault = ok[*vaultclient.Session](t)(vaultclient.NewSession(user, org, id))
		}
	}
	b.account, b.identity, b.vault = account{Token: "kyd_test", User: user, Org: org}, id, ok[*vaultclient.Session](t)(vaultclient.NewSession(user, org, id))
	// Closed while it opens, it stays closed.
	closing := js.FuncOf(func(js.Value, []js.Value) any {
		must(t, "releasedClose", map[string]string{}, nil)
		return js.Global().Get("Promise").Call("resolve", js.Null())
	})
	defer closing.Release()
	restored.Set("knownFeed", closing)
	if e := run("releasedOpen", restored, []vault.Record{first, second}); !strings.Contains(e, "closed during the check") || b.released != nil {
		t.Fatalf("closed while it opened: %q", e)
	}
	forked := newest
	forked.Hash = vault.Digest([]byte("other"))
	for name, obj := range map[string]js.Value{
		"another list of members": transport([]vault.Record{first}, forked, feed),
		"another feed":            transport([]vault.Record{first}, newest, vault.Head{Log: feed.Log, Sequence: feed.Sequence, Hash: forked.Hash}),
	} {
		if e := run("releasedOpen", obj, nil); e == "" || b.released != nil {
			t.Errorf("%s opened: %q", name, e)
		} else if strings.Contains(e, "Invalid") {
			t.Errorf("%s: %q", name, e)
		}
	}
}
