package api_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// An encrypted save that a storage report under way holds up waits for its answer, as a readable one
// does, and is stored once, with one entry in the workspace's feed at the place its intent names. What
// changed while it waited is looked at again.
func TestEncryptedSaveWaitsForTheStorageReport(t *testing.T) {
	t.Parallel()
	for _, single := range []bool{true, false} {
		t.Run(map[bool]string{true: "single request", false: "upload"}[single], func(t *testing.T) {
			t.Parallel()
			v := newPoolVault(t)
			v.freeze(0)
			v.answer(1 << 20)
			v.post(v.mgrA, v.op("usr_ann", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString()), 204)
			dir := v.cfg.Database.DataDir

			// held saves a version during a report and calls meanwhile once it is waiting. It returns the
			// answer to the save and what the save stored.
			held := func(what string, meanwhile func(drive.VaultIntent)) (code, versions, entries, objects int, in drive.VaultIntent) {
				t.Helper()
				body := v.seal([]byte(what))
				size := int64(len(body))
				rev := v.revision("usr_ann", v.mgrKey, uuid.NewString(), 1, vault.Digest(body), size)
				base, _ := v.feedHead(v.mgrA)
				in = newIntent(t, base)
				var req *http.Request
				if single {
					req = v.mgrA.request("PUT", "/api/vaults/"+rev.Vault+"/files/"+rev.File+"/versions/1", body,
						"KyDrive-Vault-Revision", header(rev), "KyDrive-Vault-Checkpoint", header(v.cp), "KyDrive-Vault-Intent", header(in))
				} else {
					u := v.open(v.mgrA, rev, 201)
					v.chunk(v.mgrA, u.ID, 0, body, size, 204)
					req = v.mgrA.request("POST", "/api/vault-uploads/"+u.ID+"/complete", nil,
						"KyDrive-Vault-Checkpoint", header(v.cp), "KyDrive-Vault-Intent", header(in))
				}
				blobs := blobFiles(t, dir)
				v.freeze(size)
				done := make(chan *httptest.ResponseRecorder, 1)
				go func() { done <- serve(v.srv, req) }()
				select {
				case w := <-done:
					t.Fatalf("%s did not wait: %d %s", what, w.Code, w.Body)
				case <-time.After(500 * time.Millisecond):
				}
				meanwhile(in)
				var w *httptest.ResponseRecorder
				select {
				case w = <-done:
				case <-time.After(20 * time.Second):
					t.Fatalf("%s still waits", what)
				}
				now, _ := v.feedHead(v.mgrA)
				return w.Code, v.count(`SELECT COUNT(*) FROM drive_vault_versions WHERE file_id=?`, rev.File),
					int(now.Sequence - base.Sequence), blobFiles(t, dir) - blobs, in
			}

			code, versions, entries, objects, in := held("saved after the answer", func(drive.VaultIntent) { v.answer(1 << 20) })
			if code != http.StatusNoContent || versions != 1 || entries != 1 || objects != 1 {
				t.Fatalf("after the answer: %d, %d versions, %d feed entries, %d objects", code, versions, entries, objects)
			}
			head, _ := v.feedHead(v.mgrA)
			if out := v.cancelIntent(v.mgrA, in.ID, 200); out.State != drive.IntentCommitted || out.Head == nil || *out.Head != head {
				t.Fatalf("the save's intent: %+v, feed head %+v", out, head)
			}

			// Another change took the place in the feed that this save was signed for.
			code, versions, entries, objects, _ = held("overtaken", func(drive.VaultIntent) {
				v.post(v.mgrA, v.op("usr_ann", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString()), 204)
				v.answer(1 << 20)
			})
			if code != http.StatusConflict || versions != 0 || entries != 1 || objects != 0 {
				t.Fatalf("overtaken: %d, %d versions, %d feed entries, %d objects", code, versions, entries, objects)
			}
			code, versions, entries, objects, _ = held("cancelled", func(in drive.VaultIntent) {
				v.cancelIntent(v.mgrA, in.ID, 200)
				v.answer(1 << 20)
			})
			if code != http.StatusConflict || versions != 0 || entries != 0 || objects != 0 {
				t.Fatalf("cancelled: %d, %d versions, %d feed entries, %d objects", code, versions, entries, objects)
			}
			code, versions, entries, objects, _ = held("no room", func(drive.VaultIntent) { v.answer(0) })
			if code != http.StatusRequestEntityTooLarge || versions != 0 || entries != 0 || objects != 0 {
				t.Fatalf("no room: %d, %d versions, %d feed entries, %d objects", code, versions, entries, objects)
			}
		})
	}
}
