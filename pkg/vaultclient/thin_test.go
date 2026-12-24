package vaultclient

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

func at(day, hour, minute int) int64 {
	return time.Date(2026, 11, day, hour, minute, 0, 0, time.UTC).UnixMilli()
}

func TestThinPlanKeepsLastHourAndOnePerDay(t *testing.T) {
	t.Parallel()
	now := time.UnixMilli(at(29, 12, 0))
	versions := []vault.Revision{
		{Number: 1, Auto: true, TimeMS: at(27, 8, 0)},
		{Number: 2, Auto: true, TimeMS: at(27, 20, 0)}, // newest of the 27th
		{Number: 3, TimeMS: 0},                         // a manual save
		{Number: 4, Auto: true, TimeMS: at(28, 2, 0)},
		{Number: 5, Auto: true, TimeMS: at(28, 23, 59)}, // newest of the 28th
		{Number: 6, Auto: true, TimeMS: at(29, 9, 0)},
		{Number: 7, Auto: true, TimeMS: at(29, 10, 59)}, // newest of today's older than an hour
		{Number: 8, Auto: true, TimeMS: at(29, 11, 1)},  // the last hour
		{Number: 9, Auto: true, TimeMS: at(29, 11, 59)},
	}
	if plan := ThinPlan(versions, now, DefaultThinning); !slices.Equal(plan, []int64{1, 4, 6}) {
		t.Fatalf("plan %v, want [1 4 6]", plan)
	}
	// Option (b) is only another window: with a day of recent history, only the 27th thins.
	if plan := ThinPlan(versions, now, Thinning{Recent: 36 * time.Hour}); !slices.Equal(plan, []int64{1}) {
		t.Fatalf("plan with a day's window %v, want [1]", plan)
	}
}

func TestThinPlanNeverManualOrCurrent(t *testing.T) {
	t.Parallel()
	now := time.UnixMilli(at(29, 12, 0))
	var manual []vault.Revision
	for n := range int64(5) {
		manual = append(manual, vault.Revision{Number: n + 1, TimeMS: at(27, int(n), 0)}) // manual with a time
	}
	manual = append(manual, vault.Revision{Number: 6, Auto: true, TimeMS: at(27, 23, 0)})
	if plan := ThinPlan(manual, now, DefaultThinning); len(plan) != 0 {
		t.Fatalf("manual saves thinned: %v", plan)
	}
	// The newest automatic revision of the day is the current one; it stays, and so does one more.
	current := []vault.Revision{
		{Number: 1, Auto: true, TimeMS: at(27, 1, 0)},
		{Number: 2, Auto: true, TimeMS: at(27, 2, 0)},
		{Number: 3, Auto: true, TimeMS: at(27, 3, 0)},
	}
	if plan := ThinPlan(current, now, DefaultThinning); !slices.Equal(plan, []int64{1}) {
		t.Fatalf("plan %v, want [1]: the current revision is never thinned", plan)
	}
}

// oldRevision is vault.Revision as signed before the auto and time fields.
type oldRevision struct {
	vault.Document
	Number    int64  `json:"number"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Binding   string `json:"binding,omitempty"`
	Signature []byte `json:"signature"`
}

func TestOldManifestReadsAsManual(t *testing.T) {
	t.Parallel()
	key, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	old := oldRevision{Document: vault.Document{Org: uuid.NewString(), Vault: uuid.NewString(), File: uuid.NewString(), Generation: 1,
		Head: vault.Head{Log: strings.Repeat("a", 64), Sequence: 1, Hash: strings.Repeat("b", 64)}, Signer: "usr_old"},
		Number: 1, Digest: strings.Repeat("c", 64), Size: 10}
	unsigned, _ := json.Marshal(old)
	if old.Signature, err = key.Sign("kydrive-vault-file-revision-v1", unsigned); err != nil {
		t.Fatal(err)
	}
	stored, _ := json.Marshal(old)
	var r vault.Revision
	dec := json.NewDecoder(strings.NewReader(string(stored)))
	dec.DisallowUnknownFields() // as the server reads a manifest (vault.Decode)
	if err := dec.Decode(&r); err != nil {
		t.Fatal(err)
	}
	if err := r.Verify(key.Public()); err != nil {
		t.Fatalf("an old manifest no longer verifies: %v", err)
	}
	if r.Auto {
		t.Fatal("an old manifest reads as automatic")
	}
	if plan := ThinPlan([]vault.Revision{r, {Number: 2}}, time.Now().Add(1000*time.Hour), DefaultThinning); len(plan) != 0 {
		t.Fatalf("an old manifest was thinned: %v", plan)
	}
}

func TestAlteredAutoFlagRefused(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	file := uuid.NewString()
	auto, err := v.mgr.SealRevision(RevisionInput{File: file, Number: 1, Body: []byte("one"), Auto: true})
	if err != nil {
		t.Fatal(err)
	}
	manual, err := v.mgr.SealRevision(RevisionInput{File: file, Number: 1, Body: []byte("one")})
	if err != nil {
		t.Fatal(err)
	}
	auto.Manifest, manual.Manifest = must(v.mgr.SignRevision(v.tree, auto.Manifest)), must(v.mgr.SignRevision(v.tree, manual.Manifest))
	if !auto.Manifest.Auto || auto.Manifest.TimeMS == 0 || manual.Manifest.Auto || manual.Manifest.TimeMS != 0 {
		t.Fatalf("sealed auto %+v, manual %+v", auto.Manifest, manual.Manifest)
	}
	stripped, forged, redated := auto.Manifest, manual.Manifest, auto.Manifest
	stripped.Auto = false
	forged.Auto, forged.TimeMS = true, auto.Manifest.TimeMS
	redated.TimeMS -= 2 * dayMS
	for name, r := range map[string]vault.Revision{"stripped": stripped, "forged": forged, "redated": redated} {
		if r.Verify(v.mgr.signing.Public()) == nil {
			t.Fatalf("%s: an altered manifest verified", name)
		}
		if _, err := v.verify([]vault.FeedEntry{{Seq: 1, Revision: &r}}); err == nil {
			t.Fatalf("%s: the feed accepted an altered manifest", name)
		}
	}
	if _, err := v.verify([]vault.FeedEntry{{Seq: 1, Revision: &auto.Manifest}}); err != nil {
		t.Fatal(err)
	}
}

func TestThinPurgesByManager(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	file := uuid.NewString()
	v.change(v.mgr, v.tree, TreeChange{Action: Create, Kind: FileItem, Item: file, Name: "notes.docx"})
	for n := range int64(4) {
		sealed, err := v.mgr.SealRevision(RevisionInput{File: file, Number: n + 1, Body: []byte("draft"), Auto: n != 1})
		if err != nil {
			t.Fatal(err)
		}
		signed := must(v.mgr.SignRevision(v.tree, sealed.Manifest))
		v.push(vault.FeedEntry{Revision: &signed})
		if err := v.mgr.VerifyFeed(v.tree, v.entries[len(v.entries)-1:]); err != nil {
			t.Fatal(err)
		}
	}
	for name, plan := range map[string][]int64{"manual": {2}, "current": {4}, "twice": {1, 1}, "unknown": {9}} {
		if _, err := v.mgr.ThinPurges(v.tree, file, plan); err == nil {
			t.Fatalf("%s: a purge was signed", name)
		}
	}
	edTree, err := v.verify(v.entries)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.ed.ThinPurges(edTree, file, []int64{1}); err == nil {
		t.Fatal("an editor signed a thinning purge")
	}
	ops, err := v.mgr.ThinPurges(v.tree, file, []int64{1, 3})
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range ops {
		v.push(vault.FeedEntry{Op: &op})
	}
	edTree, err = v.verify(v.entries)
	if err != nil {
		t.Fatal(err)
	}
	var left []int64
	for _, r := range edTree.Versions(file) {
		left = append(left, r.Number)
	}
	if !slices.Equal(left, []int64{2, 4}) {
		t.Fatalf("versions after thinning %v, want [2 4]", left)
	}
}

func TestExportNeeded(t *testing.T) {
	t.Parallel()
	digest, needed := ExportNeeded("", []byte("v1"))
	if !needed {
		t.Fatal("a first export was skipped")
	}
	if _, needed := ExportNeeded(digest, []byte("v1")); needed {
		t.Fatal("an unchanged document was exported")
	}
	if _, needed := ExportNeeded(digest, []byte("v2")); !needed {
		t.Fatal("a changed document was skipped")
	}
}
