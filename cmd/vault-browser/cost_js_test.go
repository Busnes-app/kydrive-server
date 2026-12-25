package main

import (
	"fmt"
	"os"
	"runtime"
	"syscall/js"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
)

// The launch budget for one open against the largest record the caps allow (256 vaults, 5632
// evidence items, this device's cancelled list full), through the page's entry point
// (kyDriveVaultAsync rollbackOpen) in Chromium: each open, the one that appends included, within
// costBudget, and the whole WebAssembly instance, fixture generation included, within
// memoryBudget. web/browser/vault-conformance.spec.mjs runs it in Chromium and checks the
// instance's linear memory against the same budget from the page.
const (
	costBudget   = 500 * time.Millisecond
	memoryBudget = 200 << 20
)

// timed runs f n times and returns the fastest run, so a GC pause in one run is not the cost.
func timed(n int, f func() error) (time.Duration, error) {
	best := time.Duration(1<<63 - 1)
	for range n {
		start := time.Now()
		if err := f(); err != nil {
			return 0, err
		}
		best = min(best, time.Since(start))
	}
	return best, nil
}

func TestWebSeenCost(t *testing.T) {
	ls := js.Global().Get("localStorage")
	if ls.IsUndefined() || ls.IsNull() {
		if os.Getenv("KYDRIVE_REQUIRE_BROWSER_STORAGE") != "" {
			t.Fatal("no localStorage")
		}
		t.Skip("needs browser storage")
	}
	sc, err := vaulttest.LargestRecord(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	current = nil
	ls.Call("clear")
	defer ls.Call("clear")
	d := newWebDevice(t, sc.Config)
	if err := d.Seed(sc.Stored); err != nil {
		t.Fatal(err)
	}
	runtime.GC()

	// Each step is one open through the page's entry point, timed alone (the copy of this
	// device's storage in and out of localStorage is the test harness's, not the page's).
	for i, step := range sc.Steps {
		tr, err := vaulttest.NewServedTransport(step.Served)
		if err != nil {
			t.Fatal(err)
		}
		var res vaulttest.Result
		var elapsed time.Duration
		if err := d.use(func() (err error) {
			start := time.Now()
			res, err = d.async("rollbackOpen", tr, nil)
			elapsed = time.Since(start)
			return err
		}); err != nil {
			t.Fatalf("step %d: %v", i+1, err)
		}
		if res.Code != step.Want.Code || res.Shown == nil || *res.Shown != *step.Want.Shown || tr.Appended != step.Want.Appends {
			t.Fatalf("step %d: %s shows %+v after %d appends, want %s %+v %d", i+1, res.Code, res.Shown, tr.Appended, step.Want.Code, step.Want.Shown, step.Want.Appends)
		}
		t.Logf("open %d (%d record entries appended): %v (budget %v)", i+1, tr.Appended, elapsed.Round(time.Millisecond), costBudget)
		if elapsed > costBudget {
			t.Errorf("open %d took %v, over the launch budget %v", i+1, elapsed, costBudget)
		}
	}

	// The parts of an open, each timed alone: decoding the two largest entries from the pin,
	// looking up every slot and the vault's evidence, and checking the feed against them.
	served := sc.Steps[0].Served
	tr, err := vaulttest.NewServedTransport(served)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := tr.SeenHeads(sc.Stored.SeenPin, 0)
	if err != nil {
		t.Fatal(err)
	}
	logs := answer.Logs
	id, err := sc.Config.Identity.Identity()
	if err != nil {
		t.Fatal(err)
	}
	var rec vaultclient.SeenRecord
	decode, err := timed(3, func() (err error) {
		rec, err = vaultclient.VerifySeen(vaultclient.SeenRead{Org: sc.Config.Org, User: sc.Config.User, Identities: []*vaultclient.Identity{id},
			Pin: sc.Stored.SeenPin, Logs: logs, Launch: true}, time.Now())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	vaultID := sc.Config.Invite.Vault
	var evidence []vaultclient.SeenEvidence
	lookup, _ := timed(3, func() error {
		for _, s := range rec.Entry.Slots {
			if _, ok := rec.Slot(s.Vault); !ok {
				t.Fatal("a slot the record holds is not found")
			}
		}
		evidence = rec.Evidence(vaultID)
		if !rec.HoldsEvidence(evidence) {
			t.Fatal("the record does not hold its own evidence")
		}
		return nil
	})
	if len(rec.Entry.Slots) != vaultclient.MaxSeenVaults || len(rec.Entry.Evidence) != vaultclient.MaxSeenEvidence || len(evidence) != vaultclient.MaxSeenVaultEvidence {
		t.Fatalf("the record holds %d slots and %d items, %d for the vault", len(rec.Entry.Slots), len(rec.Entry.Evidence), len(evidence))
	}
	cancelled, err := vaultclient.DecodeCancelled(vaultID, []byte(*sc.Stored.Cancelled), sc.Stored.CancelledRecorded)
	if err != nil {
		t.Fatal(err)
	}
	slot, _ := rec.Slot(vaultID)
	check, err := timed(3, func() error {
		s, err := vaultclient.NewSession(sc.Config.User, sc.Config.Org, id)
		if err != nil {
			return err
		}
		if _, err := s.OpenHistory(vaultclient.HistoryInput{Kind: sc.Config.Kind, Invite: sc.Config.Invite, Records: served.Membership, Keys: sc.Config.Keys,
			Checkpoint: served.MembershipCheckpoint, WitnessKey: sc.Config.WitnessKey, Pin: sc.Stored.MembershipPin, Pins: nil}); err != nil {
			return err
		}
		tree := vaultclient.NewTree(vaultID)
		if err := s.VerifyFeed(tree, served.Feed); err != nil {
			return err
		}
		feedLogs, err := s.FeedLogs(tree)
		if err != nil {
			return err
		}
		in := vaultclient.FeedCheck{Pin: sc.Stored.FeedPin, Record: &slot, Cancelled: &cancelled, Evidence: evidence}
		for _, log := range feedLogs[:len(feedLogs)-1] {
			cp, _, _ := tr.Checkpoint(log)
			in.Checkpoints = append(in.Checkpoints, cp)
		}
		_, known, _ := tr.Checkpoint(feedLogs[len(feedLogs)-1])
		in.NextUnknown = !known
		_, err = s.CheckFeed(tree, in)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("decode two largest entries %v, look up %d slots and %d items %v, verify and check the feed against %d cancelled writes and %d items %v",
		decode.Round(time.Millisecond), len(rec.Entry.Slots), len(evidence), lookup.Round(time.Microsecond), len(cancelled.Writes), len(evidence), check.Round(time.Millisecond))

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	t.Logf("memory: %d MiB obtained by the Go runtime (the instance's linear memory), %d MiB heap in use, %d MiB allocated in all (budget %d MiB)",
		ms.Sys>>20, ms.HeapInuse>>20, ms.TotalAlloc>>20, memoryBudget>>20)
	if ms.Sys > memoryBudget {
		t.Errorf("the instance obtained %d bytes, over the launch budget %d", ms.Sys, memoryBudget)
	}
}

// TestWebSeenCatchUp measures, without a budget, what a device pinned far behind the head pays:
// it verifies every entry from its pin, so one KyIdentity page (64 entries) at the largest
// buckets is timed here, in Chromium, and a full log (512 entries, eight pages) is reported as
// eight times that (docs/VAULT-INTEGRATION.md, "Record caps").
func TestWebSeenCatchUp(t *testing.T) {
	if ls := js.Global().Get("localStorage"); ls.IsUndefined() || ls.IsNull() {
		t.Skip("measured in Chromium (web/browser/vault-conformance.spec.mjs)")
	}
	id, err := vaultclient.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	org, user, device := "0b8e7a44-5d55-4f3c-9a47-0c2f1f0a3a01", "usr_a", "6f1c2a8e-91b2-4d1e-8f47-3c5b9e0d7a12"
	slots := make([]vaultclient.SeenSlot, vaultclient.MaxSeenVaults)
	items := make([]vaultclient.SeenEvidence, vaultclient.MaxSeenEvidence)
	for i := range slots {
		m := vault.Head{Log: vault.Digest([]byte{byte(i), 1}), Sequence: 1, Hash: vault.Digest([]byte{byte(i), 2})}
		slots[i] = vaultclient.SeenSlot{Vault: uuidFor(i), Membership: m, Feed: vault.Head{Log: vault.FeedLog(m.Log, 0), Sequence: 2, Hash: vault.Digest([]byte{byte(i), 3})}}
	}
	for i := range items {
		items[i] = vaultclient.SeenEvidence{Vault: slots[i/vaultclient.MaxSeenVaultEvidence].Vault, Kind: vaultclient.EvidenceRecord, Digest: vault.Digest([]byte(time.Duration(i).String()))}
	}
	first, err := vaultclient.StartSeen(id, org, user, device, 0, slots, items, 0, false)
	if err != nil {
		t.Fatal(err)
	}
	read := func(pin *vaultclient.SeenPin, links []vaultclient.SeenLink) (vaultclient.SeenRecord, error) {
		return vaultclient.VerifySeen(vaultclient.SeenRead{Org: org, User: user, Identities: []*vaultclient.Identity{id}, Pin: pin,
			Logs: []vaultclient.SeenLogLinks{{Index: 0, Links: links}}, Launch: true}, time.Now())
	}
	links := []vaultclient.SeenLink{first.Link}
	rec, err := read(nil, links)
	if err != nil {
		t.Fatal(err)
	}
	pin := rec.Pin()
	for len(links) < vaultclient.SeenPageEntries {
		writes, err := rec.Append(id, device, rec.Entry.Slots, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		at := rec.Pin()
		links = append(links, writes[0].Link)
		if rec, err = read(&at, links[len(links)-2:]); err != nil {
			t.Fatal(err)
		}
	}
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	page, err := timed(1, func() error { _, err := read(&pin, links); return err })
	if err != nil {
		t.Fatal(err)
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	sealed := 0
	for _, l := range links {
		sealed += len(l.Sealed)
	}
	t.Logf("catch-up: one page of %d largest entries (%d MiB sealed) verified in %v, %d MiB allocated; a full log behind is %d pages, about %v and %d MiB sealed",
		len(links), sealed>>20, page.Round(time.Millisecond), (after.TotalAlloc-before.TotalAlloc)>>20,
		vaultclient.SeenLogEntries/vaultclient.SeenPageEntries, (page * time.Duration(vaultclient.SeenLogEntries/vaultclient.SeenPageEntries)).Round(10*time.Millisecond),
		(sealed*vaultclient.SeenLogEntries/vaultclient.SeenPageEntries)>>20)
}

func uuidFor(i int) string {
	return fmt.Sprintf("%08x-0000-4000-8000-%012x", i, i)
}
