package api_test

import (
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/api"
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

// Changes signed for one place race on two servers over one database, a version's completion among them:
// one takes it, the others are refused, and each is saved once it is signed for the next.
func TestOneChangeTakesAPlaceAcrossReplicas(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	srvs := []*api.Server{v.srv, api.NewServer(v.cfg, v.st)}
	body := v.seal([]byte("private"))
	u := v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, uuid.NewString(), 1, vault.Digest(body), int64(len(body))), 201)
	v.chunk(v.mgrA, u.ID, 0, body, u.Size, 204)
	left := []string{"", uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()} // "" is the version
	for round := 0; len(left) > 0; round++ {
		codes, ops, requests := make([]int, len(left)), make([]vault.Deletion, len(left)), make([]*http.Request, len(left))
		for i, item := range left { // all signed before the first is sent, so for the same place
			requests[i] = v.mgrA.request("POST", "/api/vault-uploads/"+u.ID+"/complete", nil, "KyDrive-Vault-Revision", header(v.signed(u.ID)), "KyDrive-Vault-Checkpoint", header(v.cp))
			if item != "" {
				ops[i] = v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, item)
				requests[i] = v.mgrA.request("POST", "/api/vaults/"+v.head.Vault+"/items/"+item, vaultJSON(map[string]any{"op": ops[i], "checkpoint": v.cp}))
			}
		}
		var wg sync.WaitGroup
		for i, r := range requests {
			wg.Go(func() { codes[i] = serve(srvs[i%2], r).Code })
		}
		wg.Wait()
		var next []string
		for i, code := range codes {
			switch code {
			case 204:
				if left[i] != "" {
					v.advance(ops[i], code)
				}
			case 409:
				next = append(next, left[i])
			default:
				t.Fatalf("round %d: %v", round, codes)
			}
		}
		if len(next) != len(left)-1 {
			t.Fatalf("round %d: %v, want one saved", round, codes)
		}
		left = next
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_feed`); n != 5 {
		t.Fatalf("%d entries", n)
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
