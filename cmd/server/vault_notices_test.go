package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// The restore notice tool drafts a notice only where the witness is ahead, at the first epoch
// it does not know; the offline signer signs only valid unsigned drafts, and the signed batch
// verifies under the deployment's trust.
func TestRestoreNoticeDrafts(t *testing.T) {
	witnessKey, publisher, operator := mustKey(t), mustKey(t), mustKey(t)
	markers := t.TempDir()
	if err := os.Chmod(markers, 0o700); err != nil {
		t.Fatal(err)
	}
	w, err := vault.InitializeWitness(t.Context(), filepath.Join(t.TempDir(), "w.db"), filepath.Join(markers, "marker"), witnessKey, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	// chain gives the witness log anchor plus n links and returns each head by sequence.
	chain := func(anchor vault.Link, n int) map[int64]vault.Head {
		log := anchor.Hash()
		heads := map[int64]vault.Head{1: {Log: log, Sequence: 1, Hash: log}}
		receipts := []vault.Receipt{mustReceipt(t, publisher, log, anchor)}
		prev := log
		for i := 2; i <= n+1; i++ {
			l := vault.Link{Sequence: int64(i), Previous: prev, Record: vault.Digest([]byte{byte(i)})}
			receipts = append(receipts, mustReceipt(t, publisher, log, l))
			prev = l.Hash()
			heads[int64(i)] = vault.Head{Log: log, Sequence: int64(i), Hash: prev}
		}
		if _, err := w.Advance(t.Context(), log, receipts); err != nil {
			t.Fatal(err)
		}
		return heads
	}
	membership, other := vault.Digest([]byte("membership")), vault.Digest([]byte("other membership"))
	epoch0 := chain(vault.FeedAnchor(membership, 0), 4)
	chain(vault.FeedAnchor(membership, 1), 0) // an earlier restart's epoch the witness knows
	level := chain(vault.FeedAnchor(other, 0), 3)
	// A backup from before a restart: the current epoch matches the witness, which also knows
	// epoch 1, lost whole.
	before := vault.Digest([]byte("backup before restart"))
	beforeHeads := chain(vault.FeedAnchor(before, 0), 3)
	chain(vault.FeedAnchor(before, 1), 1)
	// A witness head at KyDrive's sequence with another hash.
	forked := vault.Digest([]byte("forked"))
	forkedHeads := chain(vault.FeedAnchor(forked, 0), 3)
	forkedHead := forkedHeads[4]
	forkedHead.Hash = vault.Digest([]byte("another head"))
	from, lost := epoch0[3], epoch0[5]
	lookup := func(ctx context.Context, log string) (vault.Checkpoint, error) { return w.Current(ctx, log) }
	cfg := &config.Config{Vault: config.VaultConfig{Witness: witnessKey.Public(), Deployment: "krotri-staging", RestoreKeys: []*hybridsig.PublicKey{operator.Public()}}}
	aheadID, levelID, beforeID, forkedID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	fenced := []drive.FencedVaultFeed{
		{Org: drive.DefaultOrg, Vault: aheadID, Membership: membership, Head: from, Epoch: 0},
		{Org: drive.DefaultOrg, Vault: levelID, Membership: other, Head: level[4], Epoch: 0},
		{Org: drive.DefaultOrg, Vault: beforeID, Membership: before, Head: beforeHeads[4], Epoch: 0},
		{Org: drive.DefaultOrg, Vault: forkedID, Membership: forked, Head: forkedHead, Epoch: 0},
	}
	var out bytes.Buffer
	drafts, err := draftNotices(t.Context(), cfg, fenced, lookup, time.Now, &out)
	if err != nil {
		t.Fatal(err)
	}
	if len(drafts) != 2 || drafts[0].Vault != aheadID || drafts[0].From != from || drafts[0].Lost != lost || drafts[0].Epoch != 2 || len(drafts[0].Signature) != 0 {
		t.Fatalf("drafts %+v", drafts)
	}
	// The lost later epoch: nothing of epoch 0 lost (Lost is From), restart into epoch 2.
	if d := drafts[1]; d.Vault != beforeID || d.From != beforeHeads[4] || d.Lost != beforeHeads[4] || d.Epoch != 2 || !d.Valid() {
		t.Fatalf("backup before a restart: %+v", d)
	}
	for _, want := range []string{levelID + ": the witness agrees", beforeID + ": lost nothing of epoch 0 and epochs 1-1 whole", forkedID + ": DIVERGED"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("summary lacks %q:\n%s", want, out.String())
		}
	}
	if drafts[0].Org != drive.DefaultOrg {
		t.Fatalf("draft org %q", drafts[0].Org)
	}
	// A witness that knows every later epoch within the limit: not "agrees", whatever the
	// current epoch shows.
	saturated := vault.Digest([]byte("saturated"))
	satHeads := chain(vault.FeedAnchor(saturated, 0), 2)
	satLookup := func(ctx context.Context, log string) (vault.Checkpoint, error) {
		if log == satHeads[3].Log {
			return w.Current(ctx, log)
		}
		return vault.Checkpoint{}, nil // every later epoch is known
	}
	out.Reset()
	satDrafts, err := draftNotices(t.Context(), cfg, []drive.FencedVaultFeed{{Org: drive.DefaultOrg, Vault: aheadID, Membership: saturated, Head: satHeads[3]}}, satLookup, time.Now, &out)
	if err != nil || len(satDrafts) != 0 || !strings.Contains(out.String(), "no epoch is free") || strings.Contains(out.String(), "agrees") {
		t.Fatalf("saturated epochs: %d drafts, %v\n%s", len(satDrafts), err, out.String())
	}
	dir := t.TempDir()
	if err := writeBatch(filepath.Join(dir, "drafts.json"), drafts); err != nil {
		t.Fatal(err)
	}
	read, err := readBatch(filepath.Join(dir, "drafts.json"))
	if err != nil {
		t.Fatal(err)
	}
	signed, err := signNotices(operator, read)
	if err != nil {
		t.Fatal(err)
	}
	if err := signed[0].VerifyIssued(cfg.Vault.NoticeTrust(), witnessKey.Public()); err != nil {
		t.Fatalf("signed notice: %v", err)
	}
	if _, err := signNotices(operator, signed); err == nil {
		t.Fatal("signed an already signed notice")
	}
	bad := read[0]
	bad.Epoch = vault.MaxFeedEpochs
	if _, err := signNotices(operator, []vault.RestoreNotice{bad}); err == nil {
		t.Fatal("signed an invalid draft")
	}
	// A checkpoint from another witness key stops the listing.
	cfg.Vault.Witness = mustKey(t).Public()
	if _, err := draftNotices(t.Context(), cfg, fenced, lookup, time.Now, &out); err == nil {
		t.Fatal("drafted from a checkpoint that does not verify")
	}
}

func mustKey(t *testing.T) *hybridsig.PrivateKey {
	t.Helper()
	k, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func mustReceipt(t *testing.T, key *hybridsig.PrivateKey, log string, l vault.Link) vault.Receipt {
	t.Helper()
	r, err := vault.SignReceipt(key, log, l)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
