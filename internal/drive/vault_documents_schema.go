package drive

// Each row is scoped by the vault's composite tenant key. A previous room stays
// reserved even after a newer binding becomes active.
const vaultDocumentsSchema = `
CREATE TABLE drive_vault_versions (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, file_id TEXT NOT NULL, revision BIGINT NOT NULL CHECK(revision>0),
 blob TEXT NOT NULL UNIQUE, digest TEXT NOT NULL, size BIGINT NOT NULL CHECK(size>0), manifest TEXT NOT NULL,
 PRIMARY KEY(org_id,vault_id,file_id,revision),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE TABLE drive_vault_bindings (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, file_id TEXT NOT NULL, head_hash TEXT NOT NULL,
 binding_id TEXT NOT NULL UNIQUE, binding TEXT NOT NULL,
 PRIMARY KEY(org_id,vault_id,file_id,head_hash),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE TABLE drive_vault_rooms (
 room TEXT PRIMARY KEY, binding_id TEXT NOT NULL REFERENCES drive_vault_bindings(binding_id) ON DELETE CASCADE
);
`

// Bind an immutable encrypted CryptPad blob to one editor generation.
const vaultEditorBlobsSchema = `
CREATE TABLE drive_vault_editor_blobs (
 blob TEXT PRIMARY KEY, binding_id TEXT NOT NULL REFERENCES drive_vault_bindings(binding_id) ON DELETE CASCADE
);
`

// Schema 35 charges checkpoint ciphertext against the existing vault and org limits.
const vaultCheckpointsSchema = `
ALTER TABLE drive_vault_editor_blobs ADD COLUMN checkpoint_object TEXT;
ALTER TABLE drive_vault_editor_blobs ADD COLUMN checkpoint_size BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_vault_editor_blobs ADD COLUMN checkpoint_until BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_vault_editor_blobs ADD COLUMN checkpoint_digest TEXT;
CREATE INDEX drive_vault_editor_blobs_binding ON drive_vault_editor_blobs(binding_id);
CREATE UNIQUE INDEX drive_vault_checkpoints_objects ON drive_vault_editor_blobs(checkpoint_object) WHERE checkpoint_object IS NOT NULL;
`

// Schema 37 (whole-drive E2E decision 11A): a vault is charged to one workspace's quota, and
// large ciphertext versions arrive through resumable sessions bound to the signing device.
// A session's size is reserved against that quota until it commits or is dropped. A file's
// trash state and each version purge keep the member-signed deletion statement behind them;
// a statement's nonce is single-use per vault.
const vaultStorageSchema = `
ALTER TABLE drive_vaults ADD COLUMN workspace TEXT;
CREATE INDEX drive_vaults_workspace ON drive_vaults(workspace);
CREATE TABLE drive_vault_uploads (
 id TEXT PRIMARY KEY, org_id TEXT NOT NULL, vault_id TEXT NOT NULL, file_id TEXT NOT NULL,
 revision BIGINT NOT NULL CHECK(revision>0), owner TEXT NOT NULL, device TEXT NOT NULL, manifest TEXT NOT NULL,
 size BIGINT NOT NULL CHECK(size>0), received BIGINT NOT NULL DEFAULT 0, expires BIGINT NOT NULL,
 completing BIGINT NOT NULL DEFAULT 0,
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE INDEX drive_vault_uploads_vault ON drive_vault_uploads(org_id,vault_id);
CREATE INDEX drive_vault_uploads_owner ON drive_vault_uploads(owner,expires);
CREATE TABLE drive_vault_upload_segments (
 session TEXT NOT NULL REFERENCES drive_vault_uploads(id) ON DELETE CASCADE, start BIGINT NOT NULL,
 path TEXT NOT NULL, size BIGINT NOT NULL, PRIMARY KEY(session,start)
);
CREATE TABLE drive_vault_file_states (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, file_id TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('live','trashed','purged')), at BIGINT NOT NULL, statement TEXT NOT NULL,
 PRIMARY KEY(org_id,vault_id,file_id),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE INDEX drive_vault_file_states_state ON drive_vault_file_states(state,at);
CREATE TABLE drive_vault_version_purges (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, file_id TEXT NOT NULL, revision BIGINT NOT NULL, statement TEXT NOT NULL,
 PRIMARY KEY(org_id,vault_id,file_id,revision),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE TABLE drive_vault_retired_rooms (room TEXT PRIMARY KEY);
CREATE TABLE drive_vault_nonces (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, nonce TEXT NOT NULL, PRIMARY KEY(org_id,vault_id,nonce),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
`

// Schema 38 (decision 9A): the stored bytes of each room's CryptPad history, as the gateway
// last measured them on the relay, the bytes admitted since and when, and whether the relay
// has deleted a retired room.
const vaultHistorySchema = `
ALTER TABLE drive_vault_rooms ADD COLUMN history_bytes BIGINT NOT NULL DEFAULT 0 CHECK(history_bytes>=0);
ALTER TABLE drive_vault_rooms ADD COLUMN history_pending BIGINT NOT NULL DEFAULT 0 CHECK(history_pending>=0);
ALTER TABLE drive_vault_rooms ADD COLUMN history_pending_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_vault_retired_rooms ADD COLUMN removed BIGINT NOT NULL DEFAULT 0;
CREATE INDEX drive_vault_rooms_binding ON drive_vault_rooms(binding_id);
`
