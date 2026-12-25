package api_test

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

const (
	saysClock   = `{"error":"device_clock"}`
	saysGeneric = `{"error":"Invalid device credential"}`
)

// off is d on a computer whose clock is off by by.
func (d *signer) off(by time.Duration) *signer {
	c := *d
	c.now = func() time.Time { return time.Now().Add(by) }
	return &c
}

// A request dated more than 5 minutes off hears device_clock before anything about its token, its
// signature or its device is looked at, and nothing else happens.
func TestDeviceClock(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	d := v.ed
	path := "/api/vaults/" + v.head.Vault + "/feed"
	expect := func(what string, r *http.Request, code int, body string) {
		t.Helper()
		if got := serve(v.srv, r); got.Code != code || body != "" && strings.TrimSpace(got.Body.String()) != body {
			t.Errorf("%s: %d %s", what, got.Code, got.Body)
		}
	}
	for _, by := range []time.Duration{-90 * time.Second, 4 * time.Minute, -4 * time.Minute} {
		expect(by.String(), d.off(by).request("GET", path, nil), 200, "")
		expect(by.String(), d.off(by).request("GET", "/api/drive/workspaces", nil), 200, "")
	}

	used := func() int { return v.count(`SELECT last_used FROM drive_devices WHERE user_id='usr_upzed'`) }
	execSQL(t, v, `UPDATE drive_devices SET last_used=last_used-7200 WHERE user_id='usr_upzed'`)
	before := used()
	key := vaultJSON(drive.VaultKey{Recipient: v.edAge.Recipient().String(), Signing: v.mgrKey.Public().Bytes()})
	stranger, unknown := *d, *d
	stranger.key, unknown.token = v.mgrA.key, drive.DevicePrefix+strings.Repeat("A", 43)
	for _, by := range []time.Duration{-6 * time.Minute, 6 * time.Minute, -24 * time.Hour} {
		far := d.off(by)
		expect("vault read", far.request("GET", path, nil), 401, saysClock)
		expect("drive read", far.request("GET", "/api/drive/workspaces", nil), 401, saysClock)
		expect("write", far.request("PUT", "/api/vault-keys", key), 401, saysClock)
		expect("unlink", far.request("DELETE", "/api/devices/self", nil), 401, saysClock)
		// The answer tells nobody whether a token or a signature is good.
		expect("another key", stranger.off(by).request("GET", path, nil), 401, saysClock)
		expect("unknown token", unknown.off(by).request("GET", path, nil), 401, saysClock)
	}
	if now := used(); now != before {
		t.Errorf("used at %d, was %d", now, before)
	}
	if got := v.call(d, "GET", "/api/vault-keys/usr_upzed", nil, 200); strings.Contains(got.Body.String(), string(vaultJSON(v.mgrKey.Public().Bytes()))) {
		t.Error("the refused write was done")
	}
	if now := used(); now == before {
		t.Error("control: a request with a right clock is recorded as used")
	}

	// With a right clock, or a date that is none, everything is told as before.
	expect("another key", stranger.request("GET", path, nil), 401, saysGeneric)
	expect("unknown token", unknown.request("GET", path, nil), 401, saysGeneric)
	for _, date := range []string{"", "yesterday", "1e3", "99999999999999999999"} {
		r := d.request("GET", path, nil)
		r.Header.Set("KyDrive-Date", date)
		expect("date "+date, r, 401, saysGeneric)
	}
	// A device whose access ended learns it once its clock is within the 5 minutes.
	for _, c := range []struct{ set, says string }{
		{`revoked_at=1`, saysGeneric}, // long ago
		{`revoked_at=NOW,wipe=0`, `{"error":"device_revoked","wipe":false}`},
		{`revoked_at=NOW,wipe=1`, `{"error":"device_revoked","wipe":true}`},
		{`revoked_at=NOW,wipe=2`, `{"error":"device_wipe_pending"}`},
	} {
		execSQL(t, v, `UPDATE drive_devices SET `+strings.ReplaceAll(c.set, "NOW", strconv.FormatInt(time.Now().Unix(), 10))+` WHERE user_id='usr_upzed'`)
		for by, says := range map[time.Duration]string{0: c.says, -4 * time.Minute: c.says, 4 * time.Minute: c.says, -6 * time.Minute: saysClock, 6 * time.Minute: saysClock} {
			expect(c.set+" "+by.String(), d.off(by).request("GET", path, nil), 401, says)
		}
	}
	// One linked before signing sends no date: it is told as before whatever its clock says.
	execSQL(t, v, `UPDATE drive_devices SET pubkey='',wipe=1 WHERE user_id='usr_upzed'`)
	r, _ := http.NewRequest("GET", "/api/drive/workspaces", nil)
	r.Header.Set("Authorization", "Bearer "+d.token)
	expect("no key", r, 401, `{"error":"device_revoked","wipe":true}`)
}

// With a server clock up to 2 minutes slow or just under 5 fast, the server takes a folder's
// statement and the completion of an upload, and past that it refuses both as before (spec
// 2026-12-11 §4.3). The start of an upload carries nothing signed by a clock and always works. Not covered here: a replay, a restart, its confirmation and notice, a
// new vault's records, the self-check and the restore fence, which ask the same rule
// (vault.Checkpoint.CheckAge).
func TestServerClockAgainstTheWitness(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	saved := 0
	for _, c := range []struct {
		by time.Duration
		ok bool
	}{{-2 * time.Second, true}, {-90 * time.Second, true}, {-3 * time.Minute, false}, {4 * time.Minute, true}, {6 * time.Minute, false}} {
		at := func() time.Time { return time.Now().Add(c.by) }
		api.SetClockForTest(v.srv, at)
		v.mgrA.now = at
		cp, err := v.witness.Current(t.Context(), v.receipts[0].Log)
		if err != nil {
			t.Fatal(err)
		}
		v.cp = cp
		pick := func(ok int) int {
			if c.ok {
				return ok
			}
			return 409
		}
		t.Log(c.by)
		folder, file, body := uuid.NewString(), uuid.NewString(), v.seal([]byte("contents"))
		v.create(vault.FolderItem, folder, "", folder, pick(204))
		r := v.revision("usr_upmgr", v.mgrKey, file, 1, vault.Digest(body), int64(len(body)))
		u := v.open(v.mgrA, r, 201)
		v.chunk(v.mgrA, u.ID, 0, body, u.Size, 204)
		v.complete(v.mgrA, u.ID, pick(204))
		if c.ok {
			saved++
		}
	}
	api.SetClockForTest(v.srv, time.Now)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions`); n != saved {
		t.Errorf("%d versions, want %d", n, saved)
	}
}
