package api_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// autoRevision is an automatic export (D7) of body, signed at a time the test chooses.
func (v *uploadVault) autoRevision(user string, key *hybridsig.PrivateKey, file string, number int64, body []byte, at time.Time) vault.Revision {
	v.t.Helper()
	r := v.revision(user, key, file, number, vault.Digest(body), int64(len(body)))
	r.Auto, r.TimeMS = true, at.UnixMilli()
	r, err := r.Sign(key)
	if err != nil {
		v.t.Fatal(err)
	}
	return r
}

func (v *uploadVault) upload(d *signer, r vault.Revision, body []byte) {
	v.t.Helper()
	u := v.open(d, r, 201)
	v.chunk(d, u.ID, 0, body, u.Size, 204)
	v.complete(d, u.ID, 204)
}

// TestVaultThinningNeedsManager: thinning is a purge of an automatic revision, and the purge
// rule (#228, DB-H1) holds for it. The signer sets the flag, so an editor allowed to purge its
// "automatic" revisions could mark any save automatic and destroy history.
func TestVaultThinningNeedsManager(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	file := uuid.NewString()
	v.place(file)
	for n := range int64(3) {
		body := v.seal([]byte("draft"))
		v.upload(v.ed, v.autoRevision("usr_upzed", v.edKey, file, n+1, body, time.Now()), body)
	}
	v.apply(v.ed, v.deletion("usr_upzed", v.edKey, file, vault.Purge, 1), 403)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions WHERE file_id=?`, file); n != 3 {
		t.Fatalf("an editor's thinning purge removed versions: %d left", n)
	}
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Purge, 1), 204)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions WHERE file_id=?`, file); n != 2 {
		t.Fatalf("a manager's thinning purge left %d versions", n)
	}
}

// TestVaultRevisionAutoFlagIsSigned: the server stores and returns the signed flag and time.
// It refuses a flag altered after signing, and a time away from the present, so an editor
// cannot date an export into another day.
func TestVaultRevisionAutoFlagIsSigned(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	file := uuid.NewString()
	v.place(file)
	body := v.seal([]byte("one"))
	manual := v.revision("usr_upzed", v.edKey, file, 1, vault.Digest(body), int64(len(body)))
	u := v.open(v.ed, manual, 201)
	v.chunk(v.ed, u.ID, 0, body, u.Size, 204)
	complete := func(r vault.Revision, want int) {
		t.Helper()
		v.call(v.ed, "POST", "/api/vault-uploads/"+u.ID+"/complete", nil, want, "KyDrive-Vault-Revision", header(r), "KyDrive-Vault-Checkpoint", header(v.cp))
	}
	forged := manual
	forged.Auto, forged.TimeMS = true, time.Now().UnixMilli()
	complete(forged, 400)
	stripped := v.autoRevision("usr_upzed", v.edKey, file, 1, body, time.Now())
	stripped.Auto = false
	complete(stripped, 400)
	for _, at := range []time.Time{time.Now().Add(-25 * time.Hour), time.Now().Add(time.Hour)} {
		complete(v.autoRevision("usr_upzed", v.edKey, file, 1, body, at), 400)
	}
	r := v.autoRevision("usr_upzed", v.edKey, file, 1, body, time.Now())
	complete(r, 204)
	w := v.call(v.mgrB, "GET", "/api/vaults/"+r.Vault+"/feed", nil, 200)
	var page vaultFeedPage
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	last := page.Entries[len(page.Entries)-1].Revision
	if last == nil || !last.Auto || last.TimeMS != r.TimeMS || last.Verify(v.edKey.Public()) != nil {
		t.Fatalf("the feed returned %+v", last)
	}
	if !strings.Contains(w.Body.String(), `"auto":true`) {
		t.Fatal("the feed does not carry the flag")
	}
}
