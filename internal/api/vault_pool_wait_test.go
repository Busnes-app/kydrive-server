package api_test

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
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
			// Its limits are for a request without a body: a save that waited still sends its answer.
			ts := httptest.NewUnstartedServer(v.srv)
			ts.Config.WriteTimeout = 200 * time.Millisecond
			ts.Start()
			t.Cleanup(ts.Close)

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
						"KyDrive-Vault-Revision", header(v.signed(u.ID)), "KyDrive-Vault-Checkpoint", header(v.cp), "KyDrive-Vault-Intent", header(in))
				}
				blobs := blobFiles(t, dir)
				v.freeze(size)
				req.RequestURI, req.URL.Scheme, req.URL.Host = "", "http", ts.Listener.Addr().String()
				done := make(chan int, 1)
				go func() {
					w, err := ts.Client().Do(req)
					if err != nil {
						t.Errorf("%s: %v", what, err)
						done <- 0
						return
					}
					said, _ := io.ReadAll(w.Body)
					w.Body.Close()
					t.Logf("%s: %d %s %s", what, w.StatusCode, w.Header.Get("Retry-After"), said)
					done <- w.StatusCode
				}()
				select {
				case code := <-done:
					t.Fatalf("%s did not wait: %d", what, code)
				case <-time.After(500 * time.Millisecond):
				}
				for until := time.Now().Add(3 * time.Second); v.count(`SELECT COUNT(*) FROM drive_completions WHERE lease>0`) != 0; time.Sleep(20 * time.Millisecond) {
					if time.Now().After(until) {
						t.Errorf("%s holds its completion slot while it waits", what)
						break
					}
				}
				meanwhile(in)
				select {
				case code = <-done:
				case <-time.After(20 * time.Second):
					t.Fatalf("%s still waits", what)
				}
				v.exec(`UPDATE drive_devices SET revoked_at=0`)
				now, _ := v.feedHead(v.mgrA)
				return code, v.count(`SELECT COUNT(*) FROM drive_vault_versions WHERE file_id=?`, rev.File),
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
			code, versions, entries, objects, _ = held("from a removed device", func(drive.VaultIntent) {
				v.exec(`UPDATE drive_devices SET revoked_at=1`)
				v.answer(1 << 20)
			})
			if code != http.StatusForbidden || versions != 0 || entries != 0 || objects != 0 {
				t.Fatalf("from a removed device: %d, %d versions, %d feed entries, %d objects", code, versions, entries, objects)
			}
			code, versions, entries, objects, _ = held("no room", func(drive.VaultIntent) { v.answer(0) })
			if code != http.StatusRequestEntityTooLarge || versions != 0 || entries != 0 || objects != 0 {
				t.Fatalf("no room: %d, %d versions, %d feed entries, %d objects", code, versions, entries, objects)
			}
		})
	}
}

// report calls before when the first byte is read.
type report struct {
	io.Reader
	before func()
}

func (r *report) Read(p []byte) (int, error) {
	if r.before != nil {
		r.before()
		r.before = nil
	}
	return r.Reader.Read(p)
}

// A report that begins while the body is read holds a save up as well, and a device that is removed
// then saves nothing.
func TestEncryptedSaveWaitsAfterItsBody(t *testing.T) {
	t.Parallel()
	v := newPoolVault(t)
	v.freeze(0)
	v.answer(1 << 20)
	v.post(v.mgrA, v.op("usr_ann", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString()), 204)
	var device string
	if err := v.db.QueryRow(`SELECT id FROM drive_devices`).Scan(&device); err != nil {
		t.Fatal(err)
	}
	ctx := drive.WithVaultDevice(t.Context(), device)
	save := func(during func()) (error, int) {
		t.Helper()
		body := v.seal([]byte("a report during the body"))
		rev := v.revision("usr_ann", v.mgrKey, uuid.NewString(), 1, vault.Digest(body), int64(len(body)))
		base, _ := v.feedHead(v.mgrA)
		err := v.st.Drive().WriteVaultVersion(ctx, objects.Dir(t.TempDir()), "usr_ann", rev, newIntent(t, base), v.cp, v.cfg.Vault.Witness, &report{bytes.NewReader(body), during}, time.Now)
		return err, v.count(`SELECT COUNT(*) FROM drive_vault_versions WHERE file_id=?`, rev.File)
	}
	var asked time.Time
	err, n := save(func() {
		v.freeze(1 << 20)
		asked = time.Now()
		time.AfterFunc(500*time.Millisecond, func() { v.answer(1 << 21) })
	})
	if err != nil || n != 1 || time.Since(asked) < 500*time.Millisecond {
		t.Fatalf("%v after %v, %d versions", err, time.Since(asked), n)
	}
	if err, n = save(func() { v.exec(`UPDATE drive_devices SET revoked_at=1`) }); !errors.Is(err, vault.ErrDenied) || n != 0 {
		t.Fatalf("a removed device: %v, %d versions", err, n)
	}
}

// A save that waited before its body waits only for the rest of its time after it.
func TestEncryptedSaveWaitsOnceForStorageReports(t *testing.T) {
	t.Parallel()
	v := newPoolVault(t)
	v.freeze(0)
	v.answer(1 << 20)
	v.post(v.mgrA, v.op("usr_ann", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: vault.FolderItem}, uuid.NewString()), 204)
	body := v.seal([]byte("two reports"))
	size := int64(len(body))
	rev := v.revision("usr_ann", v.mgrKey, uuid.NewString(), 1, vault.Digest(body), size)
	base, _ := v.feedHead(v.mgrA)
	held := func() { // a report that stays unanswered for longer than anything waits
		v.freeze(size)
		v.set("report_sent=unixepoch()+60")
	}
	held()
	const first = 5 * time.Second
	time.AfterFunc(first, func() { v.answer(1 << 20) })
	start := time.Now()
	err := v.st.Drive().WriteVaultVersion(t.Context(), objects.Dir(t.TempDir()), "usr_ann", rev, newIntent(t, base), v.cp, v.cfg.Vault.Witness, &report{bytes.NewReader(body), held}, time.Now)
	if d := time.Since(start); !errors.Is(err, drive.ErrPoolRefreshing) || d < 10*time.Second || d > 10*time.Second+first {
		t.Fatalf("%v after %v", err, d)
	}
}
