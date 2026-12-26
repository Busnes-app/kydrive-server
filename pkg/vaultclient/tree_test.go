package vaultclient

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// treeVault is a vault with a manager and an editor, both opened on the same verified log,
// and the feed a server built from the manager's signed changes.
type treeVault struct {
	t       *testing.T
	org     string
	mgr, ed *Session
	keys    map[string]MemberKey
	records []vault.Record
	tree    *Tree // the manager's own tree
	entries []vault.FeedEntry
	old     bool // changes are signed as before they named their place in the feed
}

func openTest(t *testing.T, b *Session, records []vault.Record, keys map[string]MemberKey) {
	t.Helper()
	pin := MemberPin{User: records[0].Signer, Fingerprint: records[0].State.Members[0].Fingerprint}
	kind, founder := vault.Workspace, must(hybridsig.ParsePublicKey(keys[records[0].Signer].Signing))
	if vault.People.Signed(records[0], founder) {
		kind = vault.People
	}
	verified, err := b.verifyHistory(HistoryInput{Kind: kind, FirstOpen: true, Invite: Invitation{Vault: records[0].Vault, Owner: pin}, Records: records, Keys: keys})
	if err != nil {
		t.Fatal(err)
	}
	state := verified.records[len(verified.records)-1].State
	member, ok := state.Member(b.user)
	if !ok {
		b.active = nil
		return
	}
	key, err := unwrapIdentity(member.Wrap, b.member, state.Recipient)
	if err != nil {
		t.Fatal(err)
	}
	index, err := decrypt(state.NameIndex, key, 32)
	if err != nil {
		t.Fatal(err)
	}
	b.active = &openVault{verified, key, index, vault.Checkpoint{IssuedMS: time.Now().UnixMilli()}, nil}
}

func newTreeVault(t *testing.T) *treeVault { t.Helper(); return newKindVault(t, vault.Workspace) }

func newKindVault(t *testing.T, kind vault.Kind) *treeVault {
	t.Helper()
	org := uuid.NewString()
	mi, _ := GenerateIdentity()
	ei, _ := GenerateIdentity()
	mgr, _ := NewSession("usr_mgr", org, mi)
	ed, _ := NewSession("usr_ed", org, ei)
	v := &treeVault{t: t, org: org, mgr: mgr, ed: ed, keys: map[string]MemberKey{"usr_mgr": mi.PublicKey(), "usr_ed": ei.PublicKey()}}
	create, err := mgr.CreateVault(kind)
	if err != nil {
		t.Fatal(err)
	}
	v.records = []vault.Record{create}
	openTest(t, mgr, v.records, v.keys)
	add, err := mgr.ChangeMembership(MembershipChange{Action: "add", Target: MemberPin{User: "usr_ed", Fingerprint: ei.PublicKey().Fingerprint()}, Key: ei.PublicKey(), Clicked: ei.PublicKey().Fingerprint()})
	if err != nil {
		t.Fatal(err)
	}
	v.commit(add)
	v.tree = NewTree(create.Vault)
	return v
}

func (v *treeVault) commit(r vault.Record) {
	v.records = append(v.records, r)
	openTest(v.t, v.mgr, v.records, v.keys)
	openTest(v.t, v.ed, v.records, v.keys)
}

// change signs a change as b on its own tree and appends it to the server's feed.
func (v *treeVault) change(b *Session, own *Tree, in TreeChange) vault.Deletion {
	v.t.Helper()
	op, err := b.SignTreeChange(own, in)
	if err != nil {
		v.t.Fatal(err)
	}
	if v.old {
		op.After = ""
		op = must(op.Sign(b.signing))
	}
	v.push(vault.FeedEntry{Op: &op})
	if err := b.VerifyFeed(own, v.entries[len(v.entries)-1:]); err != nil {
		v.t.Fatal(err)
	}
	return op
}

func (v *treeVault) push(e vault.FeedEntry) {
	e.Seq = int64(len(v.entries) + 1)
	v.entries = append(v.entries, e)
}

func (v *treeVault) version(file string, number int64) vault.Revision {
	v.t.Helper()
	sealed, err := v.mgr.SealRevision(RevisionInput{File: file, Number: number, Body: []byte("contents")})
	if err != nil {
		v.t.Fatal(err)
	}
	signed := oldForm(v.mgr, sealed.Manifest)
	if !v.old {
		signed = must(v.mgr.SignRevision(v.tree, sealed.Manifest))
	}
	v.push(vault.FeedEntry{Revision: &signed})
	if err := v.mgr.VerifyFeed(v.tree, v.entries[len(v.entries)-1:]); err != nil {
		v.t.Fatal(err)
	}
	return signed
}

// oldForm signs a version as before versions named their place in the feed.
func oldForm(b *Session, r vault.Revision) vault.Revision { return must(r.Sign(b.signing)) }

// verify replays entries on a fresh tree as the editor.
func (v *treeVault) verify(entries []vault.FeedEntry) (*Tree, error) {
	tree := NewTree(v.records[0].Vault).Storable()
	return tree, v.ed.VerifyFeed(tree, entries)
}

func renumber(entries []vault.FeedEntry) []vault.FeedEntry {
	out := slices.Clone(entries)
	for i := range out {
		out[i].Seq = int64(i + 1)
	}
	return out
}

func TestTreeFeedVerifies(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	folder, file, sub := uuid.NewString(), uuid.NewString(), uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: folder, Name: "Reports"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Parent: folder, Name: "q3.docx"})
	v.version(file, 1)
	v.version(file, 2)
	v.change(v.mgr, v.tree, TreeChange{Action: Move, Kind: FileItem, Item: file, Name: "q3 final.docx"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: sub, Parent: folder, Name: "Old"})
	v.change(v.mgr, v.tree, TreeChange{Action: Purge, Kind: FileItem, Item: file, Revision: 1})
	v.change(v.mgr, v.tree, TreeChange{Action: Trash, Kind: FolderItem, Item: folder})

	tree, err := v.verify(v.entries)
	if err != nil {
		t.Fatal(err)
	}
	if tree.Head() != v.tree.Head() || tree.Cursor() != int64(len(v.entries)) {
		t.Fatalf("head %+v, want %+v", tree.Head(), v.tree.Head())
	}
	it, _ := tree.Item(file)
	if name, err := v.ed.OpenName(it); err != nil || name != "q3 final.docx" || it.Parent != "" || it.Latest != 2 {
		t.Fatalf("file %+v named %q, %v", it, name, err)
	}
	// The folder's trash covers its subtree: nothing can be made or moved inside it.
	if _, err := v.ed.SignTreeChange(tree, TreeChange{Action: Create, Kind: FileItem, Item: uuid.NewString(), Parent: sub, Name: "x"}); err == nil {
		t.Fatal("created inside a trashed folder")
	}
	// A member cannot reuse a live name in the same folder, or move a folder into itself.
	if _, err := v.ed.SignTreeChange(tree, TreeChange{Action: Create, Kind: FileItem, Item: uuid.NewString(), Name: "q3 final.docx"}); err == nil {
		t.Fatal("duplicate live name accepted")
	}
	v.change(v.ed, tree, TreeChange{Action: Restore, Kind: FolderItem, Item: folder})
	if _, err := v.ed.SignTreeChange(tree, TreeChange{Action: Move, Kind: FolderItem, Item: folder, Parent: sub, Name: "Reports"}); err == nil {
		t.Fatal("folder moved into its own subtree")
	}

	// The snapshot must match the verified tree; a trashed item may be missing (trash age).
	items := func(tr *Tree) []vault.TreeItem {
		var out []vault.TreeItem
		for _, id := range []string{folder, file, sub} {
			if it, ok := tr.Item(id); ok {
				out = append(out, it)
			}
		}
		return out
	}
	snap := items(tree)
	if err := tree.CheckSnapshot(snap, tree.Head()); err != nil {
		t.Fatal(err)
	}
	if err := tree.CheckSnapshot(snap[1:], tree.Head()); err == nil {
		t.Fatal("snapshot that drops a live item accepted")
	}
	moved := slices.Clone(snap)
	moved[1].Parent = folder
	if err := tree.CheckSnapshot(moved, tree.Head()); err == nil {
		t.Fatal("snapshot with an item back in its old folder accepted")
	}
}

func TestTreeFeedRefusesTampering(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	folder, file := uuid.NewString(), uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: folder, Name: "A"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Parent: folder, Name: "f"})
	v.version(file, 1)
	v.version(file, 2)
	v.change(v.mgr, v.tree, TreeChange{Action: Move, Kind: FileItem, Item: file, Name: "g"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "B"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "C"})
	if _, err := v.verify(v.entries); err != nil {
		t.Fatal(err)
	}
	e := v.entries
	renamed := *e[4].Op
	renamed.Name = append([]byte{}, e[1].Op.Name...)
	cross := *e[0].Op // the same manager's valid statement for another vault
	cross.Vault = uuid.NewString()
	cross, _ = cross.Sign(v.mgr.signing)
	forged := *e[4].Op
	forged, _ = forged.Sign(v.ed.signing) // signed by the editor, naming the manager
	for name, entries := range map[string][]vault.FeedEntry{
		// The tree rules alone would accept these two: only the chain shows them.
		"dropped rename":       renumber([]vault.FeedEntry{e[0], e[1], e[2], e[3], e[5], e[6]}),
		"swapped statements":   renumber([]vault.FeedEntry{e[0], e[1], e[2], e[3], e[4], e[6], e[5]}),
		"dropped statement":    renumber([]vault.FeedEntry{e[0], e[2], e[3], e[4]}),
		"reordered statements": renumber([]vault.FeedEntry{e[1], e[0], e[2], e[3], e[4]}),
		"replayed statement":   renumber([]vault.FeedEntry{e[0], e[1], e[2], e[3], e[4], e[1]}),
		"dropped version":      renumber([]vault.FeedEntry{e[0], e[1], e[3], e[4]}),
		"reordered versions":   renumber([]vault.FeedEntry{e[0], e[1], e[3], e[2], e[4]}),
		"server cursor back":   {e[0], {Seq: 1, Op: e[1].Op}},
		"changed name":         renumber([]vault.FeedEntry{e[0], e[1], e[2], e[3], {Op: &renamed}}),
		"forged signer":        renumber([]vault.FeedEntry{e[0], e[1], e[2], e[3], {Op: &forged}}),
		"cross-vault":          {{Seq: 1, Op: &cross}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := v.verify(entries); err == nil {
				t.Fatal("tampered feed verified")
			}
		})
	}
}

// TestTreeFeedRefusesDemotedAndRemovedSigners: a statement counts only from a member who
// could edit at the head it cites, and heads never go back along the feed.
func TestTreeFeedRefusesDemotedAndRemovedSigners(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	edTree := NewTree(v.records[0].Vault)
	asEditor := v.change(v.ed, edTree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "mine"})
	// Demote the editor to reader (a role change rotates the key).
	before := v.records[len(v.records)-1]
	role := before
	role.Sequence, role.Previous, role.Signer, role.Change, role.Target, role.Signature = before.Sequence+1, before.Link().Hash(), "usr_mgr", "role", "usr_ed", nil
	role.State.Members = slices.Clone(before.State.Members)
	for i := range role.State.Members {
		if role.State.Members[i].User == "usr_ed" {
			role.State.Members[i].Role = vault.Reader
		}
	}
	if err := v.mgr.rotate(&role.State); err != nil {
		t.Fatal(err)
	}
	role, err := vault.Workspace.Sign(role, v.mgr.signing)
	if err != nil {
		t.Fatal(err)
	}
	v.commit(role)
	if _, err := v.ed.SignTreeChange(edTree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "late"}); err == nil {
		t.Fatal("a reader signed a tree change")
	}
	// A reader's statement at the new head, as a modified client would make it.
	demoted := vault.Deletion{Document: vault.Document{Org: v.org, Vault: role.Vault, File: uuid.NewString(), Generation: role.State.Generation,
		Head: vault.Head{Log: v.records[0].Link().Hash(), Sequence: role.Sequence, Hash: role.Link().Hash()}, Signer: "usr_ed"},
		Action: Create, Kind: FolderItem, Nonce: vault.Digest([]byte("n")), Name: []byte("x"), Tag: vault.Digest([]byte("t")),
		Sequence: 2, Previous: asEditor.Hash()}
	demoted, _ = demoted.Sign(v.ed.signing)
	if _, err := v.verify(renumber([]vault.FeedEntry{v.entries[0], {Op: &demoted}})); err == nil {
		t.Fatal("a demoted member's statement verified")
	}
	// The manager's statement at the new head, then one citing the head before it.
	mgrTree := NewTree(role.Vault)
	if err := v.mgr.VerifyFeed(mgrTree, v.entries); err != nil {
		t.Fatal(err)
	}
	newer := v.change(v.mgr, mgrTree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "new"})
	older := vault.Deletion{Document: asEditor.Document, Action: Create, Kind: FolderItem, Nonce: vault.Digest([]byte("o")),
		Name: []byte("y"), Tag: vault.Digest([]byte("u")), Sequence: 3, Previous: newer.Hash()}
	older.File, older.Signer = uuid.NewString(), "usr_mgr"
	older, _ = older.Sign(v.mgr.signing)
	if _, err := v.verify(renumber([]vault.FeedEntry{v.entries[0], v.entries[1], {Op: &older}})); err == nil {
		t.Fatal("a statement citing an older membership head verified")
	}
}

// TestTreeSnapshotAfterFolderRetention: the trash age purges a trashed folder and everything
// under it, so a snapshot may lack both; it may still not lack a live item elsewhere.
func TestTreeSnapshotAfterFolderRetention(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	folder, inner, outer := uuid.NewString(), uuid.NewString(), uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: folder, Name: "A"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: inner, Parent: folder, Name: "f"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: outer, Name: "g"})
	v.change(v.mgr, v.tree, TreeChange{Action: Trash, Kind: FolderItem, Item: folder})
	kept, _ := v.tree.Item(outer)
	if err := v.tree.CheckSnapshot([]vault.TreeItem{kept}, v.tree.Head()); err != nil {
		t.Fatal(err)
	}
	if err := v.tree.CheckSnapshot(nil, v.tree.Head()); err == nil {
		t.Fatal("a snapshot without a live item outside the trash verified")
	}
}

// TestTreeFeedBackfilledPurge: schema 38 backfills a version S1 purged as its member-signed
// purge statement in its revision's place. It verifies only there.
func TestTreeFeedBackfilledPurge(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	v.old = true
	file := uuid.NewString()
	doc, err := v.mgr.currentDocument(file, true)
	if err != nil {
		t.Fatal(err)
	}
	purge, err := (vault.Deletion{Document: doc, Action: Purge, Revision: 2, Nonce: vault.Digest([]byte("s1"))}).Sign(v.mgr.signing)
	if err != nil {
		t.Fatal(err)
	}
	one := v.version(file, 1)
	sealed, err := v.mgr.SealRevision(RevisionInput{File: file, Number: 3, Body: []byte("three")})
	if err != nil {
		t.Fatal(err)
	}
	sealed.Manifest = oldForm(v.mgr, sealed.Manifest)
	if _, err := v.verify(renumber([]vault.FeedEntry{{Revision: &one}, {Op: &purge}, {Revision: &sealed.Manifest}})); err != nil {
		t.Fatal(err)
	}
	two, err := v.mgr.SealRevision(RevisionInput{File: file, Number: 2, Body: []byte("two")})
	if err != nil {
		t.Fatal(err)
	}
	two.Manifest = oldForm(v.mgr, two.Manifest)
	// An editor's S1 purge: the manager rule covers backfilled purges too.
	edDoc, err := v.ed.currentDocument(file, true)
	if err != nil {
		t.Fatal(err)
	}
	edPurge, err := (vault.Deletion{Document: edDoc, Action: Purge, Revision: 2, Nonce: vault.Digest([]byte("e1"))}).Sign(v.ed.signing)
	if err != nil {
		t.Fatal(err)
	}
	for name, entries := range map[string][]vault.FeedEntry{
		"editor's S1 purge":  {{Revision: &one}, {Op: &edPurge}, {Revision: &sealed.Manifest}},
		"purge out of place": {{Op: &purge}, {Revision: &one}},
		// Only the place check catches a purge of a revision the feed already showed.
		"purge of a shown version": {{Revision: &one}, {Revision: &two.Manifest}, {Op: &purge}, {Revision: &sealed.Manifest}},
		"gap still refused":        {{Revision: &one}, {Revision: &sealed.Manifest}},
	} {
		if _, err := v.verify(renumber(entries)); err == nil {
			t.Fatalf("%s: verified", name)
		}
	}
}

// TestTreeDepthLimit: no move puts any item past the 256-folder path limit, and a snapshot is
// refused when the verified tree's path walk fails, so nothing deep can be omitted unseen.
func TestTreeDepthLimit(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	parent := ""
	for i := range maxDepth {
		id := uuid.NewString()
		v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: id, Parent: parent, Name: fmt.Sprint("d", i)})
		parent = id
	}
	folder, child := uuid.NewString(), uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: folder, Name: "x"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: child, Parent: folder, Name: "y"})
	// A folder may not become the 257th folder on a path, by create or by move, even empty.
	if _, err := v.mgr.SignTreeChange(v.tree, TreeChange{Action: Move, Kind: FolderItem, Item: folder, Parent: parent, Name: "x"}); err == nil {
		t.Fatal("a move past the depth limit was signed")
	}
	if _, err := v.mgr.SignTreeChange(v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Parent: parent, Name: "z"}); err == nil {
		t.Fatal("a 257th folder was created")
	}
	v.change(v.mgr, v.tree, TreeChange{Action: Move, Kind: FileItem, Item: child, Parent: parent, Name: "y"})
	// A tree deeper than the limit, as a lenient client might have built it.
	deep := uuid.NewString()
	v.tree.items[deep] = &vault.TreeItem{ID: deep, Kind: FileItem, Parent: child, State: "live"}
	v.tree.items[child].Kind = FolderItem
	var snap []vault.TreeItem
	for id := range v.tree.items {
		if id != deep {
			snap = append(snap, *v.tree.items[id])
		}
	}
	if err := v.tree.CheckSnapshot(snap, v.tree.Head()); err == nil {
		t.Fatal("a snapshot omitting an item past the depth limit verified")
	}
}

// TestTreeFeedRefusesMalformedHeads: a membership head below 1 is refused, not a panic.
func TestTreeFeedRefusesMalformedHeads(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	op := v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: uuid.NewString(), Name: "a"})
	r := v.version(uuid.NewString(), 1)
	for _, seq := range []int64{0, -1} {
		bad, rev := op, r
		bad.Head.Sequence, rev.Head.Sequence = seq, seq
		for _, e := range []vault.FeedEntry{{Seq: 1, Op: &bad}, {Seq: 1, Revision: &rev}} {
			if _, err := v.verify([]vault.FeedEntry{e}); err == nil {
				t.Fatalf("head %d verified", seq)
			}
		}
	}
}

// TestTreeNameIndex: a trashed name is free, a restore needs its name free again, and a
// purged folder frees the names inside it.
func TestTreeNameIndex(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	f, g, dir, inner := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	refused := func(in TreeChange) {
		t.Helper()
		if _, err := v.mgr.SignTreeChange(v.tree, in); err == nil {
			t.Fatalf("%s of %s accepted", in.Action, in.Item)
		}
	}
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: f, Name: "n"})
	refused(TreeChange{Action: Create, Kind: FileItem, Item: g, Name: "n"})
	v.change(v.mgr, v.tree, TreeChange{Action: Trash, Kind: FileItem, Item: f})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: g, Name: "n"})
	refused(TreeChange{Action: Restore, Kind: FileItem, Item: f})
	v.change(v.mgr, v.tree, TreeChange{Action: Move, Kind: FileItem, Item: g, Name: "m"})
	v.change(v.mgr, v.tree, TreeChange{Action: Restore, Kind: FileItem, Item: f})
	refused(TreeChange{Action: Move, Kind: FileItem, Item: g, Name: "n"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: dir, Name: "d"})
	v.change(v.mgr, v.tree, TreeChange{Action: Move, Kind: FileItem, Item: f, Parent: dir, Name: "n"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: inner, Name: "n"})
	v.change(v.mgr, v.tree, TreeChange{Action: Trash, Kind: FolderItem, Item: dir})
	v.change(v.mgr, v.tree, TreeChange{Action: Purge, Kind: FolderItem, Item: dir})
	if _, ok := v.tree.Item(f); ok || len(v.tree.Children(dir)) != 0 || len(v.tree.Children("")) != 2 {
		t.Fatalf("purge left %d children in the folder, %d at the root", len(v.tree.Children(dir)), len(v.tree.Children("")))
	}
	if _, err := v.verify(v.entries); err != nil {
		t.Fatal(err)
	}
}

// TestTreeDepthCountsTrashed: the client counts a trashed (perhaps retention-purged) subfolder,
// and an explicitly purged one, toward the path limit, as the server does.
func TestTreeDepthCountsTrashed(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	parent := ""
	for i := range maxDepth - 1 {
		id := uuid.NewString()
		v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: id, Parent: parent, Name: fmt.Sprint("d", i)})
		parent = id
	}
	folder, sub := uuid.NewString(), uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: folder, Name: "x"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: sub, Parent: folder, Name: "s"})
	v.change(v.mgr, v.tree, TreeChange{Action: Trash, Kind: FolderItem, Item: sub})
	move := TreeChange{Action: Move, Kind: FolderItem, Item: folder, Parent: parent, Name: "x"}
	if _, err := v.mgr.SignTreeChange(v.tree, move); err == nil {
		t.Fatal("a trashed subfolder was left out of the depth")
	}
	v.change(v.mgr, v.tree, TreeChange{Action: Purge, Kind: FolderItem, Item: sub})
	if _, err := v.mgr.SignTreeChange(v.tree, move); err == nil {
		t.Fatal("a purged subfolder was left out of the depth")
	}
	// Moving another folder in and out changes nothing: the purged one still counts.
	other := uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: other, Name: "o"})
	v.change(v.mgr, v.tree, TreeChange{Action: Move, Kind: FolderItem, Item: other, Parent: folder, Name: "o"})
	v.change(v.mgr, v.tree, TreeChange{Action: Move, Kind: FolderItem, Item: other, Name: "o"})
	if _, err := v.mgr.SignTreeChange(v.tree, move); err == nil {
		t.Fatal("the purged subfolder stopped counting")
	}
}

// TestTreeFeedPurgeNeedsManager: editors trash and restore, but a member's tree accepts a purge
// only from a manager, as the server does.
func TestTreeFeedPurgeNeedsManager(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	edTree := NewTree(v.records[0].Vault)
	file := uuid.NewString()
	v.change(v.ed, edTree, TreeChange{Action: Create, Kind: FileItem, Item: file, Name: "f"})
	v.change(v.ed, edTree, TreeChange{Action: Trash, Kind: FileItem, Item: file})
	if _, err := v.ed.SignTreeChange(edTree, TreeChange{Action: Purge, Kind: FileItem, Item: file}); err == nil {
		t.Fatal("an editor signed a purge")
	}
	// The purge a modified client of the editor would sign.
	doc, err := v.ed.currentDocument(file, true)
	if err != nil {
		t.Fatal(err)
	}
	head := edTree.Head()
	purge, err := (vault.Deletion{Document: doc, Action: Purge, Kind: FileItem, Nonce: vault.Digest([]byte("p")),
		Sequence: head.Sequence + 1, Previous: head.Hash}).Sign(v.ed.signing)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.verify(renumber(append(slices.Clone(v.entries), vault.FeedEntry{Op: &purge}))); err == nil {
		t.Fatal("an editor's purge verified")
	}
}

func withEntry(entries []vault.FeedEntry, e vault.FeedEntry) []vault.FeedEntry {
	return renumber(append(append([]vault.FeedEntry{}, entries...), e))
}
