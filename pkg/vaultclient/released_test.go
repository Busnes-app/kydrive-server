//go:build !js

package vaultclient

import (
	"bytes"
	"encoding/base64"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// releasedVault is a vault as a backup kept it, the membership change and the file changes after
// that, and a witness that knows all of it.
type releasedVault struct {
	*treeVault
	f       *feedWitness
	file    string
	body    []byte
	served  []vault.FeedEntry
	members []vault.Record // as in the backup
	pin     vault.Head     // the feed's newest head
	old     vault.Head     // the feed's head in the backup
	sealed  []byte         // the editor's stored feed, with the members of the backup
	later   []byte         // the same feed, stored after the membership change
	first   vault.Revision
}

func newReleasedVault(t *testing.T) *releasedVault {
	t.Helper()
	v := newTreeVault(t)
	r := &releasedVault{treeVault: v, f: newFeedWitness(t, v), file: uuid.NewString(), body: []byte("contents")}
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: r.file, Name: "q3.docx"})
	s := must(v.mgr.SealRevision(RevisionInput{File: r.file, Number: 1, Body: r.body}))
	r.first = must(v.mgr.SignRevision(v.tree, s.Manifest))
	r.body = s.Body
	v.push(vault.FeedEntry{Revision: &r.first})
	if err := v.mgr.VerifyFeed(v.tree, v.entries[1:]); err != nil {
		t.Fatal(err)
	}
	r.served, r.members = slices.Clone(v.entries), slices.Clone(v.records)
	r.old = must(v.mgr.FeedHead(v.tree))
	v.version(r.file, 2)
	tree, pin, err := r.f.open(t, v.mgr, v.entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	r.pin, r.sealed = pin, must(v.mgr.SealFeed(v.records[0].Vault, "this browser", tree))
	v.commit(must(v.mgr.ChangeMembership(MembershipChange{Action: "remove", Target: MemberPin{User: "usr_ed"}})))
	v.mgr.active.witness = r.f.key.Public() // commit opened it anew
	if tree, _, err = r.f.open(t, v.mgr, v.entries, nil); err != nil {
		t.Fatal(err)
	}
	r.later = must(v.mgr.SealFeed(v.records[0].Vault, "this browser", tree))
	return r
}

func headOf(records []vault.Record, n int) vault.Head {
	return vault.Head{Log: records[0].Link().Hash(), Sequence: int64(n), Hash: records[n-1].Link().Hash()}
}

func (r *releasedVault) checkpoint(h vault.Head) vault.Checkpoint {
	return must(vault.SignCheckpoint(r.f.key, h, time.Now(), 0))
}

func (r *releasedVault) input() ReleasedInput {
	first := r.members[0]
	return ReleasedInput{HistoryInput: HistoryInput{Kind: vault.Workspace, Invite: Invitation{Vault: first.Vault, Owner: MemberPin{User: first.Signer, Fingerprint: first.State.Members[0].Fingerprint}},
		Records: r.members, Keys: r.keys, Checkpoint: r.checkpoint(headOf(r.records, 3)), WitnessKey: base64.StdEncoding.EncodeToString(r.f.key.Public().Bytes()), FirstOpen: true}}
}

// fresh is the manager's account on a page that opened nothing yet.
func (r *releasedVault) fresh() *Session {
	return &Session{user: r.mgr.user, org: r.org, member: r.mgr.member, signing: r.mgr.signing}
}

func (r *releasedVault) feed(t *testing.T, entries []vault.FeedEntry) *Released {
	t.Helper()
	out := must(r.fresh().OpenReleased(r.input()))
	if err := out.VerifyFeed(entries); err != nil {
		t.Fatal(err)
	}
	return out
}

func (r *releasedVault) check(heads ...vault.Head) FeedCheck {
	in := FeedCheck{FirstOpen: true, Cancelled: &Cancelled{Vault: r.members[0].Vault}}
	for _, h := range heads {
		in.Checkpoints = append(in.Checkpoints, r.checkpoint(h))
	}
	return in
}

// The older state opens to read, the ordinary open goes on refusing it, and nothing of the release
// reaches the Session.
func TestReleasedReadsTheOlderState(t *testing.T) {
	t.Parallel()
	r := newReleasedVault(t)
	b := r.fresh()
	in := r.input()
	pin := headOf(r.records, 3)
	in.Pin, in.Pins, in.Held, in.FirstOpen = &pin, []vault.Head{pin, headOf(r.records, 2)}, r.records, false
	out, err := b.OpenReleased(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range r.served { // in parts
		if err := out.VerifyFeed([]vault.FeedEntry{e}); err != nil {
			t.Fatal(err)
		}
	}
	read := RevisionRead{File: r.file, Number: 1, Manifest: r.first}
	if _, err := out.BeginOpen(read); err == nil || len(out.Children("")) != 0 {
		t.Fatal("files are shown before the check")
	}
	check := r.check(r.pin)
	check.Pin, check.Record = &r.pin, &SeenSlot{Vault: r.members[0].Vault, Membership: pin, Feed: r.pin}
	out.Known("this browser", r.sealed)
	if out.known == nil {
		t.Fatal("the stored feed was not compared")
	}
	if err := out.CheckFeed(check); err != nil {
		t.Fatal(err)
	}
	files := out.Children("")
	if len(files) != 1 || files[0].Latest != 1 || must(out.OpenName(files[0])) != "q3.docx" {
		t.Fatalf("files %+v", files)
	}
	o := must(out.BeginOpen(read))
	plain := must(o.Write(r.body))
	if plain = append(plain, must(o.End())...); !bytes.Equal(plain, []byte("contents")) {
		t.Fatalf("read %q", plain)
	}
	other := read
	other.Manifest = must(r.mgr.SealRevision(RevisionInput{File: r.file, Number: 1, Body: []byte("others")})).Manifest
	if _, err := out.BeginOpen(other); err == nil {
		t.Fatal("a manifest the feed does not name opened")
	}
	if b.active != nil || len(b.floor) != 0 || len(b.feedFloor) != 0 {
		t.Fatal("the release changed the ordinary session")
	}
	if out.s.signing != nil {
		t.Fatal("a release can sign")
	}
	if _, err := out.s.SignTreeChange(out.t, TreeChange{Action: Trash, Kind: FileItem, Item: r.file}); err == nil {
		t.Fatal("a release signed a change")
	}
	if _, err := b.OpenHistory(in.HistoryInput); err == nil {
		t.Fatal("the ordinary open took the older members")
	}
	out.Close()
	if _, err := out.BeginOpen(read); err == nil || len(out.Children("")) != 0 {
		t.Fatal("a closed release still reads")
	}
}

// A list of members that contradicts what is known is refused, one that is only older is not.
func TestReleasedRefusesForkedMembers(t *testing.T) {
	t.Parallel()
	r := newReleasedVault(t)
	three := headOf(r.records, 3)
	other := func(h vault.Head) vault.Head { h.Hash = vault.Digest([]byte("other")); return h }
	log := func(h vault.Head) vault.Head { h.Log = vault.Digest([]byte("log")); return h }
	forged := slices.Clone(r.records)
	forged[2].Target = "usr_x"
	for name, tc := range map[string]struct {
		change func(*ReleasedInput)
		want   error
	}{
		"older than all":         {func(in *ReleasedInput) { in.Pin, in.Held = &three, r.records }, nil},
		"without own records":    {func(in *ReleasedInput) { in.Pin = &three }, nil},
		"no pin, not first":      {func(in *ReleasedInput) { in.FirstOpen = false }, errFirstOpen},
		"other pin, same place":  {func(in *ReleasedInput) { h := other(headOf(r.records, 2)); in.Pin = &h }, ErrReleasedForked},
		"other slot, same place": {func(in *ReleasedInput) { in.Pins = []vault.Head{other(headOf(r.records, 1))} }, ErrReleasedForked},
		"pin of another log":     {func(in *ReleasedInput) { h := log(three); in.Pin = &h }, ErrReleasedForked},
		"pins that disagree":     {func(in *ReleasedInput) { h := other(three); in.Pin, in.Pins = &h, []vault.Head{three} }, ErrReleasedForked},
		"pin not in own records": {func(in *ReleasedInput) { h := other(three); in.Pin, in.Held = &h, r.records }, ErrReleasedForked},
		"own records elsewhere":  {func(in *ReleasedInput) { in.Held = append(slices.Clone(r.records[:1]), forged[2]) }, ErrReleasedForked},
		"own records broken":     {func(in *ReleasedInput) { in.Held = []vault.Record{r.records[0], r.records[2]} }, ErrReleasedForked},
		"witness, same place":    {func(in *ReleasedInput) { in.Checkpoint = r.checkpoint(other(headOf(r.records, 2))) }, ErrReleasedForked},
		"witness of another log": {func(in *ReleasedInput) { in.Checkpoint = r.checkpoint(log(three)) }, ErrReleasedForked},
		"witness, own records":   {func(in *ReleasedInput) { in.Checkpoint, in.Held = r.checkpoint(other(three)), r.records }, ErrReleasedForked},
		"witness knows less":     {func(in *ReleasedInput) { in.Checkpoint = r.checkpoint(headOf(r.records, 1)) }, ErrReleasedUnwitnessed},
		"witness unsigned":       {func(in *ReleasedInput) { in.Checkpoint.Signature = nil }, errCheckpoint},
		"another witness": {func(in *ReleasedInput) {
			in.Checkpoint = must(vault.SignCheckpoint(must(hybridsig.Generate()), three, time.Now(), 0))
		}, errCheckpoint},
		"old answer": {func(in *ReleasedInput) {
			in.Checkpoint = must(vault.SignCheckpoint(r.f.key, three, time.Now().Add(-time.Hour), 0))
		}, ErrClock},
	} {
		in := r.input()
		tc.change(&in)
		if _, err := r.fresh().OpenReleased(in); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Every signature is still checked, and the page's own floor counts.
	in := r.input()
	in.Records = slices.Clone(in.Records)
	in.Records[1].Signature = nil
	if _, err := r.fresh().OpenReleased(in); err == nil {
		t.Error("an unsigned record passed")
	}
	b := r.fresh()
	b.floor = map[string]vault.Head{r.members[0].Vault: other(headOf(r.records, 2))}
	if _, err := b.OpenReleased(r.input()); !errors.Is(err, ErrReleasedForked) {
		t.Errorf("session floor: %v", err)
	}
	in = r.input()
	b = r.fresh()
	b.user = "usr_other"
	if _, err := b.OpenReleased(in); err == nil {
		t.Error("somebody who is not a member opened it")
	}
}

func TestReleasedRefusesForkedFeed(t *testing.T) {
	t.Parallel()
	r := newReleasedVault(t)
	other := func(h vault.Head) vault.Head { h.Hash = vault.Digest([]byte("other")); return h }
	log := func(epoch, seq int64) vault.Head {
		l := vault.FeedLog(r.f.membership(), epoch)
		return vault.Head{Log: l, Sequence: seq, Hash: vault.Digest([]byte("x"))}
	}
	forkedOld, stranger, next, badNext := other(r.old), vault.Head{Log: vault.Digest([]byte("log")), Sequence: 9, Hash: r.old.Hash}, log(3, 5), log(3, 1)
	held := func(h vault.Head) *SeenSlot { return &SeenSlot{Feed: h, Held: true} }
	for name, tc := range map[string]struct {
		change func(*FeedCheck)
		want   error
	}{
		"older than all":        {func(in *FeedCheck) { in.Pin, in.Pins = &r.pin, []vault.Head{r.old} }, nil},
		"later epoch pinned":    {func(in *FeedCheck) { in.Pin = &next }, nil},
		"not a later anchor":    {func(in *FeedCheck) { in.Pin = &badNext }, ErrFeedForked},
		"no pin, not first":     {func(in *FeedCheck) { in.FirstOpen = false }, errors.ErrUnsupported},
		"other pin, same place": {func(in *FeedCheck) { in.Pin = &forkedOld }, ErrFeedForked},
		"pin of another vault":  {func(in *FeedCheck) { in.Pin = &stranger }, ErrFeedForked},
		"pins that disagree":    {func(in *FeedCheck) { h := other(r.pin); in.Pin, in.Pins = &h, []vault.Head{r.pin} }, ErrFeedForked},
		"pin against witness":   {func(in *FeedCheck) { h := other(r.pin); in.Pin = &h }, ErrFeedForked},
		"witness, same place":   {func(in *FeedCheck) { in.Checkpoints[0] = r.checkpoint(forkedOld) }, ErrFeedForked},
		"witness, another log":  {func(in *FeedCheck) { in.Checkpoints[0] = r.checkpoint(next) }, errCheckpoint},
		"witness unsigned":      {func(in *FeedCheck) { in.Checkpoints[0].Signature = nil }, errCheckpoint},
		"witness not asked":     {func(in *FeedCheck) { in.Checkpoints = nil }, errors.ErrUnsupported},
		"witness knows less": {func(in *FeedCheck) {
			in.Checkpoints[0] = r.checkpoint(vault.FeedGenesis(r.f.membership(), 0))
		}, ErrReleasedUnwitnessed},
		"record elsewhere":         {func(in *FeedCheck) { in.Record = &SeenSlot{Feed: forkedOld} }, ErrFeedForked},
		"record's restart":         {func(in *FeedCheck) { in.Record = &SeenSlot{Feed: r.old, Via: vault.Digest([]byte("via"))} }, ErrFeedForked},
		"record, later restart":    {func(in *FeedCheck) { in.Record = &SeenSlot{Feed: next, Epoch: 3, Via: vault.Digest([]byte("via"))} }, nil},
		"held here":                {func(in *FeedCheck) { in.Record = held(r.old) }, nil},
		"held later":               {func(in *FeedCheck) { in.Record = held(r.pin) }, nil},
		"held before":              {func(in *FeedCheck) { in.Record = held(vault.FeedGenesis(r.f.membership(), 0)) }, ErrFeedPastHold},
		"cancelled list not given": {func(in *FeedCheck) { in.Cancelled = nil }, errors.ErrUnsupported},
		"cancelled here": {func(in *FeedCheck) {
			in.Cancelled = &Cancelled{Vault: r.members[0].Vault, Writes: []CancelledWrite{{Head: r.old, Records: []string{r.served[1].Record()}}}}
		}, ErrFeedCancelledSaved},
		"cancelled elsewhere": {func(in *FeedCheck) {
			in.Evidence = CancelledEvidence(r.members[0].Vault, CancelledWrite{Head: r.old, Records: []string{r.served[1].Record()}})
		}, ErrFeedCancelledSaved},
	} {
		in := r.check(r.pin)
		tc.change(&in)
		out := r.feed(t, r.served)
		err := out.CheckFeed(in)
		if tc.want == errors.ErrUnsupported && err != nil {
			err = tc.want // any refusal
		}
		if !errors.Is(err, tc.want) || (err == nil) != (len(out.Children("")) == 1) {
			t.Errorf("%s: %v, %d files", name, err, len(out.Children("")))
		}
	}
	// The feed this browser stored shows a fork that the heads alone can't.
	forked := r.feed(t, r.served[:1])
	mine := NewTree(r.members[0].Vault)
	b := r.fresh()
	openTest(t, b, r.members, r.keys)
	if err := b.VerifyFeed(mine, r.served[:1]); err != nil {
		t.Fatal(err)
	}
	op := must(b.SignTreeChange(mine, TreeChange{Action: Move, Kind: FileItem, Item: r.file, Name: "other.docx"}))
	if err := forked.VerifyFeed([]vault.FeedEntry{{Seq: 2, Op: &op}}); err != nil {
		t.Fatal(err)
	}
	if err := forked.CheckFeed(r.check(r.pin)); err != nil {
		t.Fatalf("without the stored feed: %v", err)
	}
	forked.Known("this browser", r.sealed)
	if err := forked.CheckFeed(r.check(r.pin)); !errors.Is(err, ErrFeedForked) {
		t.Fatalf("with the stored feed: %v", err)
	}
	// So does one stored after a later change of the members, with the records this browser kept.
	in := r.input()
	in.Held = r.records
	for name, tc := range map[string]struct {
		in      ReleasedInput
		entries []vault.FeedEntry
		known   bool
		want    error
	}{
		"an older feed":         {in, r.served, true, nil},
		"another feed":          {in, []vault.FeedEntry{r.served[0], {Seq: 2, Op: &op}}, true, ErrFeedForked},
		"without those records": {r.input(), []vault.FeedEntry{r.served[0], {Seq: 2, Op: &op}}, false, nil},
	} {
		out := must(r.fresh().OpenReleased(tc.in))
		out.Known("this browser", r.later)
		if err := out.VerifyFeed(tc.entries); err != nil {
			t.Fatal(name, err)
		}
		if err := out.CheckFeed(r.check(r.pin)); !errors.Is(err, tc.want) || (out.known != nil) != tc.known {
			t.Errorf("%s, stored later: %v, compared %v", name, err, out.known != nil)
		}
	}
	// An entry that does not verify, or one left out, stops the read as always.
	bad := slices.Clone(r.served)
	revision := *bad[1].Revision
	revision.Signature, bad[1].Revision = nil, &revision
	out := must(r.fresh().OpenReleased(r.input()))
	if out.VerifyFeed(bad) == nil || must(r.fresh().OpenReleased(r.input())).VerifyFeed(r.served[1:]) == nil {
		t.Fatal("a broken feed passed")
	}
}

// Served behind a restart the witness and the device know, the older epoch opens; so does a feed
// with a restart in it.
func TestReleasedAcrossRestarts(t *testing.T) {
	t.Parallel()
	v, f, _ := storedVault(t)
	r := &releasedVault{treeVault: v, f: f, members: v.records}
	r.records = append(slices.Clone(v.records), vault.Record{})
	in := r.input()
	in.Checkpoint = r.checkpoint(headOf(v.records, 2))
	tree, pin, err := f.open(t, v.mgr, v.entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, n := range map[string]int{"before the restart": 3, "after it": len(v.entries) - 2} {
		out := must(r.fresh().OpenReleased(in))
		if err := out.VerifyFeed(v.entries[:n]); err != nil {
			t.Fatal(err)
		}
		check := FeedCheck{Pin: &pin, Cancelled: &Cancelled{Vault: r.members[0].Vault}, Record: &SeenSlot{Feed: pin, Epoch: tree.Epoch(), Via: func() string {
			for via := range tree.restarts {
				return via
			}
			return ""
		}()}}
		for _, log := range must(out.FeedLogs()) {
			check.Checkpoints = append(check.Checkpoints, must(f.witness.Current(t.Context(), log)))
		}
		if err := out.CheckFeed(check); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if len(check.Checkpoints) < 2 {
			continue
		}
		// A witness that lost the end of a closed epoch knows less, though it knows all of the last one.
		check.Checkpoints[0] = r.checkpoint(vault.FeedGenesis(f.membership(), 0))
		if err := out.CheckFeed(check); !errors.Is(err, ErrReleasedUnwitnessed) || len(out.Children("")) != 0 {
			t.Errorf("%s, a witness behind in an earlier epoch: %v", name, err)
		}
	}
}
