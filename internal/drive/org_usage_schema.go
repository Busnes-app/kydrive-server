package drive

import (
	"context"
	"database/sql"
	"strings"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// orgUsageVersion is the drive schema version (57) that adds sharded incremental org byte
// accounting (drive_org_usage_buckets + drive_org_usage view), cached vault feed heads on
// drive_vaults, and missing hot-path indexes.
const orgUsageVersion = 57

// usageBucket returns a deterministic SQL expression mapping a row key (file_id, vault_id,
// upload id, room, blob, etc.) to a bucket in [0, 63] identically on SQLite and PostgreSQL.
func (d dialect) usageBucket(expr string) string {
	if d.pg {
		return "((ascii(substr(" + expr + ",1,1))*31+ascii(substr(" + expr + ",2,1))*17+ascii(substr(" + expr + ",GREATEST(1,length(" + expr + ")-1),1))*7+ascii(substr(" + expr + ",length(" + expr + "),1))*13)&63)"
	}
	return "((COALESCE(unicode(substr(" + expr + ",1,1)),0)*31+COALESCE(unicode(substr(" + expr + ",2,1)),0)*17+COALESCE(unicode(substr(" + expr + ",max(1,length(" + expr + ")-1),1)),0)*7+COALESCE(unicode(substr(" + expr + ",length(" + expr + "),1)),0)*13)&63)"
}

// orgUsageSchema creates drive_org_usage_buckets (64 shards per org), the drive_org_usage
// aggregate view, its trigger maintenance across all 7 byte-bearing tables, cached feed-head
// columns on drive_vaults, and missing hot-path indexes on feed links, public links,
// unresolved writes, completion leases, and pending editor checkpoints.
func orgUsageSchema(d dialect) string {
	var b strings.Builder
	b.WriteString(`
CREATE TABLE drive_org_usage_buckets (
 org_id TEXT NOT NULL REFERENCES drive_orgs(id) ON DELETE CASCADE,
 bucket BIGINT NOT NULL CHECK(bucket >= 0 AND bucket < 64),
 bytes BIGINT NOT NULL DEFAULT 0,
 PRIMARY KEY(org_id, bucket)
);
CREATE VIEW drive_org_usage AS
SELECT org_id, CAST(COALESCE(SUM(bytes),0) AS BIGINT) AS bytes
FROM drive_org_usage_buckets
GROUP BY org_id;
ALTER TABLE drive_vaults ADD COLUMN feed_head_seq BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_vaults ADD COLUMN feed_epoch BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_vaults ADD COLUMN feed_link_seq BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_vaults ADD COLUMN feed_head_hash TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS drive_vault_feed_epoch_link ON drive_vault_feed(org_id, vault_id, epoch, link_sequence);
CREATE INDEX IF NOT EXISTS drive_public_links_blob ON drive_public_links(blob) WHERE released = 0;
CREATE INDEX IF NOT EXISTS drive_unresolved_writes_org ON drive_unresolved_writes(org, hidden, at);
CREATE INDEX IF NOT EXISTS drive_completions_org ON drive_completions(org, lease);
CREATE INDEX IF NOT EXISTS drive_vault_editor_blobs_pending ON drive_vault_editor_blobs(binding_id) WHERE checkpoint_digest IS NULL AND checkpoint_until > 0;
`)

	addDirect := func(orgExpr, keyExpr, deltaExpr string) string {
		return "INSERT INTO drive_org_usage_buckets(org_id,bucket,bytes) VALUES(" + orgExpr + "," + d.usageBucket(keyExpr) + "," + deltaExpr + ") ON CONFLICT(org_id,bucket) DO UPDATE SET bytes=drive_org_usage_buckets.bytes+excluded.bytes;"
	}
	addSelect := func(selectSQL string) string {
		return "INSERT INTO drive_org_usage_buckets(org_id,bucket,bytes) " + selectSQL + " ON CONFLICT(org_id,bucket) DO UPDATE SET bytes=drive_org_usage_buckets.bytes+excluded.bytes;"
	}

	// 1. drive_versions (joined to drive_files -> drive_workspaces for org_id; bucketed by file_id).
	b.WriteString(d.afterTrigger("drive_versions_usage_ins", "INSERT", "drive_versions",
		"NEW.size<>0",
		addSelect("SELECT w.org_id,"+d.usageBucket("NEW.file_id")+",NEW.size FROM drive_files f JOIN drive_workspaces w ON w.id=f.workspace WHERE f.id=NEW.file_id")))
	b.WriteString(d.afterTrigger("drive_versions_usage_del", "DELETE", "drive_versions",
		"OLD.size<>0",
		addSelect("SELECT w.org_id,"+d.usageBucket("OLD.file_id")+",-OLD.size FROM drive_files f JOIN drive_workspaces w ON w.id=f.workspace WHERE f.id=OLD.file_id")))
	b.WriteString(d.afterTrigger("drive_versions_usage_upd", "UPDATE", "drive_versions",
		"NEW.size<>OLD.size",
		addSelect("SELECT w.org_id,"+d.usageBucket("NEW.file_id")+",NEW.size-OLD.size FROM drive_files f JOIN drive_workspaces w ON w.id=f.workspace WHERE f.id=NEW.file_id")))

	// 2. drive_vault_versions (direct org_id; bucketed by file_id).
	b.WriteString(d.afterTrigger("drive_vault_versions_usage_ins", "INSERT", "drive_vault_versions",
		"NEW.size<>0", addDirect("NEW.org_id", "NEW.file_id", "NEW.size")))
	b.WriteString(d.afterTrigger("drive_vault_versions_usage_del", "DELETE", "drive_vault_versions",
		"OLD.size<>0", addDirect("OLD.org_id", "OLD.file_id", "-OLD.size")))
	b.WriteString(d.afterTrigger("drive_vault_versions_usage_upd", "UPDATE", "drive_vault_versions",
		"NEW.size<>OLD.size", addDirect("NEW.org_id", "NEW.file_id", "NEW.size-OLD.size")))

	// 3. drive_vault_uploads (direct org_id; bucketed by upload id).
	b.WriteString(d.afterTrigger("drive_vault_uploads_usage_ins", "INSERT", "drive_vault_uploads",
		"NEW.size<>0", addDirect("NEW.org_id", "NEW.id", "NEW.size")))
	b.WriteString(d.afterTrigger("drive_vault_uploads_usage_del", "DELETE", "drive_vault_uploads",
		"OLD.size<>0", addDirect("OLD.org_id", "OLD.id", "-OLD.size")))
	b.WriteString(d.afterTrigger("drive_vault_uploads_usage_upd", "UPDATE", "drive_vault_uploads",
		"NEW.size<>OLD.size", addDirect("NEW.org_id", "NEW.id", "NEW.size-OLD.size")))

	// 4. drive_vault_rooms (history_bytes + history_pending, joined via drive_vault_bindings; bucketed by room).
	b.WriteString(d.afterTrigger("drive_vault_rooms_usage_ins", "INSERT", "drive_vault_rooms",
		"NEW.history_bytes+NEW.history_pending<>0",
		addSelect("SELECT b.org_id,"+d.usageBucket("NEW.room")+",NEW.history_bytes+NEW.history_pending FROM drive_vault_bindings b WHERE b.binding_id=NEW.binding_id")))
	b.WriteString(d.afterTrigger("drive_vault_rooms_usage_del", "DELETE", "drive_vault_rooms",
		"OLD.history_bytes+OLD.history_pending<>0",
		addSelect("SELECT b.org_id,"+d.usageBucket("OLD.room")+",-(OLD.history_bytes+OLD.history_pending) FROM drive_vault_bindings b WHERE b.binding_id=OLD.binding_id")))
	b.WriteString(d.afterTrigger("drive_vault_rooms_usage_upd", "UPDATE", "drive_vault_rooms",
		"NEW.history_bytes+NEW.history_pending<>OLD.history_bytes+OLD.history_pending",
		addSelect("SELECT b.org_id,"+d.usageBucket("NEW.room")+",(NEW.history_bytes+NEW.history_pending)-(OLD.history_bytes+OLD.history_pending) FROM drive_vault_bindings b WHERE b.binding_id=NEW.binding_id")))

	// 5. drive_vault_editor_blobs (committed checkpoints only: checkpoint_digest IS NOT NULL;
	// time-expiring reservations with checkpoint_digest IS NULL are read from the partial index; bucketed by blob).
	b.WriteString(d.afterTrigger("drive_vault_editor_blobs_usage_ins", "INSERT", "drive_vault_editor_blobs",
		"NEW.checkpoint_digest IS NOT NULL AND NEW.checkpoint_size<>0",
		addSelect("SELECT b.org_id,"+d.usageBucket("NEW.blob")+",NEW.checkpoint_size FROM drive_vault_bindings b WHERE b.binding_id=NEW.binding_id")))
	b.WriteString(d.afterTrigger("drive_vault_editor_blobs_usage_del", "DELETE", "drive_vault_editor_blobs",
		"OLD.checkpoint_digest IS NOT NULL AND OLD.checkpoint_size<>0",
		addSelect("SELECT b.org_id,"+d.usageBucket("OLD.blob")+",-OLD.checkpoint_size FROM drive_vault_bindings b WHERE b.binding_id=OLD.binding_id")))
	b.WriteString(d.afterTrigger("drive_vault_editor_blobs_usage_upd", "UPDATE", "drive_vault_editor_blobs",
		"(CASE WHEN NEW.checkpoint_digest IS NOT NULL THEN NEW.checkpoint_size ELSE 0 END)<>(CASE WHEN OLD.checkpoint_digest IS NOT NULL THEN OLD.checkpoint_size ELSE 0 END)",
		addSelect("SELECT b.org_id,"+d.usageBucket("NEW.blob")+",(CASE WHEN NEW.checkpoint_digest IS NOT NULL THEN NEW.checkpoint_size ELSE 0 END)-(CASE WHEN OLD.checkpoint_digest IS NOT NULL THEN OLD.checkpoint_size ELSE 0 END) FROM drive_vault_bindings b WHERE b.binding_id=NEW.binding_id")))

	// 6. drive_upload_sessions (size when reserved=true, joined to drive_workspaces; bucketed by session id).
	b.WriteString(d.afterTrigger("drive_upload_sessions_usage_ins", "INSERT", "drive_upload_sessions",
		"NEW.reserved=true AND NEW.size<>0",
		addSelect("SELECT w.org_id,"+d.usageBucket("NEW.id")+",NEW.size FROM drive_workspaces w WHERE w.id=NEW.workspace")))
	b.WriteString(d.afterTrigger("drive_upload_sessions_usage_del", "DELETE", "drive_upload_sessions",
		"OLD.reserved=true AND OLD.size<>0",
		addSelect("SELECT w.org_id,"+d.usageBucket("OLD.id")+",-OLD.size FROM drive_workspaces w WHERE w.id=OLD.workspace")))
	b.WriteString(d.afterTrigger("drive_upload_sessions_usage_upd", "UPDATE", "drive_upload_sessions",
		"(CASE WHEN NEW.reserved=true THEN NEW.size ELSE 0 END)<>(CASE WHEN OLD.reserved=true THEN OLD.size ELSE 0 END)",
		addSelect("SELECT w.org_id,"+d.usageBucket("NEW.id")+",(CASE WHEN NEW.reserved=true THEN NEW.size ELSE 0 END)-(CASE WHEN OLD.reserved=true THEN OLD.size ELSE 0 END) FROM drive_workspaces w WHERE w.id=NEW.workspace")))

	// 7. drive_public_links (size when released=0, direct org_id; bucketed by link id).
	b.WriteString(d.afterTrigger("drive_public_links_usage_ins", "INSERT", "drive_public_links",
		"NEW.released=0 AND NEW.size<>0", addDirect("NEW.org_id", "NEW.id", "NEW.size")))
	b.WriteString(d.afterTrigger("drive_public_links_usage_del", "DELETE", "drive_public_links",
		"OLD.released=0 AND OLD.size<>0", addDirect("OLD.org_id", "OLD.id", "-OLD.size")))
	b.WriteString(d.afterTrigger("drive_public_links_usage_upd", "UPDATE", "drive_public_links",
		"(CASE WHEN NEW.released=0 THEN NEW.size ELSE 0 END)<>(CASE WHEN OLD.released=0 THEN OLD.size ELSE 0 END)",
		addDirect("NEW.org_id", "NEW.id", "(CASE WHEN NEW.released=0 THEN NEW.size ELSE 0 END)-(CASE WHEN OLD.released=0 THEN OLD.size ELSE 0 END)")))

	// Explicit child deletion before parent delete so ON DELETE CASCADE paths fire child
	// AFTER DELETE triggers identically on both SQLite and PostgreSQL without double-subtracting.
	b.WriteString(d.beforeDeleteTrigger("drive_vault_bindings_usage_del", "drive_vault_bindings",
		"DELETE FROM drive_vault_rooms WHERE binding_id=OLD.binding_id;\nDELETE FROM drive_vault_editor_blobs WHERE binding_id=OLD.binding_id;"))
	b.WriteString(d.beforeDeleteTrigger("drive_vaults_usage_del", "drive_vaults",
		"DELETE FROM drive_vault_versions WHERE org_id=OLD.org_id AND vault_id=OLD.id;\nDELETE FROM drive_vault_uploads WHERE org_id=OLD.org_id AND vault_id=OLD.id;\nDELETE FROM drive_vault_bindings WHERE org_id=OLD.org_id AND vault_id=OLD.id;"))

	return b.String()
}

// fillOrgUsage backfills drive_org_usage_buckets from existing rows during the schema 57 upgrade.
func fillOrgUsage(ctx context.Context, tx *sql.Tx, d dialect) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO drive_org_usage_buckets(org_id,bucket,bytes)
SELECT org_id,bucket,SUM(bytes) FROM (
 SELECT w.org_id,`+d.usageBucket("v.file_id")+` AS bucket,v.size AS bytes FROM drive_versions v JOIN drive_files f ON f.id=v.file_id JOIN drive_workspaces w ON w.id=f.workspace WHERE v.size<>0
 UNION ALL SELECT org_id,`+d.usageBucket("file_id")+`,size FROM drive_vault_versions WHERE size<>0
 UNION ALL SELECT b.org_id,`+d.usageBucket("x.blob")+`,x.checkpoint_size FROM drive_vault_editor_blobs x JOIN drive_vault_bindings b USING(binding_id) WHERE x.checkpoint_digest IS NOT NULL AND x.checkpoint_size<>0
 UNION ALL SELECT org_id,`+d.usageBucket("id")+`,size FROM drive_vault_uploads WHERE size<>0
 UNION ALL SELECT b.org_id,`+d.usageBucket("r.room")+`,r.history_bytes+r.history_pending FROM drive_vault_rooms r JOIN drive_vault_bindings b USING(binding_id) WHERE r.history_bytes+r.history_pending<>0
 UNION ALL SELECT w.org_id,`+d.usageBucket("u.id")+`,u.size FROM drive_upload_sessions u JOIN drive_workspaces w ON w.id=u.workspace WHERE u.reserved=true AND u.size<>0
 UNION ALL SELECT org_id,`+d.usageBucket("id")+`,size FROM drive_public_links WHERE released=0 AND size<>0
) u GROUP BY org_id,bucket HAVING SUM(bytes)<>0`)
	return err
}

// fillVaultFeedHeads backfills cached feed_head_seq, feed_epoch, feed_link_seq, and
// feed_head_hash on drive_vaults from each vault's latest drive_vault_feed row during
// the schema 57 upgrade.
func fillVaultFeedHeads(ctx context.Context, tx *sql.Tx) error {
	type row struct {
		org, id             string
		seq, epoch, linkSeq int64
		linkPrev, kind, bod string
	}
	rows, err := tx.QueryContext(ctx, `SELECT v.org_id,v.id,f.seq,f.epoch,f.link_sequence,f.link_previous,f.kind,f.body
FROM drive_vaults v
JOIN drive_vault_feed f ON f.org_id=v.org_id AND f.vault_id=v.id
AND f.seq=(SELECT MAX(f2.seq) FROM drive_vault_feed f2 WHERE f2.org_id=v.org_id AND f2.vault_id=v.id)`)
	if err != nil {
		return err
	}
	var updates []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.org, &r.id, &r.seq, &r.epoch, &r.linkSeq, &r.linkPrev, &r.kind, &r.bod); err != nil {
			rows.Close()
			return err
		}
		updates = append(updates, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range updates {
		e, err := decodeFeedEntry(r.kind, r.bod)
		if err != nil {
			return err
		}
		link := vault.Link{Sequence: r.linkSeq, Previous: r.linkPrev, Record: e.Record()}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET feed_head_seq=?,feed_epoch=?,feed_link_seq=?,feed_head_hash=? WHERE org_id=? AND id=?`,
			r.seq, r.epoch, r.linkSeq, link.Hash(), r.org, r.id); err != nil {
			return err
		}
	}
	return nil
}
