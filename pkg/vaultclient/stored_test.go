//go:build !js

package vaultclient

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/scanner"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// storedVault is a vault whose feed holds every kind of entry, a restart that skipped epochs too.
func storedVault(t *testing.T) (*treeVault, *feedWitness, string) {
	t.Helper()
	v := newTreeVault(t)
	v.old = true
	f := newFeedWitness(t, v)
	folder, file, gone := uuid.NewString(), uuid.NewString(), uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FolderItem, Item: folder, Name: "Reports"})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Parent: folder, Name: "q3.docx"})
	v.version(file, 1)
	kept := slices.Clone(v.entries)
	v.version(file, 2)
	if _, _, err := f.open(t, v.ed, v.entries, nil); err != nil {
		t.Fatal(err)
	}
	mgrTree, _, _ := f.open(t, v.mgr, kept, nil)
	restart := must(v.mgr.SignFeedRestart(mgrTree, restartAt(must(f.witness.Current(t.Context(), must(v.mgr.FeedHead(mgrTree)).Log)), nil, 4)))
	v.entries, v.tree = withEntry(kept, vault.FeedEntry{Restart: &restart}), mgrTree
	if err := v.mgr.VerifyFeed(v.tree, v.entries[len(kept):]); err != nil {
		t.Fatal(err)
	}
	v.version(file, 2)
	v.change(v.mgr, v.tree, TreeChange{Action: Purge, Kind: FileItem, Item: file, Revision: 1})
	// The next version was purged before the tree existed: its S1 statement stands in its place.
	doc := must(v.mgr.currentDocument(file, true))
	s1 := must((vault.Deletion{Document: doc, Action: Purge, Revision: 3, Nonce: vault.Digest([]byte("s1"))}).Sign(v.mgr.signing))
	v.push(vault.FeedEntry{Op: &s1})
	if err := v.mgr.VerifyFeed(v.tree, v.entries[len(v.entries)-1:]); err != nil {
		t.Fatal(err)
	}
	v.old = false // changes name their place from here on
	v.version(file, 4)
	v.change(v.mgr, v.tree, TreeChange{Action: Trash, Kind: FileItem, Item: file})
	v.change(v.mgr, v.tree, TreeChange{Action: Restore, Kind: FileItem, Item: file})
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: gone, Name: "old.txt"})
	v.version(gone, 1)
	v.change(v.mgr, v.tree, TreeChange{Action: Trash, Kind: FileItem, Item: gone})
	v.change(v.mgr, v.tree, TreeChange{Action: Purge, Kind: FileItem, Item: gone})
	v.change(v.mgr, v.tree, TreeChange{Action: Move, Kind: FileItem, Item: file, Name: "q3 final.docx"})
	return v, f, file
}

// bare is t as OpenFeed gives it: unconfirmed, its placements and statements without signatures.
func bare(t *Tree) *Tree {
	t.confirmed = false
	for _, it := range t.items {
		it.Placement.Signature, it.Statement.Signature = nil, nil
	}
	return t
}

// liveItems are copies of t's live items, as a snapshot serves them.
func liveItems(t *Tree) (out []vault.TreeItem) {
	for _, it := range t.items {
		if it.State == "live" {
			out = append(out, *it)
		}
	}
	return out
}

const thisDevice = "11111111-1111-4111-8111-111111111111"

func TestStoredFeedGivesTheWholeFeedsTree(t *testing.T) {
	t.Parallel()
	v, f, file := storedVault(t)
	for k := 1; k <= len(v.entries); k++ {
		tree := must(v.verify(v.entries[:k]))
		plain := NewTree(v.records[0].Vault)
		if err := v.ed.VerifyFeed(plain, v.entries[:k]); err != nil {
			t.Fatal(err)
		}
		if plain.confirmed = true; plain.log != nil || plain.Storable().keep {
			t.Fatal("a tree nobody asked to store keeps its entries")
		}
		if _, err := v.ed.SealFeed(v.records[0].Vault, thisDevice, plain); !errors.Is(err, ErrStoredFeed) {
			t.Fatalf("a tree without its entries is sealed: %v", err)
		}
		if _, err := v.ed.SealFeed(v.records[0].Vault, thisDevice, tree); err == nil {
			t.Fatal("an unconfirmed tree is sealed")
		}
		tree.confirmed = true
		sealed := must(v.ed.SealFeed(v.records[0].Vault, thisDevice, tree))
		opened, err := v.ed.OpenFeed(v.records[0].Vault, thisDevice, sealed)
		if err != nil {
			t.Fatalf("after %d entries: %v", k, err)
		}
		if opened.Confirmed() {
			t.Fatal("a stored feed opens confirmed")
		}
		for i, e := range v.entries {
			if e.Op != nil && opened.HoldsOp(*e.Op) != (i < k) {
				t.Fatalf("after %d entries it says otherwise of statement %d", k, i+1)
			}
		}
		if live := liveItems(tree); len(live) > 0 && (tree.CheckSnapshot(live, tree.Head()) != nil || opened.CheckSnapshot(live, opened.Head()) == nil) {
			t.Fatal("a stored tree, which holds no signatures, matches a snapshot")
		}
		if !reflect.DeepEqual(opened, bare(tree)) {
			t.Fatalf("after %d entries the stored tree differs", k)
		}
		if err := v.ed.ContinueFeed(opened, v.entries[opened.Resume():]); err != nil {
			t.Fatalf("after %d entries: %v", k, err)
		}
		if !reflect.DeepEqual(bare(opened), bare(must(v.verify(v.entries)))) {
			t.Fatalf("after %d entries the continued tree differs from the whole feed's", k)
		}
		f.forward(t, v.entries, opened.Epochs())
		if _, err := f.check(t, v.ed, opened, nil); err != nil {
			t.Fatal(err)
		}
		// What it shows is worked on like any other: listed, signed on and sealed again.
		it, _ := opened.Item(file)
		if name, err := v.ed.OpenName(it); err != nil || name != "q3 final.docx" {
			t.Fatalf("name %q, %v", name, err)
		}
		if _, err := v.ed.SignTreeChange(opened, TreeChange{Action: Trash, Kind: FileItem, Item: file}); err != nil {
			t.Fatal(err)
		}
		again, err := v.ed.OpenFeed(v.records[0].Vault, thisDevice, must(v.ed.SealFeed(v.records[0].Vault, thisDevice, opened)))
		if err != nil || !reflect.DeepEqual(again, bare(opened)) {
			t.Fatalf("sealed again: %v", err)
		}
	}
}

// Put back together with this device's floors, an older stored feed only means more to read: the
// witness's checkpoint of today refuses it until everything after it is read.
func TestStoredFeedPutBack(t *testing.T) {
	t.Parallel()
	v, f, _ := storedVault(t)
	const old = 5
	tree := must(v.verify(v.entries[:old]))
	tree.confirmed = true
	sealed := must(v.ed.SealFeed(v.records[0].Vault, thisDevice, tree))
	pin := must(v.ed.FeedHead(tree))
	if _, _, err := f.open(t, v.ed, v.entries, nil); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		served []vault.FeedEntry
		ok     bool
	}{
		"nothing after it": {v.entries[:old], false},
		"a part after it":  {v.entries[:old+2], false},
		"everything":       {v.entries, true},
	} {
		v.ed.feedFloor = nil // a new session
		opened := must(v.ed.OpenFeed(v.records[0].Vault, thisDevice, sealed))
		if err := v.ed.ContinueFeed(opened, c.served[opened.Resume():]); err != nil {
			t.Fatal(err)
		}
		if _, err := f.check(t, v.ed, opened, &pin); (err == nil) != c.ok || opened.Confirmed() != c.ok {
			t.Errorf("%s: %v, confirmed %v", name, err, opened.Confirmed())
		}
	}
}

func TestStoredFeedRefused(t *testing.T) {
	t.Parallel()
	v, _, _ := storedVault(t)
	id := v.records[0].Vault
	tree := must(v.verify(v.entries))
	tree.confirmed = true
	sealed := must(v.ed.SealFeed(v.records[0].Vault, thisDevice, tree))
	refused := func(name string, b *Session, vaultID, device string, data []byte) {
		t.Helper()
		if got, err := b.OpenFeed(vaultID, device, data); got != nil || !errors.Is(err, ErrStoredFeed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	refused("another account", v.mgr, id, thisDevice, sealed)
	refused("another device", v.ed, id, uuid.NewString(), sealed)
	refused("no device", v.ed, id, "", sealed)
	refused("another vault", v.ed, uuid.NewString(), thisDevice, sealed)
	refused("nothing", v.ed, id, thisDevice, nil)
	refused("too large", v.ed, id, thisDevice, make([]byte, MaxStoredFeed+1))
	for _, n := range []int{1, 12, len(sealed) / 2, len(sealed) - 1} {
		refused("a write cut short", v.ed, id, thisDevice, sealed[:n])
	}
	for _, i := range []int{0, 20, len(sealed) - 1} {
		changed := bytes.Clone(sealed)
		changed[i] ^= 1
		refused("a changed byte", v.ed, id, thisDevice, changed)
	}

	// Sealed with the right key but not what its entries give: a mistake of this client's own.
	seal := func(change func(*storedFeed)) []byte {
		in := storedFeed{Members: tree.members, Feed: tree.feed, Epoch: tree.epoch, Tree: tree.head, Entries: slices.Clone(tree.log)}
		change(&in)
		return must(v.ed.localCipher()).Seal(nil, nil, must(json.Marshal(in)), v.ed.storedAuth(id, thisDevice))
	}
	if _, err := v.ed.OpenFeed(id, thisDevice, seal(func(*storedFeed) {})); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*storedFeed){
		"no entries":             func(in *storedFeed) { in.Entries = nil },
		"the last entry missing": func(in *storedFeed) { in.Entries = in.Entries[:len(in.Entries)-1] },
		"an entry missing":       func(in *storedFeed) { in.Entries = slices.Delete(in.Entries, 4, 5) },
		"another entry's record": func(in *storedFeed) { in.Entries[2].Record = in.Entries[1].Record },
		"another last position":  func(in *storedFeed) { in.Feed.Sequence++ },
		"no entries at all": func(in *storedFeed) {
			*in = storedFeed{Members: in.Members, Feed: vault.FeedGenesis(in.Members.Log, 0)}
		},
		"no tree head":                   func(in *storedFeed) { in.Tree.Hash = "" },
		"no record":                      func(in *storedFeed) { in.Entries[len(in.Entries)-1].Record = "" },
		"a restart's record not its own": func(in *storedFeed) { in.Entries[3].Record = in.Entries[2].Record },
		"another epoch":                  func(in *storedFeed) { in.Epoch++ },
		"another tree position":          func(in *storedFeed) { in.Tree.Sequence++ },
		"other members":                  func(in *storedFeed) { in.Members.Hash = strings.Repeat("0", 64) },
		"a restart not signed so": func(in *storedFeed) {
			r := *in.Entries[3].Restart
			r.Signature = bytes.Clone(r.Signature)
			r.Signature[0] ^= 1
			in.Entries[3].Restart = &r
		},
	} {
		refused(name, v.ed, id, thisDevice, seal(change))
	}

	if _, err := v.ed.SealFeed(uuid.NewString(), thisDevice, tree); !errors.Is(err, ErrStoredFeed) {
		t.Errorf("sealed as another vault's: %v", err)
	}

	if auth := v.ed.storedAuth(id, thisDevice); !bytes.HasSuffix(auth, []byte("\x00"+strconv.Itoa(StoredRules))) {
		t.Errorf("the rules' version is not bound: %q", auth)
	}
	for _, secret := range [][]byte{[]byte("q3.docx"), []byte(v.ed.member.String()), []byte("Reports")} {
		if bytes.Contains(must(json.Marshal(tree.log)), secret) {
			t.Errorf("a stored entry holds %q in the clear", secret[:4])
		}
	}

	// The members changed since: nothing is continued, and nothing of the old members is sealed.
	v.commit(must(v.mgr.ChangeMembership(MembershipChange{Action: "remove", Target: MemberPin{User: "usr_ed", Fingerprint: v.keys["usr_ed"].Fingerprint()}})))
	refused("other members now", v.ed, id, thisDevice, sealed)
	if _, err := v.ed.SealFeed(v.records[0].Vault, thisDevice, tree); !errors.Is(err, ErrStoredFeed) {
		t.Errorf("sealed with the members before: %v", err)
	}
}

func TestStoredFeedTooLarge(t *testing.T) {
	v, _, _ := storedVault(t)
	id := v.records[0].Vault
	tree := must(v.verify(v.entries))
	tree.confirmed = true
	size := len(must(v.ed.SealFeed(id, thisDevice, tree)))
	defer func() { maxStoredFeed = MaxStoredFeed }()
	maxStoredFeed = size
	if _, err := v.ed.OpenFeed(id, thisDevice, must(v.ed.SealFeed(id, thisDevice, tree))); err != nil {
		t.Fatal(err)
	}
	maxStoredFeed = size - 1
	if _, err := v.ed.SealFeed(id, thisDevice, tree); !errors.Is(err, ErrStoredFeedSize) {
		t.Fatalf("a feed over the limit: %v", err)
	}
}

// rulesSources are the files of this package whose code decides what VerifyFeed accepts and what a
// stored feed holds. rulesDocuments is the package of the feed's documents and digests, of which only
// the witness service (witness*.go) is left out. rulesPackages, with everything they are built from,
// are what those use: they check a signature, compute a hash or read a document.
var (
	rulesSources   = []string{"tree.go", "stored.go"}
	rulesDocuments = "github.com/Busnes-app/kydrive-server/internal/vault"
	rulesPackages  = []string{"github.com/Busnes-app/ky-primitives/hybridsig", "github.com/google/uuid", "crypto/sha256", "encoding/hex", "encoding/json"}
)

// ruled reports whether a package that rulesPackages are built from counts: other modules, and of
// Go itself what computes or decodes. The rest of Go (runtime, files, network, time) decides
// nothing about an entry.
func ruled(path string, standard bool) bool {
	if !standard {
		return true
	}
	for _, p := range []string{"crypto", "encoding", "hash", "math/big", "math/bits"} {
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// A stored feed is not verified again, so one stored under older rules must not be opened. When
// this fails, also after an update of Go or a module, raise StoredRules and put the new digest
// beside it: every device then reads its workspaces whole once. It covers the files the web app's
// module is built from, assembly included; comments and layout do not count, compiler directives do. The
// digest is that of the Go release in go.mod, which builds the module: another one here says nothing.
func TestStoredRulesVersion(t *testing.T) {
	const want = "2 41df9e2bcc354a31348b23d0b5578d3b61d93262906501b5e8e31ec21552e1e4"
	list := func(args ...string) *json.Decoder {
		cmd := exec.Command("go", append([]string{"list", "-json=ImportPath,Standard,Dir,GoFiles,SFiles,CgoFiles"}, args...)...)
		cmd.Env = append(os.Environ(), "GOOS=js", "GOARCH=wasm", "CGO_ENABLED=0", "GOFLAGS=")
		return json.NewDecoder(bytes.NewReader(must(cmd.Output())))
	}
	type source struct{ name, path string } // name is the same on every machine
	var sources []source
	for _, f := range rulesSources {
		sources = append(sources, source{f, f})
	}
	packages := map[string]bool{}
	type listed struct {
		ImportPath, Dir           string
		Standard                  bool
		GoFiles, SFiles, CgoFiles []string
	}
	var documents listed
	if err := list(rulesDocuments).Decode(&documents); err != nil || len(documents.GoFiles) == 0 {
		t.Fatal("no documents", err)
	}
	for _, f := range documents.GoFiles {
		if !strings.HasPrefix(f, "witness") {
			sources = append(sources, source{rulesDocuments + "/" + f, filepath.Join(documents.Dir, f)})
		}
	}
	for d := list(append([]string{"-deps"}, rulesPackages...)...); d.More(); {
		var p listed
		if err := d.Decode(&p); err != nil {
			t.Fatal(err)
		}
		if len(p.CgoFiles) > 0 {
			t.Fatalf("%s is built with cgo", p.ImportPath)
		}
		if ruled(p.ImportPath, p.Standard) {
			packages[p.ImportPath] = true
			for _, f := range append(p.GoFiles, p.SFiles...) {
				sources = append(sources, source{p.ImportPath + "/" + f, filepath.Join(p.Dir, f)})
			}
		}
	}
	for _, p := range append(slices.Clone(rulesPackages), "crypto/internal/fips140/ed25519", "crypto/internal/fips140/edwards25519/field", "crypto/internal/fips140/mldsa",
		"crypto/internal/fips140/sha3", "crypto/internal/fips140/sha256", "crypto/internal/fips140/sha512", "crypto/internal/constanttime", "encoding/json") {
		if !packages[p] {
			t.Errorf("%s is not covered", p)
		}
	}
	slices.SortFunc(sources, func(a, b source) int { return strings.Compare(a.name, b.name) })
	h := sha256.New()
	for _, f := range sources {
		fmt.Fprintf(h, "file %q\n", f.name)
		data := must(os.ReadFile(f.path))
		if filepath.Ext(f.path) != ".go" {
			fmt.Fprintf(h, "%q\n", data)
			continue
		}
		var s scanner.Scanner
		s.Init(token.NewFileSet().AddFile(f.path, -1, len(data)), data, nil, scanner.ScanComments)
		for {
			_, tok, text := s.Scan()
			if tok == token.EOF {
				break
			}
			if tok == token.COMMENT && !strings.HasPrefix(text, "//go:") {
				continue
			}
			if tok == token.SEMICOLON {
				text = ""
			}
			fmt.Fprintf(h, "%s %q\n", tok, text)
		}
	}
	if got := strconv.Itoa(StoredRules) + " " + hex.EncodeToString(h.Sum(nil)); got != want {
		t.Fatalf("the rules for stored feeds are %s, want %s: raise StoredRules with every change to them (read with %s)", got, want, runtime.Version())
	}
}
