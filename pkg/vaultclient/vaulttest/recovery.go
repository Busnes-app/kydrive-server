package vaulttest

import (
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

// KyIdentity #473 (seen-heads backup stream) §7.5 and §7.6, KyDrive items K1 to K4 and K7: what a
// device does after KyIdentity restores, discards or resets the record. The generation is a
// server-side control on replayed writes: a device refuses one below its floor G, signs with the
// served one, and never lets a jump relax a check. A device with no record pin that is served a
// 410 naming a new log required under its own key starts the next log without continuity; a
// pinned device refuses until its user re-checks it, which drops the pin only.

// Generations as a restore sets them: well above any rotation count, below 2^53.
const (
	genA = int64(1766086400001)
	genB = genA + 1<<20 + 86400000
)

// gone is KyIdentity after a reset or a discard of c's record (§7.3): every log compacted with its
// row kept, a new log required under the account's key, at generation.
func (g *generator) gone(c *seenChain, generation int64) *SeenServed {
	s := c.served()
	for li, l := range s.Logs {
		s.Compacted = append(s.Compacted, vaultclient.SeenPin{Log: l.Index, Head: c.headOf(li, -1)})
	}
	s.Logs, s.LogIDs = nil, nil
	s.Fingerprint, s.Generation, s.NewLogRequired = g.edID.PublicKey().Fingerprint(), generation, true
	return s
}

// at is s served at generation.
func at(s *SeenServed, generation int64) *SeenServed {
	s.Generation = generation
	return s
}

// carriedAt is carried at generation.
func (g *generator) carriedAt(entries []vault.FeedEntry, generation int64) Served {
	s := g.carried(entries)
	s.Seen.Generation = generation
	return s
}

func withGeneration(s State, generation int64) State {
	s.SeenGeneration = generation
	return s
}

// storedAt is a refusal that changes nothing but the generation floor, which rose when the read
// verified (§7.5 step 4).
func storedAt(s State, generation int64) func(*Want) {
	return func(w *Want) {
		st := withGeneration(s, generation)
		w.Stored = &st
	}
}

func (g *generator) recovery() error {
	p, b := g.p, g.b
	// T is the restored snapshot: the record holding B. After T a device appended P.
	recT := g.recB.clone()
	recA := recT.clone()
	if _, err := recA.append([]vaultclient.SeenSlot{g.slot(p, 0, "")}, 0); err != nil {
		return err
	}
	pastT := State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: recA.pin(0, -1), SeenGeneration: 3}
	unpinned := pastT
	unpinned.SeenPin = nil
	g.add(Scenario{Name: "restore/pinned-past-T", Spec: "KyIdentity #473 §7.6 case 1: a restore before this device's record pin is refused; after the re-check the device opens on its own floors and refuses anything older",
		Stored: pastT, Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), at(recT.served(), genA)), Want: refusal(SeenRefused, &b)},
			{Action: ActionRecheck, Want: Want{Code: OK, Stored: &unpinned}},
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), at(recT.served(), genA)), Want: refusal(RolledBack, &b).with(storedAt(unpinned, genA))},
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), at(recT.served(), genA)),
				Want: g.shows(withGeneration(unpinned, genA), p).with(func(w *Want) { w.Appends = 1 })},
		}})
	beforeT := State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: recT.pin(0, -1), SeenGeneration: 3}
	g.add(Scenario{Name: "restore/pinned-before-T", Spec: "KyIdentity #473 §7.6 case 2: a record pin at or before the snapshot opens normally and republishes the newer head",
		Stored: beforeT, Steps: g.open(withSeen(g.honest(g.full), at(recT.served(), genA)),
			g.shows(withGeneration(beforeT, genA), p).with(func(w *Want) { w.Appends = 1 }))})
	g.add(Scenario{Name: "restore/unpinned-floor", Spec: "KyIdentity #473 §7.6 case 3: no record pin, a local floor: opens on the floor and refuses an older feed",
		Stored: unpinned, Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), at(recT.served(), genA)), Want: refusal(RolledBack, &b).with(storedAt(unpinned, genA))},
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), at(recT.served(), genA)),
				Want: g.shows(withGeneration(unpinned, genA), p).with(func(w *Want) { w.Appends = 1 })},
		}})
	g.add(Scenario{Name: "restore/unpinned-no-floor", Spec: "KyIdentity #473 §7.6 case 4: no pin and no floor accepts the restored head; this asserts the launch residual, so a change is noticed",
		Steps: g.open(withSeen(g.honest(g.full[:4]), at(recT.served(), genA)), g.shows(State{SeenGeneration: genA}, b))})

	if err := g.discards(); err != nil {
		return err
	}

	// Generations (§7.2, §7.5 step 2).
	atP := State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: g.recP.pin(0, -1), SeenGeneration: 5}
	g.add(Scenario{Name: "generation/lower", Spec: "KyIdentity #473 §7.6 case 9: a served generation below the device's floor is refused and changes nothing; after the operator's raise it opens without a re-check",
		Stored: atP, Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), at(g.recP.served(), 4)), Want: refusal(SeenRefused, &p)},
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), at(g.recP.served(), 6)), Want: g.shows(withGeneration(atP, 6), p)},
		}})
	pastT.SeenGeneration = 1
	g.add(Scenario{Name: "generation/jump-relaxes-nothing", Spec: "KyIdentity #473 §7.6 case 10: a generation jump with an older head is still refused",
		Stored: pastT, Steps: g.open(withSeen(g.honest(g.full), at(recT.served(), 50)), refusal(SeenRefused, &b))})
	floorP := State{MembershipPin: &g.membership, FeedPin: &p, SeenGeneration: 1}
	g.add(Scenario{Name: "generation/jump-signs-with-the-served-generation", Spec: "KyIdentity #473 §7.6 case 10: after a jump the device signs its writes with the served generation and raises its floor",
		Stored: floorP, Steps: g.open(withSeen(g.honest(g.full), at(g.recB.served(), 50)),
			g.shows(withGeneration(floorP, 50), p).with(func(w *Want) { w.Appends = 1 }))})
	// §7.5 step 4: G rises as soon as a read verifies, so an open refused afterwards (here a
	// rolled-back feed) keeps it, and a later read at an older generation is refused.
	raised := withGeneration(floorP, 50)
	g.add(Scenario{Name: "generation/kept-after-a-refused-feed", Spec: "KyIdentity #473 §7.5 step 4: the floor rises when a read verifies, before the feed is checked; after an open refused for its feed, an older generation is still refused",
		Stored: floorP, Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), at(g.recB.served(), 50)),
				Want: refusal(RolledBack, &b).with(func(w *Want) { w.Stored = &raised })},
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), at(g.recB.served(), 10)), Want: refusal(SeenRefused, &b)},
		}})
	readA := State{MembershipPin: &g.membership, FeedPin: &p, SeenGeneration: genA + 1}
	g.add(Scenario{Name: "generation/restore-older-after-newer", Spec: "KyIdentity #473 §7.6 case 11: a device that read and rotated on a newer restore's copy meets an older restore's higher generation: never a generation refusal",
		Stored: readA, Steps: g.open(withSeen(g.honest(g.full), at(recT.served(), genB)),
			g.shows(withGeneration(readA, genB), p).with(func(w *Want) { w.Appends = 1 }))})
	return g.recordReset()
}

// discards are §7.6 cases 6 to 8 and the routing of §7.5 step 3 (K1, K2): the record was
// discarded, every log compacted, with the key unchanged.
func (g *generator) discards() error {
	p, b := g.p, g.b
	pinned := State{MembershipPin: &g.membership, FeedPin: &b, SeenPin: g.recB.pin(0, -1)}
	rechecked := pinned
	rechecked.SeenPin = nil
	g.add(Scenario{Name: "discard/pinned", Spec: "KyIdentity #473 §7.6 case 6: a pinned device refuses the discarded record (410); after the re-check it starts the next log on its own floor",
		Stored: pinned, Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), g.gone(g.recB, 9)), Want: refusal(SeenRefused, nil)},
			{Action: ActionRecheck, Want: Want{Code: OK, Stored: &rechecked}},
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), g.gone(g.recB, 9)),
				Want: g.shows(withGeneration(rechecked, 9), b).with(func(w *Want) { w.Appends = 1 })},
		}})
	floor := State{MembershipPin: &g.membership, FeedPin: &p}
	g.add(Scenario{Name: "discard/unpinned-floor", Spec: "KyIdentity #473 §7.6 case 7: a device with a floor starts the next log without continuity and opens on its floor; another device with a floor reads that log",
		Stored: floor, Second: g.peer(floor), Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), g.gone(g.recB, 9)),
				Want: g.shows(withGeneration(floor, 9), p).with(func(w *Want) { w.Appends = 1 })},
			{Action: ActionOpen, Device: 1, Served: g.carriedAt(g.full, 9), Want: g.shows(withGeneration(floor, 9), p)},
		}})
	g.add(Scenario{Name: "discard/unpinned-no-floor", Spec: "KyIdentity #473 §7.6 case 8: a device with no floor starts or reads the new log in reduced assurance",
		Second: g.peer(State{}), Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), g.gone(g.recB, 9)),
				Want: g.shows(State{SeenGeneration: 9}, p).with(func(w *Want) { w.Reduced, w.Appends = true, 1 })},
			{Action: ActionOpen, Device: 1, Served: g.carriedAt(g.full, 9),
				Want: g.shows(State{SeenGeneration: 9}, p).with(func(w *Want) { w.Reduced = true })},
		}})
	cut := g.gone(g.recB, 9)
	cut.Put = []string{PutAnchorOnly}
	g.add(Scenario{Name: "discard/start-cut-short-after-the-anchor", Spec: "KyIdentity #473 §7.5 step 6: a start whose first entry was lost after its anchor is unrecorded, and the next open writes that log's first entry",
		Stored: floor, Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), cut), Want: refusal(Unrecorded, nil).with(storedAt(floor, 9))},
			{Action: ActionOpen, Served: g.carriedAt(g.full, 9), Want: g.shows(withGeneration(floor, 9), p).with(func(w *Want) { w.Appends = 1 })},
		}})
	// The same cut-short start above log 0, but the witness holds an entry past that log's
	// anchor: KyIdentity withholds it, so the start is refused (the launch configuration has no
	// witness and starts as above).
	past := g.gone(g.recB, 9)
	next := past.Compacted[len(past.Compacted)-1].Log + 1
	nextID := vaultclient.SeenLog(g.org, editorUser, g.edID.PublicKey().Fingerprint(), next)
	past.Logs, past.LogIDs, past.NewLogRequired = []vaultclient.SeenLogLinks{{Index: next}}, []string{nextID}, false
	past.Witness = append(past.Witness, vault.Head{Log: nextID, Sequence: 2, Hash: nextID})
	g.add(Scenario{Name: "discard/start-cut-short-witness-past-the-anchor", Spec: "KyIdentity #473 §7.5 step 6 with §4.2: KyIdentity serves a started log holding its anchor alone, but the witness holds more of that log: refused",
		Stored: floor, Steps: g.open(withSeen(g.honest(g.full), past), refusal(SeenRefused, nil))},
		launchWants(g.shows(withGeneration(floor, 9), p).with(func(w *Want) { w.Appends = 1 })))
	// A re-checked device reads the gap at a higher generation and its start gets no answer. The
	// floor rose with the read, so the record from before the gap, served again at its older
	// generation, is refused.
	down := g.gone(g.recB, 9)
	down.Put = []string{PutDown}
	g.add(Scenario{Name: "discard/unanswered-start-keeps-the-generation", Spec: "KyIdentity #473 §7.5 steps 3 and 4: the generation of a gap this device may start is its floor before the start is sent; after a start that got no answer, the earlier record at its older generation is refused",
		Stored: withGeneration(rechecked, 3), Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), down), Want: refusal(Unrecorded, nil).with(storedAt(rechecked, 9))},
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), at(g.recB.served(), 3)), Want: refusal(SeenRefused, &b)},
		}})
	other := g.gone(g.recB, 9)
	other.Fingerprint = g.mgrID.PublicKey().Fingerprint()
	g.add(Scenario{Name: "discard/another-key", Spec: "KyIdentity #473 §7.5 step 3: a 410 naming a key this device does not hold is a gap, refused",
		Stored: floor, Steps: g.open(withSeen(g.honest(g.full), other), refusal(SeenRefused, nil))})
	gap := g.gone(g.recB, 9)
	gap.NewLogRequired = false
	g.add(Scenario{Name: "discard/gap-without-a-new-log", Spec: "KyIdentity #473 §7.5 step 3: a 410 without new_log_required is a gap, refused",
		Stored: floor, Steps: g.open(withSeen(g.honest(g.full), gap), refusal(SeenRefused, nil))})
	return nil
}

// recordReset is the operator procedure for the account's lifetime evidence cap
// (docs/VAULT-INTEGRATION.md, "Record caps"), end to end: the account's record is full at 5632
// items, so a cancellation is held; the owner resets the record with the same key (KyIdentity
// docs/SEEN-HEADS.md, "Reset"); each pinned device refuses until re-checked, the first starts a
// new log with only its own floor and cancelled list, the held cancellation is then recorded,
// the other device reads the new log, and KyIdentity replaying the old log is refused.
func (g *generator) recordReset() error {
	b := g.b
	id := g.intent.ID
	old, other := uuid.NewString(), uuid.NewString()
	slots := g.otherSlots(2)
	slots[0].Vault, slots[1].Vault = old, other
	items := append(evidenceFor(old, vaultclient.MaxSeenVaultEvidence), evidenceFor(other, vaultclient.MaxSeenEvidence-vaultclient.MaxSeenVaultEvidence)...)
	filled, err := g.newRecordWith(append(slots, g.slot(b, 0, "")), items, false)
	if err != nil {
		return err
	}
	held := State{MembershipPin: &g.membership, FeedPin: &b, SeenPin: filled.pin(0, -1), Intents: map[string]string{id: string(g.intent.Encode())}}
	list := vaultclient.Cancelled{Vault: g.vaultID(), Writes: []vaultclient.CancelledWrite{{Head: g.p, Records: g.intent.Records}}}
	listed := held
	listed.Cancelled, listed.CancelledRecorded = text(list.Encode()), 1
	rechecked := listed
	rechecked.SeenPin = nil
	recovered := rechecked
	recovered.Intents, recovered.SeenGeneration = nil, 1
	peer := State{MembershipPin: &g.membership, FeedPin: &b, SeenPin: filled.pin(0, -1)}
	peerRechecked := peer
	peerRechecked.SeenPin = nil
	cancel := func(s Served) Served {
		s.Cancel = map[string]string{id: vaultclient.CancelCancelled}
		return s
	}
	keep := map[string]string{id: IntentKeep}
	g.add(Scenario{Name: "reset/account-cap-recovers", Spec: "docs/VAULT-INTEGRATION.md record reset: past the account's 5632 items a cancellation is held and the record holds the vault; after the owner's same-key reset every device recovers through a re-check, the held cancellation is recorded in a new log that no longer holds the vault, and the old log replayed is refused",
		Stored: held, Second: g.peer(peer), Steps: []Step{
			{Action: ActionOpen, Served: cancel(withSeen(g.honest(g.full[:4]), filled.served())),
				Want: g.shows(listed, b).with(func(w *Want) { w.Code, w.Intents, w.Held, w.Appends = AccountTooManyCancelled, keep, true, 1 })},
			{Action: ActionOpen, Served: cancel(withSeen(g.honest(g.full[:4]), g.gone(filled, 1))), Want: refusal(SeenRefused, nil)},
			{Action: ActionRecheck, Want: Want{Code: OK, Stored: &rechecked}},
			{Action: ActionOpen, Served: cancel(withSeen(g.honest(g.full[:4]), g.gone(filled, 1))),
				Want: g.shows(recovered, b).with(func(w *Want) { w.Intents, w.Appends = map[string]string{id: IntentCancelled}, 1 })},
			{Action: ActionOpen, Device: 1, Served: g.carriedAt(g.full[:4], 1), Want: refusal(SeenRefused, &b)},
			{Action: ActionRecheck, Device: 1, Want: Want{Code: OK, Stored: &peerRechecked}},
			{Action: ActionOpen, Device: 1, Served: g.carriedAt(g.full[:4], 1), Want: g.shows(withGeneration(peerRechecked, 1), b)},
			// KyIdentity rolled back to before the reset, replaying the old log.
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), filled.served()), Want: refusal(SeenRefused, &b)},
		}})
	// After the reset, device A (no cancelled list) starts the new log. Device B's cancellation
	// was completed before the reset (its list holds it, no intent is left), so the new log lacks
	// its evidence until B opens the vault and puts it back. A then refuses the cancelled write.
	completed := State{MembershipPin: &g.membership, FeedPin: &b, Cancelled: text(list.Encode()), CancelledRecorded: 1}
	plain := State{MembershipPin: &g.membership, FeedPin: &b}
	g.add(Scenario{Name: "reset/devices-put-their-cancellations-back", Spec: "KyIdentity #473 §7.5: a log without continuity holds only what devices put back; a device joining it publishes its completed cancellations for the vault it opens, so another device refuses the cancelled write",
		Stored: plain, Second: g.peer(completed), Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), g.gone(filled, 1)),
				Want: g.shows(withGeneration(plain, 1), b).with(func(w *Want) { w.Appends = 1 })},
			{Action: ActionOpen, Device: 1, Served: g.carriedAt(g.full[:4], 1),
				Want: g.shows(withGeneration(completed, 1), b).with(func(w *Want) { w.Appends = 1 })},
			{Action: ActionOpen, Served: g.carriedAt(g.full, 1), Want: refusal(CancelledSaved, &b)},
		}})
	// B, holding the completed cancellation, starts the new log at the same time as another
	// device whose start (another vault's slot only) lands first: B's PUT gets 412, and its
	// append on that log must still put the cancellation back.
	rivalLog := digest("membership")
	rival := vaultclient.SeenSlot{Vault: "00000000-0000-4000-8000-000000000001", Membership: vault.Head{Log: rivalLog, Sequence: 2, Hash: digest("m")},
		Feed: vault.Head{Log: vault.FeedLog(rivalLog, 0), Sequence: 2, Hash: digest("f")}}
	first, err := vaultclient.StartSeen(g.edID, g.org, editorUser, uuid.NewString(), 1, []vaultclient.SeenSlot{rival}, nil, 0, true)
	if err != nil {
		return err
	}
	raced := g.gone(filled, 1)
	raced.Put, raced.Concurrent = []string{PutConflict}, []vaultclient.SeenWrite{first}
	g.add(Scenario{Name: "reset/a-raced-start-keeps-the-cancellations", Spec: "KyIdentity #473 §7.5 step 6: a device whose start loses to another device's (412) appends on that log with the same evidence, so its completed cancellations are put back and another device refuses the cancelled write",
		Stored: completed, Second: g.peer(plain), Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), raced),
				Want: g.shows(withGeneration(completed, 1), b).with(func(w *Want) { w.Appends = 1 })},
			{Action: ActionOpen, Device: 1, Served: g.carriedAt(g.full, 1), Want: refusal(CancelledSaved, &b).with(storedAt(plain, 1))},
		}})
	return nil
}
