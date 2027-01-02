package drive

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// The encrypted tree (design spec, "Encrypted tree (S2)"). Every change to a vault's folders
// and files is a member-signed vault.Deletion chained to the tree head, so members can verify
// each one and tell a dropped, reordered or replayed statement. The server stores the client's
// sealed names and keyed tags and never sees a plaintext name.

// maxVaultDepth bounds a folder path walk.
const maxVaultDepth = 256

type vaultItem struct{ kind, parent, state string } // kind "" is an unplaced S1 row

func vaultItemRow(ctx context.Context, q queryer, org, id, item string) (vaultItem, bool, error) {
	var it vaultItem
	err := q.QueryRowContext(ctx, `SELECT COALESCE(kind,''),COALESCE(parent,''),state FROM drive_vault_file_states WHERE org_id=? AND vault_id=? AND file_id=?`,
		org, id, item).Scan(&it.kind, &it.parent, &it.state)
	if errors.Is(err, sql.ErrNoRows) {
		return vaultItem{state: vaultLive}, false, nil
	}
	return it, err == nil, err
}

// vaultPath walks from folder up to the root. It fails with ErrMissing when a step is not a
// placed folder, and reports whether every folder is live and whether item is among them.
func vaultPath(ctx context.Context, q queryer, org, id, folder, item string) (live, contains bool, err error) {
	live = true
	for depth := 0; folder != ""; depth++ {
		it, found, err := vaultItemRow(ctx, q, org, id, folder)
		if err != nil {
			return false, false, err
		}
		if !found || it.kind != vault.FolderItem || it.state == vaultPurged {
			return false, false, vault.ErrMissing
		}
		if depth == maxVaultDepth {
			return false, false, vault.ErrInvalid
		}
		live = live && it.state == vaultLive
		contains = contains || folder == item
		folder = it.parent
	}
	return live, contains, nil
}

// vaultDepthFits reports whether placing item under parent keeps every path within
// maxVaultDepth folders: the parent's path, and for a folder itself and every folder level
// under it. Trashed and purged folders count too: the trash age purges without a statement, so
// only counting every state keeps the server and members' trees in agreement.
func vaultDepthFits(ctx context.Context, q queryer, org, id, parent, item, kind string) (bool, error) {
	depth := 0
	for folder := parent; folder != ""; depth++ {
		it, _, err := vaultItemRow(ctx, q, org, id, folder)
		if err != nil {
			return false, err
		}
		folder = it.parent
	}
	if kind != vault.FolderItem {
		return depth <= maxVaultDepth, nil
	}
	var height int
	err := q.QueryRowContext(ctx, `WITH RECURSIVE sub(id,h) AS (SELECT CAST(?3 AS TEXT),0
 UNION ALL SELECT s.file_id,sub.h+1 FROM drive_vault_file_states s JOIN sub ON s.parent=sub.id
 WHERE s.org_id=?1 AND s.vault_id=?2 AND s.kind='folder' AND sub.h<=?4)
SELECT COALESCE(MAX(h),0) FROM sub`, org, id, item, maxVaultDepth).Scan(&height)
	return depth+1+height <= maxVaultDepth, err
}

// vaultTreeHead is the newest tree statement and the feed cursor.
func vaultTreeHead(ctx context.Context, q queryer, org, id string) (vault.TreeHead, int64, error) {
	var head vault.TreeHead
	var feed int64
	err := q.QueryRowContext(ctx, `SELECT tree_sequence,tree_hash,feed_sequence FROM drive_vaults WHERE org_id=? AND id=?`, org, id).
		Scan(&head.Sequence, &head.Hash, &feed)
	return head, feed, err
}

// insertVaultFeedRow adds a feed row as schema 38 had it, with no link (schema 52 fills it).
func insertVaultFeedRow(ctx context.Context, tx *sql.Tx, org, id, kind, body string) error {
	var seq int64
	if err := tx.QueryRowContext(ctx, `UPDATE drive_vaults SET feed_sequence=feed_sequence+1 WHERE org_id=? AND id=? RETURNING feed_sequence`, org, id).Scan(&seq); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_feed(org_id,vault_id,seq,body,kind) VALUES(?,?,?,?,?)`, org, id, seq, body, kind)
	return err
}

// purgeVaultSubtree purges item, in the tree or not, and everything under it, in a fixed number of statements, and
// returns the blobs to remove after commit: the versions, and checkpoints, which are blobs of
// their own.
func purgeVaultSubtree(ctx context.Context, tx *sql.Tx, org, id, item string) ([]string, error) {
	const sub = `(WITH RECURSIVE sub(id) AS (
 SELECT CAST(?3 AS TEXT) UNION SELECT s.file_id FROM drive_vault_file_states s JOIN sub ON s.parent=sub.id WHERE s.org_id=?1 AND s.vault_id=?2)
SELECT id FROM sub)`
	blobs, err := column(ctx, tx, `SELECT blob FROM drive_vault_versions WHERE org_id=?1 AND vault_id=?2 AND file_id IN `+sub+` UNION ALL
SELECT x.checkpoint_object FROM drive_vault_editor_blobs x JOIN drive_vault_bindings b USING(binding_id)
WHERE b.org_id=?1 AND b.vault_id=?2 AND b.file_id IN `+sub+` AND x.checkpoint_object IS NOT NULL`, org, id, item)
	if err != nil {
		return nil, err
	}
	for _, q := range []string{
		// CryptPad keeps a purged room's history, so its ID may never be reserved again.
		retireRooms + ` WHERE b.org_id=?1 AND b.vault_id=?2 AND b.file_id IN ` + sub + ` ON CONFLICT DO NOTHING`,
		`DELETE FROM drive_vault_versions WHERE org_id=?1 AND vault_id=?2 AND file_id IN ` + sub,
		`DELETE FROM drive_vault_bindings WHERE org_id=?1 AND vault_id=?2 AND file_id IN ` + sub,
		`DELETE FROM drive_vault_upload_segments WHERE session IN (SELECT id FROM drive_vault_uploads WHERE org_id=?1 AND vault_id=?2 AND file_id IN ` + sub + `)`,
		`DELETE FROM drive_vault_uploads WHERE org_id=?1 AND vault_id=?2 AND file_id IN ` + sub,
	} {
		if _, err := tx.ExecContext(ctx, q, org, id, item); err != nil {
			return nil, err
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE drive_vault_file_states SET state='purged',at=?4 WHERE org_id=?1 AND vault_id=?2 AND file_id IN `+sub, org, id, item, time.Now().Unix())
	return blobs, err
}

// ApplyVaultOp applies one member-signed tree statement: create or move an item, or trash,
// restore or purge it. The signer must be the caller, an editor at the exact current membership
// head under a fresh witness checkpoint; the statement must extend the tree head and its nonce
// must be new to the vault, and it must name the feed head it is added after. A retry of the statement at the tree head changes nothing. With a
// write intent the statement commits only on the intent's base feed head, never after the
// intent was cancelled (vault_intents.go). It returns the blobs to remove after commit.
func (s *Store) ApplyVaultOp(ctx context.Context, user string, d vault.Deletion, in VaultIntent, cp vault.Checkpoint, witness *hybridsig.PublicKey, clock func() time.Time) ([]string, error) {
	if isReadOnlyLink(ctx) && d.Action == vault.Purge {
		return nil, vault.ErrDenied
	}
	if d.Kind == "" || d.After == "" {
		return nil, vault.ErrInvalid // neither S1's unchained statements nor any without a place are accepted any more
	}
	statement, _ := json.Marshal(d)
	hash := d.Hash()
	var blobs []string
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		blobs = nil
		signer, err := vaultDocumentSigner(ctx, tx, user, d.Document, cp, witness, clock)
		if err != nil {
			return err
		}
		if err := requirePersonalVault(ctx, tx, d.Org, user, d.Vault); err != nil {
			return err
		}
		if err := d.Verify(signer); err != nil {
			return err
		}
		if err := vaultFeedOpen(ctx, tx, d.Org, d.Vault); err != nil {
			return err
		}
		if err := vaultIntentOpen(ctx, tx, d.Org, d.Vault, in, clock()); err != nil {
			return err
		}
		// Editors trash and restore; only a manager destroys (root AGENTS.md: "explicit manager purge").
		if d.Action == vault.Purge {
			if _, _, err := vaultAccess(ctx, tx, user, d.Vault, roleRank[vault.Manager]); err != nil {
				return err
			}
		}
		if head, _, err := vaultTreeHead(ctx, tx, d.Org, d.Vault); err != nil || (head.Sequence == d.Sequence && head.Hash == hash) {
			return err
		}
		// Extend the tree head, and fence membership changes as a version commit does.
		n, err := rowsAffected(tx.ExecContext(ctx, `UPDATE drive_vaults SET tree_sequence=?,tree_hash=?
WHERE org_id=? AND id=? AND sequence=? AND hash=? AND tree_sequence=? AND tree_hash=?`,
			d.Sequence, hash, d.Org, d.Vault, d.Head.Sequence, d.Head.Hash, d.Sequence-1, d.Previous))
		if err != nil {
			return err
		}
		if n != 1 {
			return vault.ErrConflict
		}
		// A vault from before schema 37 gets its workspace here, so retention can find it.
		if _, err := vaultWorkspace(ctx, tx, d.Org, d.Vault); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_nonces(org_id,vault_id,nonce) VALUES(?,?,?)`, d.Org, d.Vault, d.Nonce); err != nil {
			if uniqueViolation(err) {
				return vault.ErrConflict
			}
			return err
		}
		// The nonce, the feed entry and the statement kept with the item.
		if err := s.chargeVault(ctx, tx, d.Org, d.Vault, user, vaultTransition, 3, int64(len(d.Nonce)+2*len(statement))); err != nil {
			return err
		}
		if blobs, err = applyVaultOp(ctx, tx, d, string(statement)); err != nil {
			if uniqueViolation(err) {
				return vault.ErrConflict // a live sibling has this name
			}
			return err
		}
		if err := s.appendVaultFeed(ctx, tx, d.Org, d.Vault, user, "op", string(statement), &vault.FeedEntry{Op: &d}, in, clock()); err != nil {
			return err
		}
		return event(WithOrg(ctx, d.Org), tx, user, "vault."+d.Kind+"_"+d.Action, d.File)
	})
	if err != nil {
		return nil, err
	}
	return blobs, nil
}

func applyVaultOp(ctx context.Context, tx *sql.Tx, d vault.Deletion, statement string) ([]string, error) {
	org, id, now := d.Org, d.Vault, time.Now().Unix()
	item, found, err := vaultItemRow(ctx, tx, org, id, d.File)
	if err != nil {
		return nil, err
	}
	if d.Action == vault.Create {
		// An S1 file trashed or restored before schema 38 has an unplaced row; a member's
		// create places it, live, as any unplaced file. A purged one stays purged.
		if found && (item.kind != "" || item.state == vaultPurged) {
			return nil, vault.ErrConflict
		}
		if gone, err := cleanedUp(ctx, tx, org, id, d.File); err != nil || gone {
			return nil, cmp.Or(err, vault.ErrConflict)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_vault_unplaced WHERE org_id=? AND vault_id=? AND file_id=?`, org, id, d.File); err != nil {
			return nil, err
		}
		// Versions uploaded before placement make the ID a file's.
		if latest, err := vaultLatest(ctx, tx, org, id, d.File); err != nil || (latest > 0 && d.Kind == vault.FolderItem) {
			return nil, cmp.Or(err, vault.ErrConflict)
		}
		if live, _, err := vaultPath(ctx, tx, org, id, d.Parent, d.File); err != nil || !live {
			return nil, cmp.Or(err, vault.ErrConflict)
		}
		if fits, err := vaultDepthFits(ctx, tx, org, id, d.Parent, d.File, d.Kind); err != nil || !fits {
			return nil, cmp.Or(err, vault.ErrConflict)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_file_states(org_id,vault_id,file_id,state,at,statement,kind,parent,tag,placement)
VALUES(?,?,?,'live',?,?,?,?,?,?) ON CONFLICT(org_id,vault_id,file_id) DO UPDATE SET state='live',at=excluded.at,
statement=excluded.statement,kind=excluded.kind,parent=excluded.parent,tag=excluded.tag,placement=excluded.placement`,
			org, id, d.File, now, statement, d.Kind, d.Parent, d.Tag, statement)
		return nil, err
	}
	if !found || item.kind != d.Kind || item.state == vaultPurged {
		return nil, vault.ErrMissing
	}
	// The item's own place: a statement about an item inside a trashed folder is refused.
	placed, _, err := vaultPath(ctx, tx, org, id, item.parent, d.File)
	if err != nil {
		return nil, err
	}
	switch {
	case d.Action == vault.Move && item.state == vaultLive && placed:
		live, cycle, err := vaultPath(ctx, tx, org, id, d.Parent, d.File)
		if err != nil || !live || cycle {
			return nil, cmp.Or(err, vault.ErrConflict)
		}
		if fits, err := vaultDepthFits(ctx, tx, org, id, d.Parent, d.File, d.Kind); err != nil || !fits {
			return nil, cmp.Or(err, vault.ErrConflict)
		}
		_, err = tx.ExecContext(ctx, `UPDATE drive_vault_file_states SET parent=?,tag=?,placement=? WHERE org_id=? AND vault_id=? AND file_id=?`,
			d.Parent, d.Tag, statement, org, id, d.File)
		return nil, err
	case d.Action == vault.Trash && item.state == vaultLive && placed, d.Action == vault.Restore && item.state == vaultTrashed && placed:
		state := vaultTrashed
		if d.Action == vault.Restore {
			state = vaultLive
		}
		_, err = tx.ExecContext(ctx, `UPDATE drive_vault_file_states SET state=?,at=?,statement=? WHERE org_id=? AND vault_id=? AND file_id=?`,
			state, now, statement, org, id, d.File)
		return nil, err
	case d.Action == vault.Purge && d.Revision == 0 && item.state == vaultTrashed:
		blobs, err := purgeVaultSubtree(ctx, tx, org, id, d.File)
		if err == nil {
			_, err = tx.ExecContext(ctx, `UPDATE drive_vault_file_states SET statement=? WHERE org_id=? AND vault_id=? AND file_id=?`, statement, org, id, d.File)
		}
		return blobs, err
	case d.Action == vault.Purge && d.Revision > 0:
		// The current version goes only with its file, through the trash.
		latest, err := vaultLatest(ctx, tx, org, id, d.File)
		if err != nil || d.Revision >= latest {
			return nil, cmp.Or(err, vault.ErrConflict)
		}
		var blob string
		err = tx.QueryRowContext(ctx, `DELETE FROM drive_vault_versions WHERE org_id=? AND vault_id=? AND file_id=? AND revision=? RETURNING blob`,
			org, id, d.File, d.Revision).Scan(&blob)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, vault.ErrMissing
		}
		if err != nil {
			return nil, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO drive_vault_version_purges(org_id,vault_id,file_id,revision,statement) VALUES(?,?,?,?,?)`,
			org, id, d.File, d.Revision, statement)
		return []string{blob}, err
	}
	return nil, vault.ErrConflict
}

// VaultRestore is a vault's state after a restore reset: Feed while its feed is fenced,
// Membership until its membership replay.
type VaultRestore struct {
	Feed       bool `json:"feed"`
	Membership bool `json:"membership"`
}

// VaultFeed returns up to limit feed entries after the cursor, the tree head, whether more
// follow and the restore state: the feed fenced (ConfirmVaultFeed, RestartVaultFeed) and the
// membership awaiting its replay (ReplayVault). The feed is never pruned, so a new device verifies the whole tree from entry 1.
func (s *Store) VaultFeed(ctx context.Context, user, id string, after int64, limit int) (entries []vault.FeedEntry, head vault.TreeHead, more bool, state VaultRestore, err error) {
	if after < 0 || limit < 1 {
		return nil, head, false, state, ErrInvalid
	}
	err = s.readTransaction(ctx, func(tx *sql.Tx) error {
		entries, head, more, state = []vault.FeedEntry{}, vault.TreeHead{}, false, VaultRestore{}
		record, _, err := vaultDocumentScope(ctx, tx, user, id, false)
		if err != nil {
			return err
		}
		// The feed names files and versions, and a restored list of members may still name someone
		// removed since. Only a manager's device can open the vault again, so only it gets the feed,
		// and not in an export-only sign-in, which opens nothing again. In a people folder any member
		// can, for reading, once the list of members is confirmed.
		if err := s.vaultReadable(ctx, tx, record.Org, id); errors.Is(err, vault.ErrRestored) || errors.Is(err, vault.ErrFeedRestored) {
			member, _ := record.State.Member(user)
			ceiling, cerr := vaultCeiling(ctx, tx, record.Org, id, user)
			if cerr != nil {
				return cerr
			}
			kind, cerr := vaultKind(ctx, tx, record.Org, id)
			if cerr != nil {
				return cerr
			}
			if Exporting(ctx) || min(roleRank[member.Role], ceiling) < roleRank[vault.Manager] && (kind != vault.People || errors.Is(err, vault.ErrRestored)) {
				return err
			}
		} else if err != nil {
			return err
		}
		var fenced, restored int64
		if err := tx.QueryRowContext(ctx, `SELECT feed_restored,restored FROM drive_vaults WHERE org_id=? AND id=?`, record.Org, id).Scan(&fenced, &restored); err != nil {
			return err
		}
		state = VaultRestore{Feed: fenced != 0, Membership: restored != 0}
		if head, _, err = vaultTreeHead(ctx, tx, record.Org, id); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT seq,kind,body FROM drive_vault_feed WHERE org_id=? AND vault_id=? AND seq>? ORDER BY seq LIMIT ?`, record.Org, id, after, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if len(entries) == limit {
				more = true
				break
			}
			var seq int64
			var kind, body string
			if err := rows.Scan(&seq, &kind, &body); err != nil {
				return err
			}
			e, err := decodeFeedEntry(kind, body)
			if err != nil {
				return err
			}
			e.Seq = seq
			entries = append(entries, e)
		}
		return rows.Err()
	})
	return entries, head, more, state, err
}

// VaultTree pages a vault's placed, unpurged items by ID after afterID. head and feed are the
// tree head and feed cursor in the same transaction. nextID is "" on the last page.
func (s *Store) VaultTree(ctx context.Context, user, id, afterID string, limit int) (items []vault.TreeItem, head vault.TreeHead, feed int64, nextID string, err error) {
	if limit < 1 {
		return nil, head, 0, "", ErrInvalid
	}
	err = s.readTransaction(ctx, func(tx *sql.Tx) error {
		items, head, feed, nextID = []vault.TreeItem{}, vault.TreeHead{}, 0, ""
		record, _, err := s.vaultContentScope(ctx, tx, user, id)
		if err != nil {
			return err
		}
		if head, feed, err = vaultTreeHead(ctx, tx, record.Org, id); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT s.file_id,s.kind,s.parent,s.state,s.placement,s.statement,
(SELECT COALESCE(MAX(v.revision),0) FROM drive_vault_versions v WHERE v.org_id=s.org_id AND v.vault_id=s.vault_id AND v.file_id=s.file_id)
FROM drive_vault_file_states s WHERE s.org_id=? AND s.vault_id=? AND s.kind IS NOT NULL AND s.state!='purged' AND s.file_id>?
ORDER BY s.file_id LIMIT ?`, record.Org, id, afterID, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if len(items) == limit {
				nextID = items[limit-1].ID
				break
			}
			var it vault.TreeItem
			var placement, statement string
			if err := rows.Scan(&it.ID, &it.Kind, &it.Parent, &it.State, &placement, &statement, &it.Latest); err != nil {
				return err
			}
			if err := errors.Join(vault.Decode(strings.NewReader(placement), &it.Placement), vault.Decode(strings.NewReader(statement), &it.Statement)); err != nil {
				return err
			}
			items = append(items, it)
		}
		return rows.Err()
	})
	return items, head, feed, nextID, err
}

// treeVersion is the schema version whose transaction backfills the feed (backfillVaultFeed).
const treeVersion = 38

// backfillVaultFeed gives each vault from before schema 38 a feed of the versions it already
// holds, so a client can verify them: for each file, every revision in order, as its manifest
// or, for a version S1 purged, the member-signed purge statement. Entries are ordered by the
// membership head each version cites, so heads never go back along the feed; a purge takes
// the place of its revision. Files S1 purged whole have nothing left to show.
func backfillVaultFeed(ctx context.Context, tx *sql.Tx) error {
	type entry struct {
		org, vault, file string
		revision, head   int64
		kind, body       string
	}
	rows, err := tx.QueryContext(ctx, `SELECT x.org_id,x.vault_id,x.file_id,x.revision,x.kind,x.body FROM (
 SELECT org_id,vault_id,file_id,revision,'version' AS kind,manifest AS body FROM drive_vault_versions
 UNION ALL SELECT org_id,vault_id,file_id,revision,'op',statement FROM drive_vault_version_purges) x
WHERE NOT EXISTS(SELECT 1 FROM drive_vault_file_states s WHERE s.org_id=x.org_id AND s.vault_id=x.vault_id AND s.file_id=x.file_id AND s.state='purged')
ORDER BY x.org_id,x.vault_id,x.file_id,x.revision`)
	if err != nil {
		return err
	}
	var all []entry
	for rows.Next() {
		var e entry
		if err := rows.Scan(&e.org, &e.vault, &e.file, &e.revision, &e.kind, &e.body); err != nil {
			rows.Close()
			return err
		}
		if e.kind == "version" {
			var r vault.Revision
			if err := json.Unmarshal([]byte(e.body), &r); err != nil {
				rows.Close()
				return err
			}
			e.head = r.Head.Sequence
		} else if n := len(all); n > 0 && all[n-1].vault == e.vault && all[n-1].file == e.file {
			e.head = all[n-1].head
		}
		all = append(all, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	slices.SortStableFunc(all, func(a, b entry) int {
		return cmp.Or(cmp.Compare(a.org, b.org), cmp.Compare(a.vault, b.vault), cmp.Compare(a.head, b.head),
			cmp.Compare(a.file, b.file), cmp.Compare(a.revision, b.revision))
	})
	for _, e := range all {
		if err := insertVaultFeedRow(ctx, tx, e.org, e.vault, e.kind, e.body); err != nil {
			return err
		}
	}
	return nil
}
