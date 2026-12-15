package api_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

type feedReceipts struct {
	Log      string          `json:"log"`
	Receipts []vault.Receipt `json:"receipts"`
}

func (v *uploadVault) feedReceipts(d *signer, epoch, after int64, want int) feedReceipts {
	v.t.Helper()
	var page feedReceipts
	w := v.call(d, "GET", fmt.Sprintf("/api/vaults/%s/feed/receipts?epoch=%d&after=%d", v.head.Vault, epoch, after), nil, want)
	if want == 200 {
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			v.t.Fatal(err)
		}
	}
	return page
}

// forwardFeed gives the witness every receipt of one epoch past its head, as a device does,
// and returns its checkpoint.
func (v *uploadVault) forwardFeed(d *signer, epoch int64) vault.Checkpoint {
	v.t.Helper()
	log := vault.FeedLog(v.receipts[0].Log, epoch)
	var after int64
	if cp, err := v.witness.Current(v.t.Context(), log); err == nil {
		after = cp.Head.Sequence
	}
	for {
		page := v.feedReceipts(d, epoch, after, 200)
		if page.Log != log {
			v.t.Fatalf("receipts for log %s, want %s", page.Log, log)
		}
		if len(page.Receipts) == 0 {
			break
		}
		if _, err := v.witness.Advance(v.t.Context(), log, page.Receipts); err != nil {
			v.t.Fatalf("witness refused forwarded receipts: %v", err)
		}
		after = page.Receipts[len(page.Receipts)-1].Link.Sequence
	}
	cp, err := v.witness.Current(v.t.Context(), log)
	if err != nil {
		v.t.Fatal(err)
	}
	return cp
}

// feedHead computes the feed log's head from the served feed, as a client does.
func (v *uploadVault) feedHead(d *signer) (vault.Head, int64) {
	v.t.Helper()
	membership := v.receipts[0].Log
	head, epoch := vault.FeedGenesis(membership, 0), int64(0)
	for _, e := range v.feed(d).Entries {
		link, next := vault.FeedLink(membership, epoch, head, e)
		if next != epoch {
			head, epoch = vault.FeedGenesis(membership, next), next
		}
		head.Sequence, head.Hash = link.Sequence, link.Hash()
	}
	return head, epoch
}

// TestVaultFeedRollbackAndRestart: KyDrive serves receipts for the feed log that the real
// witness accepts and that match the head a client computes from the feed. A database taken
// back under the same key serves a shorter feed than the witness holds; the restart route
// takes only a manager's restart for exactly that loss, after which the witness accepts the
// next epoch and devices compute the same head.
func TestVaultFeedRollbackAndRestart(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	// An empty feed is still a log: its anchor.
	if page := v.feedReceipts(v.ed, 0, 0, 200); len(page.Receipts) != 1 || page.Receipts[0].Link != vault.FeedAnchor(v.receipts[0].Log, 0) {
		t.Fatalf("empty feed: %d receipts", len(page.Receipts))
	}
	f := uuid.NewString()
	v.create(vault.FileItem, f, "", "f", 204)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, f, 1, v.seal([]byte("one")))
	snapshot := v.count(`SELECT feed_sequence FROM drive_vaults WHERE id=?`, v.head.Vault)
	restoredHead, _ := v.feedHead(v.ed)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, f, 2, v.seal([]byte("two")))
	v.create(vault.FolderItem, uuid.NewString(), "", "g", 204)

	lost := v.forwardFeed(v.ed, 0)
	if head, _ := v.feedHead(v.ed); lost.Head != head {
		t.Fatalf("witness head %+v, client head %+v", lost.Head, head)
	}
	v.feedReceipts(v.ed, 1, 0, 404) // no restart yet

	// The database goes back to the snapshot under the same publisher key.
	db := testdb.Open(t, v.cfg.Database)
	for _, q := range []string{`DELETE FROM drive_vault_feed WHERE vault_id=? AND seq>?`, `UPDATE drive_vaults SET feed_sequence=? WHERE id=?`} {
		args := []any{v.head.Vault, snapshot}
		if q[0] == 'U' {
			args = []any{snapshot, v.head.Vault}
		}
		if _, err := db.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatal(err)
		}
	}
	head, _ := v.feedHead(v.ed)
	if head != restoredHead || head.Sequence >= lost.Head.Sequence {
		t.Fatalf("restored head %+v, witness %+v", head, lost.Head)
	}
	if cp := v.forwardFeed(v.ed, 0); cp.Head != lost.Head {
		t.Fatalf("forwarding the restored feed moved the witness: %+v", cp.Head)
	}

	restart := func(user string, from, lostHead vault.Head) vault.FeedRestart {
		key := v.mgrKey
		if user != "usr_upmgr" {
			key = v.edKey
		}
		r, err := vault.FeedRestart{Document: vault.Document{Org: drive.DefaultOrg, Vault: v.head.Vault, File: v.head.Vault,
			Generation: v.head.State.Generation, Head: v.cp.Head, Signer: user}, From: from, Lost: lostHead}.Sign(key)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	post := func(d *signer, r vault.FeedRestart, feed vault.Checkpoint, want int) {
		t.Helper()
		v.call(d, "POST", "/api/vaults/"+v.head.Vault+"/feed/restart", vaultJSON(map[string]any{"restart": r, "checkpoint": v.cp, "feed_checkpoint": feed}), want)
	}
	post(v.ed, restart("usr_upzed", head, lost.Head), lost, 403) // an editor
	stale := head
	stale.Sequence--
	post(v.mgrA, restart("usr_upmgr", stale, lost.Head), lost, 409) // From is not the feed's head
	forged := lost.Head
	forged.Hash = vault.Digest([]byte("other"))
	post(v.mgrA, restart("usr_upmgr", head, forged), lost, 409) // Lost is not the witness's head
	post(v.mgrB, restart("usr_upmgr", head, lost.Head), lost, 204)

	after, epoch := v.feedHead(v.ed)
	if epoch != 1 || after.Log != vault.FeedLog(v.receipts[0].Log, 1) || after.Sequence != 2 {
		t.Fatalf("head after restart %+v epoch %d", after, epoch)
	}
	if cp := v.forwardFeed(v.ed, 1); cp.Head != after {
		t.Fatalf("witness took %+v, client %+v", cp.Head, after)
	}
	if cp := v.forwardFeed(v.ed, 0); cp.Head != lost.Head {
		t.Fatalf("closed epoch moved: %+v", cp.Head)
	}
	v.feedReceipts(v.ed, 2, 0, 404)
	post(v.mgrA, restart("usr_upmgr", head, lost.Head), lost, 409) // a second restart from the same head

	// The feed goes on in the new epoch, and its receipts extend the witness's head.
	// (The test took back only the feed rows, so the tree head is the server's own.)
	v.tree = v.snapshot(v.ed).Tree
	g := uuid.NewString()
	v.create(vault.FileItem, g, "", "g2", 204)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, g, 1, v.seal([]byte("new")))
	next, _ := v.feedHead(v.ed)
	if cp := v.forwardFeed(v.ed, 1); cp.Head != next || next.Sequence != 4 {
		t.Fatalf("witness %+v, client %+v", cp.Head, next)
	}
}
