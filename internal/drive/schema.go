package drive

import (
	"context"
	"database/sql"
	"fmt"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

// schema upgrades drive tables in place; entry i is version i+1. Append only: never edit
// a shipped entry. Files trashed before version 1 count from the upgrade, not the epoch.
var schema = []string{
	`ALTER TABLE drive_files ADD COLUMN trashed_at TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_files ADD COLUMN trash_batch TEXT NOT NULL DEFAULT '';
UPDATE drive_files SET trashed_at=strftime('%Y-%m-%dT%H:%M:%fZ','now') WHERE trashed;
CREATE TABLE drive_folders_v2(id TEXT PRIMARY KEY,workspace TEXT NOT NULL REFERENCES drive_workspaces(id),parent TEXT NOT NULL,name TEXT NOT NULL,trashed BOOLEAN NOT NULL DEFAULT false,trashed_at TEXT NOT NULL DEFAULT '',trash_batch TEXT NOT NULL DEFAULT '');
INSERT INTO drive_folders_v2(id,workspace,parent,name) SELECT id,workspace,parent,name FROM drive_folders;
DROP TABLE drive_folders;
ALTER TABLE drive_folders_v2 RENAME TO drive_folders;
CREATE UNIQUE INDEX drive_live_folders ON drive_folders(workspace,parent,name) WHERE trashed=false;
ALTER TABLE drive_workspaces ADD COLUMN trash_days INTEGER NOT NULL DEFAULT 0 CHECK(trash_days BETWEEN 0 AND 3650);
ALTER TABLE drive_workspaces ADD COLUMN keep_versions INTEGER NOT NULL DEFAULT 0 CHECK(keep_versions BETWEEN 0 AND 1000);`,
	`ALTER TABLE drive_files ADD COLUMN editor_epoch INTEGER NOT NULL DEFAULT 0;
ALTER TABLE drive_editor_sessions ADD COLUMN epoch INTEGER NOT NULL DEFAULT 0;`,
	`ALTER TABLE drive_versions ADD COLUMN sealed INTEGER NOT NULL DEFAULT 0;
CREATE INDEX drive_versions_blob ON drive_versions(blob);
CREATE TABLE drive_blob_retire(blob TEXT PRIMARY KEY);`,
	`ALTER TABLE drive_personal_workspaces ADD COLUMN owner_name TEXT NOT NULL DEFAULT '';
UPDATE drive_personal_workspaces SET owner_name=COALESCE((SELECT COALESCE(NULLIF(display_name,''),username) FROM users WHERE id=owner),'');`,
	// names.encryptNames finishes this step in the same transaction.
	`ALTER TABLE drive_files ADD COLUMN name_hmac TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_folders ADD COLUMN name_hmac TEXT NOT NULL DEFAULT '';
DROP INDEX drive_live_names;
DROP INDEX drive_live_folders;`,
	`ALTER TABLE drive_editor_sessions ADD COLUMN attempts INTEGER NOT NULL DEFAULT 0;
ALTER TABLE drive_editor_sessions ADD COLUMN next_attempt INTEGER NOT NULL DEFAULT 0;
CREATE INDEX drive_editor_pending ON drive_editor_sessions(next_attempt) WHERE revoked=true AND drop_done=false;
CREATE INDEX drive_editor_users ON drive_editor_sessions(user_id) WHERE revoked=false;
CREATE INDEX drive_files_workspace ON drive_files(workspace);`,
	`CREATE TABLE drive_upload_sessions(id TEXT PRIMARY KEY,owner TEXT NOT NULL,workspace TEXT NOT NULL REFERENCES drive_workspaces(id),parent TEXT NOT NULL,name TEXT NOT NULL,name_hmac TEXT NOT NULL,file TEXT NOT NULL,expected INTEGER NOT NULL,size INTEGER NOT NULL CHECK(size>=0),received INTEGER NOT NULL DEFAULT 0,expires INTEGER NOT NULL);
CREATE INDEX drive_upload_owner ON drive_upload_sessions(owner,expires);
CREATE TABLE drive_upload_segments(session TEXT NOT NULL REFERENCES drive_upload_sessions(id),start INTEGER NOT NULL,path TEXT NOT NULL,size INTEGER NOT NULL,PRIMARY KEY(session,start));`,
	`ALTER TABLE drive_upload_sessions ADD COLUMN completing INTEGER NOT NULL DEFAULT 0;`,
	`CREATE TABLE drive_app_passwords(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,name TEXT NOT NULL,hash TEXT NOT NULL UNIQUE,created TEXT NOT NULL,last_used INTEGER NOT NULL DEFAULT 0);
CREATE INDEX drive_app_passwords_user ON drive_app_passwords(user_id);`,
	// 'link' principals arrive with organisation links; the check allows them now because SQLite
	// cannot alter a CHECK later.
	`CREATE TABLE drive_shares(id TEXT PRIMARY KEY,workspace TEXT NOT NULL REFERENCES drive_workspaces(id),resource_kind TEXT NOT NULL CHECK(resource_kind IN ('folder','file')),resource_id TEXT NOT NULL,principal_kind TEXT NOT NULL CHECK(principal_kind IN ('group','user','link')),principal_id TEXT NOT NULL,role TEXT NOT NULL CHECK(role IN ('reader','editor','manager')),created_by TEXT NOT NULL,created TEXT NOT NULL,UNIQUE(resource_kind,resource_id,principal_kind,principal_id));
CREATE INDEX drive_shares_resource ON drive_shares(resource_id);
CREATE INDEX drive_shares_principal ON drive_shares(principal_kind,principal_id);
ALTER TABLE drive_workspaces ADD COLUMN editors_share INTEGER NOT NULL DEFAULT 0;`,
	// One table for organisation and (later) guest links; guest columns are unused by 'org'.
	`CREATE TABLE drive_links(id TEXT PRIMARY KEY,workspace TEXT NOT NULL REFERENCES drive_workspaces(id),resource_kind TEXT NOT NULL CHECK(resource_kind IN ('folder','file')),resource_id TEXT NOT NULL,role TEXT NOT NULL CHECK(role IN ('reader','editor')),scope TEXT NOT NULL CHECK(scope IN ('org','guest')),token_hash TEXT NOT NULL UNIQUE,expires INTEGER NOT NULL DEFAULT 0,password_hash TEXT NOT NULL DEFAULT '',upload_only INTEGER NOT NULL DEFAULT 0,created_by TEXT NOT NULL,created TEXT NOT NULL,revoked INTEGER NOT NULL DEFAULT 0);
CREATE INDEX drive_links_resource ON drive_links(resource_id);
CREATE TABLE drive_link_users(link TEXT NOT NULL REFERENCES drive_links(id),user_id TEXT NOT NULL,opened TEXT NOT NULL,PRIMARY KEY(link,user_id));`,
	// Client mtime; '' falls back to the version's creation time.
	`ALTER TABLE drive_versions ADD COLUMN mtime TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_upload_sessions ADD COLUMN mtime TEXT NOT NULL DEFAULT '';`,
	// drive_change_floor is the highest pruned seq per workspace: a cursor below it missed rows.
	`CREATE TABLE drive_changes(seq INTEGER PRIMARY KEY AUTOINCREMENT,workspace TEXT NOT NULL,kind TEXT NOT NULL CHECK(kind IN ('file','folder')),item TEXT NOT NULL,created INTEGER NOT NULL);
CREATE INDEX drive_changes_ws ON drive_changes(workspace,seq);
CREATE TABLE drive_change_floor(workspace TEXT PRIMARY KEY,seq INTEGER NOT NULL);`,
	`CREATE TABLE drive_devices(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,name TEXT NOT NULL,platform TEXT NOT NULL,hash TEXT NOT NULL UNIQUE,created TEXT NOT NULL,last_used INTEGER NOT NULL,revoked_at INTEGER NOT NULL DEFAULT 0,wipe INTEGER NOT NULL DEFAULT 0);
CREATE INDEX drive_devices_user ON drive_devices(user_id);
CREATE TABLE drive_device_codes(code_hash TEXT PRIMARY KEY,user_id TEXT NOT NULL,name TEXT NOT NULL,platform TEXT NOT NULL,challenge TEXT NOT NULL,expires INTEGER NOT NULL,used INTEGER NOT NULL DEFAULT 0);`,
	// AI agent tokens share the app password table; existing rows stay WebDAV passwords. An agent
	// token may be limited to one workspace (root_folder '') or folder.
	`ALTER TABLE drive_app_passwords ADD COLUMN scope TEXT NOT NULL DEFAULT 'dav' CHECK(scope IN ('dav','mcp:read','mcp:write'));
ALTER TABLE drive_app_passwords ADD COLUMN root_workspace TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_app_passwords ADD COLUMN root_folder TEXT NOT NULL DEFAULT '';`,
	// Blobs sealed as KYB1, which UpgradeBlobs rewrites as KYB2; every new blob is KYB2.
	`CREATE TABLE drive_blob_kyb1(blob TEXT PRIMARY KEY);
INSERT INTO drive_blob_kyb1(blob) SELECT DISTINCT blob FROM drive_versions WHERE sealed=1;`,
	// Editor sessions record the sign-in they were opened through (login_at in Unix
	// nanoseconds), so a back-channel logout reaches them after the browser session is gone.
	// Open editor sessions of directory accounts predate that binding, so no logout could
	// reach them: revoke them once, here.
	`ALTER TABLE drive_editor_sessions ADD COLUMN sso_sid TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_editor_sessions ADD COLUMN login_at INTEGER NOT NULL DEFAULT 0;
CREATE INDEX drive_editor_sids ON drive_editor_sessions(sso_sid) WHERE revoked=false AND sso_sid!='';
UPDATE drive_files SET editor_epoch=editor_epoch+1 WHERE id IN (SELECT file_id FROM drive_editor_sessions WHERE revoked=false AND user_id IN (SELECT id FROM users WHERE sso_provider!='local'));
UPDATE drive_editor_sessions SET revoked=true WHERE revoked=false AND user_id IN (SELECT id FROM users WHERE sso_provider!='local');`,
	// A deleted shared workspace keeps its rows until purge; deleted_at (RFC 3339, '' = live)
	// takes away every access to it (access.go) and starts its recovery period.
	`ALTER TABLE drive_workspaces ADD COLUMN deleted_at TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_workspaces ADD COLUMN deleted_by TEXT NOT NULL DEFAULT '';
CREATE INDEX drive_folders_workspace ON drive_folders(workspace);`,
	// An editor session opened with a service token names it, so revoking the token ends it.
	// Open sessions with no sign-in binding (login_at 0) came from service tokens, which no
	// revocation could reach, or are local sign-ins older than schema 17: revoke them once, here.
	`ALTER TABLE drive_editor_sessions ADD COLUMN service_token TEXT NOT NULL DEFAULT '';
UPDATE drive_files SET editor_epoch=editor_epoch+1 WHERE id IN (SELECT file_id FROM drive_editor_sessions WHERE revoked=false AND login_at=0);
UPDATE drive_editor_sessions SET revoked=true WHERE revoked=false AND login_at=0;`,
	// A live file and a live folder never share a name in one parent: WebDAV and the desktop
	// client could reach only one. The message makes uniqueViolation report ErrConflict.
	nameFreeSchema(sqlite),
	// KyPost (peer.go): each user's choice of the per-user switch, their Mail attachments
	// folder and the upload tickets KyPost holds (token hashes only; names sealed; pairing is
	// the issuing pairing's keyed fingerprint).
	`CREATE TABLE drive_peer_settings(user_id TEXT PRIMARY KEY,enabled INTEGER NOT NULL);
CREATE TABLE drive_peer_folders(owner TEXT PRIMARY KEY,folder TEXT NOT NULL);
CREATE TABLE drive_peer_tickets(id TEXT PRIMARY KEY,token_hash TEXT NOT NULL UNIQUE,owner TEXT NOT NULL,name TEXT NOT NULL,size INTEGER NOT NULL,expires INTEGER NOT NULL,pairing TEXT NOT NULL,session TEXT NOT NULL DEFAULT '');
CREATE INDEX drive_peer_tickets_owner ON drive_peer_tickets(owner,expires);`,
	// Files a user chose in the picker's copy mode (suite_pick.go): KyPost may fetch only these,
	// until expires.
	`CREATE TABLE drive_peer_picks(owner TEXT NOT NULL,file TEXT NOT NULL,expires INTEGER NOT NULL,PRIMARY KEY(owner,file));`,
	// Users who let KyPost make guest links (peer.go); no row is off.
	`CREATE TABLE drive_peer_guest(user_id TEXT PRIMARY KEY);`,
	// KyPost viewing copies (viewcopies.go); not files, counted in the owner's quota.
	// user_id, sso_sid, login_at and service_token (always empty) match drive_editor_sessions, so
	// revokeEditors' filters apply.
	`CREATE TABLE drive_view_copies(id TEXT PRIMARY KEY,user_id TEXT NOT NULL,workspace TEXT NOT NULL,name TEXT NOT NULL,size INTEGER NOT NULL,pairing TEXT NOT NULL,token_hash TEXT UNIQUE,ticket_expires INTEGER NOT NULL,expires INTEGER NOT NULL,blob TEXT NOT NULL DEFAULT '',sso_sid TEXT NOT NULL DEFAULT '',login_at INTEGER NOT NULL DEFAULT 0,revoked INTEGER NOT NULL DEFAULT 0,dropped INTEGER NOT NULL DEFAULT 0,next_attempt INTEGER NOT NULL DEFAULT 0,service_token TEXT NOT NULL DEFAULT '');
	CREATE INDEX drive_view_copies_workspace ON drive_view_copies(workspace);
	CREATE INDEX drive_view_copies_user ON drive_view_copies(user_id);`,
	// Suite groups (suitegroups.go): one shared workspace and one local group per KyIdentity
	// suite group, keyed on its ID. Rows are never deleted.
	`CREATE TABLE drive_suite_groups(kyid TEXT PRIMARY KEY,workspace TEXT NOT NULL UNIQUE REFERENCES drive_workspaces(id),grp TEXT NOT NULL UNIQUE REFERENCES groups(id));`,
	// Device signing keys (devices.go): the P-256 SPKI DER, std base64, a device enrolled when it
	// linked. Empty for a device linked before signing.
	`ALTER TABLE drive_devices ADD COLUMN pubkey TEXT NOT NULL DEFAULT '';`,
	// Tenancy (tenancy.go): the org registry, org_id on every org-owned table, and triggers.
	tenancySchema(sqlite, orgOwned, orgNullable),
	// Staff administrators (tenancy.go, D9): on a multi-tenant database only the staff org
	// holds role='admin'.
	staffAdminSchema(sqlite),
	erasuresSchema(sqlite),
	poolSchema(sqlite),
	cellsSearchSchema(sqlite),
	vaultSchema(sqlite),
	vaultDocumentsSchema,
	vaultEditorBlobsSchema,
	vaultCheckpointsSchema,
	vaultRecoverySchema,
	vaultStorageSchema,
	vaultTreeSchema,
	vaultHistorySchema,
	// Recovery chain eras and bytes (vault_recovery.go, DB-M2); fillRecoveryEras fills them.
	vaultRecoveryErasSchema,
	// Completion leases and their fair queue (admission.go, DB-H3).
	completionsSchema,
	// Vault metadata allowance and per-vault rates (vault_meter.go, DB-H2).
	vaultMeterSchema,
	vaultRestoredSchema,
	suiteFeedSchema,
	fileReservationSchema,
	// Workspace vaults (vault_workspace.go): one vault per workspace.
	workspaceVaultsSchema(sqlite),
	// Public links (publiclinks.go, docs/PUBLIC-LINKS.md).
	publicLinksSchema(sqlite),
	vaultWitnessRestoredSchema,
	// The recovery identity's keyring envelope (vault_recovery.go).
	vaultRecoveryEnvelopeSchema,
	// Hosted session & device lifetime ceilings, vault-browser SSO binding, and 90d service token cap.
	deviceSessionLifetimeSchema,
	// Logout lookups of device codes and devices by approving session and SID.
	deviceLogoutIndexSchema,
	// The witnessed feed log (vault_feed.go); fillVaultFeedLinks fills existing rows.
	vaultFeedLinkSchema(sqlite),
	// When a purged org's and an erased member's objects leave storage (orgpurge.go).
	storageErasureSchema,
	// Write intent outcomes (vault_intents.go, rollback spec 2026-12-17 §4.4); drive schema 54.
	vaultIntentSchema,
	// Operator restore notices and the restart reports (vault_notice.go); drive schema 55.
	vaultNoticeSchema,
	// The divergence self-check's last sweep (vault_selfcheck.go); drive schema 56.
	vaultSelfCheckSchema,
	// Incremental org byte accounting and hot-path indexes (org_usage_schema.go); drive schema 57.
	orgUsageSchema(sqlite),
	uploadReceiptSchema,
	endedDevicesSchema,
	// Vault records given back after a restore (replay.go); drive schema 60.
	vaultReplayedSchema,
	removalsSchema,
	unreadAccountsSchema,
	orgExportSchema,
	// Encrypted files nobody placed yet (vault_unplaced.go); drive schema 64.
	vaultUnplacedSchema,
	// The lines of who saves next (vault_turns.go); drive schema 65.
	vaultTurnsSchema,
	// People folders (people_folders.go); drive schema 66.
	peopleFoldersSchema(sqlite),
	// The sign-in of a hosted phone (native_sign_in.go); drive schema 67.
	nativeSignInSchema(sqlite),
	// The KyIdentity tokens of that sign-in (identity_tokens.go); drive schema 68.
	phoneSignInTokensSchema(sqlite),
	// Releases of workspaces that stay closed after a restore (vault_releases.go); drive schema 69.
	vaultReleasesSchema,
}

// deviceLogoutIndexSchema is drive schema 51: a logout finds the device codes and vault-browser
// devices of its own session, SID or user by index instead of scanning them all. Schema 50's
// partial device indexes gave the planner no way to match a bound sid or hash, so they are
// replaced by ones whose predicate the queries repeat. A pending code without a
// session binding is refused at redemption and expires within two minutes.
const deviceLogoutIndexSchema = `
DROP INDEX drive_devices_sids;
DROP INDEX drive_devices_session;
CREATE INDEX drive_devices_sids ON drive_devices(sso_sid) WHERE revoked_at=0;
CREATE INDEX drive_devices_session ON drive_devices(session_hash) WHERE revoked_at=0;
CREATE INDEX drive_device_codes_session ON drive_device_codes(session_hash);
CREATE INDEX drive_device_codes_sids ON drive_device_codes(sso_sid);
CREATE INDEX drive_device_codes_user ON drive_device_codes(user_id);
`

// deviceSessionLifetimeSchema is drive schema 50: binds vault-browser device codes and devices to
// their approving SSO login/session for logout enforcement, invalidates pre-upgrade unbound
// vault-browser devices and pending codes, and enforces hard expiry caps on hosted devices and
// service tokens.
const deviceSessionLifetimeSchema = `
ALTER TABLE drive_device_codes ADD COLUMN sso_sid TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_device_codes ADD COLUMN login_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_device_codes ADD COLUMN session_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_device_codes ADD COLUMN hard_expires_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_devices ADD COLUMN sso_sid TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_devices ADD COLUMN login_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_devices ADD COLUMN session_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_devices ADD COLUMN hard_expires_at BIGINT NOT NULL DEFAULT 0;
CREATE INDEX drive_devices_sids ON drive_devices(sso_sid) WHERE revoked_at=0 AND sso_sid!='';
CREATE INDEX drive_devices_session ON drive_devices(session_hash) WHERE revoked_at=0 AND session_hash!='';
UPDATE drive_service_tokens SET expires=unixepoch()+7776000 WHERE revoked=false AND (expires<=0 OR expires>unixepoch()+7776000);
DELETE FROM drive_device_codes WHERE platform='vault-browser' AND session_hash='';
UPDATE drive_devices SET revoked_at=unixepoch(),wipe=0 WHERE platform='vault-browser' AND revoked_at=0 AND session_hash='';
`

// storageErasureSchema is drive schema 53: when a purged org's (drive_orgs) or an erased
// member's (drive_erasures) objects leave storage, as Unix seconds, NULL until they are
// confirmed hidden; when an org purge and a member erasure committed (Unix milliseconds, the
// start of their write fence); the blobs and upload staging subtrees an erasure still has to
// hide (HideErasureBlobs); and the S3 publishes whose outcome is unknown (ReconcileWrites).
const storageErasureSchema = `
ALTER TABLE drive_orgs ADD COLUMN storage_erasure_due BIGINT;
ALTER TABLE drive_orgs ADD COLUMN purged_at BIGINT;
ALTER TABLE drive_erasures ADD COLUMN storage_erasure_due BIGINT;
ALTER TABLE drive_erasures ADD COLUMN erased_at BIGINT;
CREATE TABLE drive_erasure_blobs(subject TEXT NOT NULL,blob TEXT NOT NULL,PRIMARY KEY(subject,blob));
CREATE TABLE drive_erasure_staging(subject TEXT NOT NULL,session TEXT NOT NULL,PRIMARY KEY(subject,session));
CREATE TABLE drive_unresolved_writes(key TEXT PRIMARY KEY,org TEXT NOT NULL,at BIGINT NOT NULL,hidden BIGINT NOT NULL DEFAULT 0);
`

// erasuresSchema is drive schema 29: KyIdentity's erased subjects (Delete everything),
// multi-tenant only. Opaque IDs, never deleted, so an erased person is never provisioned again.
func erasuresSchema(d dialect) string {
	integer := "INTEGER"
	if d.pg {
		integer = "BIGINT"
	}
	return `CREATE TABLE drive_erasures(subject TEXT PRIMARY KEY,org_id TEXT NOT NULL,revision ` + integer + ` NOT NULL);`
}

// nameFreeSchema is drive schema 20's triggers.
func nameFreeSchema(d dialect) string {
	var b strings.Builder
	for _, t := range []struct{ table, other, alias, holder string }{
		{"drive_files", "drive_folders", "d", "folder"}, {"drive_folders", "drive_files", "f", "file"},
	} {
		name := strings.TrimSuffix(strings.TrimPrefix(t.table, "drive_"), "s")
		clash := fmt.Sprintf("EXISTS(SELECT 1 FROM %[1]s %[2]s WHERE %[2]s.workspace=NEW.workspace AND %[2]s.parent=NEW.parent AND %[2]s.name_hmac=NEW.name_hmac AND %[2]s.trashed=false)", t.other, t.alias)
		msg := "UNIQUE constraint failed: a " + t.holder + " has this name"
		b.WriteString(d.trigger("drive_"+name+"_name_free_insert", "INSERT", t.table, "NEW.trashed=false AND "+clash, msg))
		b.WriteString(d.trigger("drive_"+name+"_name_free_update", "UPDATE", t.table, "NEW.trashed=false AND (OLD.trashed!=NEW.trashed OR OLD.workspace!=NEW.workspace OR OLD.parent!=NEW.parent OR OLD.name_hmac!=NEW.name_hmac) AND "+clash, msg))
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// nameVersion is the schema version whose transaction encrypts existing names.
const nameVersion = 5

// clashVersion is the schema version that forbids a file and a folder sharing a name; its
// transaction renames the files of existing clashes (renameClashes).
const clashVersion = 20

// renameClashes renames each file that shares its parent and name with a folder in the same
// state (both live, or both trashed and so restored together) to the first free "<name> (n)",
// extension kept, so a handover or restore that moves both never trips the triggers. Folder
// places are loaded once: no index serves an all-states file-to-folder lookup.
func (s *Store) renameClashes(ctx context.Context, tx *sql.Tx) error {
	type place struct {
		workspace, parent, mac string
		trashed                bool
	}
	folders := map[place]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT workspace,parent,name_hmac,trashed FROM drive_folders`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var p place
		if err := rows.Scan(&p.workspace, &p.parent, &p.mac, &p.trashed); err != nil {
			rows.Close()
			return err
		}
		folders[p] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	type clash struct{ id, workspace, parent, stored string }
	var clashes []clash
	rows, err = tx.QueryContext(ctx, `SELECT id,workspace,parent,name_hmac,trashed,name FROM drive_files`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var c clash
		var p place
		if err := rows.Scan(&c.id, &p.workspace, &p.parent, &p.mac, &p.trashed, &c.stored); err != nil {
			rows.Close()
			return err
		}
		if folders[p] {
			c.workspace, c.parent = p.workspace, p.parent
			clashes = append(clashes, c)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range clashes {
		name, err := s.names.open("drive_files", c.id, c.stored)
		if err != nil {
			return err
		}
		for n := 2; ; n++ {
			// Files in any state: a trashed one may come back in the same restore. Clashes are
			// rare, so this per-candidate count (workspace index) stays cheap.
			candidate := clashName(name, n)
			mac := s.names.hmac(candidate)
			var taken int
			if err := tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM drive_files WHERE workspace=?1 AND parent=?2 AND name_hmac=?3)+(SELECT COUNT(*) FROM drive_folders WHERE workspace=?1 AND parent=?2 AND name_hmac=?3 AND trashed=false)`, c.workspace, c.parent, mac).Scan(&taken); err != nil {
				return err
			}
			if taken > 0 || folders[place{c.workspace, c.parent, mac, true}] {
				continue
			}
			stored, mac, err := s.names.seal("drive_files", c.id, candidate)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE drive_files SET name=?,name_hmac=? WHERE id=?`, stored, mac, c.id); err != nil {
				return err
			}
			// Schema 20 predates org_id (27), which change and event write: these are their
			// statements as of schema 20, and schema 27's column default gives the rows their org.
			if _, err := tx.ExecContext(ctx, `INSERT INTO drive_changes(workspace,kind,item,created) VALUES(?,'file',?,?)`, c.workspace, c.id, time.Now().Unix()); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO drive_events(id,user_id,action,resource,created) VALUES(?,'system','file.renamed',?,?)`, uuid.NewString(), c.id+" name clashed with a folder", time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
				return err
			}
			break
		}
	}
	return nil
}

// clashName is numbered(name, n) within ValidName's 255 bytes: whole runes are cut from the
// end of the base, so the extension, which picks the editor, survives.
func clashName(name string, n int) string {
	for {
		candidate := numbered(name, n)
		if len(candidate) <= 255 {
			return candidate
		}
		ext := path.Ext(name)
		if ext == name {
			ext = ""
		}
		base := strings.TrimSuffix(name, ext)
		_, size := utf8.DecodeLastRuneInString(base) // base is never empty: then ext would be ""
		name = base[:len(base)-size] + ext
	}
}

func (s *Store) migrate(ctx context.Context) error { return s.migrateTo(ctx, len(schema)) }

func (s *Store) migrateTo(ctx context.Context, version int) error {
	if s.pg {
		return s.createPostgres(ctx)
	}
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS drive_schema(version INTEGER PRIMARY KEY)`); err != nil {
		return err
	}
	for i, ddl := range schema[:version] {
		err := s.transaction(ctx, func(tx *sql.Tx) error {
			var done int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_schema WHERE version=?`, i+1).Scan(&done); err != nil || done == 1 {
				return err
			}
			if _, err := tx.ExecContext(ctx, ddl); err != nil {
				return fmt.Errorf("drive schema %d: %w", i+1, err)
			}
			if i+1 == nameVersion {
				if err := s.names.encryptNames(ctx, tx); err != nil {
					return fmt.Errorf("drive schema %d: %w", i+1, err)
				}
			}
			if i+1 == clashVersion {
				if err := s.renameClashes(ctx, tx); err != nil {
					return fmt.Errorf("drive schema %d: %w", i+1, err)
				}
			}
			if i+1 == treeVersion {
				if err := backfillVaultFeed(ctx, tx); err != nil {
					return fmt.Errorf("drive schema %d: %w", i+1, err)
				}
			}
			if i+1 == vaultFeedLinkVersion {
				if err := fillVaultFeedLinks(ctx, tx); err != nil {
					return fmt.Errorf("drive schema %d: %w", i+1, err)
				}
			}
			if i+1 == recoveryErasVersion {
				if err := fillRecoveryEras(ctx, tx); err != nil {
					return fmt.Errorf("drive schema %d: %w", i+1, err)
				}
			}
			if i+1 == orgUsageVersion {
				if err := fillOrgUsage(ctx, tx, sqlite); err != nil {
					return fmt.Errorf("drive schema %d: %w", i+1, err)
				}
				if err := fillVaultFeedHeads(ctx, tx); err != nil {
					return fmt.Errorf("drive schema %d: %w", i+1, err)
				}
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO drive_schema VALUES(?)`, i+1)
			return err
		})
		if err != nil {
			return err
		}
	}
	return scrub(ctx, s.db)
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }
