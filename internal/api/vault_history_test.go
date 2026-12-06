package api_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// gatewaySync posts one signed gateway sync and returns its status and the rooms to retire.
func gatewaySync(t *testing.T, srv *api.Server, key ed25519.PrivateKey, at time.Time, history []drive.VaultRoomHistory, removed []string, headers ...string) (int, []string) {
	code, out := gatewaySyncAll(t, srv, key, at, history, removed, headers...)
	return code, out.Retire
}

type syncAnswer struct{ Retire, Measure []string }

func gatewaySyncAll(t *testing.T, srv *api.Server, key ed25519.PrivateKey, at time.Time, history []drive.VaultRoomHistory, removed []string, headers ...string) (int, syncAnswer) {
	t.Helper()
	body := vaultJSON(map[string]any{"at": at.UnixMilli(), "history": history, "removed": removed})
	r := httptest.NewRequest("POST", "/api/vault-relay/gateway", bytes.NewReader(body))
	if key != nil {
		sig := ed25519.Sign(key, append([]byte("kydrive-vault-gateway-v1\x00"), body...))
		r.Header.Set("KyDrive-Gateway-Signature", base64.RawURLEncoding.EncodeToString(sig))
	}
	for i := 0; i+1 < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := serve(srv, r)
	var out syncAnswer
	if w.Code == 200 && json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("sync answer %s", w.Body)
	}
	return w.Code, out
}

// relayCheck asks KyDrive to admit a frame of frame bytes; an admitted edit is reserved.
func relayCheck(srv *api.Server, token, room string, edit bool, frame int64) int {
	r := httptest.NewRequest("POST", "/api/vault-relay/check", bytes.NewReader(vaultJSON(map[string]any{"room": room, "edit": edit, "bytes": frame})))
	r.Header.Set("Authorization", "Bearer "+token)
	return serve(srv, r).Code
}

// TestVaultHistoryQuota (decision 9A): CryptPad history counts against the vault's workspace
// quota, reserved per admitted frame and then measured; a room over quota refuses writes at the
// next relay check but still reads; only the gateway's key reports, and never lowers, a size; a
// purge releases the bytes and lists the room for deletion on the relay until the gateway
// confirms it.
func TestVaultHistoryQuota(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	public, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	file, room := uuid.NewString(), strings.Repeat("d4", 16)
	other, otherRoom := uuid.NewString(), strings.Repeat("e5", 16)
	lease := func(file, room string) (edit, view string) {
		t.Helper()
		v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 1, v.seal([]byte("bound "+file)))
		b, err := (vault.Binding{Document: vault.Document{Org: drive.DefaultOrg, Vault: v.head.Vault, File: file,
			Generation: v.head.State.Generation, Head: v.cp.Head, Signer: "usr_upmgr"}, Source: 1, Rooms: []string{room},
			Grants: []vault.EditorGrant{{User: "usr_upmgr", Role: vault.Manager, Wrapped: []byte("m")}, {User: "usr_upzed", Role: vault.Editor, Wrapped: []byte("e")}}}).Sign(v.mgrKey)
		if err != nil {
			t.Fatal(err)
		}
		path := "/api/vaults/" + v.head.Vault + "/files/" + file + "/editor"
		v.call(v.mgrA, "PUT", path, vaultJSON(map[string]any{"binding": b, "checkpoint": v.cp}), 204)
		v.place(file)
		token := func(edit bool) string {
			w := v.call(v.mgrA, "POST", path+"/session", vaultJSON(map[string]any{"checkpoint": v.cp, "edit": edit}), 200)
			var out struct{ Token string }
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			return out.Token
		}
		return token(true), token(false)
	}
	edit, view := lease(file, room)
	otherEdit, _ := lease(other, otherRoom)
	first := int64(v.count(`SELECT size FROM drive_vault_versions WHERE file_id=?`, file))

	// Without the gateway's key no write can be charged, so none reaches the relay.
	if code := relayCheck(v.srv, edit, room, true, 10); code != 403 {
		t.Fatalf("edit without a gateway key: %d", code)
	}
	if code, _ := gatewaySync(t, v.srv, key, time.Now(), nil, nil); code != 403 {
		t.Fatalf("sync without a configured gateway key: %d", code)
	}
	v.cfg.Vault.Gateway = public
	v.srv = api.NewServer(v.cfg, v.st)

	// Versions are the only other charge; the quota leaves 1000 bytes of history.
	base := int64(v.count(`SELECT SUM(size) FROM drive_vault_versions`))
	db := testdb.Open(t, v.cfg.Database)
	if _, err := db.ExecContext(t.Context(), `UPDATE drive_workspaces SET quota=? WHERE id=(SELECT workspace FROM drive_vaults)`, base+1000); err != nil {
		t.Fatal(err)
	}
	// expire ages otherRoom's reservations and measures it again, unchanged at 300 bytes.
	expire := func() {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), `UPDATE drive_vault_rooms SET history_pending_at=history_pending_at-130`); err != nil {
			t.Fatal(err)
		}
		gatewaySync(t, v.srv, key, time.Now(), []drive.VaultRoomHistory{{Room: otherRoom, Bytes: 300}}, nil)
	}
	if code := relayCheck(v.srv, edit, room, true, 1001); code != 413 {
		t.Fatalf("frame past quota admitted: %d", code)
	}
	if code := relayCheck(v.srv, edit, room, true, 600); code != 204 {
		t.Fatalf("write within quota: %d", code)
	}
	// The reservation counts for every room of the workspace.
	if code := relayCheck(v.srv, otherEdit, otherRoom, true, 401); code != 413 {
		t.Fatalf("reserved history not charged to the workspace: %d", code)
	}
	if code := relayCheck(v.srv, otherEdit, otherRoom, true, 400); code != 204 {
		t.Fatalf("write up to quota refused: %d", code)
	}
	if code := relayCheck(v.srv, edit, room, true, 1); code != 413 {
		t.Fatalf("write past reserved quota admitted: %d", code)
	}
	if code, out := gatewaySyncAll(t, v.srv, key, time.Now(), nil, nil); code != 200 || len(out.Measure) != 2 {
		t.Fatalf("reserved rooms not listed to measure: %d %v", code, out.Measure)
	}

	// Forged reports: no signature, another key, a relay lease, a browser origin, a stale time.
	_, stranger, _ := ed25519.GenerateKey(nil)
	report := []drive.VaultRoomHistory{{Room: room, Bytes: 0}}
	for name, code := range map[string]int{
		"unsigned": must2(gatewaySync(t, v.srv, nil, time.Now(), report, nil)),
		"stranger": must2(gatewaySync(t, v.srv, stranger, time.Now(), report, nil)),
		"lease":    must2(gatewaySync(t, v.srv, nil, time.Now(), report, nil, "Authorization", "Bearer "+edit)),
		"origin":   must2(gatewaySync(t, v.srv, key, time.Now(), report, nil, "Origin", "https://example.test")),
		"stale":    must2(gatewaySync(t, v.srv, key, time.Now().Add(-2*time.Minute), report, nil)),
	} {
		if code == 200 {
			t.Fatalf("%s sync accepted", name)
		}
	}

	// Measured growth covers the reservation: room fully, otherRoom 300 of its 400.
	if code, retire := gatewaySync(t, v.srv, key, time.Now(), []drive.VaultRoomHistory{{Room: room, Bytes: 600}, {Room: otherRoom, Bytes: 300}}, nil); code != 200 || len(retire) != 0 {
		t.Fatalf("gateway report: %d %v", code, retire)
	}
	if _, out := gatewaySyncAll(t, v.srv, key, time.Now(), nil, nil); len(out.Measure) != 1 || out.Measure[0] != otherRoom {
		t.Fatalf("partly measured room not listed: %v", out.Measure)
	}
	// A lower or forged-down size is ignored: history on the relay only grows.
	if code, _ := gatewaySync(t, v.srv, key, time.Now(), []drive.VaultRoomHistory{{Room: room, Bytes: 10}}, nil); code != 200 {
		t.Fatalf("lower report: %d", code)
	}
	if code := relayCheck(v.srv, edit, room, true, 1); code != 413 {
		t.Fatalf("measured history not refused at the relay check: %d", code)
	}
	// otherRoom's last 100 reserved bytes no measurement covered expire; the 900 measured stay.
	expire()
	if code := relayCheck(v.srv, otherEdit, otherRoom, true, 101); code != 413 {
		t.Fatalf("measured history not charged to the workspace: %d", code)
	}
	if code := relayCheck(v.srv, edit, room, true, 100); code != 204 {
		t.Fatalf("expired reservation still charged: %d", code)
	}
	gatewaySync(t, v.srv, key, time.Now(), []drive.VaultRoomHistory{{Room: room, Bytes: 1001}}, nil)
	if code := relayCheck(v.srv, edit, room, true, 0); code != 413 {
		t.Fatalf("room over quota still writes: %d", code)
	}
	if code := relayCheck(v.srv, view, room, false, 0); code != 204 {
		t.Fatalf("room over quota stopped reading: %d", code)
	}

	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Trash, 0), 204)
	if code := relayCheck(v.srv, otherEdit, otherRoom, true, 1); code != 413 {
		t.Fatalf("a trashed file released its history: %d", code)
	}
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Purge, 0), 204)
	// The purge released the file's version and its 1001 bytes of history; otherRoom keeps 300.
	if code := relayCheck(v.srv, otherEdit, otherRoom, true, 701+first); code != 413 {
		t.Fatalf("purge released more than the file: %d", code)
	}
	if code := relayCheck(v.srv, otherEdit, otherRoom, true, 700+first); code != 204 {
		t.Fatalf("purge kept bytes charged: %d", code)
	}
	expire()
	// A retired room's late report charges nothing; the room waits for deletion on the relay.
	_, retire := gatewaySync(t, v.srv, key, time.Now(), []drive.VaultRoomHistory{{Room: room, Bytes: 5000}}, nil)
	if len(retire) != 1 || retire[0] != room {
		t.Fatalf("purged room not listed for deletion: %v", retire)
	}
	if code := relayCheck(v.srv, otherEdit, otherRoom, true, 700+first); code != 204 {
		t.Fatalf("a retired room's report was charged: %d", code)
	}
	// Only a retired room is ever marked deleted.
	if _, retire := gatewaySync(t, v.srv, key, time.Now(), nil, []string{room, otherRoom}); len(retire) != 0 {
		t.Fatalf("deleted room still listed: %v", retire)
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_retired_rooms WHERE room=?`, otherRoom); n != 0 {
		t.Fatal("a bound room was retired")
	}
}

func must2(code int, _ []string) int { return code }
