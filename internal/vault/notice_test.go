package vault

import (
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

// The v2 restart and the restore notice are wire contracts like the feed log (feed_test.go):
// every value was computed independently in Python from compact JSON in Go's field order.
func TestRestartV2AndNoticeVectors(t *testing.T) {
	membership := strings.Repeat("ab", 32)
	org, id := "8f2c1a4e-5b6d-4e7f-8a9b-0c1d2e3f4a5b", "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
	log := FeedLog(membership, 0)
	from := Head{Log: log, Sequence: 3, Hash: strings.Repeat("03", 32)}
	lost := Head{Log: log, Sequence: 5, Hash: strings.Repeat("04", 32)}
	n := RestoreNotice{RestoreID: strings.Repeat("0f", 16), Deployment: "krotri-staging", Org: org, Vault: id, From: from, Lost: lost, Epoch: 1,
		Checkpoint: Checkpoint{Head: lost, IssuedMS: 1765000000000, RestoredMS: 1764000000000, Signature: []byte{7, 8}},
		ExpiresMS:  1765000000000 + MaxNoticeLifetime.Milliseconds(), Signature: []byte{9}}
	r := FeedRestart{Document: Document{Org: org, Vault: id, File: id, Generation: 1,
		Head: Head{Log: membership, Sequence: 2, Hash: strings.Repeat("cd", 32)}, Signer: "usr_a"},
		From: from, Lost: lost, Epoch: 1, Notice: n.Digest(), Signature: []byte{6}}
	discard := r
	discard.Notice = NoNotice
	for name, c := range map[string]struct{ got, want string }{
		"notice digest":     {n.Digest(), "f092155c8cb5503c3211844f19fb4fe67a6aab127d7db59075455cdf9109d08f"},
		"v2 restart record": {FeedEntry{Restart: &r}.Record(), "d0109643fda53bd31e7f3766de90b9cf651c00906030ebe406307ec5b39d597c"},
		"v2 discard record": {FeedEntry{Restart: &discard}.Record(), "5ceb940d907d73ad5c530c2c8eb52ec89131f0dc23ac8ac01a3278edf425884e"},
	} {
		if c.got != c.want {
			t.Errorf("%s = %s, want %s", name, c.got, c.want)
		}
	}
	if !n.Binds(r) || n.Binds(discard) || !r.Noticed() || discard.Noticed() {
		t.Fatal("notice binding")
	}
}

// A v1 restart keeps its domain and bytes; a v2 restart signs under its own domain, and its
// Notice is signed: changing it, or dropping it to read as v1, fails verification.
func TestFeedRestartV2Signature(t *testing.T) {
	key := must(hybridsig.Generate())
	membership := strings.Repeat("ab", 32)
	id := "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
	log := FeedLog(membership, 0)
	r := FeedRestart{Document: Document{Org: "8f2c1a4e-5b6d-4e7f-8a9b-0c1d2e3f4a5b", Vault: id, File: id, Generation: 1,
		Head: Head{Log: membership, Sequence: 1, Hash: membership}, Signer: "usr_a"},
		From: Head{Log: log, Sequence: 3, Hash: strings.Repeat("03", 32)}, Lost: Head{Log: log, Sequence: 5, Hash: strings.Repeat("04", 32)}, Epoch: 1}
	v1 := must(r.Sign(key))
	r.Notice = strings.Repeat("aa", 32)
	v2 := must(r.Sign(key))
	if v1.Verify(key.Public()) != nil || v2.Verify(key.Public()) != nil {
		t.Fatal("valid restart refused")
	}
	for name, bad := range map[string]FeedRestart{
		"notice changed": func() FeedRestart { b := v2; b.Notice = NoNotice; return b }(),
		"notice dropped": func() FeedRestart { b := v2; b.Notice = ""; return b }(),
		"notice added":   func() FeedRestart { b := v1; b.Notice = NoNotice; return b }(),
		"bad notice":     func() FeedRestart { b := r; b.Notice = "AA"; return must(b.Sign(key)) }(),
	} {
		if bad.Verify(key.Public()) == nil {
			t.Errorf("%s still verified", name)
		}
	}
}

// At most MaxFeedEpochSkip epochs per restart and MaxFeedEpochs per vault.
func TestFeedRestartEpochCaps(t *testing.T) {
	for _, c := range []struct {
		from, to int64
		ok       bool
	}{{0, 64, true}, {0, 65, false}, {191, 255, true}, {200, 255, true}, {200, 256, false}, {255, 256, false}, {255, 300, false}} {
		if got := (FeedRestart{Epoch: c.to}).WithinCaps(c.from); got != c.ok {
			t.Errorf("restart from epoch %d to %d: %v", c.from, c.to, got)
		}
	}
}

type noticeFixture struct {
	operator, witness *hybridsig.PrivateKey
	trust             NoticeTrust
	notice            RestoreNotice
	restart           FeedRestart
	fresh             Checkpoint
	now               time.Time
}

func signCheckpoint(key *hybridsig.PrivateKey, head Head, issued time.Time, restored int64) Checkpoint {
	c := Checkpoint{Head: head, IssuedMS: issued.UnixMilli(), RestoredMS: restored}
	c.Signature = must(key.Sign(checkpointDomain, c.message()))
	return c
}

func newNoticeFixture(t *testing.T) noticeFixture {
	t.Helper()
	f := noticeFixture{operator: must(hybridsig.Generate()), witness: must(hybridsig.Generate()), now: time.Now()}
	f.trust = NoticeTrust{Deployment: "krotri-staging", Keys: []*hybridsig.PublicKey{must(hybridsig.Generate()).Public(), f.operator.Public()}}
	membership := strings.Repeat("ab", 32)
	id := "1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d"
	log := FeedLog(membership, 0)
	from := Head{Log: log, Sequence: 3, Hash: strings.Repeat("03", 32)}
	lost := Head{Log: log, Sequence: 5, Hash: strings.Repeat("04", 32)}
	embedded := signCheckpoint(f.witness, lost, f.now.Add(-48*time.Hour), 0)
	f.notice = must(RestoreNotice{RestoreID: strings.Repeat("1e", 16), Deployment: "krotri-staging", Org: "8f2c1a4e-5b6d-4e7f-8a9b-0c1d2e3f4a5b", Vault: id, From: from, Lost: lost, Epoch: 1,
		Checkpoint: embedded, ExpiresMS: embedded.IssuedMS + MaxNoticeLifetime.Milliseconds()}.Sign(f.operator))
	f.restart = FeedRestart{Document: Document{Org: "8f2c1a4e-5b6d-4e7f-8a9b-0c1d2e3f4a5b", Vault: id, File: id, Generation: 1,
		Head: Head{Log: membership, Sequence: 1, Hash: membership}, Signer: "usr_a"}, From: from, Lost: lost, Epoch: 1, Notice: f.notice.Digest()}
	f.fresh = signCheckpoint(f.witness, lost, f.now.Add(-time.Minute), 0)
	return f
}

func (f noticeFixture) verify() error {
	return VerifyRestoreNotice(f.notice, f.restart, f.trust, f.witness.Public(), f.fresh, f.now)
}

// Every acceptance check of §5.1 refuses on its own; a notice is single use because it binds
// one vault, one restored head and one epoch.
func TestRestoreNoticeChecks(t *testing.T) {
	if err := newNoticeFixture(t).verify(); err != nil {
		t.Fatalf("valid notice refused: %v", err)
	}
	other := strings.Repeat("05", 32)
	for name, change := range map[string]func(*noticeFixture){
		// The restart must equal the notice exactly.
		"restart vault": func(f *noticeFixture) {
			f.restart.Vault, f.restart.File = "9e8d7c6b-5a4f-4e3d-8c2b-1a0f9e8d7c6b", "9e8d7c6b-5a4f-4e3d-8c2b-1a0f9e8d7c6b"
		},
		"restart from":    func(f *noticeFixture) { f.restart.From.Sequence = 4; f.restart.From.Hash = other },
		"restart lost":    func(f *noticeFixture) { f.restart.Lost.Sequence = 6 },
		"restart epoch":   func(f *noticeFixture) { f.restart.Epoch = 2 },
		"restart org":     func(f *noticeFixture) { f.restart.Org = "9e8d7c6b-5a4f-4e3d-8c2b-1a0f9e8d7c6b" },
		"no digest":       func(f *noticeFixture) { f.restart.Notice = NoNotice },
		"another notice":  func(f *noticeFixture) { f.restart.Notice = other },
		"deployment":      func(f *noticeFixture) { f.trust.Deployment = "krotri-production" },
		"unknown key":     func(f *noticeFixture) { f.trust.Keys = f.trust.Keys[:1] },
		"no keys":         func(f *noticeFixture) { f.trust.Keys = nil },
		"three keys":      func(f *noticeFixture) { f.trust.Keys = append(f.trust.Keys, f.trust.Keys[0]) },
		"tampered notice": func(f *noticeFixture) { f.notice.Epoch = 2; f.restart.Epoch = 2; f.restart.Notice = f.notice.Digest() },
		// The embedded checkpoint must verify and name Lost.
		"embedded forged": func(f *noticeFixture) {
			f.notice.Checkpoint = signCheckpoint(must(hybridsig.Generate()), f.notice.Lost, time.UnixMilli(f.notice.Checkpoint.IssuedMS), 0)
		},
		// The fresh checkpoint must be fresh, name Lost, match restored_ms, and be in the window.
		"fresh stale": func(f *noticeFixture) {
			f.fresh = signCheckpoint(f.witness, f.notice.Lost, f.now.Add(-10*time.Minute), 0)
		},
		"fresh other head": func(f *noticeFixture) {
			f.fresh = signCheckpoint(f.witness, Head{Log: f.notice.Lost.Log, Sequence: 6, Hash: other}, f.now, 0)
		},
		"fresh restored_ms": func(f *noticeFixture) { f.fresh = signCheckpoint(f.witness, f.notice.Lost, f.now, f.now.UnixMilli()) },
		"fresh before":      func(f *noticeFixture) { f.now = time.UnixMilli(f.notice.Checkpoint.IssuedMS).Add(-time.Minute) },
		"clock slow": func(f *noticeFixture) {
			f.fresh = signCheckpoint(f.witness, f.notice.Lost, f.now.Add(3*time.Minute), 0)
		},
	} {
		f := newNoticeFixture(t)
		change(&f)
		if f.verify() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Re-signed notices: shape and lifetime.
	for name, change := range map[string]func(*RestoreNotice){
		"expired by witness time": func(n *RestoreNotice) { n.ExpiresMS = n.Checkpoint.IssuedMS + time.Hour.Milliseconds() },
		"over 7 days":             func(n *RestoreNotice) { n.ExpiresMS++ },
		"embedded not lost":       func(n *RestoreNotice) { n.Lost.Sequence = 6 },
		"bad restore id":          func(n *RestoreNotice) { n.RestoreID = "x" },
		"epoch past the cap":      func(n *RestoreNotice) { n.Epoch = MaxFeedEpochs },
	} {
		f := newNoticeFixture(t)
		change(&f.notice)
		f.notice = must(f.notice.Sign(f.operator))
		f.restart.Lost, f.restart.Epoch, f.restart.Notice = f.notice.Lost, f.notice.Epoch, f.notice.Digest()
		if f.verify() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A checkpoint issued before expiry is still fresh for minutes after it: the notice expires
	// by the verification time too.
	f := newNoticeFixture(t)
	f.notice.ExpiresMS = f.fresh.IssuedMS + 1
	f.notice = must(f.notice.Sign(f.operator))
	f.restart.Notice = f.notice.Digest()
	if f.now.UnixMilli() < f.notice.ExpiresMS || f.fresh.IssuedMS >= f.notice.ExpiresMS {
		t.Fatal("fixture: the fresh checkpoint must predate expiry and now follow it")
	}
	if f.verify() == nil {
		t.Error("an expired notice accepted with a checkpoint issued before expiry")
	}
	// A reader of the feed later checks only what was issued, not freshness.
	f = newNoticeFixture(t)
	if f.notice.VerifyIssued(f.trust, f.witness.Public()) != nil {
		t.Fatal("issued notice refused")
	}
}

func TestVerifyHistoricalCheckpoint(t *testing.T) {
	key := must(hybridsig.Generate())
	head := Head{Log: strings.Repeat("ab", 32), Sequence: 2, Hash: strings.Repeat("cd", 32)}
	old := signCheckpoint(key, head, time.Now().Add(-30*24*time.Hour), 0)
	if VerifyHistoricalCheckpoint(key.Public(), old, head) != nil {
		t.Fatal("historical checkpoint refused")
	}
	if VerifyCheckpoint(key.Public(), old, head, time.Now()) == nil {
		t.Fatal("old checkpoint accepted as fresh")
	}
	other := head
	other.Sequence = 3
	if VerifyHistoricalCheckpoint(key.Public(), old, other) == nil || VerifyHistoricalCheckpoint(must(hybridsig.Generate()).Public(), old, head) == nil {
		t.Fatal("historical checkpoint with another head or key accepted")
	}
}
