package vaultclient

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"filippo.io/age"
	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// The encrypted tree (design spec, "Encrypted tree (S2)"). A Tree is the state a client
// verified from the vault's feed: every tree statement chained to the one before, signed by a
// member who could edit at a membership head this Session verified, and every file's versions
// numbered without a gap. It applies the server's rules, so a statement the server could not
// have accepted is refused too.

const (
	nameKeyInfo = "kydrive-vault-name-key-v1"
	nameAAD     = "kydrive-vault-name-v1"
	tagDomain   = "kydrive-vault-name-tag-v1"
)

// Tree is one vault's verified tree. Its zero value is not usable; use NewTree.
type Tree struct {
	vault       string
	head        vault.TreeHead
	cursor      int64
	membership  int64 // newest membership head an entry cited
	items       map[string]*vault.TreeItem
	latest      map[string]int64            // newest revision per file, placed or not
	versions    map[string][]vault.Revision // verified manifests per file, signatures dropped
	purged      map[string]map[int64]bool
	kids        map[string]map[string]bool // unpurged items by parent
	folders     map[string]map[string]bool // folders in any state by parent, for depthFits
	names       map[[2]string]string       // live items by parent and tag
	feed        vault.Head                 // the feed log's head; zero until initFeed
	epoch       int64                      // the feed's current epoch
	skipped     map[string]bool            // logs of epochs a restart skipped, acknowledged lost
	links       map[feedPos]string         // feed link hashes by log and sequence
	closed      map[string][2]vault.Head   // each closed epoch's log: its restart's From and Lost
	restarts    map[string]int64           // each verified restart's link hash: the epoch it starts
	records     map[string]bool            // the record digest of every verified feed entry
	restartList []vault.FeedRestart        // the verified restarts, oldest first
	placed      bool                       // an entry named its place (vault.FeedEntry.After): from then on each must
	confirmed   bool                       // CheckFeed accepted the feed as it stands
	last        string                     // the record digest of the entry at cursor
	members     vault.Head                 // the membership head the first entry was verified at
	keep        bool                       // Storable: log holds every verified entry, for SealFeed
	log         []storedEntry
}

type feedPos struct {
	log string
	seq int64
}

func NewTree(vaultID string) *Tree {
	return &Tree{vault: vaultID, items: map[string]*vault.TreeItem{}, latest: map[string]int64{}, versions: map[string][]vault.Revision{}, purged: map[string]map[int64]bool{},
		kids: map[string]map[string]bool{}, folders: map[string]map[string]bool{}, names: map[[2]string]string{}, links: map[feedPos]string{}, closed: map[string][2]vault.Head{}, skipped: map[string]bool{}, restarts: map[string]int64{}, records: map[string]bool{}}
}

// Storable makes t, before it has an entry, keep what SealFeed stores. That takes memory for every
// entry, so only a device that stores its feed asks for it.
func (t *Tree) Storable() *Tree {
	t.keep = t.cursor == 0
	return t
}

// place adds or removes an item in the indexes: its parent's children, and its live name.
func (t *Tree) place(it *vault.TreeItem, on bool) {
	name := [2]string{it.Parent, it.Placement.Tag}
	if !on {
		delete(t.kids[it.Parent], it.ID)
		if t.names[name] == it.ID {
			delete(t.names, name)
		}
		return
	}
	if t.kids[it.Parent] == nil {
		t.kids[it.Parent] = map[string]bool{}
	}
	t.kids[it.Parent][it.ID] = true
	if it.Kind == vault.FolderItem {
		if t.folders[it.Parent] == nil {
			t.folders[it.Parent] = map[string]bool{}
		}
		t.folders[it.Parent][it.ID] = true
	}
	if it.State == "live" {
		t.names[name] = it.ID
	}
}

// Head is the verified tree head; Cursor is the feed position to ask for next.
// Version returns the verified manifest of a file's revision, its signature dropped.
func (t *Tree) Version(file string, number int64) (vault.Revision, bool) {
	for _, r := range t.versions[file] {
		if r.Number == number {
			return r, true
		}
	}
	return vault.Revision{}, false
}

// HoldsOp reports whether the verified feed holds exactly the signed statement op, whatever came after it.
func (t *Tree) HoldsOp(op vault.Deletion) bool { return t.records[vault.FeedEntry{Op: &op}.Record()] }

func (t *Tree) Head() vault.TreeHead { return t.head }
func (t *Tree) Cursor() int64        { return t.cursor }

// Item returns a placed item that is not purged.
func (t *Tree) Item(id string) (vault.TreeItem, bool) {
	it, ok := t.items[id]
	if !ok || it.State == "purged" {
		return vault.TreeItem{}, false
	}
	return *it, true
}

// Known returns an item the tree was ever told of, purged ones too: what it was is still signed.
func (t *Tree) Known(id string) (vault.TreeItem, bool) {
	it, ok := t.items[id]
	if !ok {
		return vault.TreeItem{}, false
	}
	return *it, true
}

// Children lists the unpurged items placed directly under parent ("" is the root).
func (t *Tree) Children(parent string) []vault.TreeItem {
	var out []vault.TreeItem
	for id := range t.kids[parent] {
		out = append(out, *t.items[id])
	}
	return out
}

// pathLive walks from folder to the root: every step must be a placed, unpurged folder. It
// reports whether all are live and whether item is among them.
func (t *Tree) pathLive(folder, item string) (live, contains, ok bool) {
	live = true
	for depth := 0; folder != ""; depth++ {
		it, found := t.items[folder]
		if !found || it.Kind != vault.FolderItem || it.State == "purged" || depth == maxDepth {
			return false, false, false
		}
		live, contains, folder = live && it.State == "live", contains || it.ID == item, it.Parent
	}
	return live, contains, true
}

// maxDepth bounds a folder path, as the server's maxVaultDepth does.
const maxDepth = 256

// depthFits reports whether placing item under parent keeps every path within maxDepth
// folders: the parent's path, and for a folder itself and every folder level under it, in
// any state, as the server counts them (the trash age purges without a statement).
func (t *Tree) depthFits(parent, item, kind string) bool {
	depth := 0
	for it := t.items[parent]; it != nil && depth <= maxDepth; it = t.items[it.Parent] {
		depth++
	}
	if kind != vault.FolderItem {
		return depth <= maxDepth
	}
	folders := func(parent string) (out []string) {
		for id := range t.folders[parent] {
			out = append(out, id)
		}
		return out
	}
	height, level := 0, folders(item)
	for len(level) > 0 && height <= maxDepth {
		height++
		var next []string
		for _, id := range level {
			next = append(next, folders(id)...)
		}
		level = next
	}
	return depth+1+height <= maxDepth
}

func (t *Tree) nameTaken(parent, tag, except string) bool {
	id, taken := t.names[[2]string{parent, tag}]
	return taken && id != except
}

// apply checks op against the tree's rules and, when commit is set, applies it.
func (t *Tree) apply(op vault.Deletion, commit bool) error {
	refused := errors.New("The vault tree statement breaks the tree's rules")
	it, found := t.items[op.File]
	if op.Action == vault.Create {
		live, _, ok := t.pathLive(op.Parent, op.File)
		if found || !ok || !live || !t.depthFits(op.Parent, op.File, op.Kind) || (op.Kind == vault.FolderItem && t.latest[op.File] > 0) ||
			t.nameTaken(op.Parent, op.Tag, "") {
			return refused
		}
		if commit {
			t.items[op.File] = &vault.TreeItem{ID: op.File, Kind: op.Kind, Parent: op.Parent, State: "live", Placement: op, Statement: op, Latest: t.latest[op.File]}
			t.place(t.items[op.File], true)
		}
		return nil
	}
	if !found || it.Kind != op.Kind || it.State == "purged" {
		return refused
	}
	placed, _, ok := t.pathLive(it.Parent, op.File)
	if !ok {
		return refused
	}
	switch {
	case op.Action == vault.Move && it.State == "live" && placed:
		live, cycle, ok := t.pathLive(op.Parent, op.File)
		if !ok || !live || cycle || !t.depthFits(op.Parent, op.File, op.Kind) || t.nameTaken(op.Parent, op.Tag, op.File) {
			return refused
		}
		if commit {
			t.place(it, false)
			delete(t.folders[it.Parent], it.ID)
			it.Parent, it.Placement = op.Parent, op
			t.place(it, true)
		}
	case op.Action == vault.Trash && it.State == "live" && placed:
		if commit {
			t.place(it, false)
			it.State, it.Statement = "trashed", op
			t.place(it, true)
		}
	case op.Action == vault.Restore && it.State == "trashed" && placed:
		if t.nameTaken(it.Parent, it.Placement.Tag, op.File) {
			return refused
		}
		if commit {
			it.State, it.Statement = "live", op
			t.place(it, true)
		}
	case op.Action == vault.Purge && op.Revision == 0 && it.State == "trashed":
		if commit {
			it.Statement = op
			t.purgeSubtree(op.File)
		}
	case op.Action == vault.Purge && op.Revision > 0 && op.Revision < t.latest[op.File] && !t.purged[op.File][op.Revision]:
		if commit {
			if t.purged[op.File] == nil {
				t.purged[op.File] = map[int64]bool{}
			}
			t.purged[op.File][op.Revision] = true
		}
	default:
		return refused
	}
	return nil
}

func (t *Tree) purgeSubtree(id string) {
	for child := range t.kids[id] {
		t.purgeSubtree(child)
	}
	it := t.items[id]
	t.place(it, false)
	it.State = "purged"
}

// treeSigner checks a document's scope and returns the signing key of a member who could edit at
// the membership head it cites. Heads never go back along the feed. A stored document's signature
// was verified before it was sealed (OpenFeed), so it gets no key.
func (b *Session) treeSigner(t *Tree, doc vault.Document, ordered, stored bool) (key *hybridsig.PublicKey, role string, err error) {
	refused := errors.New("The vault feed entry's signer or head did not verify")
	if b.active == nil {
		return nil, "", errors.New("Open a verified vault first")
	}
	records := b.active.records
	last := records[len(records)-1]
	if doc.Org != last.Org || doc.Vault != last.Vault || doc.Vault != t.vault || doc.Head.Log != b.active.head.Log ||
		ordered && doc.Head.Sequence < t.membership {
		return nil, "", refused
	}
	if doc.Head.Sequence < 1 {
		return nil, "", refused
	}
	if doc.Head.Sequence > int64(len(records)) {
		return nil, "", errors.New("Refresh the vault membership records")
	}
	record := records[doc.Head.Sequence-1]
	member, found := record.State.Member(doc.Signer)
	if !stored {
		key, err = hybridsig.ParsePublicKey(b.active.keys[member.Fingerprint].Signing)
	}
	if !found || member.Role == vault.Reader || record.Link().Hash() != doc.Head.Hash || record.State.Generation != doc.Generation || err != nil {
		return nil, "", refused
	}
	return key, member.Role, nil
}

// VerifyFeed applies a page of feed entries to the tree, in order. It refuses, and stops at,
// the first entry that does not verify: a forged, dropped, reordered, replayed or cross-vault
// statement, a version out of sequence or a restart that is not a manager's. Entries before it
// stay applied. Each entry also extends the feed log (vault.FeedEntry.Next), which CheckFeed
// compares with the device's pin and the witness.
func (b *Session) VerifyFeed(t *Tree, entries []vault.FeedEntry) error {
	read := make([]storedEntry, len(entries))
	for i, e := range entries {
		read[i].FeedEntry = e
	}
	return b.addFeed(t, read, false)
}

// addFeed is VerifyFeed. With stored the entries are ones this device verified and sealed
// (OpenFeed): without signatures, each with its Record. Every other rule applies to them too.
func (b *Session) addFeed(t *Tree, entries []storedEntry, stored bool) error {
	if err := b.initFeed(t); err != nil {
		return err
	}
	membership := b.active.head.Log
	if t.cursor == 0 {
		t.members = b.active.head
	}
	for _, e := range entries {
		if e.Seq <= t.cursor || !e.Valid() {
			return errors.New("The vault feed is out of order")
		}
		if after := e.After(); e.Restart == nil && (after != "" || t.placed) {
			if after != t.feed.Hash {
				return errors.New("The vault feed holds a change at another place than it was made for")
			}
			t.placed = true
		}
		if err := b.verifyEntry(t, e.FeedEntry, stored); err != nil {
			return err
		}
		if !stored {
			e.Record = e.FeedEntry.Record()
		} else if !e.recorded() {
			return errors.New("A stored entry's record is not its own")
		}
		if t.keep {
			t.log = append(t.log, e.unsigned())
		}
		link, epoch := vault.FeedLinkOf(membership, t.epoch, t.feed, e.FeedEntry, e.Record)
		if epoch != t.epoch {
			t.closed[t.feed.Log] = [2]vault.Head{e.Restart.From, e.Restart.Lost}
			for skip := t.epoch + 1; skip < epoch; skip++ {
				t.skipped[vault.FeedLog(membership, skip)] = true
			}
			t.epoch, t.feed = epoch, vault.FeedGenesis(membership, epoch)
			t.links[feedPos{t.feed.Log, 1}] = t.feed.Hash
			t.restarts[link.Hash()] = epoch
			t.restartList = append(t.restartList, *e.Restart)
		}
		t.feed.Sequence, t.feed.Hash = link.Sequence, link.Hash()
		t.links[feedPos{t.feed.Log, t.feed.Sequence}] = t.feed.Hash
		t.records[link.Record] = true
		t.last, t.cursor, t.confirmed = link.Record, e.Seq, false
	}
	return nil
}

// Continues reports whether t can be brought up to date (ContinueFeed) instead of read again: it
// holds entries of the open vault, all verified with exactly the members the vault has now.
func (b *Session) Continues(t *Tree) bool {
	return b.active != nil && t != nil && t.cursor > 0 && t.members == b.active.head
}

// Resume is the feed position to ask after for ContinueFeed: the one before the last entry t
// holds, so the answer starts with that entry.
func (t *Tree) Resume() int64 { return t.cursor - 1 }

// Lengths are the lengths of every epoch's feed log, in FeedLogs' order: its anchor and entries.
func (t *Tree) Lengths() []int64 {
	out := make([]int64, 0, t.epoch+1)
	for e := range t.epoch {
		n := int64(1) // a skipped epoch holds its anchor alone
		if c, ok := t.closed[vault.FeedLog(t.members.Log, e)]; ok {
			n = c[0].Sequence
		}
		out = append(out, n)
	}
	return append(out, t.feed.Sequence)
}

// ErrFeedNotContinued: the answer does not start with the last entry the tree holds. Read the
// whole feed into a new tree.
var ErrFeedNotContinued = errors.New("The vault feed does not continue the verified one")

// ContinueFeed adds what came after a tree an earlier check verified. entries are the feed after
// Resume: the first must be the last entry t holds; the rest are verified as VerifyFeed does. So
// the tree holds only what this session verified, and is the one a read of the whole feed gives
// if the server still has the entries before that one. It does not show whether the server has:
// only a read of the whole feed notices that one of them changed. CheckFeed has to accept the
// tree like a whole one, but its refusal is of this tree: read the whole feed before it counts.
// After an error t may hold part of the answer: drop it.
func (b *Session) ContinueFeed(t *Tree, entries []vault.FeedEntry) error {
	t.confirmed = false
	if !b.Continues(t) || len(entries) == 0 || entries[0].Seq != t.cursor || entries[0].Record() != t.last {
		return ErrFeedNotContinued
	}
	return b.VerifyFeed(t, entries[1:])
}

// initFeed starts the feed log at epoch 0's anchor, fixed by the open vault's membership log.
func (b *Session) initFeed(t *Tree) error {
	if b.active == nil {
		return errors.New("Open a verified vault first")
	}
	if t.feed.Log == "" {
		t.feed = vault.FeedGenesis(b.active.head.Log, 0)
		t.links[feedPos{t.feed.Log, 1}] = t.feed.Hash
	}
	if t.feed.Log != vault.FeedLog(b.active.head.Log, t.epoch) {
		return errors.New("The vault tree belongs to another vault")
	}
	return nil
}

func (b *Session) verifyEntry(t *Tree, e vault.FeedEntry, stored bool) error {
	switch {
	case e.Restart != nil:
		r := *e.Restart
		key, role, err := b.treeSigner(t, r.Document, true, false)
		if err != nil {
			return err
		}
		// Only a manager acknowledges a loss, and only of entries past the head verified here.
		if role != vault.Manager || r.Verify(key) != nil || r.From != t.feed || !r.Restarts(t.epoch) || !r.WithinCaps(t.epoch) {
			return errors.New("The vault feed restart did not verify")
		}
		t.membership = r.Head.Sequence
	case e.Op != nil:
		op := *e.Op
		key, role, err := b.treeSigner(t, op.Document, op.Kind != "", stored)
		if err != nil {
			return err
		}
		// Editors trash and restore; only a manager purges, backfilled S1 purges included.
		if op.Action == vault.Purge && role != vault.Manager {
			return errors.New("A vault purge must come from a manager")
		}
		if op.Kind == "" {
			// A version purged under S1, backfilled in its revision's place (schema 38). It
			// stands for exactly the next revision and touches neither chain nor heads.
			if op.Action != vault.Purge || op.Revision != t.latest[op.File]+1 || !stored && op.Verify(key) != nil {
				return errors.New("The vault feed holds an S1 statement out of place")
			}
			t.latest[op.File] = op.Revision
			if t.purged[op.File] == nil {
				t.purged[op.File] = map[int64]bool{}
			}
			t.purged[op.File][op.Revision] = true
			return nil
		}
		// A stored statement's own hash is not known, only what the next one says of it (OpenFeed).
		if op.Sequence != t.head.Sequence+1 || !stored && (op.Verify(key) != nil || op.Previous != t.head.Hash) {
			return errors.New("The vault tree statement did not verify or does not follow the tree head")
		}
		if err := t.apply(op, true); err != nil {
			return err
		}
		t.head, t.membership = vault.TreeHead{Sequence: op.Sequence}, op.Head.Sequence
		if !stored {
			t.head.Hash = op.Hash()
		}
	default:
		r := *e.Revision
		key, _, err := b.treeSigner(t, r.Document, true, stored)
		if err != nil {
			return err
		}
		if !t.takesVersion(r.File) || !stored && r.Verify(key) != nil || r.Number != t.latest[r.File]+1 {
			return errors.New("The vault version did not verify or is out of sequence")
		}
		t.latest[r.File] = r.Number
		r.Signature = nil
		t.versions[r.File] = append(t.versions[r.File], r)
		if it := t.items[r.File]; it != nil {
			it.Latest = r.Number
		}
		t.membership = r.Head.Sequence
	}
	return nil
}

// takesVersion: a version of an unplaced file only counts; a placed one must be a live file.
func (t *Tree) takesVersion(file string) bool {
	it, placed := t.items[file]
	if !placed {
		return true
	}
	live, _, ok := t.pathLive(it.Parent, file)
	return ok && live && it.Kind == vault.FileItem && it.State == "live"
}

// CheckSnapshot compares a whole snapshot (every page, at one tree head) with the verified
// tree. A snapshot may lack a trashed item and anything under a trashed folder, which the
// server's trash age may have purged; it may lack nothing else, and may differ in nothing.
// A tree from OpenFeed holds no signatures, so it matches no snapshot: read the feed for one.
func (t *Tree) CheckSnapshot(items []vault.TreeItem, head vault.TreeHead) error {
	refused := errors.New("The vault snapshot differs from the verified tree")
	if head != t.head {
		return errors.New("The vault snapshot is at another tree head")
	}
	seen := map[string]bool{}
	for _, s := range items {
		it, ok := t.items[s.ID]
		if !ok || seen[s.ID] || it.State == "purged" || s.Kind != it.Kind || s.Parent != it.Parent || s.State != it.State ||
			s.Latest != it.Latest || s.Placement.Hash() != it.Placement.Hash() || s.Statement.Hash() != it.Statement.Hash() {
			return refused
		}
		seen[s.ID] = true
	}
	for id, it := range t.items {
		// The trash age purges a trashed item and everything under it.
		live, _, ok := t.pathLive(it.Parent, id)
		if !ok && it.State != "purged" || it.State == "live" && live && !seen[id] {
			return refused
		}
	}
	return nil
}

// TreeChange is one change a member makes to the tree. Create and Move take the new Parent
// ("" is the root) and plaintext Name, which never leaves the device unsealed. Revision n > 0
// with Purge purges one older version of a file.
type TreeChange struct {
	Action, Kind, Item, Parent, Name string
	Revision                         int64
}

// SignTreeChange builds and signs the statement for in on top of the verified tree and feed
// heads, after checking it against the tree's rules. Post it with the current checkpoint; on a
// conflict, read the feed and build it again.
func (b *Session) SignTreeChange(t *Tree, in TreeChange) (vault.Deletion, error) {
	feed, err := b.FeedHead(t)
	if err != nil {
		return vault.Deletion{}, err
	}
	return b.signTreeChange(t, in, t.head, feed)
}

// signTreeChange signs in on top of head and feed, the tree's heads or those after a statement
// this client signed on them but has not posted yet.
func (b *Session) signTreeChange(t *Tree, in TreeChange, head vault.TreeHead, feed vault.Head) (vault.Deletion, error) {
	doc, err := b.currentDocument(in.Item, true)
	if err != nil {
		return vault.Deletion{}, err
	}
	if doc.Vault != t.vault {
		return vault.Deletion{}, errors.New("The tree belongs to another vault")
	}
	if member, _ := b.active.records[len(b.active.records)-1].State.Member(b.user); in.Action == vault.Purge && member.Role != vault.Manager {
		return vault.Deletion{}, errors.New("Only a vault manager can purge")
	}
	nonce := make([]byte, 32)
	if _, err := rand.Read(nonce); err != nil {
		return vault.Deletion{}, err
	}
	op := vault.Deletion{Document: doc, Action: in.Action, Revision: in.Revision, Nonce: hex.EncodeToString(nonce),
		Kind: in.Kind, Sequence: head.Sequence + 1, Previous: head.Hash, After: feed.Hash}
	if in.Action == vault.Create || in.Action == vault.Move {
		op.Parent = in.Parent
		if op.Name, op.Tag, err = b.sealName(doc, in.Parent, in.Name); err != nil {
			return vault.Deletion{}, err
		}
	}
	if op, err = op.Sign(b.signing); err != nil {
		return vault.Deletion{}, err
	}
	if op.Verify(b.signing.Public()) != nil || t.apply(op, false) != nil {
		return vault.Deletion{}, errors.New("The tree change is not allowed here")
	}
	return op, nil
}

// ValidName admits what a vault tree may store: 1 to 255 bytes of UTF-8, no slash or NUL,
// and not "." or "..". Names are exact and case-sensitive, as in the plaintext drive.
func ValidName(name string) bool {
	return len(name) > 0 && len(name) <= 255 && utf8.ValidString(name) && !strings.ContainsAny(name, "/\x00") && name != "." && name != ".."
}

func nameAuth(doc vault.Document, item string, generation int64) []byte {
	return []byte(nameAAD + "\x00" + doc.Org + "\x00" + doc.Vault + "\x00" + item + "\x00" + strconv.FormatInt(generation, 10))
}

func (b *Session) nameTag(parent, name string) string {
	mac := hmac.New(sha256.New, b.active.index)
	mac.Write([]byte(tagDomain + "\x00" + parent + "\x00" + name))
	return hex.EncodeToString(mac.Sum(nil))
}

func nameCipher(key *age.HybridIdentity) (cipher.AEAD, error) {
	secret, err := hkdf.Key(sha256.New, []byte(key.String()), nil, nameKeyInfo, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(secret)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// sealName encrypts a name under the document's generation and computes its tag under the
// vault's name-index key, bound to the parent so equal names in two folders look unrelated.
func (b *Session) sealName(doc vault.Document, parent, name string) ([]byte, string, error) {
	if !ValidName(name) {
		return nil, "", errors.New("Invalid file or folder name")
	}
	aead, err := nameCipher(b.active.identity)
	if err != nil {
		return nil, "", err
	}
	return aead.Seal(nil, nil, []byte(name), nameAuth(doc, doc.File, doc.Generation)), b.nameTag(parent, name), nil
}

// OpenName decrypts a verified item's name and checks its tag, so a member's client that
// sealed one name and tagged another is caught.
func (b *Session) OpenName(it vault.TreeItem) (string, error) {
	p := it.Placement
	if b.active == nil || p.File != it.ID {
		return "", errors.New("Open a verified vault first")
	}
	key, err := b.generationIdentity(p.Generation)
	if err != nil {
		return "", err
	}
	aead, err := nameCipher(key)
	if err != nil {
		return "", err
	}
	name, err := aead.Open(nil, nil, p.Name, nameAuth(p.Document, p.File, p.Generation))
	if err != nil || !ValidName(string(name)) || !hmac.Equal([]byte(b.nameTag(p.Parent, string(name))), []byte(p.Tag)) {
		return "", errors.New("The vault item name did not verify")
	}
	return string(name), nil
}
