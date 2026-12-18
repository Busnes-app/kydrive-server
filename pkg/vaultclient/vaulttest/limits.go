package vaulttest

import (
	"slices"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

// limits covers the record's caps at the owner's option C (18 Dec): 256 vaults, 4096 evidence
// items per vault and 5632 per account, and KyIdentity's 409 seen_heads_full, which a device must
// handle whatever the caps are (a stale device pinned in an older log keeps it retained).
func (g *generator) limits() error {
	if err := g.vaultCap(); err != nil {
		return err
	}
	if err := g.accountCap(); err != nil {
		return err
	}
	if err := g.heldReads(); err != nil {
		return err
	}
	largest, err := g.largestRecord()
	if err != nil {
		return err
	}
	g.out = append(g.out, largest) // the launch configuration already
	return g.recordFull()
}

// heldReads: a vault held past the cancelled-list cap is read-only, not unchecked. The first
// open records the vault's hold; every open still verifies the feed against the device's floor
// and a fresh read of the record: a rolled-back feed and a feed past the hold are refused, and
// the honest feed is shown read-only at the held head with the intent kept. The web adapter reads
// every listed file after each open that shows a head (cmd/vault-browser readPath).
func (g *generator) heldReads() error {
	b := g.b
	id := g.intent.ID
	writes := make([]vaultclient.CancelledWrite, vaultclient.MaxCancelled)
	for i := range writes {
		writes[i] = vaultclient.CancelledWrite{Head: vault.Head{Log: digest("log"), Sequence: 7, Hash: digest("head")}, Records: []string{digest("record")}}
	}
	c := vaultclient.Cancelled{Vault: g.vaultID(), Writes: writes}
	full := State{MembershipPin: &g.membership, FeedPin: &b, Cancelled: text(c.Encode()), CancelledRecorded: c.Recorded(),
		Intents: map[string]string{id: string(g.intent.Encode())}}
	keep := map[string]string{id: IntentKeep}
	answer := func(s Served) Served {
		s.Cancel = map[string]string{id: vaultclient.CancelCancelled}
		return s
	}
	heldAtB := g.shows(full, b).with(func(w *Want) { w.Code, w.Held, w.Intents = TooManyCancelled, true, keep })
	g.add(Scenario{Name: "cancelled/held-vault-reads-check-the-feed-and-record", Spec: "§4.4 a vault held past the cap is read-only: the record holds it, and every open still checks the feed against the floor and a fresh record, and shows the held head read-only; another device refuses the cancelled write",
		Stored: full, Second: g.peer(State{MembershipPin: &g.membership, FeedPin: &b}), Steps: []Step{
			{Action: ActionOpen, Served: answer(withSeen(g.honest(g.full[:4]), g.recB.served())), Want: heldAtB.with(func(w *Want) { w.Appends = 1 })},
			// A rolled-back feed: refused from this device's floor.
			{Action: ActionOpen, Served: answer(g.carried(g.full[:3])), Want: refusal(RolledBack, &b)},
			// Another member's write moved the feed past the hold: refused from the record.
			{Action: ActionOpen, Served: answer(g.carried(g.legit)), Want: refusal(PastHold, &b)},
			{Action: ActionOpen, Served: answer(g.carried(g.full[:4])), Want: heldAtB},
			// The other device has neither the intent nor the evidence: the hold refuses the write.
			{Action: ActionOpen, Device: 1, Served: g.carried(g.full), Want: refusal(PastHold, &b)},
		}})
	return nil
}

// otherSlots are n slots of other vaults of the account.
func (g *generator) otherSlots(n int) []vaultclient.SeenSlot {
	out := make([]vaultclient.SeenSlot, n)
	for i := range out {
		m := vault.Head{Log: digest("membership"), Sequence: 1, Hash: digest("membership head")}
		out[i] = vaultclient.SeenSlot{Vault: uuid.NewString(), Membership: m,
			Feed: vault.Head{Log: vault.FeedLog(m.Log, 0), Sequence: 3, Hash: digest("feed head")}}
	}
	return out
}

// evidenceFor are n distinct items of a vault's cancellation evidence (digest adds a random
// suffix to its label; TestCapRecordsReachTheirMaxima checks none collapse).
func evidenceFor(vaultID string, n int) []vaultclient.SeenEvidence {
	out := make([]vaultclient.SeenEvidence, n)
	for i := range out {
		out[i] = vaultclient.SeenEvidence{Vault: vaultID, Kind: vaultclient.EvidenceRecord, Digest: digest("cancelled")}
	}
	return out
}

// vaultCap: an account's record holds at most MaxSeenVaults vaults. A vault the full record has
// no slot for never opens, and nothing is stored; the vaults it holds keep opening.
func (g *generator) vaultCap() error {
	b := g.b
	full, err := g.newRecord(g.otherSlots(vaultclient.MaxSeenVaults), false)
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "vaults/a-257th-vault-never-opens", Spec: "§4.2 at most 256 vaults per account (MaxSeenVaults): the record cannot take a 257th, so it is not shown and nothing is stored",
		Steps: g.open(withSeen(g.honest(g.full[:4]), full.served()), refusal(TooManyVaults, nil))})
	room, err := g.newRecord(g.otherSlots(vaultclient.MaxSeenVaults-1), false)
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "vaults/the-256th-vault-opens", Spec: "§4.2 the 256th vault is recorded and opens",
		Steps: g.open(withSeen(g.honest(g.full[:4]), room.served()), g.shows(State{}, b).with(func(w *Want) { w.Reduced, w.Appends = true, 1 }))})
	atCap, err := g.newRecord(append(g.otherSlots(vaultclient.MaxSeenVaults-1), g.slot(g.h3, 0, "")), false)
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "vaults/a-recorded-vault-at-the-cap-keeps-working", Spec: "§4.2 a vault the full record holds still records its newer heads",
		Stored: State{MembershipPin: &g.membership, FeedPin: &g.h3},
		Steps:  g.open(withSeen(g.honest(g.full[:4]), atCap.served()), g.shows(State{}, b).with(func(w *Want) { w.Appends = 1 }))})
	return nil
}

// accountCap: the account's 5632 items are for its lifetime, and a reseed frees none. The old
// vault, held at its own cap of 4096, and another vault fill the account; the manager moves the
// files to a new vault (this scenario's), which opens and records its head. Its first cancelled
// write is then past the account's cap: the head is shown read-only, the intent and the list stay,
// and writes are held, as documented (docs/VAULT-INTEGRATION.md, "Record caps").
func (g *generator) accountCap() error {
	b := g.b
	id := g.intent.ID
	old, other := uuid.NewString(), uuid.NewString()
	slots := g.otherSlots(2)
	slots[0].Vault, slots[1].Vault = old, other
	items := append(evidenceFor(old, vaultclient.MaxSeenVaultEvidence), evidenceFor(other, vaultclient.MaxSeenEvidence-vaultclient.MaxSeenVaultEvidence)...)
	filled, err := g.newRecordWith(slots, items, false)
	if err != nil {
		return err
	}
	held := State{MembershipPin: &g.membership, FeedPin: &b, Intents: map[string]string{id: string(g.intent.Encode())}}
	list := vaultclient.Cancelled{Vault: g.vaultID(), Writes: []vaultclient.CancelledWrite{{Head: g.p, Records: g.intent.Records}}}
	listed := held
	listed.Cancelled, listed.CancelledRecorded = text(list.Encode()), 1
	keep := map[string]string{id: IntentKeep}
	answered := g.carried(g.full[:4])
	answered.Cancel = map[string]string{id: vaultclient.CancelCancelled}
	g.add(Scenario{Name: "evidence/account-cap-survives-a-reseed", Spec: "§4.4 at most 5632 items per account for its lifetime (MaxSeenEvidence): after a reseed the new vault records its head, and its first cancellation is held past the account's cap",
		Stored: held, Steps: []Step{
			// The reseeded vault's first open: KyDrive has not answered the write yet.
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), filled.served()),
				Want: g.shows(held, b).with(func(w *Want) { w.Intents, w.Held, w.Appends = keep, true, 1 })},
			// KyDrive refuses the write: the account cannot take its evidence, so the record holds
			// the new vault instead.
			{Action: ActionOpen, Served: answered,
				Want: g.shows(listed, b).with(func(w *Want) { w.Code, w.Intents, w.Held, w.Appends = AccountTooManyCancelled, keep, true, 1 })},
		}})
	return nil
}

// fullQuota is KyIdentity's 512 MiB quota with an older log, pinned by a stale device, keeping
// enough retained that c's next entry of the same bucket does not fit: compaction cannot release
// that log while the pin stays. Its cancellation reserve is spent (both tiers zero).
func fullQuota(c *seenChain) *SeenQuota {
	retained, next := chainBytes(c)
	const quota = 512 << 20
	return &SeenQuota{Bytes: quota, Pinned: quota - retained - next/2}
}

// chainBytes are c's retained bytes as KyIdentity counts them, and its head entry's.
func chainBytes(c *seenChain) (retained, next int64) {
	for _, l := range c.logs {
		for _, link := range l.Links {
			retained += stored(link)
		}
	}
	last := c.logs[len(c.logs)-1].Links
	return retained, stored(last[len(last)-1])
}

// reserved is q at a KyIdentity with the cancellation reserve.
func reserved(q *SeenQuota) *SeenQuota {
	out := *q
	out.Reserve, out.HoldReserve = SeenReserveBytes, SeenHoldReserveBytes
	return &out
}

// pastEvidenceReserve is a full quota whose evidence tier is spent too: c's next entry of the
// same bucket passes the quota and the evidence reserve, and fits the hold tier.
func pastEvidenceReserve(c *seenChain) *SeenQuota {
	retained, next := chainBytes(c)
	q := reserved(&SeenQuota{Bytes: 512 << 20})
	q.Pinned = q.Bytes + q.Reserve - retained - next/2
	return q
}

// recordFull: KyIdentity refuses a cancellation's evidence append with 409 seen_heads_full, its
// quota held by a stale device's pin in an older log. Until the record holds the evidence or a
// hold, a device that never saw the cancellation would accept the cancelled write once space is
// freed, so the cancelling device spends KyIdentity's cancellation reserve: the evidence first,
// and past that reserve a hold of every vault. No device opens against a KyIdentity without the
// reserve. If the reserve was spent (on other content, by a holder of the record key), nothing is
// recorded: the cancelling device keeps the intent and the list, shows only what the record
// already holds, read-only, and holds writes; a fresh device shows nothing the record does not
// hold while it stays full. Reads still check the feed against a fresh record.
func (g *generator) recordFull() error {
	b := g.b
	id := g.intent.ID
	plain := State{MembershipPin: &g.membership, FeedPin: &b}
	held := plain
	held.Intents = map[string]string{id: string(g.intent.Encode())}
	list := vaultclient.Cancelled{Vault: g.vaultID(), Writes: []vaultclient.CancelledWrite{{Head: g.p, Records: g.intent.Records}}}
	afterCancel := plain
	afterCancel.Cancelled, afterCancel.CancelledRecorded = text(list.Encode()), 1
	listed := afterCancel
	listed.Intents = held.Intents
	outcome := func(o string) map[string]string { return map[string]string{id: o} }
	withQuota := func(seen *SeenServed, q *SeenQuota) *SeenServed { seen.Quota = q; return seen }
	cancel := func(entries []vault.FeedEntry, seen *SeenServed) Served {
		s := withSeen(g.honest(entries), seen)
		s.Cancel = map[string]string{id: vaultclient.CancelCancelled}
		return s
	}
	carried := func(entries []vault.FeedEntry, q *SeenQuota) Served {
		s := g.carried(entries)
		s.Seen.Quota = q
		return s
	}
	q := fullQuota(g.recB)
	cancelled := g.shows(afterCancel, b).with(func(w *Want) { w.Intents, w.Appends = outcome(IntentCancelled), 1 })

	// With the reserve: the evidence is recorded although the record is full, so B refuses the
	// cancelled write whether or not space has been freed since.
	g.add(Scenario{Name: "full/reserve-records-the-evidence-two-devices", Spec: "§4.4 KyIdentity answers 409 seen_heads_full to A's evidence append: A claims the cancellation reserve and records the evidence, every head unchanged, then deletes the intent; B refuses the cancelled write while the record is full and after space is freed",
		Stored: held, Second: g.peer(State{}), Steps: []Step{
			{Action: ActionOpen, Served: cancel(g.full[:4], withQuota(g.recB.served(), reserved(q))),
				Want: cancelled.with(func(w *Want) { w.Reserved = []string{ReserveEvidence} })},
			{Action: ActionOpen, Device: 1, Served: carried(g.full, reserved(q)), Want: refusal(CancelledSaved, &b)},
			// The stale device is unlinked: compaction releases the older log, and the cancelled
			// write reaches the feed before A opens again.
			{Action: ActionOpen, Device: 1, Served: carried(g.full, nil), Want: refusal(CancelledSaved, &b)},
			{Action: ActionOpen, Device: 1, Served: carried(g.full[:4], nil), Want: g.shows(State{}, b)},
		}})

	// Past the evidence reserve: one entry holds every vault of the account, so no later
	// cancellation needs space. The record holds this vault at H3, behind the head A verified (the
	// full record could not take B), and another vault: the hold moves this vault's slot to B and
	// leaves the other's heads as they are.
	other := g.otherSlots(1)[0]
	two, err := g.newRecord([]vaultclient.SeenSlot{g.slot(g.h3, 0, ""), other}, false)
	if err != nil {
		return err
	}
	everyHeld := g.shows(listed, b).with(func(w *Want) {
		w.Code, w.Intents, w.Held, w.Appends, w.Reserved = VaultHeld, outcome(IntentKeep), true, 1, []string{ReserveHold}
	})
	g.add(Scenario{Name: "full/past-the-evidence-reserve-every-vault-is-held", Spec: "§4.4 KyIdentity answers 409 seen_heads_full to A's evidence append and to its evidence reserve claim: A holds every vault of the account in one entry from the hold reserve, its own at the head it verified and the others at their recorded heads; B refuses the cancelled write after space is freed and shows the held head read-only; A publishes the evidence once there is room, and the vault stays held",
		Stored: held, Second: g.peer(State{}), Steps: []Step{
			{Action: ActionOpen, Served: cancel(g.full[:4], withQuota(two.served(), pastEvidenceReserve(two))), Want: everyHeld},
			{Action: ActionOpen, Device: 1, Served: carried(g.full, nil), Want: refusal(PastHold, &b)},
			{Action: ActionOpen, Device: 1, Served: carried(g.full[:4], nil), Want: g.shows(State{}, b).with(func(w *Want) { w.Code, w.Held = VaultHeld, true })},
			{Action: ActionOpen, Served: carried(g.full[:4], nil),
				Want: g.shows(afterCancel, b).with(func(w *Want) { w.Code, w.Intents, w.Held, w.Appends = VaultHeld, outcome(IntentCancelled), true, 1 })},
		}})

	// Without the reserve (a KyIdentity whose reads name no tiers, and which would refuse a claim)
	// no device opens: had A opened, its cancellation would stay on A alone, and B, opening after
	// space is freed and before A retries, would accept the cancelled write.
	noReserve := func(s Served) Served { s.Seen.NoReserve = true; return s }
	g.add(Scenario{Name: "full/without-the-reserve-no-device-opens", Spec: "§4.4 KyIdentity's reads name no cancellation reserve: A, holding a cancelled intent, refuses to open while the record is full, sending nothing; B, served the cancelled write, refuses while it is full and after space is freed, before A opens again",
		Stored: held, Second: g.peer(State{}), Steps: []Step{
			{Action: ActionOpen, Served: noReserve(cancel(g.full[:4], withQuota(g.recB.served(), q))), Want: refusal(ReserveMissing, &b)},
			{Action: ActionOpen, Device: 1, Served: noReserve(carried(g.full, q)), Want: refusal(ReserveMissing, &b)},
			// The stale device is unlinked: compaction releases the older log. A has not reopened.
			{Action: ActionOpen, Device: 1, Served: noReserve(carried(g.full, nil)), Want: refusal(ReserveMissing, &b)},
			{Action: ActionOpen, Served: noReserve(carried(g.full[:4], nil)), Want: refusal(ReserveMissing, &b)},
		}})

	// The reserve spent (a holder of the record key filled it): KyIdentity answers 409 to the
	// claims too, nothing is recorded, and A stays held.
	heldFull := g.shows(listed, b).with(func(w *Want) { w.Code, w.Intents, w.Held = RecordFull, outcome(IntentKeep), true })
	g.add(Scenario{Name: "full/reserve-spent-the-cancelling-device-stays-held", Spec: "§4.4 KyIdentity answers 409 seen_heads_full to A's evidence append and to both reserve claims: A keeps the intent and the list, shows the recorded head read-only and holds writes; a fresh device B shows nothing the record does not hold while it is full; once the pin is released A publishes and B refuses the write",
		Stored: held, Second: g.peer(State{}), Steps: []Step{
			{Action: ActionOpen, Served: cancel(g.full[:4], withQuota(g.recB.served(), q)), Want: heldFull},
			// Still full: a fresh device served the cancelled write cannot record it, so shows nothing.
			{Action: ActionOpen, Device: 1, Served: carried(g.full, q), Want: refusal(RecordFull, &b)},
			// It opens what the record already holds.
			{Action: ActionOpen, Device: 1, Served: carried(g.full[:4], q), Want: g.shows(State{}, b)},
			// A reopens, still full: nothing is lost and writes stay held.
			{Action: ActionOpen, Served: carried(g.full[:4], q), Want: heldFull.with(func(w *Want) { w.Stored, w.StoredSeenPinAtHead = nil, false })},
			// The stale device is unlinked (or its pin moves): compaction releases the older log.
			{Action: ActionOpen, Served: carried(g.full[:4], &SeenQuota{Bytes: q.Bytes}), Want: cancelled},
			{Action: ActionOpen, Device: 1, Served: carried(g.full, nil), Want: refusal(CancelledSaved, &b)},
		}})
	g.add(Scenario{Name: "full/control-released-pin-records-the-evidence", Spec: "§4.4 control for the scenarios above: with the older log released, the same append fits the quota and the write is cancelled without the reserve",
		Stored: held, Steps: g.open(cancel(g.full[:4], withQuota(g.recB.served(), reserved(&SeenQuota{Bytes: q.Bytes}))), cancelled)})

	// Reads while full still check a fresh record: another device recorded a newer head L before
	// the record filled. A stale feed is refused from the record alone, and the honest feed is
	// shown read-only at L, the head the record holds, with the intent kept.
	recL := g.recB.clone()
	legit := g.headOf(g.legit)
	if _, err := recL.append([]vaultclient.SeenSlot{g.slot(legit, 0, "")}, 0); err != nil {
		return err
	}
	pinned := listed
	pinned.SeenPin = recL.pin(0, 0)
	shownL := pinned
	shownL.FeedPin = &legit
	ql := fullQuota(recL) // the reserve spent, so the evidence stays unrecorded
	g.add(Scenario{Name: "full/reads-check-a-fresh-record", Spec: "§4.2 a full record is still read live on every open: a feed older than its slot is refused, and the honest feed is shown read-only at the head it holds",
		Stored: pinned, Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), withQuota(recL.served(), ql)), Want: refusal(RolledBack, &legit)},
			{Action: ActionOpen, Served: withSeen(g.honest(g.legit), withQuota(recL.served(), ql)),
				Want: Want{Code: RecordFull, Shown: &legit, Held: true, Intents: outcome(IntentKeep), Recorded: &legit, Stored: &shownL, StoredSeenPinAtHead: true}},
		}})
	return nil
}

// LargestRecordScenario names the scenario LargestRecord builds.
const LargestRecordScenario = "launch/cost/largest-record"

// LargestRecord is one device opening a vault against the largest record the caps allow, in the
// launch configuration: 256 vaults and 5632 evidence items (4096 of them this vault's), so every
// entry is at the largest buckets, with this device's own cancelled list full at 4096 writes. The
// record has two such entries and the device is pinned at the first, so an open verifies both;
// the first step shows the recorded head, and the second, after another member's write, appends
// a third entry and reads the record again. It is what cmd/vault-browser's cost test times in
// Chromium; Generate includes it too, so every client passes it.
func LargestRecord(now time.Time) (Scenario, error) {
	g, err := newGenerator(now)
	if err != nil {
		return Scenario{}, err
	}
	return g.largestRecord()
}

func (g *generator) largestRecord() (Scenario, error) {
	b, p := g.b, g.p
	other := uuid.NewString()
	slots := append(g.otherSlots(vaultclient.MaxSeenVaults-2), g.slot(g.h3, 0, ""))
	slots = append(slots, vaultclient.SeenSlot{Vault: other, Membership: slots[0].Membership, Feed: slots[0].Feed})
	items := append(evidenceFor(g.vaultID(), vaultclient.MaxSeenVaultEvidence), evidenceFor(other, vaultclient.MaxSeenEvidence-vaultclient.MaxSeenVaultEvidence)...)
	rec, err := g.newRecordWith(slots, items, false)
	if err != nil {
		return Scenario{}, err
	}
	moved := slices.Clone(rec.rec.Entry.Slots)
	for i := range moved {
		if moved[i].Vault == g.vaultID() {
			moved[i] = g.slot(b, 0, "")
		}
	}
	if _, err := rec.append(moved, 0); err != nil {
		return Scenario{}, err
	}
	writes := make([]vaultclient.CancelledWrite, vaultclient.MaxCancelled)
	for i := range writes {
		writes[i] = vaultclient.CancelledWrite{Head: vault.Head{Log: digest("log"), Sequence: 7, Hash: digest("head")}, Records: []string{digest("record")}}
	}
	c := vaultclient.Cancelled{Vault: g.vaultID(), Writes: writes}
	stored := State{MembershipPin: &g.membership, FeedPin: &b, SeenPin: rec.pin(0, 0), Cancelled: text(c.Encode()), CancelledRecorded: c.Recorded()}
	sc := Scenario{Name: LargestRecordScenario, Spec: "§4.2 the largest record the caps allow (256 vaults, 5632 items) opens and publishes", Config: g.config(editorUser),
		Stored: stored, Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), rec.served()), Want: g.shows(stored, b)},
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), rec.served()), Want: g.shows(stored, p).with(func(w *Want) { w.Appends = 1 })},
		}}
	sc.Config.SeenWitnessKey = ""
	return sc, nil
}
