package vaulttest

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

// Generate builds every scenario with checkpoints issued at now. Each run makes new keys and a
// new vault; the outcomes do not depend on them.
func Generate(now time.Time) (Fixtures, error) {
	g, err := newGenerator(now)
	if err != nil {
		return Fixtures{}, err
	}
	for _, add := range []func() error{g.feed, g.record, g.rollover, g.publish, g.acks, g.restore, g.caps, g.intents, g.places, g.cancelled, g.evidence, g.limits, g.recovery, g.people, g.kinds} {
		if err := add(); err != nil {
			return Fixtures{}, err
		}
	}
	return Fixtures{Version: FixturesVersion, CreatedMS: now.UnixMilli(), Scenarios: g.out}, nil
}

// generator holds the shared vault: five entries by the manager, the last a version 2 manifest
// that the editor's write intent carries.
type generator struct {
	*world
	full                 []vault.FeedEntry
	write                vault.FeedEntry // full[4], the intent's write
	p, b, h3             vault.Head      // the heads after 5, 4 and 3 entries
	fork, moved, legit   []vault.FeedEntry
	restored             []vault.FeedEntry // full[:3], a KyDrive restored from a backup
	covered, skip, short []vault.FeedEntry // restored plus a restart covering P, skipping to 3, losing only up to B
	coverRestart         vault.FeedEntry
	coverHash, skipHash  string     // the link hashes of the covering and skipping restarts
	recB, recP           *seenChain // the editor's record holding B, and P
	out                  []Scenario
	intent               vaultclient.WriteIntent
	pinned, mgrPin       State
}

func newGenerator(now time.Time) (*generator, error) {
	w, err := newWorld(now, vault.Workspace)
	if err != nil {
		return nil, err
	}
	g := &generator{world: w}
	folder, file := uuid.NewString(), uuid.NewString()
	steps := []func() (vault.FeedEntry, error){
		func() (vault.FeedEntry, error) {
			return w.change(w.tree, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FolderItem, Item: folder, Name: "Reports"})
		},
		func() (vault.FeedEntry, error) {
			return w.change(w.tree, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FileItem, Item: file, Parent: folder, Name: "q3.docx"})
		},
		func() (vault.FeedEntry, error) { return w.version(file, 1) },
		func() (vault.FeedEntry, error) {
			return w.change(w.tree, vaultclient.TreeChange{Action: vaultclient.Move, Kind: vaultclient.FileItem, Item: file, Name: "q3 final.docx"})
		},
		func() (vault.FeedEntry, error) { return w.version(file, 2) },
	}
	for _, step := range steps {
		e, err := step()
		if err != nil {
			return nil, err
		}
		if err := w.push(e); err != nil {
			return nil, err
		}
	}
	g.full, g.write = w.entries, w.entries[4]
	g.p, g.b, g.h3 = w.headOf(g.full), w.headOf(g.full[:4]), w.headOf(g.full[:3])

	// A fork at P: another version 2 of the same file.
	alt, err := w.version(file, 2)
	if err != nil {
		return nil, err
	}
	g.fork = join(g.full[:4], []vault.FeedEntry{alt})
	// Another write on B, then the intent's write after it: its record at another position.
	atB := vaultclient.NewTree(w.vaultID())
	if err := w.mgr.VerifyFeed(atB, g.full[:4]); err != nil {
		return nil, err
	}
	other, err := w.change(atB, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FolderItem, Item: uuid.NewString(), Name: "Drafts"})
	if err != nil {
		return nil, err
	}
	g.legit = join(g.full[:4], []vault.FeedEntry{other})
	g.moved = join(g.full[:4], []vault.FeedEntry{other, g.write})

	g.restored = join(g.full[:3])
	if g.coverRestart, err = w.restart(g.restored, g.p, 1, nil); err != nil {
		return nil, err
	}
	g.covered = join(g.restored, []vault.FeedEntry{g.coverRestart})
	skip, err := w.restart(g.restored, g.p, 3, nil)
	if err != nil {
		return nil, err
	}
	g.skip = join(g.restored, []vault.FeedEntry{skip})
	g.coverHash, g.skipHash = restartLink(g.mlog(), *g.coverRestart.Restart), restartLink(g.mlog(), *skip.Restart)
	short, err := w.restart(g.restored, g.b, 1, nil)
	if err != nil {
		return nil, err
	}
	g.short = join(g.restored, []vault.FeedEntry{short})

	id, err := vaultclient.NewIntentID(now.Add(-time.Minute))
	if err != nil {
		return nil, err
	}
	g.intent = vaultclient.WriteIntent{ID: id, Vault: w.vaultID(), Base: g.b, Records: []string{g.write.Record()}, Head: g.p}
	g.pinned = State{MembershipPin: &w.membership, FeedPin: &g.p}
	g.mgrPin = g.pinned
	if g.recB, err = w.recordAt(g.b, 0, ""); err != nil {
		return nil, err
	}
	if g.recP, err = w.recordAt(g.p, 0, ""); err != nil {
		return nil, err
	}
	return g, nil
}

// add emits sc, configured with the seen-heads witness, and for every scenario that opens or
// restores its launch copy "launch/<name>": the same steps with no seen-heads witness key (§4.2
// launch read rule), adjusted by launch where the witness changes the outcome.
func (g *generator) add(sc Scenario, launch ...func(*Scenario)) {
	if sc.Config.User == "" {
		sc.Config = g.config(editorUser)
	}
	g.out = append(g.out, sc)
	if !slices.ContainsFunc(sc.Steps, func(s Step) bool { return s.Action != ActionIntentID }) {
		return
	}
	l := sc
	l.Name, l.Steps = "launch/"+sc.Name, slices.Clone(sc.Steps)
	l.Config.SeenWitnessKey = ""
	if sc.Second != nil {
		second := *sc.Second
		second.Config.SeenWitnessKey = ""
		l.Second = &second
	}
	for _, f := range launch {
		f(&l)
	}
	g.out = append(g.out, l)
}

// launchWants replaces the launch copy's wanted outcomes, step by step.
func launchWants(wants ...Want) func(*Scenario) {
	return func(sc *Scenario) {
		for i, w := range wants {
			sc.Steps[i].Want = w
		}
	}
}

// peer is a second device of the editor's account with stored state.
func (g *generator) peer(stored State) *Peer {
	return &Peer{Config: g.config(editorUser), Stored: stored}
}

// carried serves entries with KyIdentity and its witness as the last step that served a record
// left them.
func (g *generator) carried(entries []vault.FeedEntry) Served {
	seen := g.noRecord()
	seen.FromPrevious = true
	return withSeen(g.honest(entries), seen)
}

func (g *generator) open(served Served, want Want) []Step {
	return []Step{{Action: ActionOpen, Served: served, Want: want}}
}

func withSeen(s Served, seen *SeenServed) Served {
	s.Seen = seen
	return s
}

// shows is an open that shows head, recorded, with the pins stored after pre.
func (g *generator) shows(pre State, head vault.Head) Want {
	st := pre
	st.MembershipPin, st.FeedPin = &g.membership, &head
	return Want{Code: OK, Shown: &head, Recorded: &head, Stored: &st, StoredSeenPinAtHead: true}
}

// refusal shows nothing and changes nothing; recorded is what the record still holds.
func refusal(code string, recorded *vault.Head) Want { return Want{Code: code, Recorded: recorded} }

func (w Want) with(f func(*Want)) Want {
	f(&w)
	return w
}

// witnessed is a witness holding entries, with the overrides for some epochs.
func (g *generator) witnessed(entries []vault.FeedEntry, override map[int64]vault.Head) map[int64]vault.Head {
	h := g.heads(entries)
	for e, head := range override {
		h[e] = head
	}
	return h
}

// kinds serves a vault of one kind to a device that opens it as the other. The vault is genuine and
// the account is a member, so nothing else is wrong with it.
func (g *generator) kinds() error {
	w, err := newWorld(g.now, vault.People)
	if err != nil {
		return err
	}
	e, err := w.change(w.tree, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FolderItem, Item: uuid.NewString(), Name: "Receipts"})
	if err != nil {
		return err
	}
	if err := w.push(e); err != nil {
		return err
	}
	for _, c := range []struct {
		name    string
		w       *world
		as      vault.Kind
		entries []vault.FeedEntry
	}{{"a-people-folder-as-a-workspace", w, vault.Workspace, w.entries}, {"a-workspace-as-a-people-folder", g.world, vault.People, g.full}} {
		for _, user := range []string{editorUser, managerUser} {
			cfg := c.w.config(user)
			cfg.Kind = c.as
			steps := g.open(withSeen(c.w.honest(c.entries), c.w.noRecord()), refusal(Refused, nil))
			steps = append(steps, Step{Action: ActionRestore, Served: withSeen(c.w.honest(c.entries), c.w.noRecord()), Want: refusal(Refused, nil)})
			g.add(Scenario{Name: "kind/" + c.name + "-" + map[string]string{editorUser: "editor", managerUser: "manager"}[user], Spec: "HistoryInput.Kind: a vault opens only as what its founder signed it for; else nothing is shown, stored, recorded or signed",
				Config: cfg, Steps: steps})
		}
	}
	return nil
}

func (g *generator) feed() error {
	p, b := g.p, g.b
	recP, recB, none := g.recP.served(), g.recB.served(), g.noRecord()
	g.add(Scenario{Name: "feed/first-open", Spec: "§4.4–§4.5 a first open with no record: reduced assurance, then the first record entry",
		Steps: g.open(withSeen(g.honest(g.full), none), g.shows(State{}, p).with(func(w *Want) { w.Reduced, w.Appends = true, 1 }))})
	anchorOnly := g.noRecord()
	anchorOnly.Put = []string{PutAnchorOnly}
	g.add(Scenario{Name: "feed/first-open-after-anchor-only", Spec: "§4.4 a first open whose record start stopped after the log's anchor: the next open starts it again after that anchor",
		Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), anchorOnly), Want: refusal(Unrecorded, nil)},
			{Action: ActionOpen, Served: g.carried(g.full), Want: g.shows(State{}, p).with(func(w *Want) { w.Reduced, w.Appends = true, 1 })},
		}})
	// The witness at exactly this key's first anchor is "no record yet", and always reduced
	// assurance (§4.5), floors or not; anything else it holds for that log is refused.
	fp := g.edID.PublicKey().Fingerprint()
	log0 := vaultclient.SeenLog(g.org, editorUser, fp, 0)
	witnessAt := func(h vault.Head) *SeenServed {
		s := g.noRecord()
		s.Witness = []vault.Head{h}
		return s
	}
	anchored := witnessAt(vault.Head{Log: log0, Sequence: 1, Hash: log0})
	anchored.Logs, anchored.LogIDs = []vaultclient.SeenLogLinks{{Index: 0}}, []string{log0}
	g.add(Scenario{Name: "feed/floor-after-anchor-only-is-reduced", Spec: "§4.5 a device with a floor and no record pin, whose record holds only its first anchor: reduced assurance, then the first entry",
		Stored: g.pinned, Steps: g.open(withSeen(g.honest(g.full), anchored), g.shows(g.pinned, p).with(func(w *Want) { w.Reduced, w.Appends = true, 1 }))},
		launchWants(g.shows(g.pinned, p).with(func(w *Want) { w.Appends = 1 }))) // no witness: an empty record, as before
	for _, c := range []struct {
		name string
		head vault.Head
	}{
		{"another-keys-anchor", vault.Head{Log: log0, Sequence: 1, Hash: vaultclient.SeenLog(g.org, editorUser, g.mgrID.PublicKey().Fingerprint(), 0)}},
		{"another-logs-anchor", vault.Head{Log: log0, Sequence: 1, Hash: vaultclient.SeenLog(g.org, editorUser, fp, 1)}},
		{"past-the-anchor", vault.Head{Log: log0, Sequence: 2, Hash: log0}},
	} {
		g.add(Scenario{Name: "feed/first-open-witness-holds-" + c.name, Spec: "§4.2 KyIdentity serves no record, but the witness holds something other than this key's first anchor",
			Steps: g.open(withSeen(g.honest(g.full), witnessAt(c.head)), refusal(SeenRefused, nil))},
			launchWants(g.shows(State{}, p).with(func(w *Want) { w.Reduced, w.Appends = true, 1 }))) // no witness to hold anything
	}
	g.add(Scenario{Name: "feed/first-open-record-unavailable", Spec: "§4.4 a device with no floor stays closed while the record cannot be read",
		Steps: g.open(g.honest(g.full), refusal(Unrecorded, nil))})
	g.add(Scenario{Name: "feed/pinned-open", Spec: "§2 honest feed, already recorded", Stored: g.pinned,
		Steps: g.open(withSeen(g.honest(g.full), recP), g.shows(g.pinned, p))})
	g.add(Scenario{Name: "feed/tree-rollback", Spec: "R2/R4 a dropped statement", Stored: State{MembershipPin: &g.membership, FeedPin: &b},
		Steps: g.open(withSeen(g.honest(g.full[:3]), recB), refusal(RolledBack, &b))})
	g.add(Scenario{Name: "feed/file-rollback", Spec: "R2/R4 a dropped manifest", Stored: g.pinned,
		Steps: g.open(withSeen(g.honest(g.full[:4]), recP), refusal(RolledBack, &p))})
	g.add(Scenario{Name: "feed/witness-ahead", Spec: "R2 a fresh device behind the witness",
		Steps: g.open(withSeen(g.served(g.full[:4], g.heads(g.full)), none), refusal(Behind, nil))})
	g.add(Scenario{Name: "feed/fork-at-pin", Spec: "§4.3 the same sequence with another hash", Stored: g.pinned,
		Steps: g.open(withSeen(g.honest(g.fork), recP), refusal(Forked, &p))})
	g.add(Scenario{Name: "feed/missing-restart", Spec: "R2 a restart the feed withholds (NextUnknown)",
		Steps: g.open(withSeen(g.served(g.restored, g.knows(g.heads(g.restored), 1)), none), refusal(RolledBack, nil))})
	covered, skipped := g.headOf(g.covered), g.headOf(g.skip)
	coverWitness := g.witnessed(g.covered, map[int64]vault.Head{0: p})
	acked := g.pinned
	acked.Acks = []string{g.coverHash}
	g.add(Scenario{Name: "feed/restart-covers-pin", Spec: "R1, §5.2 a restart covering the pin opens once this device's user accepts it", Stored: g.pinned,
		Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.served(g.covered, coverWitness), recP), Want: refusal(AckRequired, &p).with(func(w *Want) { w.Ack = g.coverHash })},
			{Action: ActionOpen, Acknowledge: true, Served: withSeen(g.served(g.covered, coverWitness), recP),
				Want: g.shows(acked, covered).with(func(w *Want) { w.Appends = 1 })},
		}})
	g.add(Scenario{Name: "feed/restart-short-of-pin", Spec: "R1 a restart that does not cover the pin", Stored: g.pinned,
		Steps: g.open(withSeen(g.served(g.short, g.witnessed(g.short, map[int64]vault.Head{0: b})), recP), refusal(RolledBack, &p))})
	skipAcked := g.pinned
	skipAcked.Acks = []string{g.skipHash}
	skipWitness := g.witnessed(g.skip, map[int64]vault.Head{0: p})
	g.add(Scenario{Name: "feed/skipped-epochs", Spec: "§5.3 epochs a restart skips are lost whole", Stored: g.pinned,
		Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.served(g.skip, skipWitness), recP), Want: refusal(AckRequired, &p).with(func(w *Want) { w.Ack = g.skipHash })},
			{Action: ActionOpen, Acknowledge: true, Served: withSeen(g.served(g.skip, skipWitness), recP),
				Want: g.shows(skipAcked, skipped).with(func(w *Want) { w.Appends = 1 })},
		}})
	later := vault.Head{Log: vault.FeedLog(g.mlog(), 3), Sequence: 2, Hash: digest("later")}
	g.add(Scenario{Name: "feed/floor-in-unreached-epoch", Spec: "§4.3 an epoch the served restart chain does not reach",
		Stored: State{MembershipPin: &g.membership, FeedPin: &later}, Steps: g.open(withSeen(g.honest(g.full), recP), refusal(RolledBack, &p))})
	return nil
}

func (g *generator) record() error {
	p, b := g.p, g.b
	// The editor's record: B, then P, then P again (another device's append).
	chain, err := g.recordAt(b, 0, "")
	if err != nil {
		return err
	}
	for range 2 {
		if _, err := chain.append([]vaultclient.SeenSlot{g.slot(p, 0, "")}, 0); err != nil {
			return err
		}
	}
	all := chain.served()
	g.add(Scenario{Name: "record/holds-the-head", Spec: "§4.4 the record already holds the head: shown without an append",
		Steps: g.open(withSeen(g.honest(g.full), all), g.shows(State{}, p))})
	g.add(Scenario{Name: "record/slot-past-the-feed", Spec: "R5 another device saw a newer head than KyDrive and its witness serve",
		Steps: g.open(withSeen(g.honest(g.full[:4]), all), refusal(RolledBack, &p))})
	replay := chain.served()
	replay.Logs[0].Links = replay.Logs[0].Links[:2]
	g.add(Scenario{Name: "record/replayed-older-entry", Spec: "§10 KyIdentity replays an older entry; the witness head does not match (at launch, the residual: a device with no record pin accepts it)",
		Steps: g.open(withSeen(g.honest(g.full), replay), refusal(SeenBehind, &p))}, launchWants(g.shows(State{}, p)))
	both := chain.served()
	both.Logs[0].Links = both.Logs[0].Links[:2]
	both.Witness = []vault.Head{chain.headOf(0, 1)}
	g.add(Scenario{Name: "record/rolled-back-with-its-witness", Spec: "R8 KyIdentity and the seen-heads witness restored, device pinned",
		Stored: State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: chain.pin(0, 2)},
		Steps:  g.open(withSeen(g.honest(g.full), both), refusal(SeenRefused, &p))})
	forkedPin := chain.pin(0, 1)
	forkedPin.Head.Hash = digest("forked record")
	g.add(Scenario{Name: "record/forked-record-pin", Spec: "§4.2 a record that forks from the device's record pin",
		Stored: State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: forkedPin},
		Steps:  g.open(withSeen(g.honest(g.full), all), refusal(SeenRefused, &p))})
	gap := chain.served()
	gap.Logs[0].Links = append(gap.Logs[0].Links[:1:1], gap.Logs[0].Links[2])
	g.add(Scenario{Name: "record/gap-in-compacted-log", Spec: "§4.2 a device served a gap refuses",
		Stored: State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: chain.pin(0, 0)},
		Steps:  g.open(withSeen(g.honest(g.full), gap), refusal(SeenRefused, &p))})

	// An entry that drops the vault's floor and a later one that restores it, signed with the
	// account key by the test-only signer: refused from a pin before the drop and from scratch.
	drop, err := g.recordAt(p, 0, "")
	if err != nil {
		return err
	}
	if err := drop.forge(drop.entryAfter(nil), 0); err != nil {
		return err
	}
	if err := drop.forge(drop.entryAfter([]vaultclient.SeenSlot{g.slot(p, 0, "")}), 0); err != nil {
		return err
	}
	g.add(Scenario{Name: "record/intermediate-entry-drops-a-floor", Spec: "§10 an intermediate entry drops a floor and a later one restores it",
		Steps: g.open(withSeen(g.honest(g.full), drop.served()), refusal(SeenRefused, &p))})
	g.add(Scenario{Name: "record/floor-drop-after-the-pin", Spec: "§10 a device pinned before the drop refuses",
		Stored: State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: drop.pin(0, 0)},
		Steps:  g.open(withSeen(g.honest(g.full), drop.served()), refusal(SeenRefused, &p))})

	fork := vault.Head{Log: p.Log, Sequence: p.Sequence, Hash: digest("fork")}
	forked, err := g.recordAt(fork, 0, "")
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "record/forked-slot", Spec: "§4.3 a record slot at a held position with another hash",
		Steps: g.open(withSeen(g.honest(g.full), forked.served()), refusal(Forked, &fork))})

	otherLog := digest("membership")
	other := vaultclient.SeenSlot{Vault: uuid.NewString(), Membership: vault.Head{Log: otherLog, Sequence: 2, Hash: digest("m")},
		Feed: vault.Head{Log: vault.FeedLog(otherLog, 0), Sequence: 2, Hash: digest("f")}}
	noSlot, err := g.newRecord([]vaultclient.SeenSlot{other}, false)
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "record/no-slot", Spec: "§4.5 reduced assurance: the record has no slot; the slot is then published",
		Steps: g.open(withSeen(g.honest(g.full), noSlot.served()), g.shows(State{}, p).with(func(w *Want) { w.Reduced, w.Appends = true, 1 }))})
	none, err := g.newRecord([]vaultclient.SeenSlot{g.slot(p, 0, "")}, true)
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "record/no-continuity", Spec: "§4.5 reduced assurance: continuity none",
		Steps: g.open(withSeen(g.honest(g.full), none.served()), g.shows(State{}, p).with(func(w *Want) { w.Reduced = true }))})
	hour := g.now.Add(-time.Hour).UnixMilli()
	restored := chain.served()
	restored.RestoredMS = hour
	g.add(Scenario{Name: "record/witness-restored", Spec: "§4.5 reduced assurance: the seen-heads witness restored after the head (no witness at launch)",
		Steps: g.open(withSeen(g.honest(g.full), restored), g.shows(State{}, p).with(func(w *Want) { w.Reduced = true }))}, launchWants(g.shows(State{}, p)))
	pinned := State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: chain.pin(0, 2)}
	g.add(Scenario{Name: "record/re-anchor-after-witness-restore", Spec: "§4.5 a device with a record pin re-anchors the chain", Stored: pinned,
		Steps: g.open(withSeen(g.honest(g.full), restored), g.shows(pinned, p).with(func(w *Want) { w.Appends = 1 }))}, launchWants(g.shows(pinned, p)))
	anchored := chain.clone()
	if _, err := anchored.append([]vaultclient.SeenSlot{g.slot(p, 0, "")}, hour); err != nil {
		return err
	}
	reanchored := anchored.served()
	reanchored.RestoredMS = hour
	g.add(Scenario{Name: "record/after-re-anchor", Spec: "§10 after a pinned device re-anchors: normal open",
		Steps: g.open(withSeen(g.honest(g.full), reanchored), g.shows(State{}, p))})
	older := State{MembershipPin: &g.membership, FeedPin: &b}
	g.add(Scenario{Name: "record/older-slot-is-published", Spec: "§4.4 a record slot the feed passes is older: the new head is published before it is shown",
		Stored: older, Steps: g.open(withSeen(g.honest(g.full), g.recB.served()), g.shows(older, p).with(func(w *Want) { w.Appends = 1 }))})

	covered := g.headOf(g.covered)
	witness := g.witnessed(g.covered, map[int64]vault.Head{0: p})
	at := State{MembershipPin: &g.membership, FeedPin: &covered, Acks: []string{g.coverHash}}
	for _, c := range []struct {
		name, via string
		want      Want
	}{{"record/via-the-served-restart", g.coverHash, g.shows(at, covered)}, {"record/via-another-restart", digest("via"), refusal(Forked, &covered)}} {
		rec, err := g.recordAt(covered, 1, c.via)
		if err != nil {
			return err
		}
		g.add(Scenario{Name: c.name, Spec: "§4.3 a slot's via must be the served restart", Stored: at,
			Steps: g.open(withSeen(g.served(g.covered, witness), rec.served()), c.want)})
	}
	return nil
}

// rollover covers a full log's rollover entry, read from a pin in the old log and from scratch,
// and a rollover forged before the log is full. The old log is served from late entries only,
// as compaction leaves it; the test-only signer writes those, and the writer the rollover.
func (g *generator) rollover() error {
	p := g.p
	slots := []vaultclient.SeenSlot{g.slot(p, 0, "")}
	tail := &seenChain{w: g.world, device: uuid.NewString()}
	prev := digest("compacted")
	for seq := int64(vaultclient.SeenLogEntries - 2); seq <= vaultclient.SeenLogEntries+1; seq++ {
		e := vaultclient.SeenEntry{Org: g.org, User: editorUser, Device: tail.device, Kind: vaultclient.SeenNormal, Log: 0, Sequence: seq, Previous: prev, Slots: slots}
		link, err := forgeSeen(g.secrets(editorUser), e)
		if err != nil {
			return err
		}
		tail.addUnchecked(vaultclient.SeenWrite{Log: 0, Link: link})
		prev = link.Link.Hash()
	}
	tail.ids[0] = vaultclient.SeenLog(g.org, editorUser, g.edID.PublicKey().Fingerprint(), 0)
	if err := tail.add(); err != nil {
		return err
	}
	writes, err := tail.append(slots, 0)
	if err != nil {
		return err
	}
	if len(writes) != 2 || writes[1].Log != 1 {
		return fmt.Errorf("vaulttest: the writer did not roll the full log over")
	}
	pin := tail.pin(0, 0)
	g.add(Scenario{Name: "record/rollover-from-a-pin", Spec: "§4.2 a rollover, read from a pin in the full log",
		Stored: State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: pin},
		Steps:  g.open(withSeen(g.honest(g.full), tail.served()), g.shows(State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: pin}, p))})
	g.add(Scenario{Name: "record/rollover-fresh-device", Spec: "§4.2 a fresh device reads the current log from its start",
		Steps: g.open(withSeen(g.honest(g.full), tail.served()), g.shows(State{}, p))})
	// The rollover was written but the next log holds only its anchor: the old log is live, so
	// this is no reset, and a fresh device must not start that log without continuity.
	cut := tail.served()
	cut.Logs[len(cut.Logs)-1].Links = nil
	cut.Witness = cut.Witness[:len(cut.Witness)-1]
	g.add(Scenario{Name: "record/rollover-cut-short-after-the-anchor", Spec: "KyIdentity #473 §7.5: an anchor alone after a live log is a rollover cut short, refused, never a start without continuity",
		Steps: g.open(withSeen(g.honest(g.full), cut), refusal(SeenRefused, nil))})

	early, err := g.recordAt(p, 0, "")
	if err != nil {
		return err
	}
	rollover := early.entryAfter(slots)
	rollover.Kind = vaultclient.SeenRollover
	if err := early.forge(rollover, 0); err != nil {
		return err
	}
	first := vaultclient.SeenEntry{Org: g.org, User: editorUser, Device: uuid.NewString(), Kind: vaultclient.SeenNormal, Log: 1, Sequence: 2,
		Previous: vaultclient.SeenLog(g.org, editorUser, g.edID.PublicKey().Fingerprint(), 1), Cites: early.head().Hash, Slots: slots}
	if err := early.forge(first, 1); err != nil {
		return err
	}
	g.add(Scenario{Name: "record/forged-rollover", Spec: "§10 a forged rollover is refused",
		Stored: State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: early.pin(0, 0)},
		Steps:  g.open(withSeen(g.honest(g.full), early.served()), refusal(SeenRefused, &p))})
	return nil
}

func (g *generator) publish() error {
	p, b := g.p, g.b
	pre := State{MembershipPin: &g.membership, FeedPin: &b}
	script := func(put []string, concurrent []vaultclient.SeenWrite, stalled bool) *SeenServed {
		s := g.recB.served()
		s.Put, s.Concurrent, s.Stalled = put, concurrent, stalled
		return s
	}
	// Other devices' entries on top of the record at B: another vault's slot moving on.
	otherLog := digest("membership")
	otherMembership := vault.Head{Log: otherLog, Sequence: 2, Hash: digest("m")}
	concurrent := func(n int, last *vault.Head) ([]vaultclient.SeenWrite, error) {
		c := g.recB.clone()
		var out []vaultclient.SeenWrite
		for i := range n {
			other := vaultclient.SeenSlot{Vault: "00000000-0000-4000-8000-000000000001", Membership: otherMembership,
				Feed: vault.Head{Log: vault.FeedLog(otherLog, 0), Sequence: int64(2 + i), Hash: digest("f")}}
			own := g.slot(b, 0, "")
			if last != nil && i == n-1 {
				own = g.slot(*last, 0, "")
			}
			w, err := c.append([]vaultclient.SeenSlot{own, other}, 0)
			if err != nil {
				return nil, err
			}
			out = append(out, w...)
		}
		return out, nil
	}
	g.add(Scenario{Name: "publish/lost-put-response", Spec: "§4.4 a lost PUT response: re-read, the record holds the head", Stored: pre,
		Steps: g.open(withSeen(g.honest(g.full), script([]string{PutLost}, nil, false)), g.shows(pre, p).with(func(w *Want) { w.Appends = 1 }))})
	g.add(Scenario{Name: "publish/kyidentity-down", Spec: "§4.4 the append fails: nothing newer than the recorded head is shown", Stored: pre,
		Steps: g.open(withSeen(g.honest(g.full), script([]string{PutDown}, nil, false)), refusal(Unrecorded, &b))})
	g.add(Scenario{Name: "publish/witness-stalled", Spec: "§4.4 the seen-heads witness never names the append (at launch the live re-read counts)", Stored: pre,
		Steps: g.open(withSeen(g.honest(g.full), script(nil, nil, true)), refusal(Unrecorded, &p).with(func(w *Want) { w.Appends = 1 }))},
		launchWants(g.shows(pre, p).with(func(w *Want) { w.Appends = 1 })))
	one, err := concurrent(1, nil)
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "publish/one-412", Spec: "§4.4 a 412: re-read, check the floors again, append on the new head", Stored: pre,
		Steps: g.open(withSeen(g.honest(g.full), script([]string{PutConflict}, one, false)), g.shows(pre, p).with(func(w *Want) { w.Appends = 1 }))})
	two, err := concurrent(2, nil)
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "publish/two-412s", Spec: "§4.4 two 412s, then the append", Stored: pre,
		Steps: g.open(withSeen(g.honest(g.full), script([]string{PutConflict, PutConflict}, two, false)), g.shows(pre, p).with(func(w *Want) { w.Appends = 1 }))})
	three, err := concurrent(3, nil)
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "publish/three-412s", Spec: "§10 three 412s: the vault stays closed", Stored: pre,
		Steps: g.open(withSeen(g.honest(g.full), script([]string{PutConflict, PutConflict, PutConflict}, three, false)), refusal(Unrecorded, &b))})
	holds, err := concurrent(1, &p)
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "publish/412-another-device-recorded-it", Spec: "§4.4 A and B open at once: B's entry already holds the head", Stored: pre,
		Steps: g.open(withSeen(g.honest(g.full), script([]string{PutConflict}, holds, false)), g.shows(pre, p))})
	// A and B open at once and B saw a newer head: the re-read record refuses A's older feed.
	h3 := g.h3
	behind := State{MembershipPin: &g.membership, FeedPin: &h3}
	recH3, err := g.recordAt(h3, 0, "")
	if err != nil {
		return err
	}
	c := recH3.clone()
	newer, err := c.append([]vaultclient.SeenSlot{g.slot(p, 0, "")}, 0)
	if err != nil {
		return err
	}
	race := recH3.served()
	race.Put, race.Concurrent = []string{PutConflict}, newer
	g.add(Scenario{Name: "publish/412-another-device-saw-newer", Spec: "§10 B never shows a head the record does not hold", Stored: behind,
		Steps: g.open(withSeen(g.honest(g.full[:4]), race), refusal(RolledBack, &p))})

	// An unrecorded head never becomes the recorded pin, and an outage opens nothing, not even
	// the head recorded before it.
	g.add(Scenario{Name: "publish/unrecorded-head-never-pinned", Spec: "§4.4 a failed publish, then an outage", Stored: pre,
		Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), script([]string{PutDown}, nil, false)), Want: refusal(Unrecorded, &b)},
			{Action: ActionOpen, Served: g.honest(g.full), Want: refusal(Unrecorded, nil)},
			{Action: ActionOpen, Served: g.honest(g.full[:4]), Want: refusal(Unrecorded, nil)},
		}})
	g.add(Scenario{Name: "publish/outage-with-the-recorded-head", Spec: "§4.4 no equal-pin exception: an outage with an equal recorded pin stays closed", Stored: g.pinned,
		Steps: g.open(g.honest(g.full), refusal(Unrecorded, nil))})
	// §10 joint rollback during a record outage: A and B both recorded B; A then records P.
	// KyDrive and the feed witness roll back to B together while the record is down: B, whose
	// pin equals the served head, stays closed, and refuses once the record holds A's slot.
	g.add(Scenario{Name: "publish/joint-rollback-during-record-outage", Spec: "§10 joint rollback of KyDrive and the feed witness during a record outage (two devices)",
		Stored: pre, Second: g.peer(pre), Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), g.recB.served()), Want: g.shows(pre, p).with(func(w *Want) { w.Appends = 1 })},
			{Action: ActionOpen, Device: 1, Served: g.honest(g.full[:4]), Want: refusal(Unrecorded, nil)},
			{Action: ActionOpen, Device: 1, Served: g.carried(g.full[:4]), Want: refusal(RolledBack, &p)},
		}})
	g.add(Scenario{Name: "publish/outage-without-a-floor", Spec: "§4.4 an outage without a floor stays closed",
		Steps: g.open(g.served(g.full, g.heads(g.full)), refusal(Unrecorded, nil))})
	return nil
}

// acks covers per-device acknowledgements (§5.2) after device A accepted a restored copy.
func (g *generator) acks() error {
	p := g.p
	covered := g.headOf(g.covered)
	witness := g.witnessed(g.covered, map[int64]vault.Head{0: p})
	published, err := g.recordAt(covered, 1, g.coverHash) // A's publication after accepting
	if err != nil {
		return err
	}
	ask := refusal(AckRequired, &covered).with(func(w *Want) { w.Ack = g.coverHash })
	g.add(Scenario{Name: "ack/another-device-still-asks", Spec: "§5.2 A acknowledges while B refuses: B stays closed until its own user accepts", Stored: g.pinned,
		Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.served(g.covered, witness), published.served()), Want: ask},
			{Action: ActionOpen, Served: withSeen(g.served(g.covered, witness), published.served()), Want: ask},
		}})
	acked := g.pinned
	acked.Acks = []string{g.coverHash}
	g.add(Scenario{Name: "ack/stored-choice-opens", Spec: "§5.2 the choice is stored on this device", Stored: acked,
		Steps: g.open(withSeen(g.served(g.covered, witness), published.served()), g.shows(acked, covered))})
	// A 412 re-read holds another device's floor that the restart covers: this device asks too,
	// and saves nothing.
	otherLog := digest("membership")
	other := vaultclient.SeenSlot{Vault: "00000000-0000-4000-8000-000000000001", Membership: vault.Head{Log: otherLog, Sequence: 2, Hash: digest("m")},
		Feed: vault.Head{Log: vault.FeedLog(otherLog, 0), Sequence: 2, Hash: digest("f")}}
	start, err := g.newRecord([]vaultclient.SeenSlot{other}, false)
	if err != nil {
		return err
	}
	race := start.served()
	if race.Concurrent, err = start.clone().append([]vaultclient.SeenSlot{other, g.slot(p, 0, "")}, 0); err != nil {
		return err
	}
	race.Put = []string{PutConflict}
	g.add(Scenario{Name: "ack/412-reveals-a-covered-floor", Spec: "§5.2 a 412 re-read holds a floor the restart covers: the device asks before showing or saving anything",
		Steps: g.open(withSeen(g.served(g.covered, witness), race), refusal(AckRequired, &p).with(func(w *Want) { w.Ack = g.coverHash }))})
	fresh := State{Acks: []string{g.coverHash}}
	g.add(Scenario{Name: "ack/new-profile-asks-again", Spec: "§5.2 a new profile asks again for a restart covering a floor from the record",
		Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.served(g.covered, witness), g.recP.served()), Want: refusal(AckRequired, &p).with(func(w *Want) { w.Ack = g.coverHash })},
			{Action: ActionOpen, Acknowledge: true, Served: withSeen(g.served(g.covered, witness), g.recP.served()),
				Want: g.shows(fresh, covered).with(func(w *Want) { w.Appends = 1 })},
		}})
	return nil
}

func (g *generator) restore() error {
	p, h3 := g.p, g.h3
	served := func(witness map[int64]vault.Head) Served {
		return withSeen(g.served(g.restored, witness), g.noRecord())
	}
	restoredWitness := served(map[int64]vault.Head{0: p})
	notice := func(n *vault.RestoreNotice, err error) Served {
		if err != nil {
			panic(err)
		}
		s := served(map[int64]vault.Head{0: p})
		s.Notice = n
		return s
	}
	restart := func(notice string) *vault.FeedRestart {
		return &vault.FeedRestart{From: h3, Lost: p, Epoch: 1, Notice: notice}
	}
	mgr := g.config(managerUser)
	hour := g.now.Add(-time.Hour)
	valid, err := g.notice(g.operator, g.vaultID(), h3, p, 1, hour, 0)
	if err != nil {
		return err
	}
	step := func(s Served, want Want) []Step { return []Step{{Action: ActionRestore, Served: s, Want: want}} }
	signed := func(r *vault.FeedRestart) Want { return Want{Code: OK, Restart: r} }
	g.add(Scenario{Name: "restore/discard-without-notice", Spec: "§5.2 a discard restart carries no notice", Config: mgr, Stored: g.mgrPin,
		Steps: step(restoredWitness, signed(restart(vault.NoNotice)))})
	g.add(Scenario{Name: "restore/valid-notice", Spec: "§5.1 a bound notice", Config: mgr, Stored: g.mgrPin,
		Steps: step(notice(valid, nil), signed(restart(valid.Digest())))})
	bad := map[string]func() (*vault.RestoreNotice, error){
		"restore/notice-for-another-vault": func() (*vault.RestoreNotice, error) {
			return g.notice(g.operator, uuid.NewString(), h3, p, 1, hour, 0)
		},
		"restore/notice-for-another-epoch": func() (*vault.RestoreNotice, error) { return g.notice(g.operator, g.vaultID(), h3, p, 2, hour, 0) },
		"restore/notice-for-an-earlier-restore": func() (*vault.RestoreNotice, error) {
			return g.notice(g.operator, g.vaultID(), g.headOf(g.full[:2]), p, 1, hour, 0)
		},
		"restore/notice-with-another-lost": func() (*vault.RestoreNotice, error) {
			return g.notice(g.operator, g.vaultID(), h3, g.b, 1, hour, 0)
		},
		"restore/notice-expired": func() (*vault.RestoreNotice, error) {
			return g.notice(g.operator, g.vaultID(), h3, p, 1, g.now.Add(-8*24*time.Hour), 0)
		},
		"restore/notice-from-an-untrusted-key": func() (*vault.RestoreNotice, error) {
			other, err := hybridsig.Generate()
			if err != nil {
				return nil, err
			}
			return g.notice(other, g.vaultID(), h3, p, 1, hour, 0)
		},
	}
	for _, name := range sortedKeys(bad) {
		g.add(Scenario{Name: name, Spec: "§5.1 a notice that does not bind or verify is refused", Config: mgr, Stored: g.mgrPin,
			Steps: step(notice(bad[name]()), refusal(RestoreNotice, nil))})
	}
	stamped := notice(valid, nil)
	stamped.Checkpoints[p.Log] = g.sign(g.witness, p, g.now, hour.UnixMilli())
	g.add(Scenario{Name: "restore/notice-restored-ms-differs", Spec: "§5.1 the fresh checkpoint's restored_ms must equal the notice's",
		Config: mgr, Stored: g.mgrPin, Steps: step(stamped, refusal(RestoreNotice, nil))})

	noticed, err := g.restart(g.restored, p, 1, valid)
	if err != nil {
		return err
	}
	after := join(g.restored, []vault.FeedEntry{noticed})
	lost := vault.Head{Log: g.headOf(after).Log, Sequence: g.headOf(after).Sequence + 1, Hash: digest("lost")}
	reuse := withSeen(g.served(after, g.witnessed(after, map[int64]vault.Head{0: p, 1: lost})), g.noRecord())
	reuse.Notice = valid
	g.add(Scenario{Name: "restore/notice-reused-after-its-restart", Spec: "§5.1 a notice is single use", Config: mgr,
		Stored: State{MembershipPin: &g.membership, FeedPin: &lost}, Steps: step(reuse, refusal(RestoreNotice, nil))})
	past := vault.Head{Log: p.Log, Sequence: p.Sequence + 1, Hash: digest("past")}
	g.add(Scenario{Name: "restore/floor-past-the-witness", Spec: "§5.3 every floor must be covered", Config: mgr,
		Stored: State{MembershipPin: &g.membership, FeedPin: &past}, Steps: step(restoredWitness, refusal(RestoreNotCovered, nil))})
	g.add(Scenario{Name: "restore/record-unavailable", Spec: "§4.4 no restart is signed without the record", Config: mgr, Stored: g.mgrPin,
		Steps: step(g.served(g.restored, map[int64]vault.Head{0: p}), refusal(Unrecorded, nil))})
	return nil
}

func (g *generator) caps() error {
	p, h3 := g.p, g.h3
	mgr := g.config(managerUser)
	step := func(s Served, want Want) []Step {
		return []Step{{Action: ActionRestore, Served: withSeen(s, g.noRecord()), Want: want}}
	}
	witness := map[int64]vault.Head{0: p}
	g.add(Scenario{Name: "caps/64-epochs-ahead", Spec: "§5.3 exactly 64 epochs accepted", Config: mgr, Stored: g.mgrPin,
		Steps: step(g.served(g.restored, g.knows(witness, span(1, 63)...)), Want{Code: OK, Restart: &vault.FeedRestart{From: h3, Lost: p, Epoch: 64, Notice: vault.NoNotice}})})
	g.add(Scenario{Name: "caps/65-epochs-ahead", Spec: "§5.3 65 refused", Config: mgr, Stored: g.mgrPin,
		Steps: step(g.served(g.restored, g.knows(witness, span(1, 64)...)), refusal(RestoreEpochCap, nil))})

	// Restarts to epochs 64, 128 and 192, then a loss in 192.
	chain := g.restored
	for _, epoch := range []int64{64, 128, 192} {
		r, err := g.restart(chain, g.headOf(chain), epoch, nil)
		if err != nil {
			return err
		}
		chain = join(chain, []vault.FeedEntry{r})
	}
	head := g.headOf(chain)
	lost := vault.Head{Log: head.Log, Sequence: head.Sequence + 1, Hash: digest("lost")}
	held := g.witnessed(chain, map[int64]vault.Head{192: lost})
	stored := State{MembershipPin: &g.membership, FeedPin: &lost}
	g.add(Scenario{Name: "caps/lifetime-epoch-255", Spec: "§5.3 the last epoch under the 256 lifetime cap", Config: mgr, Stored: stored,
		Steps: step(g.served(chain, g.knows(held, span(193, 254)...)), Want{Code: OK, Restart: &vault.FeedRestart{From: head, Lost: lost, Epoch: 255, Notice: vault.NoNotice}})})
	g.add(Scenario{Name: "caps/lifetime-epoch-256", Spec: "§5.3 the 256 lifetime cap", Config: mgr, Stored: stored,
		Steps: step(g.served(chain, g.knows(held, span(193, 255)...)), refusal(RestoreEpochCap, nil))})
	return nil
}

func (g *generator) intents() error {
	p, b := g.p, g.b
	recB := g.recB.served()
	id, encoded := g.intent.ID, string(g.intent.Encode())
	held := State{MembershipPin: &g.membership, FeedPin: &b, Intents: map[string]string{id: encoded}}
	served := func(entries []vault.FeedEntry, answer string) Served {
		s := withSeen(g.honest(entries), g.recB.served())
		if answer != "" {
			s.Cancel = map[string]string{id: answer}
		}
		return s
	}
	list := vaultclient.Cancelled{Vault: g.vaultID(), Writes: []vaultclient.CancelledWrite{{Head: p, Records: g.intent.Records}}}
	afterCancel := State{MembershipPin: &g.membership, FeedPin: &b, Cancelled: text(list.Encode()), CancelledRecorded: 1}
	outcome := func(o string) map[string]string { return map[string]string{id: o} }
	cancelled := g.shows(afterCancel, b).with(func(w *Want) { w.Intents, w.Appends = outcome(IntentCancelled), 1 })
	published := g.shows(State{MembershipPin: &g.membership, FeedPin: &b}, p).with(func(w *Want) { w.Intents, w.Appends = outcome(IntentPublished), 1 })
	kept := g.shows(held, b).with(func(w *Want) { w.Intents, w.Held = outcome(IntentKeep), true })

	plain := State{MembershipPin: &g.membership, FeedPin: &b}
	g.add(Scenario{Name: "intent/crash-before-save", Spec: "§4.4 a crash before the intent is saved: nothing was sent", Stored: plain,
		Steps: g.open(withSeen(g.honest(g.full[:4]), recB), g.shows(plain, b))})
	legit := g.headOf(g.legit)
	g.add(Scenario{Name: "intent/delayed-commit", Spec: "§10 TestVaultWriteIntentDelayedCommit (a) and (c); TestCancelledRecordsOutlivePrune",
		Stored: held, Steps: []Step{
			{Action: ActionOpen, Served: served(g.full[:4], vaultclient.CancelCancelled), Want: cancelled},
			// The released write commits anyway, at its own position, then after another entry.
			// The record is the one the cancel published its evidence to.
			{Action: ActionOpen, Served: g.carried(g.full), Want: refusal(CancelledSaved, &b)},
			{Action: ActionOpen, Served: g.carried(g.moved), Want: refusal(CancelledSaved, &b)},
			// Other writes on B still open.
			{Action: ActionOpen, Served: g.carried(g.legit), Want: g.shows(afterCancel, legit).with(func(w *Want) { w.Appends = 1 })},
		}})
	// The cancel answer arrives while the served feed already holds the write after another
	// entry, so H is not its head: the write is recorded as cancelled, and this feed is refused.
	g.add(Scenario{Name: "intent/cancelled-write-in-the-same-feed", Spec: "§4.4 a cancelled entry record at any position is never shown, in the open that cancels it",
		Stored: held, Steps: g.open(served(g.moved, vaultclient.CancelCancelled), refusal(CancelledSaved, &b).with(func(w *Want) { w.Stored, w.Appends = &afterCancel, 1 }))})
	g.add(Scenario{Name: "intent/committed-before-cancel", Spec: "§10 TestVaultWriteIntentDelayedCommit (b): H is published before the intent is deleted",
		Stored: held, Steps: g.open(served(g.full, vaultclient.CancelCommitted), published)})
	g.add(Scenario{Name: "intent/committed-not-yet-served", Spec: "§4.4 a committed answer with a feed still at B keeps the intent",
		Stored: held, Steps: g.open(served(g.full[:4], vaultclient.CancelCommitted), kept)})
	g.add(Scenario{Name: "intent/expired-not-held", Spec: "§4.4 expired and not in the feed is cancelled", Stored: held,
		Steps: g.open(served(g.full[:4], vaultclient.CancelExpired), cancelled)})
	g.add(Scenario{Name: "intent/expired-held", Spec: "§4.4 expired and in the feed is published", Stored: held,
		Steps: g.open(served(g.full, vaultclient.CancelExpired), published)})
	g.add(Scenario{Name: "intent/no-answer", Spec: "§4.4 no answer keeps the intent; a feed still at B never clears it", Stored: held,
		Steps: g.open(served(g.full[:4], ""), kept)})
	g.add(Scenario{Name: "intent/crash-after-commit", Spec: "§4.4 a crash after the commit, response lost", Stored: held,
		Steps: g.open(served(g.full, ""), published)})
	g.add(Scenario{Name: "intent/crash-after-publish", Spec: "§4.4 a crash after the publish: the record already holds H", Stored: held,
		Steps: g.open(withSeen(g.honest(g.full), g.recP.served()),
			g.shows(State{MembershipPin: &g.membership, FeedPin: &b}, p).with(func(w *Want) { w.Intents = outcome(IntentPublished) }))})
	down := withSeen(g.honest(g.full), g.recB.served())
	down.Seen.Put = []string{PutDown}
	g.add(Scenario{Name: "intent/own-write-not-yet-recorded", Spec: "§4.4 the device's own write before publication: marker shown, next write held, not pinned",
		Stored: held, Steps: g.open(down, Want{Code: OK, Shown: &p, NotRecorded: true, Held: true, Intents: outcome(IntentKeep), Recorded: &b})})

	unavailable := g.honest(g.full[:4])
	unavailable.Cancel = map[string]string{id: vaultclient.CancelCancelled}
	g.add(Scenario{Name: "intent/record-unavailable-waits", Spec: "§4.4 step 0: while the record cannot be read, no intent is reconciled and nothing is shown, the device's own write included",
		Stored: held, Steps: []Step{
			{Action: ActionOpen, Served: unavailable, Want: refusal(Unrecorded, nil)},
			{Action: ActionOpen, Served: g.honest(g.full), Want: refusal(Unrecorded, nil)},
		}})

	damaged := map[string]map[string]string{
		"intent/damaged-truncated":   {id: encoded[:len(encoded)-7]},
		"intent/damaged-zero-bytes":  {id: ""},
		"intent/damaged-another-key": {id[:12] + "0123456789abcdef0123": encoded},
		"intent/damaged-uppercase-id": func() map[string]string {
			in := g.intent
			in.ID = upper(in.ID)
			return map[string]string{in.ID: string(in.Encode())}
		}(),
		"intent/damaged-another-vault": func() map[string]string {
			in := g.intent
			in.Vault = uuid.NewString()
			return map[string]string{id: string(in.Encode())}
		}(),
	}
	for _, name := range sortedKeys(damaged) {
		g.add(Scenario{Name: name, Spec: "§4.4 a damaged intent closes the vault", Stored: State{MembershipPin: &g.membership, FeedPin: &b, Intents: damaged[name]},
			Steps: g.open(withSeen(g.honest(g.full[:4]), recB), refusal(IntentDamaged, &b))})
	}
	g.add(Scenario{Name: "intent/id-format", Spec: "§4.4 intent_id: 12 hex digits of Unix-ms time, then 80 random bits",
		Steps: []Step{{Action: ActionIntentID, NowMS: g.now.UnixMilli(), Want: Want{Code: OK}},
			{Action: ActionIntentID, NowMS: 1, Want: Want{Code: OK}}}})
	return nil
}

// places are writes that name their place in the feed: valid directly after the head they were made
// for and nowhere else, so a refused one is dead by itself and leaves no trace in list or record.
func (g *generator) places() error {
	w := *g.world
	w.placed = true
	base := g.full[:4]
	tree := func(entries []vault.FeedEntry) (*vaultclient.Tree, error) {
		t := vaultclient.NewTree(w.vaultID())
		return t, w.mgr.VerifyFeed(t, renumber(entries))
	}
	folder := func(entries []vault.FeedEntry, item, name string) (vault.FeedEntry, error) {
		t, err := tree(entries)
		if err != nil {
			return vault.FeedEntry{}, err
		}
		return w.change(t, vaultclient.TreeChange{Action: vaultclient.Create, Kind: vaultclient.FolderItem, Item: item, Name: name})
	}
	item := uuid.NewString()
	mine, err := folder(base, item, "Mine")
	if err != nil {
		return err
	}
	theirs, err := folder(base, uuid.NewString(), "Theirs")
	if err != nil {
		return err
	}
	withTheirs := join(base, []vault.FeedEntry{theirs})
	next, err := folder(withTheirs, uuid.NewString(), "Next")
	if err != nil {
		return err
	}
	w.placed = false
	old, err := folder(withTheirs, uuid.NewString(), "Old form")
	if err != nil {
		return err
	}
	saved := join(base, []vault.FeedEntry{mine})
	b, h := g.b, g.headOf(saved)
	id, err := vaultclient.NewIntentID(g.now)
	if err != nil {
		return err
	}
	encoded := string(vaultclient.WriteIntent{ID: id, Vault: g.vaultID(), Base: b, Records: []string{mine.Record()}, Head: h, Item: item}.Encode())
	plain := State{MembershipPin: &g.membership, FeedPin: &b}
	held, aside := plain, plain
	held.Intents, aside.Refused = map[string]string{id: encoded}, []string{encoded}
	outcome := func(o string) map[string]string { return map[string]string{id: o} }
	served := func(entries []vault.FeedEntry, answer string) Served {
		s := withSeen(g.honest(entries), g.recB.served())
		if answer != "" {
			s.Cancel = map[string]string{id: answer}
		}
		return s
	}
	at := g.headOf(withTheirs)
	g.add(Scenario{Name: "place/another-was-first", Spec: "a write whose place another took is dead without any answer; nothing is recorded", Stored: held,
		Steps: []Step{
			{Action: ActionOpen, Served: served(withTheirs, ""), Want: g.shows(plain, at).with(func(w *Want) { w.Intents, w.Appends = outcome(IntentDead), 1 })},
			// It can't come later: at no other place, and at its own only in a feed the pins refuse.
			{Action: ActionOpen, Served: g.carried(join(withTheirs, []vault.FeedEntry{mine})), Want: Want{Code: Refused, Recorded: &at}},
			{Action: ActionOpen, Served: g.carried(saved), Want: Want{Code: Forked, Recorded: &at}},
			{Action: ActionOpen, Served: g.carried(join(withTheirs, []vault.FeedEntry{next})), Want: g.shows(plain, g.headOf(join(withTheirs, []vault.FeedEntry{next}))).with(func(w *Want) { w.Appends = 1 })},
		}})
	g.add(Scenario{Name: "place/old-form-after-the-new", Spec: "once an entry named its place, each must", Stored: plain,
		Steps: g.open(served(join(withTheirs, []vault.FeedEntry{old}), ""), refusal(Refused, &b))})
	g.add(Scenario{Name: "place/no-answer", Spec: "no answer at an unmoved head keeps the intent", Stored: held,
		Steps: g.open(served(base, ""), g.shows(held, b).with(func(w *Want) { w.Intents, w.Held = outcome(IntentKeep), true }))})
	g.add(Scenario{Name: "place/saved", Spec: "the feed holds H: published, whatever the answer", Stored: held,
		Steps: g.open(served(saved, vaultclient.CancelCancelled), g.shows(plain, h).with(func(w *Want) { w.Intents, w.Appends = outcome(IntentPublished), 1 }))})
	refusedAtB := g.shows(aside, b).with(func(w *Want) { w.Intents = outcome(IntentDead) })
	g.add(Scenario{Name: "place/there-after-all", Spec: "cancelled at an unmoved head and saved all the same: shown, and said", Stored: held,
		Steps: []Step{
			{Action: ActionOpen, Served: served(base, vaultclient.CancelCancelled), Want: refusedAtB},
			{Action: ActionOpen, Served: g.carried(saved), Want: g.shows(plain, h).with(func(w *Want) { w.Late, w.Appends = item, 1 })},
			{Action: ActionOpen, Served: g.carried(saved), Want: g.shows(plain, h)},
		}})
	g.add(Scenario{Name: "place/refused-and-gone-on", Spec: "cancelled at an unmoved head, then another write took the place", Stored: held,
		Steps: []Step{
			{Action: ActionOpen, Served: served(base, vaultclient.CancelExpired), Want: refusedAtB},
			{Action: ActionOpen, Served: g.carried(withTheirs), Want: g.shows(plain, at).with(func(w *Want) { w.Appends = 1 })},
		}})
	return nil
}

func upper(s string) string {
	out := []byte(s)
	for i, c := range out {
		if c >= 'a' && c <= 'f' {
			out[i] = c - 'a' + 'A'
		}
	}
	return string(out)
}

func (g *generator) cancelled() error {
	p, b := g.p, g.b
	id := g.intent.ID
	recB := func(entries []vault.FeedEntry) Served { return withSeen(g.honest(entries), g.recB.served()) }
	fake := func(n int) []vaultclient.CancelledWrite {
		out := make([]vaultclient.CancelledWrite, n)
		for i := range out {
			out[i] = vaultclient.CancelledWrite{Head: vault.Head{Log: digest("log"), Sequence: 7, Hash: digest("head")}, Records: []string{digest("record")}}
		}
		return out
	}
	stored := func(writes []vaultclient.CancelledWrite, intents bool) State {
		c := vaultclient.Cancelled{Vault: g.vaultID(), Writes: writes}
		s := State{MembershipPin: &g.membership, FeedPin: &b, Cancelled: text(c.Encode()), CancelledRecorded: c.Recorded()}
		if intents {
			s.Intents = map[string]string{id: string(g.intent.Encode())}
		}
		return s
	}
	mine := vaultclient.CancelledWrite{Head: p, Records: g.intent.Records}
	old := stored(append(fake(3), mine), false)
	g.add(Scenario{Name: "cancelled/kept-for-the-vault-lifetime", Spec: "§4.4 the list is never pruned: a write saved long after its cancel is refused",
		Stored: old, Steps: g.open(recB(g.full), refusal(CancelledSaved, &b))})
	g.add(Scenario{Name: "cancelled/record-at-another-position", Spec: "§4.4 a listed record at any position is refused",
		Stored: old, Steps: g.open(recB(g.moved), refusal(CancelledSaved, &b))})
	g.add(Scenario{Name: "cancelled/unrelated-writes-open", Spec: "§4.4 the list refuses only its own heads and records",
		Stored: old, Steps: g.open(recB(g.legit), g.shows(old, g.headOf(g.legit)).with(func(w *Want) { w.Appends = 1 }))})

	answer := func(s Served) Served {
		s.Cancel = map[string]string{id: vaultclient.CancelCancelled}
		return s
	}
	almost := fake(vaultclient.MaxCancelled - 1)
	g.add(Scenario{Name: "cancelled/one-under-the-cap-then-one-more", Spec: "§4.4 the cap is 4096 per vault per device (MaxCancelled)",
		Stored: stored(almost, true), Steps: g.open(answer(recB(g.full[:4])),
			g.shows(stored(append(almost, mine), false), b).with(func(w *Want) { w.Intents, w.Appends = map[string]string{id: IntentCancelled}, 1 }))})
	full := stored(fake(vaultclient.MaxCancelled), true)
	g.add(Scenario{Name: "cancelled/past-the-cap-keeps-the-vault-held", Spec: "§4.4 overflow keeps the intent, the list and the pins, holds writes and records the vault's hold: the vault is read-only until it is reseeded",
		Stored: full, Steps: g.open(answer(recB(g.full[:4])),
			g.shows(full, b).with(func(w *Want) {
				w.Code, w.Held, w.Intents, w.Appends = TooManyCancelled, true, map[string]string{id: IntentKeep}, 1
			}))})

	one := stored(fake(1), false)
	damaged := map[string]State{
		"cancelled/damaged-zero-bytes":          {Cancelled: text(nil), CancelledRecorded: 1},
		"cancelled/damaged-zero-bytes-no-count": {Cancelled: text(nil)},
		"cancelled/damaged-absent-with-count":   {CancelledRecorded: 2},
		"cancelled/damaged-shortened":           {Cancelled: one.Cancelled, CancelledRecorded: 2},
		"cancelled/damaged-not-json":            {Cancelled: text([]byte("{\"vault\":")), CancelledRecorded: 1},
		"cancelled/damaged-another-vault": func() State {
			c := vaultclient.Cancelled{Vault: uuid.NewString(), Writes: fake(1)}
			return State{Cancelled: text(c.Encode()), CancelledRecorded: 1}
		}(),
		"cancelled/damaged-over-the-cap": func() State {
			c := vaultclient.Cancelled{Vault: g.vaultID(), Writes: fake(vaultclient.MaxCancelled + 1)}
			return State{Cancelled: text(c.Encode()), CancelledRecorded: vaultclient.MaxCancelled + 1}
		}(),
	}
	for _, name := range sortedKeys(damaged) {
		s := damaged[name]
		s.MembershipPin, s.FeedPin = &g.membership, &b
		g.add(Scenario{Name: name, Spec: "§4.4 a damaged list closes the vault", Stored: s,
			Steps: g.open(recB(g.full[:4]), refusal(CancelledDamaged, &b))})
	}
	plain := State{MembershipPin: &g.membership, FeedPin: &b}
	g.add(Scenario{Name: "cancelled/absent-never-cancelled", Spec: "§4.4 only a device that never cancelled may have no list",
		Stored: plain, Steps: g.open(recB(g.full[:4]), g.shows(plain, b))})
	return nil
}

// evidence covers shared cancellation evidence (§4.4): device A cancels a write and publishes
// the evidence before it deletes the intent; KyDrive then saves the write anyway and both
// devices refuse it, B from the record alone.
func (g *generator) evidence() error {
	p, b := g.p, g.b
	id := g.intent.ID
	plain := State{MembershipPin: &g.membership, FeedPin: &b}
	held := plain
	held.Intents = map[string]string{id: string(g.intent.Encode())}
	list := vaultclient.Cancelled{Vault: g.vaultID(), Writes: []vaultclient.CancelledWrite{{Head: p, Records: g.intent.Records}}}
	afterCancel := plain
	afterCancel.Cancelled, afterCancel.CancelledRecorded = text(list.Encode()), 1
	listed := afterCancel
	listed.Intents = held.Intents
	outcome := func(o string) map[string]string { return map[string]string{id: o} }
	cancel := func(seen *SeenServed) Served {
		s := withSeen(g.honest(g.full[:4]), seen)
		s.Cancel = map[string]string{id: vaultclient.CancelCancelled}
		return s
	}
	cancelled := g.shows(afterCancel, b).with(func(w *Want) { w.Intents, w.Appends = outcome(IntentCancelled), 1 })
	for _, c := range []struct {
		name, spec string
		entries    []vault.FeedEntry
		second     State
	}{
		{"evidence/two-devices-refuse-a-cancelled-write", "§10 A cancels and publishes; the write reaches the witnessed feed; A refuses from its list, B from the record", g.full, plain},
		{"evidence/two-devices-refuse-it-at-another-position", "§10 the same with the records replayed at a later position", g.moved, plain},
		{"evidence/cleared-profile-refuses", "§10 B with a cleared profile and no floor refuses from the record's evidence", g.full, State{}},
	} {
		g.add(Scenario{Name: c.name, Spec: c.spec, Stored: held, Second: g.peer(c.second), Steps: []Step{
			{Action: ActionOpen, Served: cancel(g.recB.served()), Want: cancelled},
			{Action: ActionOpen, Served: g.carried(c.entries), Want: refusal(CancelledSaved, &b)},
			{Action: ActionOpen, Device: 1, Served: g.carried(c.entries), Want: refusal(CancelledSaved, &b)},
		}})
	}
	if err := g.refusedReplay(held, afterCancel, outcome); err != nil {
		return err
	}
	down := g.recB.served()
	down.Put = []string{PutDown}
	g.add(Scenario{Name: "evidence/kept-until-the-record-holds-it", Spec: "§10 the record cannot take A's evidence when its cancel answer arrives: A keeps the intent and the hold, and deletes it once the evidence counts",
		Stored: held, Steps: []Step{
			{Action: ActionOpen, Served: cancel(down), Want: g.shows(listed, b).with(func(w *Want) { w.Intents, w.Held = outcome(IntentKeep), true })},
			{Action: ActionOpen, Served: withSeen(g.honest(g.full[:4]), g.recB.served()), Want: cancelled},
		}})
	refused := afterCancel
	refused.SeenPin = g.recB.pin(0, -1) // the record pin the first open saved
	g.add(Scenario{Name: "evidence/published-when-the-feed-is-refused", Spec: "§10 A's evidence append fails; the cancelled write then reaches the feed: A refuses it and publishes the evidence, and B refuses it from the record",
		Stored: held, Second: g.peer(plain), Steps: []Step{
			{Action: ActionOpen, Served: cancel(down), Want: g.shows(listed, b).with(func(w *Want) { w.Intents, w.Held = outcome(IntentKeep), true })},
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), g.recB.served()), Want: refusal(CancelledSaved, &b).with(func(w *Want) { w.Stored, w.Appends = &refused, 1 })},
			{Action: ActionOpen, Device: 1, Served: g.carried(g.full), Want: refusal(CancelledSaved, &b)},
		}})
	// A and B open at once: B's entry, which A's append loses to, holds A's slot and B's
	// evidence against the write A's feed holds. A refuses the feed rather than show it.
	raced := g.recB.clone()
	against, err := raced.rec.Append(g.edID, uuid.NewString(), []vaultclient.SeenSlot{g.slot(p, 0, "")}, vaultclient.CancelledEvidence(g.vaultID(), list.Writes[0]), 0)
	if err != nil {
		return err
	}
	race := g.recB.served()
	race.Put, race.Concurrent = []string{PutConflict}, against
	g.add(Scenario{Name: "evidence/412-another-device-cancelled-it", Spec: "§10 a 412 re-read holds this device's slot and another device's evidence against the feed: the feed is refused",
		Stored: plain, Steps: g.open(withSeen(g.honest(g.full), race), refusal(CancelledSaved, &p))})
	full := evidenceFor(g.vaultID(), vaultclient.MaxSeenVaultEvidence)
	capped, err := g.newRecordWith([]vaultclient.SeenSlot{g.slot(b, 0, "")}, full, false)
	if err != nil {
		return err
	}
	atCap := g.shows(listed, b).with(func(w *Want) { w.Code, w.Intents, w.Held, w.Appends = TooManyCancelled, outcome(IntentKeep), true, 1 })
	g.add(Scenario{Name: "evidence/past-the-cap-keeps-the-vault-held", Spec: "§4.4 a cancellation past the record's 4096 items per vault (MaxSeenVaultEvidence) is not recorded there; the intent stays, writes are held and the record holds the vault",
		Stored: held, Steps: g.open(cancel(capped.served()), atCap)})
	if err := g.heldAtTheCap(held, capped, atCap); err != nil {
		return err
	}
	unslotted, err := g.newRecordWith(nil, full, false)
	if err != nil {
		return err
	}
	// The pending evidence of a write A cancelled meets the cap once the write reaches the feed
	// (another device filled the vault's items after A's evidence append failed): A holds the
	// vault at the recorded head instead, and B, with neither the intent nor the evidence, refuses.
	g.add(Scenario{Name: "evidence/pending-past-the-cap-holds-the-vault", Spec: "§4.4 A's stored evidence for a cancelled write in the feed cannot be published past the cap: the record holds the vault at its recorded head instead, never neither; B refuses the write",
		Stored: listed, Second: g.peer(plain), Steps: []Step{
			{Action: ActionOpen, Served: withSeen(g.honest(g.full), capped.served()), Want: refusal(CancelledSaved, &b).with(func(w *Want) { w.Appends = 1 })},
			{Action: ActionOpen, Device: 1, Served: g.carried(g.full), Want: refusal(PastHold, &b)},
		}})
	g.add(Scenario{Name: "evidence/past-the-cap-records-the-head-alone", Spec: "§4.4 the same when the record does not yet hold the head: it records the head without the evidence, and writes are held",
		Stored: held, Steps: g.open(cancel(unslotted.served()),
			g.shows(listed, b).with(func(w *Want) { w.Code, w.Intents, w.Held, w.Appends = TooManyCancelled, outcome(IntentKeep), true, 1 }))})

	// An intermediate entry drops an evidence item and a later one restores it.
	items := []vaultclient.SeenEvidence{{Vault: g.vaultID(), Kind: vaultclient.EvidenceHead, Digest: digest("head")}}
	drop, err := g.newRecordWith([]vaultclient.SeenSlot{g.slot(p, 0, "")}, items, false)
	if err != nil {
		return err
	}
	pin := drop.pin(0, 0)
	for _, keep := range [][]vaultclient.SeenEvidence{nil, items} {
		e := drop.entryAfter([]vaultclient.SeenSlot{g.slot(p, 0, "")})
		e.Evidence = keep
		if err := drop.forge(e, 0); err != nil {
			return err
		}
	}
	g.add(Scenario{Name: "record/intermediate-entry-drops-evidence", Spec: "§10 an intermediate entry drops an evidence item and a later one restores it",
		Steps: g.open(withSeen(g.honest(g.full), drop.served()), refusal(SeenRefused, &p))})
	g.add(Scenario{Name: "record/evidence-drop-after-the-pin", Spec: "§10 a device pinned before the evidence drop refuses",
		Stored: State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: pin},
		Steps:  g.open(withSeen(g.honest(g.full), drop.served()), refusal(SeenRefused, &p))})
	return nil
}

// heldAtTheCap: device A's cancellation meets the record's evidence cap, so A records the
// vault's hold in place of the evidence, never the head alone. Device B has neither A's intent nor
// its evidence; it refuses every feed past the held head, A's cancelled write at its own position
// or at another, and shows the held head read-only. A refuses the write from its own list.
func (g *generator) heldAtTheCap(held State, capped *seenChain, atCap Want) error {
	b := g.b
	served := withSeen(g.honest(g.full[:4]), capped.served())
	served.Cancel = map[string]string{g.intent.ID: vaultclient.CancelCancelled}
	for _, c := range []struct {
		name, spec string
		second     State
	}{
		{"evidence/held-at-the-cap-two-devices", "§4.4 A's evidence meets the cap, so the record holds the vault: B refuses A's cancelled write at its position or another, and shows the held head read-only",
			State{MembershipPin: &g.membership, FeedPin: &b}},
		{"evidence/held-at-the-cap-cleared-profile", "§4.4 the same for B with a cleared profile and no floor", State{}},
	} {
		g.add(Scenario{Name: c.name, Spec: c.spec, Stored: held, Second: g.peer(c.second), Steps: []Step{
			{Action: ActionOpen, Served: served, Want: atCap},
			{Action: ActionOpen, Device: 1, Served: g.carried(g.full), Want: refusal(PastHold, &b)},
			{Action: ActionOpen, Device: 1, Served: g.carried(g.moved), Want: refusal(PastHold, &b)},
			{Action: ActionOpen, Device: 1, Served: g.carried(g.full[:4]), Want: g.shows(c.second, b).with(func(w *Want) { w.Code, w.Held = VaultHeld, true })},
			{Action: ActionOpen, Served: g.carried(g.full), Want: refusal(CancelledSaved, &b)},
		}})
	}
	return nil
}

// refusedReplay is the council's attack on a write KyDrive refused (a crafted 409): device A's
// intent is for the version 2 write on B, but the feed A verifies holds another version 2 there
// (the fork), so the write's place is taken. A still cancels it and publishes its evidence: a
// place taken in the feed one device verified is not proof across restores and fresh devices.
// KyDrive then restores from a backup to before that place, restarts into a new epoch, and serves
// the refused write there to a fresh profile, whose user accepts the restored copy. That device
// refuses the feed from the record's evidence alone. The control runs the same fresh open
// against a record without the evidence and shows the write, so the evidence is what refuses it.
func (g *generator) refusedReplay(held, afterCancel State, outcome func(string) map[string]string) error {
	forkHead := g.headOf(g.fork)
	restart, err := g.restart(g.restored, forkHead, 1, nil)
	if err != nil {
		return err
	}
	rewound := join(g.restored, []vault.FeedEntry{restart, g.write})
	witness := g.witnessed(rewound, map[int64]vault.Head{0: forkHead})
	ackHash := restartLink(g.mlog(), *restart.Restart)
	cancel := withSeen(g.honest(g.fork), g.recB.served())
	cancel.Cancel = map[string]string{g.intent.ID: vaultclient.CancelCancelled}
	replay := func(seen *SeenServed) Served { return withSeen(g.served(rewound, witness), seen) }
	carried := g.noRecord()
	carried.FromPrevious = true
	g.add(Scenario{Name: "evidence/refused-write-replayed-after-a-rewind", Spec: "§4.4 a write refused with a 409 whose place the verified feed took is still cancelled with evidence; KyDrive rewinds past that place and serves it to a fresh profile, which refuses it from the record",
		Stored: held, Second: g.peer(State{}), Steps: []Step{
			{Action: ActionOpen, Served: cancel, Want: g.shows(afterCancel, forkHead).with(func(w *Want) { w.Intents, w.Appends = outcome(IntentCancelled), 1 })},
			{Action: ActionOpen, Device: 1, Acknowledge: true, Served: replay(carried), Want: refusal(CancelledSaved, &forkHead)},
		}})
	noEvidence, err := g.recordAt(forkHead, 0, "")
	if err != nil {
		return err
	}
	shown := g.headOf(rewound)
	g.add(Scenario{Name: "evidence/control-rewound-replay-without-evidence", Spec: "§4.4 control for the scenario above: without the evidence, the fresh profile that accepts the restored copy shows the replayed write",
		Steps: []Step{
			{Action: ActionOpen, Served: replay(noEvidence.served()), Want: refusal(AckRequired, &forkHead).with(func(w *Want) { w.Ack = ackHash })},
			{Action: ActionOpen, Acknowledge: true, Served: replay(noEvidence.served()),
				Want: g.shows(State{Acks: []string{ackHash}}, shown).with(func(w *Want) { w.Appends = 1 })},
		}})
	return nil
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
