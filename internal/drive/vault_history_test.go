package drive_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// historyFixture installs a vault of org-a's team workspace with one binding, its rooms and
// checkpoint blobs, and returns the binding's relay grant and the org's other used bytes.
func historyFixture(t *testing.T, o *orgs, rooms, blobs []string) (drive.VaultRelayGrant, int64) {
	t.Helper()
	g := drive.VaultRelayGrant{Org: "org-a", Vault: uuid.NewString(), File: uuid.NewString(), User: "a1",
		Device: uuid.NewString(), Binding: "history-binding", Expires: time.Now().Add(time.Minute).UnixMilli(), Edit: true}
	stmts := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used,org_id)
VALUES(?,?,'fixture','vault-browser','fixture-device-hash','',unixepoch(),?)`, []any{g.Device, g.User, g.Org}},
		{`INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash,workspace) VALUES(?,?,'fixture-log',1,'fixture-head',?)`, []any{g.Org, g.Vault, o.teamA.ID}},
		{`INSERT INTO drive_vault_bindings(org_id,vault_id,file_id,head_hash,binding_id,binding) VALUES(?,?,?,'fixture-head',?,'{}')`, []any{g.Org, g.Vault, g.File, g.Binding}},
	}
	for _, room := range rooms {
		stmts = append(stmts, struct {
			query string
			args  []any
		}{`INSERT INTO drive_vault_rooms(room,binding_id) VALUES(?,?)`, []any{room, g.Binding}})
	}
	for _, blob := range blobs {
		stmts = append(stmts, struct {
			query string
			args  []any
		}{`INSERT INTO drive_vault_editor_blobs(blob,binding_id) VALUES(?,?)`, []any{blob, g.Binding}})
	}
	for _, stmt := range stmts {
		if _, err := o.db.Exec(stmt.query, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}
	var used int64
	if err := o.db.QueryRow(`SELECT COALESCE(SUM(v.size),0) FROM drive_versions v JOIN drive_files f ON f.id=v.file_id
JOIN drive_workspaces w ON w.id=f.workspace WHERE w.org_id=?`, g.Org).Scan(&used); err != nil {
		t.Fatal(err)
	}
	return g, used
}

// TestVaultHistoryPoolQuota: in the org pool, CryptPad history counts like any other
// ciphertext. An admitted write is reserved until a measurement's growth covers it or it
// expires; a lower report never lowers the size; dropping the binding (a purge) releases both.
func TestVaultHistoryPoolQuota(t *testing.T) {
	t.Parallel()
	o := poolOrgs(t)
	room := strings.Repeat("c3", 16)
	g, used := historyFixture(t, o, []string{room}, nil)
	grant(t, o.db, g.Org, used+100)
	reserve := func(bytes int64, want error) {
		t.Helper()
		if err := o.d.ReserveVaultHistory(o.ctx, g, room, bytes, time.Now); !errors.Is(err, want) {
			t.Fatalf("reserve %d: %v, want %v", bytes, err, want)
		}
	}
	record := func(bytes int64) {
		t.Helper()
		if err := o.d.RecordVaultHistory(o.ctx, time.Now().UnixMilli(), []drive.VaultRoomHistory{{Room: room, Bytes: bytes}}); err != nil {
			t.Fatal(err)
		}
	}
	reserve(101, drive.ErrQuota)
	reserve(60, nil)
	reserve(41, drive.ErrQuota) // the 60 reserved bytes count
	if rooms, err := o.d.UnmeasuredVaultRooms(o.ctx); err != nil || len(rooms) != 1 || rooms[0] != room {
		t.Fatalf("reserved room not listed to measure: %v %v", rooms, err)
	}
	record(50) // 50 measured, 10 still reserved
	reserve(41, drive.ErrQuota)
	record(1) // lower: ignored
	reserve(41, drive.ErrQuota)
	record(70) // growth of 20 covers the last 10
	reserve(31, drive.ErrQuota)
	if rooms, _ := o.d.UnmeasuredVaultRooms(o.ctx); len(rooms) != 0 {
		t.Fatalf("measured room still listed: %v", rooms)
	}
	reserve(30, nil)
	// A measurement begun two minutes after the last reservation drops what is left of it.
	if _, err := o.db.Exec(`UPDATE drive_vault_rooms SET history_pending_at=history_pending_at-130`); err != nil {
		t.Fatal(err)
	}
	reserve(1, drive.ErrQuota)
	if rooms, _ := o.d.UnmeasuredVaultRooms(o.ctx); len(rooms) != 1 {
		t.Fatal("an old reservation expired without a measurement")
	}
	record(0)
	reserve(30, nil)
	for _, bytes := range []int64{-1, 1<<20 + 1} {
		reserve(bytes, vault.ErrInvalid)
	}
	if err := o.d.RecordVaultHistory(o.ctx, time.Now().UnixMilli(), []drive.VaultRoomHistory{{Room: room, Bytes: -1}}); !errors.Is(err, vault.ErrInvalid) {
		t.Fatalf("negative size accepted: %v", err)
	}
	if _, err := o.db.Exec(`DELETE FROM drive_vault_bindings WHERE binding_id=?`, g.Binding); err != nil {
		t.Fatal(err)
	}
	reserve(1, vault.ErrDenied)
	o.exec(t, `INSERT INTO drive_vault_bindings(org_id,vault_id,file_id,head_hash,binding_id,binding) VALUES(?,?,?,'fixture-head',?,'{}')`, g.Org, g.Vault, g.File, g.Binding)
	o.exec(t, `INSERT INTO drive_vault_rooms(room,binding_id) VALUES(?,?)`, room, g.Binding)
	reserve(100, nil) // the dropped binding released its history and reservation
}

// TestVaultHistoryRace: no measurement lands while concurrent history writes, to one room or
// rooms sharing the pool, and checkpoint uploads compete for the last 1000 bytes. Every
// admission sees the others, so together they never exceed it.
func TestVaultHistoryRace(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		rooms, checkpoints int
	}{{"same room", 1, 0}, {"rooms sharing a quota", 4, 0}, {"history and checkpoints", 2, 10}} {
		t.Run(tc.name, func(t *testing.T) {
			o := poolOrgs(t)
			var rooms, blobs []string
			for i := range tc.rooms {
				rooms = append(rooms, fmt.Sprintf("%032x", 0xd0+i))
			}
			for i := range tc.checkpoints {
				blobs = append(blobs, fmt.Sprintf("%048x", 0xe0+i))
			}
			g, used := historyFixture(t, o, rooms, blobs)
			grant(t, o.db, g.Org, used+1000)
			root := objects.Dir(t.TempDir())
			const frame = 100
			var admitted sync.WaitGroup
			var mu sync.Mutex
			total := int64(0)
			done := func(err error) {
				if err == nil {
					mu.Lock()
					total += frame
					mu.Unlock()
				} else if !errors.Is(err, drive.ErrQuota) && !errors.Is(err, drive.ErrPoolRefreshing) {
					t.Error(err)
				}
			}
			for i := range 20 {
				admitted.Go(func() { done(o.d.ReserveVaultHistory(o.ctx, g, rooms[i%len(rooms)], frame, time.Now)) })
			}
			for _, blob := range blobs {
				admitted.Go(func() {
					done(o.d.WriteVaultCheckpoint(o.ctx, root, g, blob, frame, strings.NewReader(strings.Repeat("x", frame)), time.Now))
				})
			}
			admitted.Wait()
			if total > 1000 || total == 0 {
				t.Fatalf("admitted %d bytes of 1000", total)
			}
		})
	}
}

// A write to a room is admitted only by a grant that still holds when it is reserved, also after it
// waited for a storage report, and only while the room is there.
func TestVaultHistoryAsksTheGrantAtTheEnd(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		end   string
		clock func() time.Time
	}{
		"expired":                  {"", func() time.Time { return time.Now().Add(time.Hour) }},
		"the device is removed":    {`UPDATE drive_devices SET revoked_at=1`, time.Now},
		"the person is disabled":   {`UPDATE users SET status='inactive' WHERE id='a1'`, time.Now},
		"the members changed":      {`UPDATE drive_vaults SET hash='newer'`, time.Now},
		"the room is gone":         {`DELETE FROM drive_vault_rooms`, time.Now},
		"the encrypted file is":    {`DELETE FROM drive_vault_bindings`, time.Now},
		"they lost the workspace":  {`DELETE FROM drive_grants`, time.Now},
		"nothing (the check runs)": {"", time.Now},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := poolOrgs(t)
			room := strings.Repeat("c3", 16)
			g, used := historyFixture(t, o, []string{room}, nil)
			o.exec(t, `INSERT INTO drive_workspace_vaults(org_id,workspace,vault_id) VALUES(?,?,?)`, g.Org, o.teamA.ID, g.Vault)
			grant(t, o.db, g.Org, used+100)
			r, ok := o.freeze(t, true, g.Org)
			if !ok {
				t.Fatal("no report")
			}
			done := make(chan error, 1)
			go func() { done <- o.d.ReserveVaultHistory(o.ctx, g, room, 4, c.clock) }()
			if c.end != "" || name[0] == 'n' {
				select {
				case err := <-done:
					t.Fatalf("it did not wait: %v", err)
				case <-time.After(100 * time.Millisecond):
				}
			}
			if c.end != "" {
				o.exec(t, c.end)
			}
			o.apply(t, okAnswer(r, 100))
			want := vault.ErrDenied
			if name[0] == 'n' {
				want = nil
			}
			if err := <-done; !errors.Is(err, want) {
				t.Fatalf("%v, want %v", err, want)
			}
		})
	}
}

// The grant holds when the write is counted, also after it waited for the organization's row, which
// only PostgreSQL makes it do.
func TestVaultRelayWriteAsksTheGrantAfterItsLastWait(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("SQLite takes one writer at a time")
	}
	room, blob := strings.Repeat("c3", 16), strings.Repeat("e4", 24)
	for name, write := range map[string]func(*orgs, drive.VaultRelayGrant) error{
		"room": func(o *orgs, g drive.VaultRelayGrant) error {
			return o.d.ReserveVaultHistory(o.ctx, g, room, 4, time.Now)
		},
		"checkpoint": func(o *orgs, g drive.VaultRelayGrant) error {
			return o.d.WriteVaultCheckpoint(o.ctx, objects.Dir(t.TempDir()), g, blob, 4, strings.NewReader("blob"), time.Now)
		},
	} {
		for _, changed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, members changed %v", name, changed), func(t *testing.T) {
				t.Parallel()
				o := poolOrgs(t)
				g, used := historyFixture(t, o, []string{room}, []string{blob})
				grant(t, o.db, g.Org, used+100)
				holder, err := o.db.BeginTx(o.ctx, nil)
				noErr(t, "holder", err)
				defer func() { _ = holder.Rollback() }()
				if _, err := holder.Exec(`SELECT id FROM drive_orgs WHERE id=? FOR UPDATE`, g.Org); err != nil {
					t.Fatal(err)
				}
				pid := backend(t, holder)
				done := make(chan error, 1)
				go func() { done <- write(o, g) }()
				until(t, "the write waits for the organization", func() bool { return blockedBy(t, o, pid) })
				var want error
				if changed {
					want = vault.ErrDenied
					o.exec(t, `UPDATE drive_vaults SET hash='newer'`)
				}
				noErr(t, "release", holder.Commit())
				if err := <-done; !errors.Is(err, want) {
					t.Fatalf("%v, want %v", err, want)
				}
			})
		}
	}
}
