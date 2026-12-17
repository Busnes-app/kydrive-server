package drive

import (
	"context"
	"database/sql"
	"strings"
)

// orgUsageVersion is the drive schema version (55) that adds incremental org byte accounting
// (drive_org_usage) and missing hot-path indexes.
const orgUsageVersion = 55

// orgUsageSchema creates drive_org_usage, its trigger maintenance across all 7 byte-bearing
// tables, and missing hot-path indexes on feed links, public links, unresolved writes,
// completion leases, and pending editor checkpoints.
func orgUsageSchema(d dialect) string {
	var b strings.Builder
	b.WriteString(`
CREATE TABLE drive_org_usage (
 org_id TEXT PRIMARY KEY REFERENCES drive_orgs(id) ON DELETE CASCADE,
 bytes BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS drive_vault_feed_epoch_link ON drive_vault_feed(org_id, vault_id, epoch, link_sequence);
CREATE INDEX IF NOT EXISTS drive_public_links_blob ON drive_public_links(blob) WHERE released = 0;
CREATE INDEX IF NOT EXISTS drive_unresolved_writes_org ON drive_unresolved_writes(org, hidden, at);
CREATE INDEX IF NOT EXISTS drive_completions_org ON drive_completions(org, lease);
CREATE INDEX IF NOT EXISTS drive_vault_editor_blobs_pending ON drive_vault_editor_blobs(binding_id) WHERE checkpoint_digest IS NULL AND checkpoint_until > 0;
`)

	addDirect := func(orgExpr, deltaExpr string) string {
		return "INSERT INTO drive_org_usage(org_id,bytes) VALUES(" + orgExpr + "," + deltaExpr + ") ON CONFLICT(org_id) DO UPDATE SET bytes=drive_org_usage.bytes+excluded.bytes;"
	}
	addSelect := func(selectSQL string) string {
		return "INSERT INTO drive_org_usage(org_id,bytes) " + selectSQL + " ON CONFLICT(org_id) DO UPDATE SET bytes=drive_org_usage.bytes+excluded.bytes;"
	}

	// 1. drive_versions (joined to drive_files -> drive_workspaces for org_id).
	b.WriteString(d.afterTrigger("drive_versions_usage_ins", "INSERT", "drive_versions",
		"NEW.size<>0",
		addSelect("SELECT w.org_id,NEW.size FROM drive_files f JOIN drive_workspaces w ON w.id=f.workspace WHERE f.id=NEW.file_id")))
	b.WriteString(d.afterTrigger("drive_versions_usage_del", "DELETE", "drive_versions",
		"OLD.size<>0",
		addSelect("SELECT w.org_id,-OLD.size FROM drive_files f JOIN drive_workspaces w ON w.id=f.workspace WHERE f.id=OLD.file_id")))
	b.WriteString(d.afterTrigger("drive_versions_usage_upd", "UPDATE", "drive_versions",
		"NEW.size<>OLD.size",
		addSelect("SELECT w.org_id,NEW.size-OLD.size FROM drive_files f JOIN drive_workspaces w ON w.id=f.workspace WHERE f.id=NEW.file_id")))

	// 2. drive_vault_versions (direct org_id).
	b.WriteString(d.afterTrigger("drive_vault_versions_usage_ins", "INSERT", "drive_vault_versions",
		"NEW.size<>0", addDirect("NEW.org_id", "NEW.size")))
	b.WriteString(d.afterTrigger("drive_vault_versions_usage_del", "DELETE", "drive_vault_versions",
		"OLD.size<>0", addDirect("OLD.org_id", "-OLD.size")))
	b.WriteString(d.afterTrigger("drive_vault_versions_usage_upd", "UPDATE", "drive_vault_versions",
		"NEW.size<>OLD.size", addDirect("NEW.org_id", "NEW.size-OLD.size")))

	// 3. drive_vault_uploads (direct org_id).
	b.WriteString(d.afterTrigger("drive_vault_uploads_usage_ins", "INSERT", "drive_vault_uploads",
		"NEW.size<>0", addDirect("NEW.org_id", "NEW.size")))
	b.WriteString(d.afterTrigger("drive_vault_uploads_usage_del", "DELETE", "drive_vault_uploads",
		"OLD.size<>0", addDirect("OLD.org_id", "-OLD.size")))
	b.WriteString(d.afterTrigger("drive_vault_uploads_usage_upd", "UPDATE", "drive_vault_uploads",
		"NEW.size<>OLD.size", addDirect("NEW.org_id", "NEW.size-OLD.size")))

	// 4. drive_vault_rooms (history_bytes + history_pending, joined via drive_vault_bindings).
	b.WriteString(d.afterTrigger("drive_vault_rooms_usage_ins", "INSERT", "drive_vault_rooms",
		"NEW.history_bytes+NEW.history_pending<>0",
		addSelect("SELECT b.org_id,NEW.history_bytes+NEW.history_pending FROM drive_vault_bindings b WHERE b.binding_id=NEW.binding_id")))
	b.WriteString(d.afterTrigger("drive_vault_rooms_usage_del", "DELETE", "drive_vault_rooms",
		"OLD.history_bytes+OLD.history_pending<>0",
		addSelect("SELECT b.org_id,-(OLD.history_bytes+OLD.history_pending) FROM drive_vault_bindings b WHERE b.binding_id=OLD.binding_id")))
	b.WriteString(d.afterTrigger("drive_vault_rooms_usage_upd", "UPDATE", "drive_vault_rooms",
		"NEW.history_bytes+NEW.history_pending<>OLD.history_bytes+OLD.history_pending",
		addSelect("SELECT b.org_id,(NEW.history_bytes+NEW.history_pending)-(OLD.history_bytes+OLD.history_pending) FROM drive_vault_bindings b WHERE b.binding_id=NEW.binding_id")))

	// 5. drive_vault_editor_blobs (committed checkpoints only: checkpoint_digest IS NOT NULL;
	// time-expiring reservations with checkpoint_digest IS NULL are read from the partial index).
	b.WriteString(d.afterTrigger("drive_vault_editor_blobs_usage_ins", "INSERT", "drive_vault_editor_blobs",
		"NEW.checkpoint_digest IS NOT NULL AND NEW.checkpoint_size<>0",
		addSelect("SELECT b.org_id,NEW.checkpoint_size FROM drive_vault_bindings b WHERE b.binding_id=NEW.binding_id")))
	b.WriteString(d.afterTrigger("drive_vault_editor_blobs_usage_del", "DELETE", "drive_vault_editor_blobs",
		"OLD.checkpoint_digest IS NOT NULL AND OLD.checkpoint_size<>0",
		addSelect("SELECT b.org_id,-OLD.checkpoint_size FROM drive_vault_bindings b WHERE b.binding_id=OLD.binding_id")))
	b.WriteString(d.afterTrigger("drive_vault_editor_blobs_usage_upd", "UPDATE", "drive_vault_editor_blobs",
		"(CASE WHEN NEW.checkpoint_digest IS NOT NULL THEN NEW.checkpoint_size ELSE 0 END)<>(CASE WHEN OLD.checkpoint_digest IS NOT NULL THEN OLD.checkpoint_size ELSE 0 END)",
		addSelect("SELECT b.org_id,(CASE WHEN NEW.checkpoint_digest IS NOT NULL THEN NEW.checkpoint_size ELSE 0 END)-(CASE WHEN OLD.checkpoint_digest IS NOT NULL THEN OLD.checkpoint_size ELSE 0 END) FROM drive_vault_bindings b WHERE b.binding_id=NEW.binding_id")))

	// 6. drive_upload_sessions (size when reserved=true, joined to drive_workspaces).
	b.WriteString(d.afterTrigger("drive_upload_sessions_usage_ins", "INSERT", "drive_upload_sessions",
		"NEW.reserved=true AND NEW.size<>0",
		addSelect("SELECT w.org_id,NEW.size FROM drive_workspaces w WHERE w.id=NEW.workspace")))
	b.WriteString(d.afterTrigger("drive_upload_sessions_usage_del", "DELETE", "drive_upload_sessions",
		"OLD.reserved=true AND OLD.size<>0",
		addSelect("SELECT w.org_id,-OLD.size FROM drive_workspaces w WHERE w.id=OLD.workspace")))
	b.WriteString(d.afterTrigger("drive_upload_sessions_usage_upd", "UPDATE", "drive_upload_sessions",
		"(CASE WHEN NEW.reserved=true THEN NEW.size ELSE 0 END)<>(CASE WHEN OLD.reserved=true THEN OLD.size ELSE 0 END)",
		addSelect("SELECT w.org_id,(CASE WHEN NEW.reserved=true THEN NEW.size ELSE 0 END)-(CASE WHEN OLD.reserved=true THEN OLD.size ELSE 0 END) FROM drive_workspaces w WHERE w.id=NEW.workspace")))

	// 7. drive_public_links (size when released=0, direct org_id).
	b.WriteString(d.afterTrigger("drive_public_links_usage_ins", "INSERT", "drive_public_links",
		"NEW.released=0 AND NEW.size<>0", addDirect("NEW.org_id", "NEW.size")))
	b.WriteString(d.afterTrigger("drive_public_links_usage_del", "DELETE", "drive_public_links",
		"OLD.released=0 AND OLD.size<>0", addDirect("OLD.org_id", "-OLD.size")))
	b.WriteString(d.afterTrigger("drive_public_links_usage_upd", "UPDATE", "drive_public_links",
		"(CASE WHEN NEW.released=0 THEN NEW.size ELSE 0 END)<>(CASE WHEN OLD.released=0 THEN OLD.size ELSE 0 END)",
		addDirect("NEW.org_id", "(CASE WHEN NEW.released=0 THEN NEW.size ELSE 0 END)-(CASE WHEN OLD.released=0 THEN OLD.size ELSE 0 END)")))

	// Explicit child deletion before parent delete so ON DELETE CASCADE paths fire child
	// AFTER DELETE triggers identically on both SQLite and PostgreSQL without double-subtracting.
	b.WriteString(d.beforeDeleteTrigger("drive_vault_bindings_usage_del", "drive_vault_bindings",
		"DELETE FROM drive_vault_rooms WHERE binding_id=OLD.binding_id;\nDELETE FROM drive_vault_editor_blobs WHERE binding_id=OLD.binding_id;"))
	b.WriteString(d.beforeDeleteTrigger("drive_vaults_usage_del", "drive_vaults",
		"DELETE FROM drive_vault_versions WHERE org_id=OLD.org_id AND vault_id=OLD.id;\nDELETE FROM drive_vault_uploads WHERE org_id=OLD.org_id AND vault_id=OLD.id;\nDELETE FROM drive_vault_bindings WHERE org_id=OLD.org_id AND vault_id=OLD.id;"))

	return b.String()
}

// fillOrgUsage backfills drive_org_usage from existing rows during the schema 55 upgrade.
func fillOrgUsage(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO drive_org_usage(org_id,bytes)
SELECT id,total FROM (
 SELECT o.id,
  (SELECT COALESCE(SUM(v.size),0) FROM drive_versions v JOIN drive_files f ON f.id=v.file_id JOIN drive_workspaces w ON w.id=f.workspace WHERE w.org_id=o.id)
 +(SELECT COALESCE(SUM(size),0) FROM drive_vault_versions WHERE org_id=o.id)
 +(SELECT COALESCE(SUM(x.checkpoint_size),0) FROM drive_vault_editor_blobs x JOIN drive_vault_bindings b USING(binding_id) WHERE b.org_id=o.id AND x.checkpoint_digest IS NOT NULL)
 +(SELECT COALESCE(SUM(size),0) FROM drive_vault_uploads WHERE org_id=o.id)
 +(SELECT COALESCE(SUM(r.history_bytes+r.history_pending),0) FROM drive_vault_rooms r JOIN drive_vault_bindings b USING(binding_id) WHERE b.org_id=o.id)
 +(SELECT COALESCE(SUM(u.size),0) FROM drive_upload_sessions u JOIN drive_workspaces w ON w.id=u.workspace WHERE w.org_id=o.id AND u.reserved=true)
 +(SELECT COALESCE(SUM(size),0) FROM drive_public_links WHERE org_id=o.id AND released=0) AS total
 FROM drive_orgs o
) u WHERE u.total<>0`)
	return err
}
