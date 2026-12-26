package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// The feed log (rollback spec, "Tree and file rollback: the feed log"). Each feed row keeps its
// link in the witnessed feed log: its epoch (restarts before it, its own included) and its
// link's sequence and previous hash; its record is the entry's (vault.FeedEntry.Record). The
// head is the last row's link, or epoch 0's anchor for an empty feed.

// vaultFeedLinkVersion is the schema version whose transaction fills existing rows' links.
const vaultFeedLinkVersion = 52

// vaultFeedLinkSchema is drive schema 52: feed rows keep their link, a manager's restart is a
// feed entry kind, and drive_vaults.feed_restored fences feed writes after a restore reset (the
// reset's time in Unix milliseconds, 0 when clear) until ConfirmVaultFeed or RestartVaultFeed.
func vaultFeedLinkSchema(d dialect) string {
	if d.pg {
		return `
ALTER TABLE drive_vault_feed DROP CONSTRAINT drive_vault_feed_kind_check;
ALTER TABLE drive_vault_feed ADD CONSTRAINT drive_vault_feed_kind_check CHECK(kind IN ('op','version','restart'));
ALTER TABLE drive_vault_feed ADD COLUMN epoch BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_vault_feed ADD COLUMN link_sequence BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_vault_feed ADD COLUMN link_previous TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_vaults ADD COLUMN feed_restored BIGINT NOT NULL DEFAULT 0;
`
	}
	return `
CREATE TABLE drive_vault_feed_linked (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, seq BIGINT NOT NULL CHECK(seq>0), body TEXT NOT NULL,
 kind TEXT NOT NULL CHECK(kind IN ('op','version','restart')),
 epoch BIGINT NOT NULL DEFAULT 0, link_sequence BIGINT NOT NULL DEFAULT 0, link_previous TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(org_id,vault_id,seq),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
INSERT INTO drive_vault_feed_linked(org_id,vault_id,seq,body,kind) SELECT org_id,vault_id,seq,body,kind FROM drive_vault_feed;
DROP TABLE drive_vault_feed;
ALTER TABLE drive_vault_feed_linked RENAME TO drive_vault_feed;
ALTER TABLE drive_vaults ADD COLUMN feed_restored BIGINT NOT NULL DEFAULT 0;
`
}

// fillVaultFeedLinks computes the links of every existing feed, which has no restarts, a vault
// and a bounded batch of rows at a time, so memory stays bounded however large the feeds.
func fillVaultFeedLinks(ctx context.Context, tx *sql.Tx) error {
	type vaultRow struct{ org, id, log string }
	var vaults []vaultRow
	rows, err := tx.QueryContext(ctx, `SELECT org_id,id,log_id FROM drive_vaults ORDER BY org_id,id`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var v vaultRow
		if err := rows.Scan(&v.org, &v.id, &v.log); err != nil {
			rows.Close()
			return err
		}
		vaults = append(vaults, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, v := range vaults {
		head, after := vault.FeedGenesis(v.log, 0), int64(0)
		for {
			type row struct {
				seq        int64
				kind, body string
			}
			var batch []row
			rows, err := tx.QueryContext(ctx, `SELECT seq,kind,body FROM drive_vault_feed WHERE org_id=? AND vault_id=? AND seq>? ORDER BY seq LIMIT ?`,
				v.org, v.id, after, feedFillBatch)
			if err != nil {
				return err
			}
			for rows.Next() {
				var r row
				if err := rows.Scan(&r.seq, &r.kind, &r.body); err != nil {
					rows.Close()
					return err
				}
				batch = append(batch, r)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
			for _, r := range batch {
				e, err := decodeFeedEntry(r.kind, r.body)
				if err != nil {
					return err
				}
				link, _ := vault.FeedLink(v.log, 0, head, e)
				if _, err := tx.ExecContext(ctx, `UPDATE drive_vault_feed SET epoch=0,link_sequence=?,link_previous=? WHERE org_id=? AND vault_id=? AND seq=?`,
					link.Sequence, link.Previous, v.org, v.id, r.seq); err != nil {
					return err
				}
				head.Sequence, head.Hash, after = link.Sequence, link.Hash(), r.seq
			}
			if len(batch) < feedFillBatch {
				break
			}
		}
	}
	return nil
}

// feedFillBatch is how many feed rows fillVaultFeedLinks holds at once.
const feedFillBatch = 500

func decodeFeedEntry(kind, body string) (vault.FeedEntry, error) {
	var e vault.FeedEntry
	var err error
	switch kind {
	case "op":
		e.Op = new(vault.Deletion)
		err = json.Unmarshal([]byte(body), e.Op)
	case "version":
		e.Revision = new(vault.Revision)
		err = json.Unmarshal([]byte(body), e.Revision)
	case "restart":
		e.Restart = new(vault.FeedRestart)
		err = json.Unmarshal([]byte(body), e.Restart)
	default:
		err = vault.ErrInvalid
	}
	return e, err
}

// vaultFeedHeadFromFeed computes the authoritative feed head and epoch from the latest
// drive_vault_feed row using the (org_id, vault_id, seq) primary key. Called only when
// drive_vaults.feed_head_seq trails feed_sequence (e.g. an older replica appended without
// updating the cached head columns during a rolling update or rollback/roll-forward).
func vaultFeedHeadFromFeed(ctx context.Context, q queryer, org, id, log string) (vault.Head, int64, int64, error) {
	var tailSeq, epoch, sequence int64
	var previous, kind, body string
	err := q.QueryRowContext(ctx, `SELECT seq,epoch,link_sequence,link_previous,kind,body FROM drive_vault_feed WHERE org_id=? AND vault_id=? ORDER BY seq DESC LIMIT 1`,
		org, id).Scan(&tailSeq, &epoch, &sequence, &previous, &kind, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return vault.FeedGenesis(log, 0), 0, 0, nil
	}
	if err != nil {
		return vault.Head{}, 0, 0, err
	}
	e, err := decodeFeedEntry(kind, body)
	if err != nil {
		return vault.Head{}, 0, 0, err
	}
	link := vault.Link{Sequence: sequence, Previous: previous, Record: e.Record()}
	return vault.Head{Log: vault.FeedLog(log, epoch), Sequence: sequence, Hash: link.Hash()}, tailSeq, epoch, nil
}

// vaultFeedHead is the feed log's head and epoch, cached on drive_vaults (schema 57):
// feed_head_seq tracks the drive_vault_feed.seq the cached columns represent. When
// feed_head_seq matches feed_sequence (the steady-state hot path), this reads one row
// with zero feed-table queries; if an older replica advanced feed_sequence without
// updating the cache, it falls back to drive_vault_feed's tail row.
func vaultFeedHead(ctx context.Context, q queryer, org, id string) (vault.Head, int64, string, error) {
	var log, headHash string
	var seq, headSeq, epoch, linkSeq int64
	if err := q.QueryRowContext(ctx, `SELECT log_id,feed_sequence,feed_head_seq,feed_epoch,feed_link_seq,feed_head_hash FROM drive_vaults WHERE org_id=? AND id=?`, org, id).
		Scan(&log, &seq, &headSeq, &epoch, &linkSeq, &headHash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = vault.ErrMissing
		}
		return vault.Head{}, 0, "", err
	}
	if seq == headSeq && (seq == 0 || headHash != "") {
		if seq == 0 {
			return vault.FeedGenesis(log, 0), 0, log, nil
		}
		return vault.Head{Log: vault.FeedLog(log, epoch), Sequence: linkSeq, Hash: headHash}, epoch, log, nil
	}
	head, _, trueEpoch, err := vaultFeedHeadFromFeed(ctx, q, org, id, log)
	if err != nil {
		return vault.Head{}, 0, "", err
	}
	return head, trueEpoch, log, nil
}

// vaultFeedOpen refuses a write while the restore reset's fence holds. For the files appendVaultFeed is
// the choke point; the upload preflight and ApplyVaultOp also call it first, so no work is
// done for a write that would be refused. What writes past the feed asks here itself: an editor's
// binding and session, a turn in the line, a people folder's name.
func vaultFeedOpen(ctx context.Context, q queryer, org, id string) error {
	var fenced int64
	if err := q.QueryRowContext(ctx, `SELECT feed_restored FROM drive_vaults WHERE org_id=? AND id=?`, org, id).Scan(&fenced); err != nil {
		return err
	}
	if fenced != 0 {
		return vault.ErrFeedRestored
	}
	return nil
}

// vaultPlaceOpen refuses a change that appendVaultFeed would refuse for its place, before any work.
func vaultPlaceOpen(ctx context.Context, q queryer, org, id string, e vault.FeedEntry) error {
	head, _, _, err := vaultFeedHead(ctx, q, org, id)
	if err != nil {
		return err
	}
	return atPlace(e, head)
}

func atPlace(e vault.FeedEntry, head vault.Head) error {
	switch e.After() {
	case "":
		return vault.ErrInvalid
	case head.Hash:
		return nil
	}
	return vault.ErrConflict
}

// appendVaultFeed adds one tree statement ("op"), version manifest ("version") or restart
// ("restart") to the feed, linked after the vault's cached feed head. Locking and updating
// drive_vaults orders concurrent appends to one vault and any write-intent cancellation with
// them: a write with an intent extends only the intent's base head and records the head it
// produced (vault_intents.go). If feed_head_seq trails feed_sequence (older replica wrote
// during rolling update or rollback/roll-forward), the true tail is read from drive_vault_feed
// under the same FOR UPDATE lock and the cached columns are repaired atomically with the append.
// Passing entry avoids re-unmarshaling body on the hot path. A statement or version is added only
// after the head it names (vault.FeedEntry.After); one that names none is no longer accepted.
func (s *Store) appendVaultFeed(ctx context.Context, tx *sql.Tx, org, id, user, kind, body string, entry *vault.FeedEntry, in VaultIntent, now time.Time) error {
	forUpdate := ""
	if s.pg {
		forUpdate = " FOR UPDATE"
	}
	var log, headHash string
	var seq, headSeq, epoch, linkSeq, feedRestored int64
	if err := tx.QueryRowContext(ctx, `SELECT log_id,feed_sequence,feed_head_seq,feed_epoch,feed_link_seq,feed_head_hash,feed_restored FROM drive_vaults WHERE org_id=? AND id=?`+forUpdate, org, id).
		Scan(&log, &seq, &headSeq, &epoch, &linkSeq, &headHash, &feedRestored); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return vault.ErrMissing
		}
		return err
	}
	// After a restore reset, nothing but a restart extends the restored feed until its recovery
	// completes: a write on it could pass the witness's head on a branch the witness refuses.
	if kind != "restart" && feedRestored != 0 {
		return vault.ErrFeedRestored
	}
	var head vault.Head
	if seq == headSeq && (seq == 0 || headHash != "") {
		head = vault.FeedGenesis(log, 0)
		if seq > 0 {
			head = vault.Head{Log: vault.FeedLog(log, epoch), Sequence: linkSeq, Hash: headHash}
		}
	} else {
		var tailSeq int64
		var err error
		head, tailSeq, epoch, err = vaultFeedHeadFromFeed(ctx, tx, org, id, log)
		if err != nil {
			return err
		}
		if tailSeq > seq {
			seq = tailSeq
		}
	}
	var e vault.FeedEntry
	if entry != nil {
		e = *entry
	} else {
		var err error
		e, err = decodeFeedEntry(kind, body)
		if err != nil {
			return err
		}
	}
	if err := checkVaultIntent(ctx, tx, org, id, in, head, now); err != nil {
		return err
	}
	if kind != "restart" {
		if err := atPlace(e, head); err != nil {
			return err
		}
	}
	link, nextEpoch := vault.FeedLink(log, epoch, head, e)
	nextHash := link.Hash()
	nextSeq := seq + 1
	if _, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET feed_sequence=?,feed_head_seq=?,feed_epoch=?,feed_link_seq=?,feed_head_hash=? WHERE org_id=? AND id=?`,
		nextSeq, nextSeq, nextEpoch, link.Sequence, nextHash, org, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_feed(org_id,vault_id,seq,body,kind,epoch,link_sequence,link_previous) VALUES(?,?,?,?,?,?,?,?)`,
		org, id, nextSeq, body, kind, nextEpoch, link.Sequence, link.Previous); err != nil {
		return err
	}
	return recordVaultIntent(ctx, tx, org, id, user, in, vault.Head{Log: vault.FeedLog(log, nextEpoch), Sequence: link.Sequence, Hash: nextHash}, now)
}

// VaultFeedLinks returns, for a member, up to vault.MaxReceipts links of one epoch's feed log
// after sequence after (the anchor first when after is 0), with the log, for the caller to
// sign as receipts a device forwards to the witness.
func (s *Store) VaultFeedLinks(ctx context.Context, user, id string, epoch, after int64) (string, []vault.Link, error) {
	if epoch < 0 || after < 0 {
		return "", nil, ErrInvalid
	}
	var log string
	var links []vault.Link
	err := s.readTransaction(ctx, func(tx *sql.Tx) error {
		log, links = "", nil
		record, _, err := vaultDocumentScope(ctx, tx, user, id, false)
		if err != nil {
			return err
		}
		_, current, membership, err := vaultFeedHead(ctx, tx, record.Org, id)
		if err != nil {
			return err
		}
		if epoch > current {
			return vault.ErrMissing
		}
		log = vault.FeedLog(membership, epoch)
		if after < 1 {
			links = append(links, vault.FeedAnchor(membership, epoch))
		}
		rows, err := tx.QueryContext(ctx, `SELECT link_sequence,link_previous,kind,body FROM drive_vault_feed
WHERE org_id=? AND vault_id=? AND epoch=? AND link_sequence>? ORDER BY link_sequence LIMIT ?`, record.Org, id, epoch, after, vault.MaxReceipts-len(links))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var l vault.Link
			var kind, body string
			if err := rows.Scan(&l.Sequence, &l.Previous, &kind, &body); err != nil {
				return err
			}
			e, err := decodeFeedEntry(kind, body)
			if err != nil {
				return err
			}
			l.Record = e.Record()
			links = append(links, l)
		}
		return rows.Err()
	})
	return log, links, err
}

// RestartVaultFeed appends a manager's restart after a restore from a backup. The signer must
// be the caller, a manager at the exact current membership head under a fresh checkpoint (so a
// restored vault's membership replay comes first); From must be the feed's head and Epoch a
// later one that acknowledges a loss (vault.FeedRestart.Restarts) within the epoch caps
// (vault.FeedRestart.WithinCaps: 64 per restart, 256 per vault); and the
// witness's fresh checkpoint of that epoch's log must name Lost, or, when the witness says it
// was itself restored with loss, a head before Lost. The restart is v2: a non-zero Notice must
// name a stored operator notice that passes vault.VerifyRestoreNotice against that fresh
// checkpoint (exact vault, From, Lost and Epoch; the embedded checkpoint verified as a record of
// the past; the same restored_ms; before expiry). The accepted restart is queued for the fleet
// monitor's event log. Devices check the restart again; these checks keep a mistaken one out of
// the feed.
//
// The restart's report for the fleet monitor's event log is queued in the same transaction and
// delivered later (PendingVaultRestartReports); the log is an advisory trail, never a condition
// of acceptance.
func (s *Store) RestartVaultFeed(ctx context.Context, user string, r vault.FeedRestart, cp, feed vault.Checkpoint, witness *hybridsig.PublicKey, trust vault.NoticeTrust, clock func() time.Time) error {
	if !r.Valid() {
		return vault.ErrInvalid
	}
	body, _ := json.Marshal(r)
	return s.transaction(ctx, func(tx *sql.Tx) error {
		signer, err := vaultDocumentSigner(ctx, tx, user, r.Document, cp, witness, clock)
		if err != nil {
			return err
		}
		if _, _, err := vaultAccess(ctx, tx, user, r.Vault, roleRank[vault.Manager]); err != nil {
			return err
		}
		if err := r.Verify(signer); err != nil {
			return err
		}
		head, epoch, _, err := vaultFeedHead(ctx, tx, r.Org, r.Vault)
		if err != nil {
			return err
		}
		if r.From != head || !r.Restarts(epoch) || !r.WithinCaps(epoch) {
			return vault.ErrConflict
		}
		if vault.VerifyCheckpoint(witness, feed, feed.Head, clock()) != nil || feed.Head.Log != head.Log {
			return vault.ErrInvalid
		}
		if feed.Head != r.Lost && (feed.RestoredMS == 0 || feed.Head.Sequence >= r.Lost.Sequence) {
			return vault.ErrConflict
		}
		if err := checkRestartNotice(ctx, tx, r, trust, witness, feed, clock()); err != nil {
			return err
		}
		if err := s.chargeVault(ctx, tx, r.Org, r.Vault, user, vaultTransition, 1, int64(len(body))); err != nil {
			return err
		}
		if err := s.appendVaultFeed(ctx, tx, r.Org, r.Vault, user, "restart", string(body), &vault.FeedEntry{Restart: &r}, VaultIntent{}, clock()); err != nil {
			return err
		}
		// What the files lost is settled. Who is in a people folder is not (ConfirmVaultFeed).
		if _, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET feed_restored=CASE kind WHEN 'people' THEN feed_restored ELSE 0 END,feed_read=feed_restored WHERE org_id=? AND id=?`, r.Org, r.Vault); err != nil {
			return err
		}
		link, _, _, err := vaultFeedHead(ctx, tx, r.Org, r.Vault)
		if err != nil {
			return err
		}
		if err := insertRestartReport(ctx, tx, VaultRestartReport{Org: r.Org, Vault: r.Vault, Epoch: r.Epoch, Link: link.Hash,
			Notice: r.Notice, TimeMS: clock().UnixMilli()}); err != nil {
			return err
		}
		return event(WithOrg(ctx, r.Org), tx, user, "vault.feed_restart", r.Vault)
	})
}

// ConfirmVaultFeed lifts a restored vault's feed fence when a manager's device shows the witness
// agrees with the restored feed: a fresh checkpoint, issued after the restore reset, naming
// exactly the feed's head, from a witness not restored with loss since the vault's state
// (Checkpoint.RestoredMS no newer than witness_restored, as ReplayVault requires). Nothing was
// lost, so no restart is needed. The checkpoint is checked whether or not the fence holds.
// In a people folder it is confirmed for reading only, by any member, once the list of members is
// back: feed_read then names this fence, everybody reads and nobody writes. Who left after the backup
// may be in that list again, and only a person can tell: writing waits until a manager has said that
// it is right, with members the hash of the signed head they looked at. A list changed since is
// ErrConflict. A folder whose managers are all gone stays readable, for good.
// In a workspace's vault a manager is required: the server cannot see whether the witness knows a later epoch, which
// the manager's device checks (vaultclient FeedCheck.NextUnknown) before confirming.
func (s *Store) ConfirmVaultFeed(ctx context.Context, user, id, members string, cp vault.Checkpoint, witness *hybridsig.PublicKey, clock func() time.Time) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		// A write, though a reader makes it: not for a sign-in that only exports.
		if _, err := vaultPrincipal(ctx, tx, user); err != nil {
			return err
		}
		record, list, err := vaultAccess(ctx, tx, user, id, roleRank[vault.Reader])
		if err != nil {
			return err
		}
		kind, err := vaultKind(ctx, tx, record.Org, id)
		if err != nil {
			return err
		}
		lift, action, reading := `feed_restored=0`, "vault.feed_confirmed", kind == vault.People && members == ""
		if reading {
			lift, action = `feed_read=feed_restored`, "vault.feed_confirmed_reading"
			err = vaultWritable(ctx, tx, record.Org, id)
		} else if _, _, err = vaultAccess(ctx, tx, user, id, roleRank[vault.Manager]); errors.Is(err, vault.ErrKeyChange) {
			err = nil // whoever is gone still has to come out, which nobody writes before
		}
		if err == nil && members != "" && members != list.Hash {
			err = vault.ErrConflict
		}
		if err != nil {
			return err
		}
		var fenced, read, witnessRestored int64
		if err := tx.QueryRowContext(ctx, `SELECT feed_restored,feed_read,witness_restored FROM drive_vaults WHERE org_id=? AND id=?`, record.Org, id).Scan(&fenced, &read, &witnessRestored); err != nil {
			return err
		}
		head, _, _, err := vaultFeedHead(ctx, tx, record.Org, id)
		if err != nil {
			return err
		}
		if vault.VerifyCheckpoint(witness, cp, head, clock()) != nil || cp.RestoredMS > witnessRestored {
			return vault.ErrConflict
		}
		if fenced == 0 || reading && read == fenced {
			return nil // already: a page confirms at each opening
		}
		if cp.IssuedMS <= fenced {
			return vault.ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET `+lift+` WHERE org_id=? AND id=? AND feed_restored=?`, record.Org, id, fenced); err != nil {
			return err
		}
		return event(WithOrg(ctx, record.Org), tx, user, action, id)
	})
}
