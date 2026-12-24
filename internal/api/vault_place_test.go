package api_test

import (
	"slices"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// A change is taken only directly after the feed head it was signed for: not by its old form, not
// where another change was faster, and never later. An upload keeps its session through that, and the
// same encrypted file is saved once its version is signed for the new head.
func TestChangesAreTakenAtTheirPlaceOnly(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	file := uuid.NewString()
	body := v.seal([]byte("private"))
	folder := func() vault.Deletion {
		return v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString())
	}
	first := v.revision("usr_upmgr", v.mgrKey, file, 1, vault.Digest(body), int64(len(body)))
	u := v.open(v.mgrA, first, 201)
	v.chunk(v.mgrA, u.ID, 0, body, u.Size, 204)
	complete := func(r vault.Revision, want int) {
		t.Helper()
		v.call(v.mgrA, "POST", "/api/vault-uploads/"+u.ID+"/complete", nil, want, "KyDrive-Vault-Revision", header(r), "KyDrive-Vault-Checkpoint", header(v.cp))
	}

	old, oldOp := first, folder()
	old.After, oldOp.After = "", ""
	old, _ = old.Sign(v.mgrKey)
	oldOp, _ = oldOp.Sign(v.mgrKey)
	complete(old, 400)
	v.post(v.mgrA, oldOp, 400)
	unsigned := first
	unsigned.After = strings.Repeat("0", 64)
	complete(unsigned, 400) // the place is under the signature

	late := folder()
	v.post(v.ed, v.op("usr_upzed", v.edKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString()), 204)
	complete(first, 409)
	v.post(v.mgrA, late, 409)
	moved := late // the tree head too: the feed head alone refuses it
	moved.Sequence, moved.Previous = v.tree.Sequence+1, v.tree.Hash
	moved, _ = moved.Sign(v.mgrKey)
	v.post(v.mgrA, moved, 409)

	// Another version than the session's, signed for the right place, is none of its business.
	other := v.revision("usr_upmgr", v.mgrKey, file, 1, vault.Digest([]byte("other")), int64(len(body)))
	complete(other, 400)
	again := v.signed(u.ID)
	complete(again, 204)
	complete(again, 404) // its session is over
	v.post(v.mgrA, late, 409)
	v.post(v.mgrA, folder(), 204)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions`); n != 1 {
		t.Fatalf("%d versions", n)
	}
	page := v.feed(v.ed)
	if len(page.Entries) != 3 || page.Entries[1].After() != again.After || slices.ContainsFunc(page.Entries, func(e vault.FeedEntry) bool { return e.After() == "" }) {
		t.Fatalf("feed %+v", page.Entries)
	}
}

// A page from before the server's update names no format, or another: it reads and writes nothing.
func TestVaultRequestsNameTheirFormat(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	id := v.head.Vault
	body := v.seal([]byte("private"))
	r := v.revision("usr_upmgr", v.mgrKey, uuid.NewString(), 1, vault.Digest(body), int64(len(body)))
	u := v.open(v.mgrA, r, 201)
	for _, c := range []struct {
		method, path string
		body         []byte
	}{
		{"GET", "/api/vaults/" + id + "/feed", nil},
		{"GET", "/api/vaults/" + id + "/records", nil},
		{"POST", "/api/vaults/" + id + "/files/" + r.File + "/uploads", draft(r)},
		{"PUT", "/api/vault-uploads/" + u.ID, body},
		{"POST", "/api/vault-uploads/" + u.ID + "/complete", nil},
		{"POST", "/api/vaults/" + id + "/intents/" + newIntent(t, vault.Head{}).ID + "/cancel", nil},
		{"PUT", "/api/vault-keys", []byte("{}")},
	} {
		for _, format := range []string{"", "1"} {
			w := v.call(v.mgrA, c.method, c.path, c.body, 400, vaultFormat, format)
			if !strings.Contains(w.Body.String(), "Reload the page") {
				t.Errorf("%s %s: %s", c.method, c.path, w.Body)
			}
		}
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_feed`); n != 0 {
		t.Fatalf("%d entries", n)
	}
}
