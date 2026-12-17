package vaulttest

import (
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
	for _, add := range []func() error{g.feed, g.record, g.restore, g.caps, g.intents, g.cancelled} {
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
	out                  []Scenario
	intent               vaultclient.WriteIntent
	pinned, mgrPin       State
}

func newGenerator(now time.Time) (*generator, error) {
	w, err := newWorld(now)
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
	return g, nil
}

func (g *generator) add(sc Scenario) {
	if sc.Config.User == "" {
		sc.Config = g.config(editorUser)
	}
	g.out = append(g.out, sc)
}

func (g *generator) open(served Served, want Want) []Step {
	return []Step{{Action: ActionOpen, Served: served, Want: want}}
}

// witnessed is a witness holding entries, with the overrides for some epochs.
func (g *generator) witnessed(entries []vault.FeedEntry, override map[int64]vault.Head) map[int64]vault.Head {
	h := g.heads(entries)
	for e, head := range override {
		h[e] = head
	}
	return h
}

func ok(head vault.Head) Want { return Want{Code: OK, Head: &head} }

func refusal(code string) Want { return Want{Code: code} }

func (g *generator) feed() error {
	p, b := g.p, g.b
	fresh := ok(p)
	fresh.Reduced = true
	g.add(Scenario{Name: "feed/first-open", Spec: "§4.5 a first open with no record is reduced assurance",
		Steps: g.open(g.honest(g.full), withStored(fresh, State{FeedPin: &p}))})
	g.add(Scenario{Name: "feed/pinned-open", Spec: "§2 honest feed", Stored: g.pinned,
		Steps: g.open(g.honest(g.full), ok(p))})
	// KyDrive and the feed witness rolled back together (R4): only the device's pin refuses.
	g.add(Scenario{Name: "feed/tree-rollback", Spec: "R2/R4 a dropped statement", Stored: State{MembershipPin: &g.membership, FeedPin: &b},
		Steps: g.open(g.honest(g.full[:3]), withStored(refusal(RolledBack), State{FeedPin: &b}))})
	g.add(Scenario{Name: "feed/file-rollback", Spec: "R2/R4 a dropped manifest", Stored: g.pinned,
		Steps: g.open(g.honest(g.full[:4]), withStored(refusal(RolledBack), State{FeedPin: &p}))})
	g.add(Scenario{Name: "feed/witness-ahead", Spec: "R2 a fresh device behind the witness",
		Steps: g.open(g.served(g.full[:4], g.heads(g.full)), refusal(Behind))})
	g.add(Scenario{Name: "feed/fork-at-pin", Spec: "§4.3 the same sequence with another hash", Stored: g.pinned,
		Steps: g.open(g.honest(g.fork), refusal(Forked))})
	g.add(Scenario{Name: "feed/missing-restart", Spec: "R2 a restart the feed withholds (NextUnknown)",
		Steps: g.open(g.served(g.restored, g.knows(g.heads(g.restored), 1)), refusal(RolledBack))})
	covered := g.headOf(g.covered)
	g.add(Scenario{Name: "feed/restart-covers-pin", Spec: "R1 a restart covering the pin", Stored: g.pinned,
		Steps: g.open(g.served(g.covered, g.witnessed(g.covered, map[int64]vault.Head{0: p})), withStored(ok(covered), State{FeedPin: &covered}))})
	g.add(Scenario{Name: "feed/restart-short-of-pin", Spec: "R1 a restart that does not cover the pin", Stored: g.pinned,
		Steps: g.open(g.served(g.short, g.witnessed(g.short, map[int64]vault.Head{0: b})), refusal(RolledBack))})
	g.add(Scenario{Name: "feed/skipped-epochs", Spec: "§5.3 epochs a restart skips are lost whole", Stored: g.pinned,
		Steps: g.open(g.served(g.skip, g.witnessed(g.skip, map[int64]vault.Head{0: p})), ok(g.headOf(g.skip)))})
	later := vault.Head{Log: vault.FeedLog(g.mlog(), 3), Sequence: 2, Hash: digest("later")}
	g.add(Scenario{Name: "feed/floor-in-unreached-epoch", Spec: "§4.3 an epoch the served restart chain does not reach",
		Stored: State{MembershipPin: &g.membership, FeedPin: &later}, Steps: g.open(g.honest(g.full), refusal(RolledBack))})
	return nil
}

func withStored(w Want, s State) Want {
	w.Stored = &s
	return w
}

func withSeen(s Served, seen *SeenServed) Served {
	s.Seen = seen
	return s
}

func (g *generator) record() error {
	p, b := g.p, g.b
	// The editor's record: B, then P, then P again (another device's append).
	chain, err := g.startSeen([]vaultclient.SeenSlot{g.slot(b, 0, "")}, false)
	if err != nil {
		return err
	}
	for range 2 {
		if err := chain.append([]vaultclient.SeenSlot{g.slot(p, 0, "")}); err != nil {
			return err
		}
	}
	g.add(Scenario{Name: "record/holds-the-head", Spec: "§4.4 publish before display: the record holds the head",
		Steps: g.open(withSeen(g.honest(g.full), chain.all()), withStored(ok(p), State{FeedPin: &p, SeenPin: chain.pin(2)}))})
	g.add(Scenario{Name: "record/slot-past-the-feed", Spec: "R5 another device saw a newer head than KyDrive and its witness serve",
		Steps: g.open(withSeen(g.honest(g.full[:4]), chain.all()), withStored(refusal(RolledBack), State{}))})
	g.add(Scenario{Name: "record/replayed-older-entry", Spec: "§10 KyIdentity replays an older entry; the witness head does not match",
		Steps: g.open(withSeen(g.honest(g.full), chain.served(chain.links[:2], 2, 0)), refusal(SeenBehind))})
	g.add(Scenario{Name: "record/rolled-back-with-its-witness", Spec: "R8 KyIdentity and the seen-heads witness restored, device pinned",
		Stored: State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: chain.pin(2)},
		Steps:  g.open(withSeen(g.honest(g.full), chain.served(chain.links[:2], 1, 0)), refusal(SeenRefused))})
	// The record is unavailable and the device holds a record pin: a newer served head stays
	// closed, even when KyDrive and its witness agree on it; the recorded head opens.
	g.add(Scenario{Name: "record/unavailable-newer-head", Spec: "§4.4 the record cannot be read: nothing newer than the last recorded head",
		Stored: State{MembershipPin: &g.membership, FeedPin: &b, SeenPin: chain.pin(0)},
		Steps:  g.open(g.honest(g.full), withStored(refusal(SeenRefused), State{FeedPin: &b}))})
	g.add(Scenario{Name: "record/unavailable-recorded-head", Spec: "§4.4 an outage with an equal recorded pin opens",
		Stored: State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: chain.pin(2)},
		Steps:  g.open(g.honest(g.full), ok(p))})
	g.add(Scenario{Name: "record/unavailable-restore", Spec: "§4.4 no restart is signed without the record", Config: g.config(managerUser),
		Stored: State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: chain.pin(2)},
		Steps:  []Step{{Action: ActionRestore, Served: g.served(g.restored, map[int64]vault.Head{0: p}), Want: refusal(SeenRefused)}}})
	forkedPin := chain.pin(1)
	forkedPin.Head.Hash = digest("forked record")
	g.add(Scenario{Name: "record/forked-record-pin", Spec: "§4.2 a record that forks from the device's record pin",
		Stored: State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: forkedPin},
		Steps:  g.open(withSeen(g.honest(g.full), chain.all()), refusal(SeenRefused))})
	gap := []vaultclient.SeenLink{chain.links[0], chain.links[2]}
	g.add(Scenario{Name: "record/gap-in-compacted-log", Spec: "§4.2 a device served a gap refuses",
		Stored: State{MembershipPin: &g.membership, FeedPin: &p, SeenPin: chain.pin(0)},
		Steps:  g.open(withSeen(g.honest(g.full), chain.served(gap, 2, 0)), refusal(SeenRefused))})

	forked, err := g.startSeen([]vaultclient.SeenSlot{g.slot(vault.Head{Log: p.Log, Sequence: p.Sequence, Hash: digest("fork")}, 0, "")}, false)
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "record/forked-slot", Spec: "§4.3 a record slot at a held position with another hash",
		Steps: g.open(withSeen(g.honest(g.full), forked.all()), refusal(Forked))})

	reduced := ok(p)
	reduced.Reduced = true
	otherLog := digest("membership")
	other := vaultclient.SeenSlot{Vault: uuid.NewString(), Membership: vault.Head{Log: otherLog, Sequence: 2, Hash: digest("m")},
		Feed: vault.Head{Log: vault.FeedLog(otherLog, 0), Sequence: 2, Hash: digest("f")}}
	noSlot, err := g.startSeen([]vaultclient.SeenSlot{other}, false)
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "record/no-slot", Spec: "§4.5 reduced assurance: the record has no slot",
		Steps: g.open(withSeen(g.honest(g.full), noSlot.all()), reduced)})
	none, err := g.startSeen([]vaultclient.SeenSlot{g.slot(p, 0, "")}, true)
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "record/no-continuity", Spec: "§4.5 reduced assurance: continuity none",
		Steps: g.open(withSeen(g.honest(g.full), none.all()), reduced)})
	g.add(Scenario{Name: "record/witness-restored", Spec: "§4.5 reduced assurance: the seen-heads witness restored after the head",
		Steps: g.open(withSeen(g.honest(g.full), chain.served(chain.links, 2, g.now.Add(-time.Hour).UnixMilli())), reduced)})
	g.add(Scenario{Name: "record/witness-restored-pinned", Spec: "§4.5 a device with a local floor uses it", Stored: g.pinned,
		Steps: g.open(withSeen(g.honest(g.full), chain.served(chain.links, 2, g.now.Add(-time.Hour).UnixMilli())), ok(p))})
	older, err := g.startSeen([]vaultclient.SeenSlot{g.slot(b, 0, "")}, false)
	if err != nil {
		return err
	}
	g.add(Scenario{Name: "record/older-slot", Spec: "§4.3 a record slot the served feed passes is simply older", Stored: g.pinned,
		Steps: g.open(withSeen(g.honest(g.full), older.all()), ok(p))})

	covered := g.headOf(g.covered)
	witness := g.witnessed(g.covered, map[int64]vault.Head{0: p})
	via := vault.Link{Sequence: 2, Previous: vault.FeedLog(g.mlog(), 1), Record: g.coverRestart.Record()}.Hash()
	for _, c := range []struct {
		name, via string
		want      Want
	}{{"record/via-the-served-restart", via, ok(covered)}, {"record/via-another-restart", digest("via"), refusal(Forked)}} {
		rec, err := g.startSeen([]vaultclient.SeenSlot{g.slot(covered, 1, c.via)}, false)
		if err != nil {
			return err
		}
		g.add(Scenario{Name: c.name, Spec: "§4.3 a slot's via must be the served restart", Stored: g.pinned,
			Steps: g.open(withSeen(g.served(g.covered, witness), rec.all()), c.want)})
	}
	// The device's own write is published: the intent stays until a seen-heads checkpoint names
	// an entry holding H, and settling again publishes again.
	intents := map[string]string{g.intent.ID: string(g.intent.Encode())}
	g.add(Scenario{Name: "intent/crash-after-publish", Spec: "§4.4 a crash after the publish",
		Stored: State{MembershipPin: &g.membership, FeedPin: &b, Intents: intents},
		Steps: g.open(withSeen(g.honest(g.full), chain.all()), withStored(Want{Code: OK, Head: &p, Intents: map[string]string{g.intent.ID: IntentPublish}},
			State{FeedPin: &p, Intents: intents}))})
	return nil
}

func (g *generator) restore() error {
	p, h3 := g.p, g.h3
	restoredWitness := g.served(g.restored, map[int64]vault.Head{0: p})
	notice := func(n *vault.RestoreNotice, err error) Served {
		if err != nil {
			panic(err)
		}
		s := g.served(g.restored, map[int64]vault.Head{0: p})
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
	g.add(Scenario{Name: "restore/discard-without-notice", Spec: "§5.2 a discard restart carries no notice", Config: mgr, Stored: g.mgrPin,
		Steps: step(restoredWitness, Want{Code: OK, Restart: restart(vault.NoNotice)})})
	g.add(Scenario{Name: "restore/valid-notice", Spec: "§5.1 a bound notice", Config: mgr, Stored: g.mgrPin,
		Steps: step(notice(valid, nil), Want{Code: OK, Restart: restart(valid.Digest())})})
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
			Steps: step(notice(bad[name]()), refusal(RestoreNotice))})
	}
	// The fresh checkpoint's restored_ms differs from the notice's embedded one.
	stamped := notice(valid, nil)
	stamped.Checkpoints[p.Log] = g.sign(g.witness, p, g.now, hour.UnixMilli())
	g.add(Scenario{Name: "restore/notice-restored-ms-differs", Spec: "§5.1 the fresh checkpoint's restored_ms must equal the notice's",
		Config: mgr, Stored: g.mgrPin, Steps: step(stamped, refusal(RestoreNotice))})

	// A notice reused after its restart: the feed holds the restart, and the next restore names
	// its own From, Lost and Epoch.
	noticed, err := g.restart(g.restored, p, 1, valid)
	if err != nil {
		return err
	}
	after := join(g.restored, []vault.FeedEntry{noticed})
	head := g.headOf(after)
	g.add(Scenario{Name: "restore/accepted-restart-opens", Spec: "§5.1 a device whose pin the noticed restart covers opens", Stored: g.pinned,
		Steps: g.open(g.served(after, g.witnessed(after, map[int64]vault.Head{0: p})), ok(head))})
	lost := vault.Head{Log: head.Log, Sequence: head.Sequence + 1, Hash: digest("lost")}
	reuse := g.served(after, g.witnessed(after, map[int64]vault.Head{0: p, 1: lost}))
	reuse.Notice = valid
	g.add(Scenario{Name: "restore/notice-reused-after-its-restart", Spec: "§5.1 a notice is single use", Config: mgr,
		Stored: State{MembershipPin: &g.membership, FeedPin: &lost}, Steps: step(reuse, refusal(RestoreNotice))})
	// A manager whose own floor is past the witness's head, with no restored_ms: not covered.
	past := vault.Head{Log: p.Log, Sequence: p.Sequence + 1, Hash: digest("past")}
	g.add(Scenario{Name: "restore/floor-past-the-witness", Spec: "§5.3 every floor must be covered", Config: mgr,
		Stored: State{MembershipPin: &g.membership, FeedPin: &past}, Steps: step(restoredWitness, refusal(RestoreNotCovered))})
	return nil
}

func (g *generator) caps() error {
	p, h3 := g.p, g.h3
	mgr := g.config(managerUser)
	step := func(s Served, want Want) []Step { return []Step{{Action: ActionRestore, Served: s, Want: want}} }
	witness := map[int64]vault.Head{0: p}
	g.add(Scenario{Name: "caps/64-epochs-ahead", Spec: "§5.3 exactly 64 epochs accepted", Config: mgr, Stored: g.mgrPin,
		Steps: step(g.served(g.restored, g.knows(witness, span(1, 63)...)), Want{Code: OK, Restart: &vault.FeedRestart{From: h3, Lost: p, Epoch: 64, Notice: vault.NoNotice}})})
	g.add(Scenario{Name: "caps/65-epochs-ahead", Spec: "§5.3 65 refused", Config: mgr, Stored: g.mgrPin,
		Steps: step(g.served(g.restored, g.knows(witness, span(1, 64)...)), refusal(RestoreEpochCap))})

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
		Steps: step(g.served(chain, g.knows(held, span(193, 255)...)), refusal(RestoreEpochCap))})
	return nil
}

func (g *generator) intents() error {
	p, b := g.p, g.b
	id, text := g.intent.ID, string(g.intent.Encode())
	held := State{MembershipPin: &g.membership, FeedPin: &b, Intents: map[string]string{id: text}}
	cancel := func(s Served, answer string) Served {
		s.Cancel = map[string]string{id: answer}
		return s
	}
	afterCancel := State{FeedPin: &b, CancelledRecorded: 1}
	g.add(Scenario{Name: "intent/crash-before-save", Spec: "§4.4 a crash before the intent is saved: nothing was sent",
		Stored: State{MembershipPin: &g.membership, FeedPin: &b}, Steps: g.open(g.honest(g.full[:4]), withStored(ok(b), State{FeedPin: &b}))})
	g.add(Scenario{Name: "intent/delayed-commit", Spec: "§10 TestVaultWriteIntentDelayedCommit (a) and (c); TestCancelledRecordsOutlivePrune",
		Stored: held, Steps: []Step{
			{Action: ActionOpen, Served: cancel(g.honest(g.full[:4]), vaultclient.CancelCancelled),
				Want: withStored(Want{Code: OK, Head: &b, Intents: map[string]string{id: IntentCancelled}}, afterCancel)},
			// The released write commits anyway, at its own position, then after another entry.
			{Action: ActionOpen, Served: g.honest(g.full), Want: withStored(refusal(CancelledSaved), afterCancel)},
			{Action: ActionOpen, Served: g.honest(g.moved), Want: withStored(refusal(CancelledSaved), afterCancel)},
			// Other writes on B still open.
			{Action: ActionOpen, Served: g.honest(g.legit), Want: withStored(ok(g.headOf(g.legit)), State{FeedPin: ptr(g.headOf(g.legit)), CancelledRecorded: 1})},
		}})
	g.add(Scenario{Name: "intent/committed-before-cancel", Spec: "§10 TestVaultWriteIntentDelayedCommit (b): the feed holds H, so publish",
		Stored: held, Steps: g.open(cancel(g.honest(g.full), vaultclient.CancelCommitted),
			withStored(Want{Code: OK, Head: &p, Intents: map[string]string{id: IntentPublish}}, State{FeedPin: &p, Intents: held.Intents}))})
	g.add(Scenario{Name: "intent/committed-not-yet-served", Spec: "§4.4 a committed answer with a feed still at B keeps the intent",
		Stored: held, Steps: g.open(cancel(g.honest(g.full[:4]), vaultclient.CancelCommitted),
			withStored(Want{Code: OK, Head: &b, Intents: map[string]string{id: IntentKeep}}, held))})
	g.add(Scenario{Name: "intent/expired-not-held", Spec: "§4.4 expired and not in the feed is cancelled", Stored: held,
		Steps: g.open(cancel(g.honest(g.full[:4]), vaultclient.CancelExpired),
			withStored(Want{Code: OK, Head: &b, Intents: map[string]string{id: IntentCancelled}}, afterCancel))})
	g.add(Scenario{Name: "intent/expired-held", Spec: "§4.4 expired and in the feed is published", Stored: held,
		Steps: g.open(cancel(g.honest(g.full), vaultclient.CancelExpired),
			withStored(Want{Code: OK, Head: &p, Intents: map[string]string{id: IntentPublish}}, State{FeedPin: &p, Intents: held.Intents}))})
	g.add(Scenario{Name: "intent/no-answer", Spec: "§4.4 no answer keeps the intent; a feed still at B never clears it", Stored: held,
		Steps: g.open(g.honest(g.full[:4]), withStored(Want{Code: OK, Head: &b, Intents: map[string]string{id: IntentKeep}}, held))})
	g.add(Scenario{Name: "intent/crash-after-commit", Spec: "§4.4 a crash after the commit, response lost", Stored: held,
		Steps: g.open(g.honest(g.full), withStored(Want{Code: OK, Head: &p, Intents: map[string]string{id: IntentPublish}}, State{FeedPin: &p, Intents: held.Intents}))})

	damaged := map[string]map[string]string{
		"intent/damaged-truncated":   {id: text[:len(text)-7]},
		"intent/damaged-zero-bytes":  {id: ""},
		"intent/damaged-another-key": {id[:12] + "0123456789abcdef0123": text},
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
		s := State{MembershipPin: &g.membership, FeedPin: &b, Intents: damaged[name]}
		g.add(Scenario{Name: name, Spec: "§4.4 a damaged intent closes the vault", Stored: s,
			Steps: g.open(g.honest(g.full[:4]), withStored(refusal(IntentDamaged), s))})
	}
	g.add(Scenario{Name: "intent/id-format", Spec: "§4.4 intent_id: 12 hex digits of Unix-ms time, then 80 random bits",
		Steps: []Step{{Action: ActionIntentID, NowMS: g.now.UnixMilli(), Want: Want{Code: OK}},
			{Action: ActionIntentID, NowMS: 1, Want: Want{Code: OK}}}})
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
	old := append(fake(3), mine)
	g.add(Scenario{Name: "cancelled/kept-for-the-vault-lifetime", Spec: "§4.4 the list is never pruned: a write saved long after its cancel is refused",
		Stored: stored(old, false), Steps: g.open(g.honest(g.full), withStored(refusal(CancelledSaved), State{FeedPin: &b, CancelledRecorded: 4}))})
	g.add(Scenario{Name: "cancelled/record-at-another-position", Spec: "§4.4 a listed record at any position is refused",
		Stored: stored(old, false), Steps: g.open(g.honest(g.moved), refusal(CancelledSaved))})
	g.add(Scenario{Name: "cancelled/unrelated-writes-open", Spec: "§4.4 the list refuses only its own heads and records",
		Stored: stored(old, false), Steps: g.open(g.honest(g.legit), ok(g.headOf(g.legit)))})

	answer := func(s Served) Served {
		s.Cancel = map[string]string{id: vaultclient.CancelCancelled}
		return s
	}
	g.add(Scenario{Name: "cancelled/255-then-one-more", Spec: "§4.4 the cap is 256 per vault per device",
		Stored: stored(fake(255), true), Steps: g.open(answer(g.honest(g.full[:4])),
			withStored(Want{Code: OK, Head: &b, Intents: map[string]string{id: IntentCancelled}}, State{FeedPin: &b, CancelledRecorded: 256}))})
	full := stored(fake(256), true)
	g.add(Scenario{Name: "cancelled/257th-keeps-the-vault-held", Spec: "§4.4 overflow keeps the intent and the vault held",
		Stored: full, Steps: g.open(answer(g.honest(g.full[:4])),
			withStored(Want{Code: TooManyCancelled, Intents: map[string]string{id: IntentKeep}}, full))})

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
			c := vaultclient.Cancelled{Vault: g.vaultID(), Writes: fake(257)}
			return State{Cancelled: text(c.Encode()), CancelledRecorded: 257}
		}(),
	}
	for _, name := range sortedKeys(damaged) {
		s := damaged[name]
		s.MembershipPin, s.FeedPin = &g.membership, &b
		g.add(Scenario{Name: name, Spec: "§4.4 a damaged list closes the vault", Stored: s,
			Steps: g.open(g.honest(g.full[:4]), withStored(refusal(CancelledDamaged), State{FeedPin: &b, CancelledRecorded: s.CancelledRecorded}))})
	}
	g.add(Scenario{Name: "cancelled/absent-never-cancelled", Spec: "§4.4 only a device that never cancelled may have no list",
		Stored: State{MembershipPin: &g.membership, FeedPin: &b}, Steps: g.open(g.honest(g.full[:4]), ok(b))})
	return nil
}

func sortedKeys[V any](m map[string]V) []string { return slices.Sorted(maps.Keys(m)) }
