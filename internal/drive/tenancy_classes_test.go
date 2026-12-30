package drive

// Every table in the main database has exactly one class (TestEveryTableIsClassified).
// OrgOwnedTables carry org_id; DerivedTables reach an org through the foreign key to the
// table named; PlatformTables hold no customer content.
var (
	OrgOwnedTables = []string{
		"users", "groups", "audit_records",
		"drive_workspaces", "drive_events", "drive_service_tokens", "drive_editor_documents",
		"drive_editor_saves", "drive_app_passwords", "drive_changes", "drive_change_floor",
		"drive_devices", "drive_device_codes", "drive_peer_settings", "drive_peer_folders",
		"drive_peer_tickets", "drive_peer_picks", "drive_peer_guest", "drive_view_copies",
		"drive_vault_user_keys", "drive_vaults", "drive_vault_records",
		"drive_public_links", "drive_public_link_usage", "drive_public_strikes",
	}
	// NullableOrgID tables may hold platform rows (org_id NULL).
	NullableOrgID = map[string]bool{"audit_records": true, "drive_events": true}
	DerivedTables = map[string]string{
		"drive_suite_subjects": "drive_suite_feed",
		"drive_search_index":   "drive_orgs", "drive_search_queue": "drive_orgs", "drive_org_usage_buckets": "drive_orgs",
		"drive_vault_versions": "drive_vaults", "drive_vault_bindings": "drive_vaults",
		"drive_vault_rooms": "drive_vault_bindings", "drive_vault_editor_blobs": "drive_vault_bindings",
		"drive_vault_recovery": "drive_vault_user_keys",
		"drive_vault_uploads":  "drive_vaults", "drive_vault_upload_segments": "drive_vault_uploads",
		"drive_vault_file_states": "drive_vaults", "drive_vault_turns": "drive_vaults", "drive_vault_releases": "drive_vaults", "drive_vault_version_purges": "drive_vaults", "drive_vault_nonces": "drive_vaults", "drive_vault_feed": "drive_vaults", "drive_vault_unplaced": "drive_vaults", "drive_vault_intents": "drive_vaults",
		"drive_vault_notices": "drive_vaults", "drive_vault_restart_reports": "drive_vaults", "drive_vault_window_probes": "drive_vaults",
		"drive_vault_usage": "drive_orgs", "drive_vault_rates": "drive_vaults", "drive_workspace_vaults": "drive_vaults",
		"drive_people_folders": "drive_vaults", "drive_people_members": "drive_vaults",
		"sessions": "users", "session_ends": "users", "drive_unread_accounts": "users", "group_members": "groups", "mfa_challenges": "users",
		"drive_personal_workspaces": "drive_workspaces", "drive_grants": "drive_workspaces",
		"drive_folders": "drive_workspaces", "drive_files": "drive_workspaces",
		"drive_versions": "drive_files", "drive_editor_sessions": "drive_files",
		"drive_upload_sessions": "drive_workspaces", "drive_upload_segments": "drive_upload_sessions", "drive_upload_receipts": "drive_workspaces",
		"drive_shares": "drive_workspaces", "drive_links": "drive_workspaces",
		"drive_link_users": "drive_links", "drive_suite_groups": "drive_workspaces",
		"drive_public_link_segments": "drive_public_links",
	}
	// The inbound feed can name an org before its mirror row exists.
	StagedOrgTables = []string{"drive_suite_feed"}
	PlatformTables  = []string{
		"schema_migrations", "server_settings", "session_logouts", "sso_logout_tokens", "sso_logouts", "sso_subject_logouts",
		"drive_schema", "drive_key", "drive_name_scrub", "drive_blob_retire", "drive_blob_kyb1",
		"drive_orgs", "drive_erasures", "drive_erasure_blobs", "drive_erasure_staging", "drive_unresolved_writes", "drive_cells", "drive_vault_retired_rooms",
		"drive_completions", "drive_suite_foreign_orgs", // admission and routing state: org IDs, no content
		"drive_removals",        // an ended access without an account: a subject hash, a revision and a date
		"drive_ended_devices",   // what a deleted account's devices are told: a token hash, a date and a flag
		"drive_vault_selfcheck", // the divergence self-check's last sweep: cell-wide totals only
	}
	// MultiTenantTables exist on a multi-tenant database only (orgKeysDDL), each reaching an
	// org through its foreign key to the table named: the org data keys (D14).
	MultiTenantTables = map[string]string{"drive_org_keys": "drive_orgs"}
	// KeptAfterOrgPurge are the tables with an org column that an org purge leaves its rows in
	// on purpose (TestEveryOrgTableIsPurgedOrKept), each with why.
	KeptAfterOrgPurge = map[string]string{
		"drive_orgs":               "the tombstone: purged=1 keeps the ID from being reused",
		"drive_erasures":           "the erasure ledger a bulk restore replays (subjects and dates, no content)",
		"drive_unresolved_writes":  "unconfirmed object keys; they date the org's storage erasure and leave after retention",
		"drive_completions":        "admission leases and waiters (a session ID, no content): admission expires them on time, and every purge pass deletes those an hour past their lease or last poll",
		"drive_suite_foreign_orgs": "orgs another cell serves, never this cell's",
		"sso_logouts":              "logout fences, removed when they expire",
	}
	// SharedStateTables are platform tables on PostgreSQL only: the replicas' short-lived
	// security state (store.Shared), keyed by limit, key or token, never by org.
	SharedStateTables = []string{"shared_windows", "shared_spent", "shared_tickets", "shared_dav_locks"}
)
