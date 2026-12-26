package vaulttest

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

const (
	managerUser = "usr_mgr"
	editorUser  = "usr_ed"
	deployment  = "kydrive-conformance"
)

// world is one vault: a manager and an editor, the witnesses, the operator's restore key and
// the manager's feed. Its sessions sign; devices under test only verify.
type world struct {
	now                     time.Time
	org                     string
	mgrID, edID             *vaultclient.Identity
	mgr, ed                 *vaultclient.Session
	keys                    map[string]vaultclient.MemberKey
	kind                    vault.Kind
	records                 []vault.Record
	membership              vault.Head
	witness, seen, operator *hybridsig.PrivateKey
	entries                 []vault.FeedEntry
	tree                    *vaultclient.Tree // the manager's own tree of entries
	placed                  bool              // new entries name their place; else they are as before that
}

func (w *world) vaultID() string { return w.records[0].Vault }

func (w *world) mlog() string { return w.membership.Log }

func (w *world) sign(key *hybridsig.PrivateKey, h vault.Head, issued time.Time, restoredMS int64) vault.Checkpoint {
	cp, err := vault.SignCheckpoint(key, h, issued, restoredMS)
	if err != nil {
		panic(err)
	}
	return cp
}

func (w *world) openSession(b *vaultclient.Session) error {
	_, err := b.OpenHistory(vaultclient.HistoryInput{Kind: w.kind, Invite: w.invite(), Records: w.records, Keys: w.keys, FirstOpen: true,
		WitnessKey: encodeKey(w.witness.Public().Bytes()), Checkpoint: w.sign(w.witness, w.head(), w.now, 0)})
	return err
}

func (w *world) head() vault.Head {
	last := w.records[len(w.records)-1]
	return vault.Head{Log: w.records[0].Link().Hash(), Sequence: last.Sequence, Hash: last.Link().Hash()}
}

func (w *world) invite() vaultclient.Invitation {
	return vaultclient.Invitation{Vault: w.records[0].Vault, Owner: vaultclient.MemberPin{User: managerUser, Fingerprint: w.mgrID.PublicKey().Fingerprint()}}
}

func newWorld(now time.Time, kind vault.Kind) (*world, error) {
	w := &world{now: now, kind: kind, org: uuid.NewString()}
	var err error
	for _, k := range []**hybridsig.PrivateKey{&w.witness, &w.seen, &w.operator} {
		if *k, err = hybridsig.Generate(); err != nil {
			return nil, err
		}
	}
	if w.mgrID, err = vaultclient.GenerateIdentity(); err != nil {
		return nil, err
	}
	if w.edID, err = vaultclient.GenerateIdentity(); err != nil {
		return nil, err
	}
	if w.mgr, err = vaultclient.NewSession(managerUser, w.org, w.mgrID); err != nil {
		return nil, err
	}
	if w.ed, err = vaultclient.NewSession(editorUser, w.org, w.edID); err != nil {
		return nil, err
	}
	w.keys = map[string]vaultclient.MemberKey{managerUser: w.mgrID.PublicKey(), editorUser: w.edID.PublicKey()}
	create, err := w.mgr.CreateVault(kind)
	if err != nil {
		return nil, err
	}
	w.records = []vault.Record{create}
	if err := w.openSession(w.mgr); err != nil {
		return nil, err
	}
	if err := w.admit(editorUser, w.edID); err != nil {
		return nil, err
	}
	if err := w.openSession(w.ed); err != nil {
		return nil, err
	}
	w.tree = vaultclient.NewTree(w.vaultID())
	return w, nil
}

// admit lets user in with the key a manager was shown and chose; expel takes them out with a new key.
func (w *world) admit(user string, id *vaultclient.Identity) error {
	w.keys[user] = id.PublicKey()
	pin := vaultclient.MemberPin{User: user, Fingerprint: id.PublicKey().Fingerprint()}
	return w.member(vaultclient.MembershipChange{Action: "add", Target: pin, Key: id.PublicKey(), Clicked: pin.Fingerprint})
}

func (w *world) expel(user string) error {
	return w.member(vaultclient.MembershipChange{Action: "remove", Target: vaultclient.MemberPin{User: user, Fingerprint: w.keys[user].Fingerprint()}})
}

func (w *world) member(in vaultclient.MembershipChange) error {
	record, err := w.mgr.ChangeMembership(in)
	if err != nil {
		return err
	}
	w.records = append(w.records, record)
	w.membership = w.head()
	return w.openSession(w.mgr)
}

func (w *world) push(e vault.FeedEntry) error {
	w.entries = renumber(append(w.entries, e))
	return w.mgr.VerifyFeed(w.tree, w.entries[len(w.entries)-1:])
}

func (w *world) change(tree *vaultclient.Tree, in vaultclient.TreeChange) (vault.FeedEntry, error) {
	op, err := w.mgr.SignTreeChange(tree, in)
	if err == nil && !w.placed {
		op.After = ""
		op, err = op.Sign(w.managerKey())
	}
	return vault.FeedEntry{Op: &op}, err
}

func (w *world) managerKey() *hybridsig.PrivateKey {
	s := w.secrets(managerUser)
	key, err := hybridsig.FromSeeds(s.ML, s.Ed)
	if err != nil {
		panic(err)
	}
	return key
}

func (w *world) version(file string, n int64) (vault.FeedEntry, error) {
	sealed, err := w.mgr.SealRevision(vaultclient.RevisionInput{File: file, Number: n, Body: []byte("contents " + fmt.Sprint(n))})
	if err != nil {
		return vault.FeedEntry{}, err
	}
	signed := sealed.Manifest
	if w.placed {
		signed, err = w.mgr.SignRevision(w.tree, signed)
	} else {
		signed, err = signed.Sign(w.managerKey())
	}
	return vault.FeedEntry{Revision: &signed}, err
}

func renumber(entries []vault.FeedEntry) []vault.FeedEntry {
	out := slices.Clone(entries)
	for i := range out {
		out[i].Seq = int64(i + 1)
	}
	return out
}

func join(parts ...[]vault.FeedEntry) []vault.FeedEntry {
	var out []vault.FeedEntry
	for _, p := range parts {
		out = append(out, p...)
	}
	return renumber(out)
}

// heads are the head of each epoch's log for entries: the newest link the feed holds, or the
// anchor of an epoch a restart skipped.
func (w *world) heads(entries []vault.FeedEntry) map[int64]vault.Head {
	m := w.mlog()
	head, epoch := vault.FeedGenesis(m, 0), int64(0)
	out := map[int64]vault.Head{0: head}
	for _, e := range entries {
		link, next := vault.FeedLink(m, epoch, head, e)
		for ; epoch < next; epoch++ {
			out[epoch+1] = vault.FeedGenesis(m, epoch+1)
		}
		head = vault.Head{Log: vault.FeedLog(m, epoch), Sequence: link.Sequence, Hash: link.Hash()}
		out[epoch] = head
	}
	return out
}

// headOf is the current head of entries.
func (w *world) headOf(entries []vault.FeedEntry) vault.Head {
	h := w.heads(entries)
	return h[int64(len(h)-1)]
}

// served is a step serving entries with a feed witness that holds witness (epoch → head).
func (w *world) served(entries []vault.FeedEntry, witness map[int64]vault.Head) Served {
	s := Served{Membership: w.records, MembershipCheckpoint: w.sign(w.witness, w.membership, w.now, 0), Feed: renumber(entries),
		Checkpoints: map[string]vault.Checkpoint{}}
	for _, h := range witness {
		s.Checkpoints[h.Log] = w.sign(w.witness, h, w.now, 0)
	}
	return s
}

// honest serves entries with a witness that holds exactly them.
func (w *world) honest(entries []vault.FeedEntry) Served { return w.served(entries, w.heads(entries)) }

// knows adds the anchors of epochs to a witness, as a restart past them leaves them.
func (w *world) knows(witness map[int64]vault.Head, epochs ...int64) map[int64]vault.Head {
	out := map[int64]vault.Head{}
	for e, h := range witness {
		out[e] = h
	}
	for _, e := range epochs {
		out[e] = vault.FeedGenesis(w.mlog(), e)
	}
	return out
}

func span(from, to int64) []int64 {
	var out []int64
	for e := from; e <= to; e++ {
		out = append(out, e)
	}
	return out
}

// restart is the manager's restart of a restored feed restored, which the witness saw up to
// lost, into the first epoch the witness does not know.
func (w *world) restart(restored []vault.FeedEntry, lost vault.Head, firstUnknown int64, notice *vault.RestoreNotice) (vault.FeedEntry, error) {
	if err := w.openSession(w.mgr); err != nil {
		return vault.FeedEntry{}, err
	}
	tree := vaultclient.NewTree(w.vaultID())
	if err := w.mgr.VerifyFeed(tree, renumber(restored)); err != nil {
		return vault.FeedEntry{}, err
	}
	trust, err := w.config(managerUser).Trust()
	if err != nil {
		return vault.FeedEntry{}, err
	}
	r, err := w.mgr.SignFeedRestart(tree, vaultclient.RestartInput{Checkpoint: w.sign(w.witness, lost, w.now, 0),
		FirstUnknown: firstUnknown, Notice: notice, Trust: trust})
	return vault.FeedEntry{Restart: &r}, err
}

func (w *world) secrets(user string) Secrets {
	id := w.edID
	if user == managerUser {
		id = w.mgrID
	}
	recipient, ml, ed := id.Secrets()
	return Secrets{recipient, ml, ed}
}

func (w *world) config(user string) Config {
	return Config{Org: w.org, User: user, Device: uuid.NewString(), Identity: w.secrets(user), Kind: w.kind, Invite: w.invite(), Keys: w.keys,
		WitnessKey: encodeKey(w.witness.Public().Bytes()), SeenWitnessKey: encodeKey(w.seen.Public().Bytes()),
		Deployment: deployment, NoticeKeys: []string{encodeKey(w.operator.Public().Bytes())}}
}

// notice is an operator notice for a restart from → lost into epoch, read from a checkpoint
// issued at issued with restoredMS, signed by key.
func (w *world) notice(key *hybridsig.PrivateKey, vaultID string, from, lost vault.Head, epoch int64, issued time.Time, restoredMS int64) (*vault.RestoreNotice, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	cp := w.sign(w.witness, lost, issued, restoredMS)
	n, err := vault.RestoreNotice{RestoreID: hex.EncodeToString(id), Deployment: deployment, Org: w.org, Vault: vaultID,
		From: from, Lost: lost, Epoch: epoch, Checkpoint: cp, ExpiresMS: cp.IssuedMS + vault.MaxNoticeLifetime.Milliseconds()}.Sign(key)
	return &n, err
}

// seenChain is the editor's seen-heads record as KyIdentity holds it: its logs, each log's ID,
// and the verified record at its head.
type seenChain struct {
	w      *world
	device string
	logs   []vaultclient.SeenLogLinks
	ids    []string
	rec    vaultclient.SeenRecord
}

func (w *world) newRecord(slots []vaultclient.SeenSlot, noContinuity bool) (*seenChain, error) {
	return w.newRecordWith(slots, nil, noContinuity)
}

// newRecordWith starts a record holding slots and cancellation evidence.
func (w *world) newRecordWith(slots []vaultclient.SeenSlot, evidence []vaultclient.SeenEvidence, noContinuity bool) (*seenChain, error) {
	c := &seenChain{w: w, device: uuid.NewString()}
	write, err := vaultclient.StartSeen(w.edID, w.org, editorUser, c.device, 0, slots, evidence, 0, noContinuity)
	if err != nil {
		return nil, err
	}
	return c, c.add(write)
}

// recordAt is a one-entry record holding h for the vault.
func (w *world) recordAt(h vault.Head, epoch int64, via string) (*seenChain, error) {
	return w.newRecord([]vaultclient.SeenSlot{w.slot(h, epoch, via)}, false)
}

// clone is a copy that grows on its own.
func (c *seenChain) clone() *seenChain {
	out := *c
	out.logs = nil
	for _, l := range c.logs {
		out.logs = append(out.logs, vaultclient.SeenLogLinks{Index: l.Index, Links: slices.Clone(l.Links)})
	}
	out.ids = slices.Clone(c.ids)
	return &out
}

// append writes slots after the head as a device of the account would, restoredMS being the
// seen-heads witness stamp it verified, and returns the writes.
func (c *seenChain) append(slots []vaultclient.SeenSlot, restoredMS int64) ([]vaultclient.SeenWrite, error) {
	writes, err := c.rec.Append(c.w.edID, uuid.NewString(), slots, nil, restoredMS)
	if err != nil {
		return nil, err
	}
	return writes, c.add(writes...)
}

// add appends writes (or forged links) as KyIdentity would and verifies the new head.
func (c *seenChain) add(writes ...vaultclient.SeenWrite) error {
	for _, wr := range writes {
		c.addUnchecked(wr)
	}
	rec, err := vaultclient.VerifySeen(c.read(), c.w.now)
	if err == nil {
		c.rec = rec
	}
	return err
}

// read is the newest log read from its first held entry, with the witness at its head.
func (c *seenChain) read() vaultclient.SeenRead {
	last := c.logs[len(c.logs)-1]
	in := vaultclient.SeenRead{Org: c.w.org, User: editorUser, Identities: []*vaultclient.Identity{c.w.edID},
		Logs: []vaultclient.SeenLogLinks{last}, Witness: c.w.seen.Public(), Checkpoint: c.w.sign(c.w.seen, c.head(), c.w.now, 0)}
	if first := last.Links[0].Link; first.Sequence != 2 {
		in.Pin = &vaultclient.SeenPin{Log: last.Index, Head: vault.Head{Log: c.ids[len(c.ids)-1], Sequence: first.Sequence, Hash: first.Hash()}}
	}
	return in
}

func (c *seenChain) head() vault.Head { return c.headOf(len(c.logs)-1, -1) }

// headOf is entry i of log li (-1: its last) as a head.
func (c *seenChain) headOf(li, i int) vault.Head {
	links := c.logs[li].Links
	if i < 0 {
		i = len(links) - 1
	}
	l := links[i].Link
	return vault.Head{Log: c.ids[li], Sequence: l.Sequence, Hash: l.Hash()}
}

// pin is the record pin at entry i of log li.
func (c *seenChain) pin(li, i int) *vaultclient.SeenPin {
	return &vaultclient.SeenPin{Log: c.logs[li].Index, Head: c.headOf(li, i)}
}

// served is KyIdentity holding the whole chain and the witness at every log's head.
func (c *seenChain) served() *SeenServed {
	s := c.w.noRecord()
	for li, l := range c.logs {
		s.Logs = append(s.Logs, vaultclient.SeenLogLinks{Index: l.Index, Links: slices.Clone(l.Links)})
		s.LogIDs = append(s.LogIDs, c.ids[li])
		s.Witness = append(s.Witness, c.headOf(li, -1))
	}
	return s
}

// noRecord is an account with no record: KyIdentity holds nothing and the witness knows no log.
func (w *world) noRecord() *SeenServed {
	ml, ed := w.seen.Seeds()
	return &SeenServed{WitnessML: ml, WitnessEd: ed}
}

// forge signs entry e at the chain's head with the test-only signer.
func (c *seenChain) forge(e vaultclient.SeenEntry, log int64) error {
	link, err := forgeSeen(c.w.secrets(editorUser), e)
	if err != nil {
		return err
	}
	c.addUnchecked(vaultclient.SeenWrite{Log: log, Link: link})
	return nil
}

// addUnchecked adds a link without verifying the new head: a forged chain need not verify.
func (c *seenChain) addUnchecked(wr vaultclient.SeenWrite) {
	if n := len(c.logs); n == 0 || wr.Log == c.logs[n-1].Index+1 {
		c.logs = append(c.logs, vaultclient.SeenLogLinks{Index: wr.Log})
		c.ids = append(c.ids, wr.Link.Link.Previous)
	}
	c.logs[len(c.logs)-1].Links = append(c.logs[len(c.logs)-1].Links, wr.Link)
}

// entryAfter is a normal entry after the chain's head with slots.
func (c *seenChain) entryAfter(slots []vaultclient.SeenSlot) vaultclient.SeenEntry {
	h := c.head()
	return vaultclient.SeenEntry{Org: c.w.org, User: editorUser, Device: uuid.NewString(), Kind: vaultclient.SeenNormal,
		Log: c.logs[len(c.logs)-1].Index, Sequence: h.Sequence + 1, Previous: h.Hash, Slots: slots}
}

func (w *world) slot(feed vault.Head, epoch int64, via string) vaultclient.SeenSlot {
	return vaultclient.SeenSlot{Vault: w.vaultID(), Membership: w.membership, Feed: feed, Epoch: epoch, Via: via}
}

func digest(label string) string { return vault.Digest([]byte(label + uuid.NewString())) }

func ptr[T any](v T) *T { return &v }
