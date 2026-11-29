package drive_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// TestVaultHistoryPoolQuota: in the org pool, measured CryptPad history counts like any other
// ciphertext, a lower report never lowers it, and dropping the binding (a purge) releases it.
func TestVaultHistoryPoolQuota(t *testing.T) {
	o := poolOrgs(t)
	org, id, binding, room := "org-a", uuid.NewString(), "history-binding", strings.Repeat("c3", 16)
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,workspace) VALUES(?,?,'fixture-log',1,'fixture-head',?)`, []any{org, id, o.teamA.ID}},
		{`INSERT INTO drive_vault_bindings(org_id,vault_id,file_id,head_hash,binding_id,binding) VALUES(?,?,?,'fixture-head',?,'{}')`, []any{org, id, uuid.NewString(), binding}},
		{`INSERT INTO drive_vault_rooms(room,binding_id) VALUES(?,?)`, []any{room, binding}},
	} {
		if _, err := o.db.Exec(stmt.query, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	var used int64
	if err := o.db.QueryRow(`SELECT COALESCE(SUM(v.size),0) FROM drive_versions v JOIN drive_files f ON f.id=v.file_id
JOIN drive_workspaces w ON w.id=f.workspace WHERE w.org_id=?`, org).Scan(&used); err != nil {
		t.Fatal(err)
	}
	grant(t, o.db, org, used+100)
	if err := o.d.VaultHistoryFits(o.ctx, org, id, 100); err != nil {
		t.Fatalf("history within the grant refused: %v", err)
	}
	record := func(bytes int64) {
		t.Helper()
		if err := o.d.RecordVaultHistory(o.ctx, []drive.VaultRoomHistory{{Room: room, Bytes: bytes}}); err != nil {
			t.Fatal(err)
		}
	}
	record(60)
	if err := o.d.VaultHistoryFits(o.ctx, org, id, 41); !errors.Is(err, drive.ErrQuota) {
		t.Fatalf("measured history not charged to the pool: %v", err)
	}
	record(1)
	if err := o.d.VaultHistoryFits(o.ctx, org, id, 41); !errors.Is(err, drive.ErrQuota) {
		t.Fatalf("a lower report released history: %v", err)
	}
	if err := o.d.RecordVaultHistory(o.ctx, []drive.VaultRoomHistory{{Room: room, Bytes: -1}}); !errors.Is(err, vault.ErrInvalid) {
		t.Fatalf("negative size accepted: %v", err)
	}
	if _, err := o.db.Exec(`DELETE FROM drive_vault_bindings WHERE binding_id=?`, binding); err != nil {
		t.Fatal(err)
	}
	if err := o.d.VaultHistoryFits(o.ctx, org, id, 100); err != nil {
		t.Fatalf("dropped binding kept its history charged: %v", err)
	}
}
