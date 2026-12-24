package api_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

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

type fencedFeedPage struct {
	Restored   bool `json:"restored"`
	Membership bool `json:"membership_restored"`
}

func (v *uploadVault) feedState(d *signer) fencedFeedPage { return v.feedPage(d) }

func (v *uploadVault) feedPage(d *signer) fencedFeedPage {
	v.t.Helper()
	var page fencedFeedPage
	if err := json.Unmarshal(v.call(d, "GET", "/api/vaults/"+v.head.Vault+"/feed", nil, 200).Body.Bytes(), &page); err != nil {
		v.t.Fatal(err)
	}
	return page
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
	// The backup: every vault table's rows, as a capsule holds them.
	db := testdb.Open(t, v.cfg.Database)
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	tables := map[string]string{"drive_vaults": "id", "drive_vault_feed": "vault_id", "drive_vault_versions": "vault_id",
		"drive_vault_file_states": "vault_id", "drive_vault_nonces": "vault_id", "drive_vault_version_purges": "vault_id"}
	for table, key := range tables {
		exec(`CREATE TABLE backup_`+table+` AS SELECT * FROM `+table+` WHERE `+key+`=?`, v.head.Vault)
	}
	restoredHead, _ := v.feedHead(v.ed)
	backupTree := v.tree
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, f, 2, v.seal([]byte("two")))
	v.create(vault.FolderItem, uuid.NewString(), "", "g", 204)

	lost := v.forwardFeed(v.ed, 0)
	if head, _ := v.feedHead(v.ed); lost.Head != head {
		t.Fatalf("witness head %+v, client head %+v", lost.Head, head)
	}
	v.feedReceipts(v.ed, 1, 0, 404) // no restart yet

	// The capsule restore: the backup's rows come back under the same publisher key, and the
	// restore reset marks the vault restored.
	for _, table := range []string{"drive_vault_feed", "drive_vault_versions", "drive_vault_file_states", "drive_vault_nonces", "drive_vault_version_purges"} {
		exec(`DELETE FROM `+table+` WHERE vault_id=?`, v.head.Vault)
		exec(`INSERT INTO ` + table + ` SELECT * FROM backup_` + table)
	}
	var feedSeq, feedHeadSeq, feedEpoch, feedLinkSeq, treeSeq int64
	var feedHeadHash, treeHash string
	if err := db.QueryRowContext(t.Context(), `SELECT feed_sequence,feed_head_seq,feed_epoch,feed_link_seq,feed_head_hash,tree_sequence,tree_hash FROM backup_drive_vaults`).Scan(&feedSeq, &feedHeadSeq, &feedEpoch, &feedLinkSeq, &feedHeadHash, &treeSeq, &treeHash); err != nil {
		t.Fatal(err)
	}
	resetAt := time.Now().Add(-time.Second).UnixMilli()
	exec(`UPDATE drive_vaults SET feed_sequence=?,feed_head_seq=?,feed_epoch=?,feed_link_seq=?,feed_head_hash=?,tree_sequence=?,tree_hash=?,restored=?,feed_restored=? WHERE id=?`, feedSeq, feedHeadSeq, feedEpoch, feedLinkSeq, feedHeadHash, treeSeq, treeHash, resetAt, resetAt, v.head.Vault)
	v.tree = backupTree
	head, _ := v.feedHead(v.ed)
	if head != restoredHead || head.Sequence >= lost.Head.Sequence {
		t.Fatalf("restored head %+v, witness %+v", head, lost.Head)
	}
	if cp := v.forwardFeed(v.ed, 0); cp.Head != lost.Head {
		t.Fatalf("forwarding the restored feed moved the witness: %+v", cp.Head)
	}

	restartAt := func(user string, from, lostHead vault.Head, epoch int64) vault.FeedRestart {
		key := v.mgrKey
		if user != "usr_upmgr" {
			key = v.edKey
		}
		r, err := vault.FeedRestart{Document: vault.Document{Org: v.org, Vault: v.head.Vault, File: v.head.Vault,
			Generation: v.head.State.Generation, Head: v.cp.Head, Signer: user}, From: from, Lost: lostHead, Epoch: epoch, Notice: vault.NoNotice}.Sign(key)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	restart := func(user string, from, lostHead vault.Head) vault.FeedRestart {
		return restartAt(user, from, lostHead, 1)
	}
	post := func(d *signer, r vault.FeedRestart, feed vault.Checkpoint, want int) {
		t.Helper()
		v.call(d, "POST", "/api/vaults/"+v.head.Vault+"/feed/restart", vaultJSON(map[string]any{"restart": r, "checkpoint": v.cp, "feed_checkpoint": feed}), want)
	}
	// The restored vault takes no write, a restart included, until its membership is replayed.
	post(v.mgrA, restart("usr_upmgr", head, lost.Head), lost, 409)
	fresh, err := v.witness.Current(t.Context(), v.receipts[0].Log)
	if err != nil {
		t.Fatal(err)
	}
	v.call(v.mgrA, "POST", "/api/vaults/"+v.head.Vault+"/replay", vaultJSON(vault.Replay{Checkpoint: fresh}), 200)
	v.cp = fresh
	lost = v.forwardFeed(v.ed, 0)
	// The membership is writable again, but the feed stays fenced: an editor's statement would
	// extend the restored branch past what the witness holds.
	v.post(v.ed, v.op("usr_upzed", v.edKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString()), 409)
	if page := v.feedPage(v.ed); !page.Restored {
		t.Fatal("the feed does not say it is fenced")
	}
	// Nor does a checkpoint of the witness's head, which is not the restored feed's, lift it.
	v.call(v.mgrA, "POST", "/api/vaults/"+v.head.Vault+"/feed/confirm", vaultJSON(map[string]any{"checkpoint": lost}), 409)
	if page := v.feedState(v.ed); !page.Restored || page.Membership {
		t.Fatalf("feed state after the membership replay: %+v", page)
	}
	post(v.ed, restart("usr_upzed", head, lost.Head), lost, 403) // an editor
	stale := head
	stale.Sequence--
	post(v.mgrA, restart("usr_upmgr", stale, lost.Head), lost, 409) // From is not the feed's head
	forged := lost.Head
	forged.Hash = vault.Digest([]byte("other"))
	post(v.mgrA, restart("usr_upmgr", head, forged), lost, 409)          // Lost is not the witness's head
	post(v.mgrA, restartAt("usr_upmgr", head, lost.Head, 65), lost, 409) // past the 64-epoch skip limit
	v1 := restart("usr_upmgr", head, lost.Head)
	v1.Notice = ""
	if v1, err = v1.Sign(v.mgrKey); err != nil {
		t.Fatal(err)
	}
	post(v.mgrA, v1, lost, 400) // a v1 restart: devices sign v2 with a notice digest or NoNotice
	unknown := restart("usr_upmgr", head, lost.Head)
	unknown.Notice = vault.Digest([]byte("a notice KyDrive does not hold"))
	if unknown, err = unknown.Sign(v.mgrKey); err != nil {
		t.Fatal(err)
	}
	post(v.mgrA, unknown, lost, 409)
	post(v.mgrB, restart("usr_upmgr", head, lost.Head), lost, 204)
	if page := v.feedPage(v.ed); page.Restored {
		t.Fatal("the restart left the feed fenced")
	}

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

	// The feed goes on in the new epoch from the restored tree: the restored file's second
	// version again, and a new folder; their receipts extend the witness's head.
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, f, 2, v.seal([]byte("two again")))
	v.create(vault.FolderItem, uuid.NewString(), "", "g2", 204)
	next, _ := v.feedHead(v.ed)
	if cp := v.forwardFeed(v.ed, 1); cp.Head != next || next.Sequence != 4 {
		t.Fatalf("witness %+v, client %+v", cp.Head, next)
	}
}

// TestVaultFeedConfirmAfterLosslessRestore: a restore that lost no feed entry the witness saw
// needs no restart. The fence holds until a member shows a witness checkpoint, issued after the
// reset, of exactly the restored feed's head.
func TestVaultFeedConfirmAfterLosslessRestore(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	f := uuid.NewString()
	v.create(vault.FileItem, f, "", "f", 204)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, f, 1, v.seal([]byte("one")))
	stale := v.forwardFeed(v.ed, 0) // issued before the reset
	before := v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString())
	time.Sleep(5 * time.Millisecond)
	db := testdb.Open(t, v.cfg.Database)
	if _, err := db.ExecContext(t.Context(), `UPDATE drive_vaults SET feed_restored=? WHERE id=?`, time.Now().UnixMilli(), v.head.Vault); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	confirm := func(cp vault.Checkpoint, want int) {
		t.Helper()
		v.call(v.mgrA, "POST", "/api/vaults/"+v.head.Vault+"/feed/confirm", vaultJSON(map[string]any{"checkpoint": cp}), want)
	}
	// A version is refused when its upload starts, before any byte is sent, while the feed is
	// fenced; so is a tree statement.
	body := v.seal([]byte("two"))
	v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, f, 2, vault.Digest(body), int64(len(body))), 409)
	v.create(vault.FolderItem, uuid.NewString(), "", "fenced", 409)
	v.post(v.mgrA, before, 409)
	confirm(stale, 409) // issued before the reset
	head, _ := v.feedHead(v.ed)
	wrong := v.forwardFeed(v.ed, 0)
	wrong.Head.Sequence--
	confirm(wrong, 409) // another head (its signature no longer verifies either)
	fresh := v.forwardFeed(v.ed, 0)
	if fresh.Head != head {
		t.Fatalf("witness %+v, feed %+v", fresh.Head, head)
	}
	// Only a manager confirms: the server cannot see whether the witness knows a later epoch.
	v.call(v.ed, "POST", "/api/vaults/"+v.head.Vault+"/feed/confirm", vaultJSON(map[string]any{"checkpoint": fresh}), 403)
	// A witness restored with loss since the vault's state cannot vouch that nothing was lost:
	// a replacement witness with the same keys, stamped restored, fed every receipt.
	stamped := v.witness
	v.witness = must(vault.InitializeRestoredWitness(t.Context(), filepath.Join(t.TempDir(), "witness.db"), witnessMarker(t), v.witnessKey, v.publisher.Public()))
	t.Cleanup(func() { v.witness.Close() })
	restoredCP := v.forwardFeed(v.ed, 0)
	if restoredCP.RestoredMS == 0 || restoredCP.Head != head {
		t.Fatalf("restored witness checkpoint %+v", restoredCP)
	}
	confirm(restoredCP, 409)
	v.witness = stamped
	confirm(fresh, 204)
	confirm(fresh, 204)         // a clear fence stays clear
	confirm(wrong, 409)         // and the checkpoint is still checked
	v.post(v.mgrA, before, 204) // nothing was lost, so a change signed before the restore still has its place
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, f, 2, body)
	if next, _ := v.feedHead(v.ed); next.Sequence != head.Sequence+2 {
		t.Fatalf("the version did not extend the feed: %+v", next)
	}
}
