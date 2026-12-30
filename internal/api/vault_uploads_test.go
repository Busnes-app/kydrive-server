package api_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// uploadVault is a witnessed vault with a manager (two linked devices) and an editor.
type uploadVault struct {
	t                 *testing.T
	org               string
	srv               *api.Server
	st                store.Store
	cfg               *config.Config
	witness           *vault.Witness
	witnessKey        *hybridsig.PrivateKey // to start a replacement witness with the same keys
	publisher         *hybridsig.PrivateKey
	mgrA, mgrB, ed    *signer
	mgrKey, edKey     *hybridsig.PrivateKey
	mgrAge, edAge     *age.HybridIdentity
	gen               *age.HybridIdentity
	head              vault.Record
	receipts          []vault.Receipt
	cp                vault.Checkpoint
	mgrPrint, edPrint string
	tree              vault.TreeHead
	kind              vault.Kind
	opened            sync.Map // each upload session's version, by ID
}

func newUploadVault(t *testing.T) *uploadVault {
	t.Helper()
	_, st, cfg := setupTestServer(t)
	return newUploadVaultOn(t, st, cfg)
}

// newHostedUploadVault is newUploadVault on a multi-tenant server, in the staff's organization.
func newHostedUploadVault(t *testing.T) *uploadVault { return newHostedVault(t, vault.Workspace) }

func newHostedVault(t *testing.T, kind vault.Kind) *uploadVault {
	t.Helper()
	cfg := newDefaultTestConfig(t, t.TempDir(), multiTestDB(t))
	cfg.Database.PeopleFolders = kind == vault.People
	cfg.Security.KeyInDataDir = false
	st, err := store.Open(t.Context(), cfg.Database, cfg.Security.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return newVaultOn(t, st, cfg, kind)
}

func newUploadVaultOn(t *testing.T, st store.Store, cfg *config.Config) *uploadVault {
	t.Helper()
	return newVaultOn(t, st, cfg, vault.Workspace)
}

func newVaultOn(t *testing.T, st store.Store, cfg *config.Config, kind vault.Kind) *uploadVault {
	t.Helper()
	v := &uploadVault{t: t, kind: kind, org: st.Drive().LocalOrg(), st: st, cfg: cfg}
	v.configure()
	v.srv = api.NewServer(cfg, st)
	drive.AdmitOlderProgramsForTest(st.Drive(), true) // full links stand in for pages on a hosted server
	v.found(loginAs(t, v.srv, st, "upmgr", "user"), loginAs(t, v.srv, st, "upzed", "user"))
	return v
}

// configure gives the server's configuration the vault keys and starts their witness.
func (v *uploadVault) configure() {
	v.t.Helper()
	var err error
	publisher, witnessKey := mustHybrid(v.t), mustHybrid(v.t)
	v.publisher, v.witnessKey = publisher, witnessKey
	if v.witness, err = vault.InitializeWitness(v.t.Context(), filepath.Join(v.t.TempDir(), "witness.db"), witnessMarker(v.t), witnessKey, publisher.Public()); err != nil {
		v.t.Fatal(err)
	}
	v.t.Cleanup(func() { v.witness.Close() })
	v.cfg.Vault = config.VaultConfig{Publisher: publisher, Witness: witnessKey.Public()}
}

// found links the devices of usr_upmgr (session mgr) and usr_upzed (session ed), and creates the
// vault the first manages and the second edits.
func (v *uploadVault) found(mgr, ed *http.Cookie) {
	t, srv := v.t, v.srv
	t.Helper()
	origin := api.DeviceOriginForTest(srv)
	v.mgrA, v.mgrB = linkSigned(t, srv, mgr, origin), linkSigned(t, srv, mgr, origin)
	v.ed = linkSigned(t, srv, ed, origin)
	v.mgrKey, v.edKey = mustHybrid(t), mustHybrid(t)
	v.mgrAge, v.edAge, v.gen = mustAge(t), mustAge(t), mustAge(t)
	mk := drive.VaultKey{Recipient: v.mgrAge.Recipient().String(), Signing: v.mgrKey.Public().Bytes()}
	ek := drive.VaultKey{Recipient: v.edAge.Recipient().String(), Signing: v.edKey.Public().Bytes()}
	v.mgrPrint, v.edPrint = mk.Fingerprint(), ek.Fingerprint()
	v.call(v.mgrA, "PUT", "/api/vault-keys", vaultJSON(mk), 204)
	v.call(v.ed, "PUT", "/api/vault-keys", vaultJSON(ek), 204)
	create := vault.Record{
		Org: v.org, Vault: uuid.NewString(), Sequence: 1, Change: "create", Signer: "usr_upmgr",
		State: vault.State{Generation: 1, Recipient: v.gen.Recipient().String(), NameIndex: v.wrap(v.gen, "index"),
			Members: []vault.Member{{User: "usr_upmgr", Fingerprint: v.mgrPrint, Role: vault.Manager, Wrap: v.wrap(v.mgrAge, v.gen.String())}}},
	}
	v.commit(create)
	add := v.head
	add.Sequence, add.Previous, add.Change, add.Target, add.Signature = 2, v.head.Link().Hash(), "add", "usr_upzed", nil
	add.State.Members = append(slices.Clone(add.State.Members), vault.Member{User: "usr_upzed", Fingerprint: v.edPrint, Role: vault.Editor, Wrap: v.wrap(v.edAge, v.gen.String())})
	v.commit(add)
}

func mustHybrid(t *testing.T) *hybridsig.PrivateKey {
	t.Helper()
	k, err := hybridsig.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func mustAge(t *testing.T) *age.HybridIdentity {
	t.Helper()
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func (v *uploadVault) wrap(to *age.HybridIdentity, data string) []byte {
	var out bytes.Buffer
	w, err := age.Encrypt(&out, to.Recipient())
	if err == nil {
		_, err = w.Write([]byte(data))
	}
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		v.t.Fatal(err)
	}
	return out.Bytes()
}

func (v *uploadVault) call(d *signer, method, path string, body []byte, want int, headers ...string) *httptest.ResponseRecorder {
	v.t.Helper()
	w := serve(v.srv, d.request(method, path, body, headers...))
	if w.Code != want {
		v.t.Fatalf("%s %s: %d, want %d (%s)", method, path, w.Code, want, w.Body)
	}
	return w
}

// commit signs record as the manager, commits it and advances the witness to it.
func (v *uploadVault) commit(record vault.Record) {
	v.t.Helper()
	signed, err := v.kind.Sign(record, v.mgrKey)
	if err != nil {
		v.t.Fatal(err)
	}
	path, body := "/api/vaults/"+signed.Vault+"/records", vaultJSON(signed)
	if v.kind == vault.People && signed.Sequence == 1 {
		path, body = "/api/drive/people-folders", vaultJSON(map[string]any{"record": signed, "name": v.folderName(signed, "Trip")})
	}
	var receipt vault.Receipt
	if err := json.Unmarshal(v.call(v.mgrA, "POST", path, body, 200).Body.Bytes(), &receipt); err != nil {
		v.t.Fatal(err)
	}
	v.head, v.receipts = signed, append(v.receipts, receipt)
	if v.cp, err = v.witness.Advance(v.t.Context(), receipt.Log, v.receipts); err != nil {
		v.t.Fatal(err)
	}
}

// remove takes the editor out of the vault, rotating its key.
func (v *uploadVault) remove() {
	v.t.Helper()
	next := mustAge(v.t)
	r := v.head
	r.Sequence, r.Previous, r.Change, r.Target, r.Signature = v.head.Sequence+1, v.head.Link().Hash(), "remove", "usr_upzed", nil
	r.State = vault.State{Generation: v.head.State.Generation + 1, Recipient: next.Recipient().String(),
		Previous: v.wrap(next, v.gen.String()), NameIndex: v.wrap(next, "index2"),
		Members: []vault.Member{{User: "usr_upmgr", Fingerprint: v.mgrPrint, Role: vault.Manager, Wrap: v.wrap(v.mgrAge, next.String())}}}
	v.commit(r)
	v.gen = next
}

// revision signs a manifest for ciphertext of the given digest and size as user.
func (v *uploadVault) revision(user string, key *hybridsig.PrivateKey, file string, number int64, digest string, size int64) vault.Revision {
	v.t.Helper()
	r, err := (vault.Revision{Document: vault.Document{Org: v.org, Vault: v.head.Vault, File: file,
		Generation: v.head.State.Generation, Head: v.cp.Head, Signer: user}, Number: number, Digest: digest, Size: size, After: v.after()}).Sign(key)
	if err != nil {
		v.t.Fatal(err)
	}
	return r
}

// after is the hash of the feed's head: the place the next change is signed for.
func (v *uploadVault) after() string {
	v.t.Helper()
	after, err := feedAfter(testdb.Open(v.t, v.cfg.Database), v.head.Vault)
	if err != nil {
		v.t.Fatal(err)
	}
	return after
}

func feedAfter(db *sql.DB, id string) (string, error) {
	var log, hash string
	err := db.QueryRow(`SELECT log_id,feed_head_hash FROM drive_vaults WHERE id=?`, id).Scan(&log, &hash)
	return cmp.Or(hash, vault.FeedGenesis(log, 0).Hash), err
}

// signed is the version session id was opened for, signed for the feed's head as it is now.
func (v *uploadVault) signed(id string) vault.Revision {
	v.t.Helper()
	held, ok := v.opened.Load(id)
	if !ok {
		v.t.Fatal("no such session")
	}
	r, key := held.(vault.Revision), v.mgrKey
	if r.Signer == "usr_upzed" {
		key = v.edKey
	}
	r.After = v.after()
	r, err := r.Sign(key)
	if err != nil {
		v.t.Fatal(err)
	}
	return r
}

func draft(r vault.Revision) []byte {
	return vaultJSON(map[string]any{"number": r.Number, "size": r.Size, "digest": r.Digest})
}

func header(in any) string { return base64.RawURLEncoding.EncodeToString(vaultJSON(in)) }

func (v *uploadVault) open(d *signer, r vault.Revision, want int) drive.VaultUpload {
	v.t.Helper()
	w := v.call(d, "POST", "/api/vaults/"+r.Vault+"/files/"+r.File+"/uploads", draft(r), want)
	var u drive.VaultUpload
	if want/100 == 2 {
		if err := json.Unmarshal(w.Body.Bytes(), &u); err != nil {
			v.t.Fatal(err)
		}
		v.opened.Store(u.ID, r)
	}
	return u
}

func (v *uploadVault) chunk(d *signer, id string, start int64, data []byte, total int64, want int) *httptest.ResponseRecorder {
	v.t.Helper()
	rng := "bytes " + strconv.FormatInt(start, 10) + "-" + strconv.FormatInt(start+int64(len(data))-1, 10) + "/" + strconv.FormatInt(total, 10)
	return v.call(d, "PUT", "/api/vault-uploads/"+id, data, want, "Content-Range", rng, "Content-Type", "application/octet-stream")
}

func (v *uploadVault) complete(d *signer, id string, want int) {
	v.t.Helper()
	v.call(d, "POST", "/api/vault-uploads/"+id+"/complete", nil, want, "KyDrive-Vault-Revision", header(v.signed(id)), "KyDrive-Vault-Checkpoint", header(v.cp))
}

func (v *uploadVault) count(query string, args ...any) int {
	v.t.Helper()
	var n int
	if err := testdb.Open(v.t, v.cfg.Database).QueryRowContext(v.t.Context(), query, args...).Scan(&n); err != nil {
		v.t.Fatal(err)
	}
	return n
}

func (v *uploadVault) seal(plain []byte) []byte {
	v.t.Helper()
	var out bytes.Buffer
	w, err := age.Encrypt(&out, v.gen.Recipient())
	if err == nil {
		_, err = w.Write(plain)
	}
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		v.t.Fatal(err)
	}
	return out.Bytes()
}

func blobFiles(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	filepath.WalkDir(filepath.Join(dir, "blobs"), func(_ string, e os.DirEntry, err error) error {
		if err == nil && !e.IsDir() {
			n++
		}
		return nil
	})
	return n
}

// TestVaultUploadRefusesMismatchedCiphertext: assembled bytes whose digest differs from the
// signed manifest are refused, and nothing is stored: no version, no blob, no session.
func TestVaultUploadRefusesMismatchedCiphertext(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	good, bad := v.seal([]byte("signed contents")), v.seal([]byte("swapped content"))
	if len(good) != len(bad) {
		t.Fatal("fixture ciphertexts differ in size")
	}
	before := blobFiles(t, v.cfg.Database.DataDir)
	r := v.revision("usr_upmgr", v.mgrKey, uuid.NewString(), 1, vault.Digest(good), int64(len(good)))
	u := v.open(v.mgrA, r, 201)
	v.chunk(v.mgrA, u.ID, 0, bad, u.Size, 204)
	v.complete(v.mgrA, u.ID, 400)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions`); n != 0 {
		t.Fatalf("mismatched upload stored %d versions", n)
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_uploads`); n != 0 {
		t.Fatal("mismatched session kept its reservation")
	}
	if after := blobFiles(t, v.cfg.Database.DataDir); after != before {
		t.Fatalf("mismatched upload left %d blob files", after-before)
	}
	// A body longer than the signed size never reaches staging.
	u = v.open(v.mgrA, r, 201)
	v.chunk(v.mgrA, u.ID, 0, append(slices.Clone(good), 'x'), u.Size+1, 400)
}

// TestVaultUploadBoundToDevice: a session answers only the account, device and org that opened it.
func TestVaultUploadBoundToDevice(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	body := v.seal([]byte("device bound"))
	r := v.revision("usr_upmgr", v.mgrKey, uuid.NewString(), 1, vault.Digest(body), int64(len(body)))
	u := v.open(v.mgrA, r, 201)
	path := "/api/vault-uploads/" + u.ID
	v.call(v.mgrB, "GET", path, nil, 403)
	v.chunk(v.mgrB, u.ID, 0, body, u.Size, 403)
	v.chunk(v.ed, u.ID, 0, body, u.Size, 404)
	v.chunk(v.mgrA, u.ID, 0, body, u.Size, 204)
	v.complete(v.mgrB, u.ID, 403)
	v.complete(v.ed, u.ID, 404)
	v.call(v.mgrB, "DELETE", path, nil, 403)
	// Another org's account presenting the opener's device ID.
	db := testdb.Open(t, v.cfg.Database)
	other := uuid.NewString()
	for _, q := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO drive_orgs(id,status) VALUES(?,'active')`, []any{other}},
		{`INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,CURRENT_TIMESTAMP)`, []any{drive.OrgsFreshUntil, polledNow()}},
		{`INSERT INTO users(id,username,status,created_at,updated_at,org_id) VALUES('usr_upother','upother','active',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,?)`, []any{other}},
	} {
		if _, err := db.ExecContext(t.Context(), q.query, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	var device string
	if err := db.QueryRowContext(t.Context(), `SELECT device FROM drive_vault_uploads WHERE id=?`, u.ID).Scan(&device); err != nil {
		t.Fatal(err)
	}
	staging := objects.DirTree(filepath.Join(v.cfg.Database.DataDir, "staging"))
	blobs := objects.Dir(filepath.Join(v.cfg.Database.DataDir, "blobs"))
	if err := v.st.Drive().CompleteVaultUpload(t.Context(), staging, blobs, "usr_upother", device, u.ID, v.signed(u.ID), drive.VaultIntent{}, v.cp, v.cfg.Vault.Witness, time.Now); err != vault.ErrMissing {
		t.Fatalf("cross-org completion: %v", err)
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions`); n != 0 {
		t.Fatal("another device committed the session")
	}
	v.complete(v.mgrA, u.ID, 204)
}

// TestVaultUploadRevokedBeforeCommit: a member removed after opening a session cannot commit
// it, with the old checkpoint or a fresh one.
func TestVaultUploadRevokedBeforeCommit(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	body := v.seal([]byte("editor upload"))
	r := v.revision("usr_upzed", v.edKey, uuid.NewString(), 1, vault.Digest(body), int64(len(body)))
	u := v.open(v.ed, r, 201)
	v.chunk(v.ed, u.ID, 0, body, u.Size, 204)
	old := v.cp
	v.remove()
	v.call(v.ed, "POST", "/api/vault-uploads/"+u.ID+"/complete", nil, 404, "KyDrive-Vault-Revision", header(v.signed(u.ID)), "KyDrive-Vault-Checkpoint", header(old))
	v.complete(v.ed, u.ID, 404)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions`); n != 0 {
		t.Fatal("removed member's upload was stored")
	}
	// They can still cancel their own session and release its reservation.
	v.call(v.ed, "DELETE", "/api/vault-uploads/"+u.ID, nil, 204)
}

// TestVaultUploadQuota: open sessions reserve their size; a quota exhausted mid-upload
// refuses the commit and releases the reservation.
func TestVaultUploadQuota(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	body := v.seal(bytes.Repeat([]byte("q"), 4096))
	size := int64(len(body))
	db := testdb.Open(t, v.cfg.Database)
	setQuota := func(q int64) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), `UPDATE drive_workspaces SET quota=? WHERE id=(SELECT workspace FROM drive_vaults)`, q); err != nil {
			t.Fatal(err)
		}
	}
	setQuota(size + size/2)
	file := uuid.NewString()
	r := v.revision("usr_upmgr", v.mgrKey, file, 1, vault.Digest(body), size)
	u := v.open(v.mgrA, r, 201)
	// The open session's reservation leaves no room for a second one.
	v.open(v.mgrB, v.revision("usr_upmgr", v.mgrKey, uuid.NewString(), 1, vault.Digest(body), size), 413)
	v.chunk(v.mgrA, u.ID, 0, body, size, 204)
	setQuota(size - 1)
	blobs := blobFiles(t, v.cfg.Database.DataDir)
	v.complete(v.mgrA, u.ID, 413)
	// The commit was refused before COMMIT, so the blob it wrote is removed at once.
	if after := blobFiles(t, v.cfg.Database.DataDir); after != blobs {
		t.Fatalf("refused commit left %d blob files", after-blobs)
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_uploads`); n != 0 {
		t.Fatal("refused commit kept its reservation")
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions`); n != 0 {
		t.Fatal("over-quota version stored")
	}
	v.call(v.mgrA, "GET", "/api/vault-uploads/"+u.ID, nil, 404)
	setQuota(size)
	u = v.open(v.mgrA, r, 201)
	v.chunk(v.mgrA, u.ID, 0, body, size, 204)
	v.complete(v.mgrA, u.ID, 204)
	// Committed ciphertext counts against the workspace quota.
	v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, file, 2, vault.Digest(body), size), 413)
	// The file size limit bounds a session.
	v.cfg.Drive.MaxFileSize = size - 1
	v.srv = api.NewServer(v.cfg, v.st)
	setQuota(1 << 30)
	v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, file, 2, vault.Digest(body), size), 413)
}

// TestVaultUploadLargeResumed streams a ciphertext over 64 MiB in chunks, survives an
// interrupted chunk and a stale offset, commits it once.
func TestVaultUploadLargeResumed(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("large upload")
	}
	v := newUploadVault(t)
	sealed, err := os.CreateTemp(t.TempDir(), "sealed")
	if err != nil {
		t.Fatal(err)
	}
	defer sealed.Close()
	plainSum, cipherSum := sha256.New(), sha256.New()
	w, err := age.Encrypt(io.MultiWriter(sealed, cipherSum), v.gen.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	const plainSize = 70 << 20
	src := rand.NewChaCha8([32]byte{7})
	if _, err := io.CopyN(io.MultiWriter(w, plainSum), src, plainSize); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	info, _ := sealed.Stat()
	size := info.Size()
	r := v.revision("usr_upmgr", v.mgrKey, uuid.NewString(), 1, hex.EncodeToString(cipherSum.Sum(nil)), size)
	u := v.open(v.mgrA, r, 201)
	read := func(off, n int64) []byte {
		t.Helper()
		data := make([]byte, n)
		if _, err := sealed.ReadAt(data, off); err != nil {
			t.Fatal(err)
		}
		return data
	}
	const piece = 32 << 20
	v.chunk(v.mgrA, u.ID, 0, read(0, piece), size, 204)
	// An interrupted chunk (a short body) stores nothing.
	short := read(piece, piece)
	req := v.mgrA.request("PUT", "/api/vault-uploads/"+u.ID, short[:1<<20], "Content-Range",
		"bytes "+strconv.Itoa(piece)+"-"+strconv.Itoa(2*piece-1)+"/"+strconv.FormatInt(size, 10))
	if got := serve(v.srv, req); got.Code/100 == 2 {
		t.Fatalf("short chunk accepted: %d", got.Code)
	}
	var status drive.VaultUpload
	if err := json.Unmarshal(v.call(v.mgrA, "GET", "/api/vault-uploads/"+u.ID, nil, 200).Body.Bytes(), &status); err != nil || status.Received != piece {
		t.Fatalf("resume offset %d (%v)", status.Received, err)
	}
	if got := v.chunk(v.mgrA, u.ID, 0, read(0, 1024), size, 409); got.Header().Get("Upload-Offset") != strconv.Itoa(piece) {
		t.Fatalf("conflict offset %q", got.Header().Get("Upload-Offset"))
	}
	v.complete(v.mgrA, u.ID, 409) // incomplete
	v.chunk(v.mgrA, u.ID, piece, short, size, 204)
	v.chunk(v.mgrA, u.ID, 2*piece, read(2*piece, size-2*piece), size, 204)
	v.complete(v.mgrA, u.ID, 204)
	v.open(v.mgrA, r, 409) // its number is taken
	got := serve(v.srv, v.mgrA.request("GET", "/api/vaults/"+r.Vault+"/files/"+r.File+"/versions/latest", nil))
	if got.Code != 200 || int64(got.Body.Len()) != size {
		t.Fatalf("download: %d, %d bytes", got.Code, got.Body.Len())
	}
	dec, err := age.Decrypt(got.Body, v.gen)
	if err != nil {
		t.Fatal(err)
	}
	check := sha256.New()
	if n, err := io.Copy(check, dec); err != nil || n != plainSize || !bytes.Equal(check.Sum(nil), plainSum.Sum(nil)) {
		t.Fatalf("decrypted %d bytes, %v", n, err)
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_uploads`); n != 0 {
		t.Fatal("committed session left behind")
	}
}

// put stores body as revision number of file through a resumable session.
func (v *uploadVault) put(d *signer, user string, key *hybridsig.PrivateKey, file string, number int64, body []byte) {
	v.t.Helper()
	u := v.open(d, v.revision(user, key, file, number, vault.Digest(body), int64(len(body))), 201)
	v.chunk(d, u.ID, 0, body, u.Size, 204)
	v.complete(d, u.ID, 204)
}

// A person disabled and enabled again is back in their encrypted workspaces: they link a device anew,
// their account key is the one the members know, and they read what they saved before and write. (A
// manager's browser that opened the workspace meanwhile took them out: TestWorkspaceMembersKeepsThePaused.)
func TestEditorIsBackAfterBeingDisabled(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	file, before := uuid.NewString(), v.seal([]byte("before"))
	v.put(v.ed, "usr_upzed", v.edKey, file, 1, before)
	if _, err := testdb.Open(t, v.cfg.Database).ExecContext(t.Context(), `UPDATE users SET sso_provider='kysignon',sso_subject='sub-zed' WHERE id='usr_upzed'`); err != nil {
		t.Fatal(err)
	}
	for i, active := range []bool{false, true} {
		if _, err := v.st.Users().ApplyDirectoryUser(t.Context(), &store.DirectoryUser{ID: "usr_upzed", Provider: "kysignon", Subject: "sub-zed", Username: "upzed", Active: active, Revision: int64(i + 1)}); err != nil {
			t.Fatal(err)
		}
		v.call(v.ed, "GET", "/api/vaults/"+v.head.Vault+"/records", nil, 401)
	}
	back := linkSigned(t, v.srv, loginAsExisting(t, v.srv, v.st, "upzed"), v.ed.origin)
	v.call(back, "GET", "/api/vaults/"+v.head.Vault+"/records", nil, 200)
	if got := v.call(back, "GET", "/api/vault-keys/usr_upzed", nil, 200); !strings.Contains(got.Body.String(), v.edAge.Recipient().String()) {
		t.Fatalf("another account key: %s", got.Body)
	}
	if got := v.call(back, "GET", "/api/vaults/"+v.head.Vault+"/files/"+file+"/versions/1", nil, 200); !bytes.Equal(got.Body.Bytes(), before) {
		t.Fatalf("read %d other bytes", got.Body.Len())
	}
	v.put(back, "usr_upzed", v.edKey, file, 2, v.seal([]byte("after")))
}

func (v *uploadVault) deletion(user string, key *hybridsig.PrivateKey, file, action string, revision int64) vault.Deletion {
	v.t.Helper()
	return v.op(user, key, vault.Deletion{Action: action, Kind: vault.FileItem, Revision: revision}, file)
}

// op signs a tree statement about item on top of the tree head as user. Create and move get a
// stand-in sealed name and tag; the server sees only opaque bytes either way.
func (v *uploadVault) op(user string, key *hybridsig.PrivateKey, d vault.Deletion, item string) vault.Deletion {
	v.t.Helper()
	d.Document = vault.Document{Org: v.org, Vault: v.head.Vault, File: item,
		Generation: v.head.State.Generation, Head: v.cp.Head, Signer: user}
	d.Nonce, d.Sequence, d.Previous = vault.Digest([]byte(uuid.NewString())), v.tree.Sequence+1, v.tree.Hash
	d.After = v.after()
	if (d.Action == vault.Create || d.Action == vault.Move) && d.Name == nil {
		d.Name, d.Tag = []byte("sealed "+item), vault.Digest([]byte(d.Parent+"/"+item))
	}
	d, err := d.Sign(key)
	if err != nil {
		v.t.Fatal(err)
	}
	return d
}

// apply posts a trash, restore or purge statement; post takes any tree statement.
func (v *uploadVault) apply(dev *signer, d vault.Deletion, want int) {
	v.t.Helper()
	v.call(dev, "POST", "/api/vaults/"+d.Vault+"/files/"+d.File+"/deletions", vaultJSON(map[string]any{"deletion": d, "checkpoint": v.cp}), want)
	v.advance(d, want)
}

func (v *uploadVault) post(dev *signer, d vault.Deletion, want int) {
	v.t.Helper()
	v.call(dev, "POST", "/api/vaults/"+d.Vault+"/items/"+d.File, vaultJSON(map[string]any{"op": d, "checkpoint": v.cp}), want)
	v.advance(d, want)
}

func (v *uploadVault) advance(d vault.Deletion, want int) {
	if want/100 == 2 {
		v.tree = vault.TreeHead{Sequence: d.Sequence, Hash: d.Hash()}
	}
}

// place creates a file item at the root as the manager.
func (v *uploadVault) place(file string) {
	v.t.Helper()
	v.post(v.mgrA, v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: vault.FileItem}, file), 204)
}

// TestVaultDeletionStatements: trash, restore and purge need a member-signed statement from
// the calling editor at the current head; a forged, replayed, cross-file or stale statement is
// refused; members can read and verify the statement behind each deletion; purge and the trash
// age release quota and blobs.
func TestVaultDeletionStatements(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	file := uuid.NewString()
	body := v.seal([]byte("version one"))
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 1, body)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 2, v.seal([]byte("version two")))
	v.place(file)
	used := func() int {
		return v.count(`SELECT COALESCE(SUM(size),0) FROM drive_vault_versions`)
	}

	// Forged: the editor signs a statement naming the manager; a statement for another file.
	forged := v.deletion("usr_upmgr", v.edKey, file, vault.Trash, 0)
	v.apply(v.mgrA, forged, 400)
	v.apply(v.ed, v.deletion("usr_upmgr", v.mgrKey, file, vault.Trash, 0), 403)
	other := v.deletion("usr_upmgr", v.mgrKey, uuid.NewString(), vault.Trash, 0)
	v.call(v.mgrA, "POST", "/api/vaults/"+v.head.Vault+"/files/"+file+"/deletions", vaultJSON(map[string]any{"deletion": other, "checkpoint": v.cp}), 400)
	// The current version is purged only through the trash; an older one on its own.
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Purge, 2), 409)
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Purge, 0), 409)
	before, blobs := used(), blobFiles(t, v.cfg.Database.DataDir)
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Purge, 1), 204)
	if used() != before-len(body) || blobFiles(t, v.cfg.Database.DataDir) != blobs-1 {
		t.Fatal("version purge kept its bytes")
	}

	// The editor trashes; a replay of the same statement is refused.
	trash := v.deletion("usr_upzed", v.edKey, file, vault.Trash, 0)
	v.apply(v.ed, trash, 204)
	restore := v.deletion("usr_upzed", v.edKey, file, vault.Restore, 0)
	restore.Nonce = trash.Nonce
	if restore, _ = restore.Sign(v.edKey); true {
		v.apply(v.ed, restore, 409)
	}
	// A trashed file takes no new version.
	late := v.seal([]byte("late"))
	v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, file, 3, vault.Digest(late), int64(len(late))), 409)
	var listed drive.VaultDeletions
	if err := json.Unmarshal(v.call(v.mgrB, "GET", "/api/vaults/"+v.head.Vault+"/deletions", nil, 200).Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	var got vault.Deletion
	if len(listed.Files) != 1 || listed.Files[0].State != "trashed" || len(listed.Versions) != 1 ||
		json.Unmarshal(listed.Files[0].Statement, &got) != nil || got.Verify(v.edKey.Public()) != nil || got.Nonce != trash.Nonce {
		t.Fatalf("listed deletions do not verify: %+v", listed)
	}
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Restore, 0), 204)
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Trash, 0), 204)

	// A removed member's statement, and one citing the old head, are refused.
	stale := v.deletion("usr_upmgr", v.mgrKey, file, vault.Restore, 0)
	edStatement := v.deletion("usr_upzed", v.edKey, file, vault.Restore, 0)
	v.remove()
	v.apply(v.ed, edStatement, 404)
	v.apply(v.mgrA, stale, 409)

	// The trash age purges it and releases its quota and blobs.
	db := testdb.Open(t, v.cfg.Database)
	if _, err := db.ExecContext(t.Context(), `UPDATE drive_vault_file_states SET at=at-31*86400`); err != nil {
		t.Fatal(err)
	}
	purged, err := v.st.Drive().ApplyVaultRetention(t.Context(), time.Now(), 30)
	if err != nil || len(purged) != 1 {
		t.Fatalf("retention purged %v, %v", purged, err)
	}
	if used() != 0 {
		t.Fatal("retention kept the bytes")
	}
	v.call(v.mgrA, "GET", "/api/vaults/"+v.head.Vault+"/files/"+file+"/versions/latest", nil, 404)
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Restore, 0), 404)
	v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, file, 1, vault.Digest(late), int64(len(late))), 409)
}

// TestVaultUploadCompletionOfTrashedFile: a session whose file was trashed after it opened is
// refused before any byte is re-sealed, so neither the completion nor its retry adds a blob.
func TestVaultUploadCompletionOfTrashedFile(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	file := uuid.NewString()
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 1, v.seal([]byte("version one")))
	v.place(file)
	next := v.seal([]byte("version two"))
	u := v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, file, 2, vault.Digest(next), int64(len(next))), 201)
	v.chunk(v.mgrA, u.ID, 0, next, u.Size, 204)
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Trash, 0), 204)
	blobs := blobFiles(t, v.cfg.Database.DataDir)
	v.complete(v.mgrA, u.ID, 409)
	v.complete(v.mgrA, u.ID, 409)
	if after := blobFiles(t, v.cfg.Database.DataDir); after != blobs {
		t.Fatalf("completing a trashed file left %d blob files", after-blobs)
	}
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions WHERE file_id=?`, file); n != 1 {
		t.Fatalf("trashed file has %d versions", n)
	}
}

// TestVaultRetentionOfLegacyVault: a vault from before schema 37 has no workspace yet; trashing
// one of its files assigns it, so the trash age still purges the file.
func TestVaultRetentionOfLegacyVault(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	file := uuid.NewString()
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 1, v.seal([]byte("legacy")))
	v.place(file)
	db := testdb.Open(t, v.cfg.Database)
	if _, err := db.ExecContext(t.Context(), `UPDATE drive_vaults SET workspace=NULL`); err != nil {
		t.Fatal(err)
	}
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Trash, 0), 204)
	if _, err := db.ExecContext(t.Context(), `UPDATE drive_vault_file_states SET at=at-31*86400`); err != nil {
		t.Fatal(err)
	}
	purged, err := v.st.Drive().ApplyVaultRetention(t.Context(), time.Now(), 30)
	if err != nil || len(purged) != 1 {
		t.Fatalf("retention purged %v, %v", purged, err)
	}
}

// TestVaultPurgeRetiresRooms: CryptPad keeps a room's history after its file is purged, so the
// room IDs a purged binding reserved can never be bound again, by this vault or another file.
func TestVaultPurgeRetiresRooms(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	file, room := uuid.NewString(), strings.Repeat("a", 32)
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 1, v.seal([]byte("bound")))
	bind := func(file, room string, want int) {
		t.Helper()
		b, err := (vault.Binding{Document: vault.Document{Org: v.org, Vault: v.head.Vault, File: file,
			Generation: v.head.State.Generation, Head: v.cp.Head, Signer: "usr_upmgr"}, Source: 1, Rooms: []string{room},
			Grants: []vault.EditorGrant{{User: "usr_upmgr", Role: vault.Manager, Wrapped: []byte("m")}, {User: "usr_upzed", Role: vault.Editor, Wrapped: []byte("e")}}}).Sign(v.mgrKey)
		if err != nil {
			t.Fatal(err)
		}
		v.call(v.mgrA, "PUT", "/api/vaults/"+v.head.Vault+"/files/"+file+"/editor", vaultJSON(map[string]any{"binding": b, "checkpoint": v.cp}), want)
	}
	bind(file, room, 204)
	v.place(file)
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Trash, 0), 204)
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Purge, 0), 204)
	other := uuid.NewString()
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, other, 1, v.seal([]byte("other")))
	bind(other, room, 409)
	bind(other, strings.Repeat("b", 32), 204)
}

// TestVaultPurgeNeedsManager: editors trash and restore, but only a manager destroys a vault
// file or an older version, even straight after the editor's own trash.
func TestVaultPurgeNeedsManager(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	file := uuid.NewString()
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 1, v.seal([]byte("one")))
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 2, v.seal([]byte("two")))
	v.place(file)
	v.apply(v.ed, v.deletion("usr_upzed", v.edKey, file, vault.Purge, 1), 403)
	v.apply(v.ed, v.deletion("usr_upzed", v.edKey, file, vault.Trash, 0), 204)
	v.apply(v.ed, v.deletion("usr_upzed", v.edKey, file, vault.Purge, 0), 403)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions WHERE file_id=?`, file); n != 2 {
		t.Fatalf("an editor's purge removed versions: %d left", n)
	}
	v.apply(v.mgrA, v.deletion("usr_upmgr", v.mgrKey, file, vault.Purge, 0), 204)
}

// A vault completion runs on after its connection drops, so shutdown must wait for it before
// the store closes (WaitDetached), as for ordinary completions.
func TestVaultCompletionIsTracked(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	body := v.seal(bytes.Repeat([]byte("t"), 48<<20))
	u := v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, uuid.NewString(), 1, vault.Digest(body), int64(len(body))), 201)
	const piece = 32 << 20
	v.chunk(v.mgrA, u.ID, 0, body[:piece], u.Size, 204)
	v.chunk(v.mgrA, u.ID, piece, body[piece:], u.Size, 204)
	complete := func() int {
		return serve(v.srv, v.mgrA.request("POST", "/api/vault-uploads/"+u.ID+"/complete", nil, "KyDrive-Vault-Revision", header(v.signed(u.ID)), "KyDrive-Vault-Checkpoint", header(v.cp))).Code
	}
	go complete()
	time.Sleep(20 * time.Millisecond) // let it take the claim
	if got := complete(); got != 409 {
		t.Skipf("the completion was not observed in flight: %d", got)
	}
	v.srv.WaitDetached()
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_versions`); n != 1 {
		t.Fatal("WaitDetached returned with a vault completion still running")
	}
}

// A completion that finds no free slot answers 503 with Retry-After and keeps its session across
// every busy path (queued then wait expired, queue full, pre-admission lookup wait expired, and
// completion deadline exceeded), so the client's retry completes it once capacity returns (DB-H3).
func TestVaultUploadCompletionBusyIsRetried(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	d := v.st.Drive()
	org, err := d.UserOrg(t.Context(), "usr_upmgr")
	if err != nil {
		t.Fatal(err)
	}
	stage := func(data string) drive.VaultUpload {
		t.Helper()
		body := v.seal([]byte(data))
		size := int64(len(body))
		u := v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, uuid.NewString(), 1, vault.Digest(body), size), 201)
		v.chunk(v.mgrA, u.ID, 0, body, size, 204)
		return u
	}
	u1, u2 := stage("queued-then-expired"), stage("queue-full")

	// Hold the cell's single completion slot explicitly in drive_completions so none of the busy
	// paths depend on wall-clock timing.
	db := testdb.Open(t, v.cfg.Database)
	nowMS := time.Now().UnixMilli()
	leaseMS := time.Now().Add(time.Hour).UnixMilli()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO drive_completions(session,cell,org,queued,seen,lease) VALUES('held-slot','',?,?,?,?)`, org, nowMS, nowMS, leaseMS); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Exec(`DELETE FROM drive_completions WHERE session='held-slot'`)
	}()

	// Path 1: queued, then the admission wait expires before a slot frees.
	waited := 0
	d.SetAdmission(drive.Admission{
		Cell: 1, Org: 1, Queue: 1, Wait: time.Minute,
		WaitFor: func(_ context.Context, _, _ time.Duration) error {
			waited++
			if n := v.count(`SELECT COUNT(*) FROM drive_completions WHERE session=? AND lease=0`, u1.ID); n != 1 {
				t.Errorf("queued session %s missing from drive_completions: %d", u1.ID, n)
			}
			return drive.ErrBusy
		},
	})
	w := v.call(v.mgrA, "POST", "/api/vault-uploads/"+u1.ID+"/complete", nil, 503, "KyDrive-Vault-Revision", header(v.signed(u1.ID)), "KyDrive-Vault-Checkpoint", header(v.cp))
	if waited != 1 {
		t.Fatalf("queued wait hook ran %d times, want 1", waited)
	}
	if got := w.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("queued-expired Retry-After = %q, want 5", got)
	}
	v.call(v.mgrA, "GET", "/api/vault-uploads/"+u1.ID, nil, 200)
	if n := v.count(`SELECT COUNT(*) FROM drive_completions WHERE session=? AND lease=0`, u1.ID); n != 1 {
		t.Fatalf("queued session %s lost its queue place: %d", u1.ID, n)
	}

	// Path 2: per-org queue is full (u1 holds the one queue slot), refused immediately without waiting.
	d.SetAdmission(drive.Admission{
		Cell: 1, Org: 1, Queue: 1, Wait: time.Minute,
		WaitFor: func(_ context.Context, _, _ time.Duration) error {
			t.Error("queue-full completion must not enter the wait loop")
			return drive.ErrBusy
		},
	})
	w = v.call(v.mgrA, "POST", "/api/vault-uploads/"+u2.ID+"/complete", nil, 503, "KyDrive-Vault-Revision", header(v.signed(u2.ID)), "KyDrive-Vault-Checkpoint", header(v.cp))
	if got := w.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("queue-full Retry-After = %q, want 5", got)
	}
	v.call(v.mgrA, "GET", "/api/vault-uploads/"+u2.ID, nil, 200)
	if n := v.count(`SELECT COUNT(*) FROM drive_completions WHERE session=?`, u2.ID); n != 0 {
		t.Fatalf("queue-full session %s was unexpectedly queued: %d", u2.ID, n)
	}

	// Path 3: completion deadline error (e.g. caller/work budget deadline) also sets Retry-After.
	d.SetAdmission(drive.Admission{
		Cell: 1, Org: 1, Queue: 2, Wait: time.Minute,
		WaitFor: func(_ context.Context, _, _ time.Duration) error {
			return context.DeadlineExceeded
		},
	})
	w = v.call(v.mgrA, "POST", "/api/vault-uploads/"+u2.ID+"/complete", nil, 503, "KyDrive-Vault-Revision", header(v.signed(u2.ID)), "KyDrive-Vault-Checkpoint", header(v.cp))
	if got := w.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("deadline-exceeded Retry-After = %q, want 5", got)
	}
	v.call(v.mgrA, "GET", "/api/vault-uploads/"+u2.ID, nil, 200)

	// Path 4: pre-admission lookup expires at Admission.Wait.
	d.SetAdmission(drive.Admission{Cell: 1, Org: 1, Queue: 1, Wait: 0})
	w = v.call(v.mgrA, "POST", "/api/vault-uploads/"+u2.ID+"/complete", nil, 503, "KyDrive-Vault-Revision", header(v.signed(u2.ID)), "KyDrive-Vault-Checkpoint", header(v.cp))
	if got := w.Header().Get("Retry-After"); got != "5" {
		t.Fatalf("lookup-timeout Retry-After = %q, want 5", got)
	}
	v.call(v.mgrA, "GET", "/api/vault-uploads/"+u2.ID, nil, 200)

	// Releasing the slot lets both kept sessions complete cleanly.
	if _, err := db.ExecContext(t.Context(), `DELETE FROM drive_completions WHERE session='held-slot'`); err != nil {
		t.Fatal(err)
	}
	d.SetAdmission(drive.DefaultAdmission)
	v.complete(v.mgrA, u1.ID, 204)
	v.complete(v.mgrA, u2.ID, 204)
}

// timeoutStage represents an object backend timing out before the first ciphertext bytes.
type timeoutStage struct{ objects.Tree }

type timeoutSegment struct{ objects.Store }

func (s timeoutStage) Sub(id string) objects.Store { return timeoutSegment{s.Tree.Sub(id)} }

func (s timeoutSegment) Open(ctx context.Context, _ string) (objects.Object, error) {
	if _, ok := ctx.Deadline(); !ok {
		return nil, errors.New("staging read has no deadline")
	}
	return nil, context.DeadlineExceeded
}

func TestVaultCompletionStagingTimeoutIsRetryable(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	body, file := v.seal([]byte("resume after storage timeout")), uuid.NewString()
	size := int64(len(body))
	u := v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, file, 1, vault.Digest(body), size), 201)
	v.chunk(v.mgrA, u.ID, 0, body, size, 204)
	db := testdb.Open(t, v.cfg.Database)
	var device string
	if err := db.QueryRowContext(t.Context(), `SELECT device FROM drive_vault_uploads WHERE id=?`, u.ID).Scan(&device); err != nil {
		t.Fatal(err)
	}
	staging := objects.DirTree(filepath.Join(v.cfg.Database.DataDir, "staging"))
	blobs := objects.Dir(filepath.Join(v.cfg.Database.DataDir, "blobs"))
	err := v.st.Drive().CompleteVaultUpload(t.Context(), timeoutStage{staging}, blobs, "usr_upmgr", device, u.ID, v.signed(u.ID), drive.VaultIntent{}, v.cp, v.cfg.Vault.Witness, time.Now)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("staging timeout: %v", err)
	}
	v.complete(v.mgrA, u.ID, 204)
}

// timeoutDropTree simulates staging cleanup hitting the completion deadline after a permanent
// refusal, causing CompleteVaultUpload to return errors.Join(refusal, context.DeadlineExceeded).
type timeoutDropTree struct{ objects.Tree }

func (timeoutDropTree) RemoveAll(context.Context, string) error { return context.DeadlineExceeded }

func TestVaultCompletionJoinedCleanupDeadlinePreservesRefusal(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t)
	db := testdb.Open(t, v.cfg.Database)
	staging := timeoutDropTree{objects.DirTree(filepath.Join(v.cfg.Database.DataDir, "staging"))}
	blobs := objects.Dir(filepath.Join(v.cfg.Database.DataDir, "blobs"))

	// Quota refusal joined with cleanup DeadlineExceeded must still answer 413, never 503.
	body := v.seal(bytes.Repeat([]byte("q"), 4096))
	size := int64(len(body))
	uQuota := v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, uuid.NewString(), 1, vault.Digest(body), size), 201)
	v.chunk(v.mgrA, uQuota.ID, 0, body, size, 204)
	var device string
	if err := db.QueryRowContext(t.Context(), `SELECT device FROM drive_vault_uploads WHERE id=?`, uQuota.ID).Scan(&device); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `UPDATE drive_workspaces SET quota=? WHERE id=(SELECT workspace FROM drive_vaults)`, size-1); err != nil {
		t.Fatal(err)
	}
	err := v.st.Drive().CompleteVaultUpload(t.Context(), staging, blobs, "usr_upmgr", device, uQuota.ID, v.signed(uQuota.ID), drive.VaultIntent{}, v.cp, v.cfg.Vault.Witness, time.Now)
	if !errors.Is(err, drive.ErrQuota) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("quota + cleanup deadline = %v, want joined ErrQuota and DeadlineExceeded", err)
	}
	w := httptest.NewRecorder()
	api.VaultCompletionErrorForTest(v.srv, w, err)
	if w.Code != http.StatusRequestEntityTooLarge || w.Header().Get("Retry-After") != "" {
		t.Fatalf("quota + cleanup deadline response = %d Retry-After=%q, want 413 empty", w.Code, w.Header().Get("Retry-After"))
	}

	// Invalid ciphertext refusal joined with cleanup DeadlineExceeded must still answer 400, never 503.
	if _, err := db.ExecContext(t.Context(), `UPDATE drive_workspaces SET quota=? WHERE id=(SELECT workspace FROM drive_vaults)`, int64(1)<<30); err != nil {
		t.Fatal(err)
	}
	good := v.seal([]byte("signed bytes"))
	bad := v.seal([]byte("other bytes!"))
	if len(bad) != len(good) {
		t.Fatalf("fixture mismatch: %d != %d", len(bad), len(good))
	}
	uBad := v.open(v.mgrA, v.revision("usr_upmgr", v.mgrKey, uuid.NewString(), 1, vault.Digest(good), int64(len(good))), 201)
	v.chunk(v.mgrA, uBad.ID, 0, bad, int64(len(bad)), 204)
	err = v.st.Drive().CompleteVaultUpload(t.Context(), staging, blobs, "usr_upmgr", device, uBad.ID, v.signed(uBad.ID), drive.VaultIntent{}, v.cp, v.cfg.Vault.Witness, time.Now)
	if !errors.Is(err, vault.ErrInvalid) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("invalid + cleanup deadline = %v, want joined vault.ErrInvalid and DeadlineExceeded", err)
	}
	w = httptest.NewRecorder()
	api.VaultCompletionErrorForTest(v.srv, w, err)
	if w.Code != http.StatusBadRequest || w.Header().Get("Retry-After") != "" {
		t.Fatalf("invalid + cleanup deadline response = %d Retry-After=%q, want 400 empty", w.Code, w.Header().Get("Retry-After"))
	}
}

// Tree statements and membership records are charged to the org and count against the
// vault's hourly rates: past either, the write is refused with 413 and stores nothing. A
// manager's removal still commits once editors' statements have spent both, and the removed
// member is then refused (DB-H2).
func TestVaultTransitionsAreMetered(t *testing.T) {
	t.Parallel()
	v := newUploadVault(t) // two membership records: create and add
	file := uuid.NewString()
	v.put(v.mgrA, "usr_upmgr", v.mgrKey, file, 1, v.seal([]byte("one")))
	v.st.Drive().SetVaultMeter(drive.VaultMeter{Items: 1000, Bytes: 1 << 30, UserItems: 1000, UserBytes: 1 << 30, Transitions: 3, Bindings: 240})
	v.place(file)
	v.apply(v.ed, v.deletion("usr_upzed", v.edKey, file, vault.Trash, 0), 204)
	v.apply(v.ed, v.deletion("usr_upzed", v.edKey, file, vault.Restore, 0), 204)
	v.apply(v.ed, v.deletion("usr_upzed", v.edKey, file, vault.Trash, 0), 413)
	if n := v.count(`SELECT COUNT(*) FROM drive_vault_nonces`); n != 3 {
		t.Fatalf("%d nonces stored, want 3: a refused statement stores nothing", n)
	}
	if n := v.count(`SELECT items FROM drive_vault_usage WHERE pool='' AND user_id=''`); n != 2+3*3 {
		t.Fatalf("charged %d rows, want 11", n)
	}
	// The editor's statements spent the hourly rate and the whole allowance: the removal commits.
	v.st.Drive().SetVaultMeter(drive.VaultMeter{Items: 11, Bytes: 1 << 30, UserItems: 11, UserBytes: 1 << 30, Transitions: 3, Bindings: 240})
	statement := v.deletion("usr_upzed", v.edKey, file, vault.Restore, 0)
	v.remove()
	v.apply(v.ed, statement, 404)
	// Other writes are refused past the allowance; a manager's key rotation still commits.
	v.post(v.mgrA, v.op("usr_upmgr", v.mgrKey, vault.Deletion{Action: vault.Create, Kind: vault.FileItem}, uuid.NewString()), 413)
	gen := mustAge(t)
	next := v.head
	next.Sequence, next.Previous, next.Change, next.Target, next.Signature = v.head.Sequence+1, v.head.Link().Hash(), "rotate", "", nil
	next.State = vault.State{Generation: v.head.State.Generation + 1, Recipient: gen.Recipient().String(),
		Previous: v.wrap(gen, v.gen.String()), NameIndex: v.wrap(gen, "index3"),
		Members: []vault.Member{{User: "usr_upmgr", Fingerprint: v.mgrPrint, Role: vault.Manager, Wrap: v.wrap(v.mgrAge, gen.String())}}}
	v.commit(next)
}

// poolVault is a vault in an organization with a storage pool, whose only member is usr_ann (mgrA).
type poolVault struct {
	*uploadVault
	db *sql.DB
}

func newPoolVault(t *testing.T) *poolVault {
	t.Helper()
	const org = "10000000-0000-4000-8000-00000000000a"
	m := setupEmptyMultiServer(t)
	drive.AdmitOlderProgramsForTest(m.st.Drive(), true) // full links are what this tests
	recordOrgs(t, m.st.Drive(), m.db, org)
	for _, q := range []string{
		`INSERT INTO server_settings(key,value,updated_at) VALUES('orgs_fresh_until',CAST(unixepoch()+86400 AS TEXT),CURRENT_TIMESTAMP) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		`INSERT INTO users(id,username,email,display_name,password_hash,role,status,sso_provider,recovery_codes_hash,created_at,updated_at,org_id) VALUES('usr_ann','ann','ann@local.test','Ann','','user','active','local','[]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'` + org + `')`,
	} {
		if _, err := m.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	v := &uploadVault{t: t, kind: vault.Workspace, org: org, st: m.st, cfg: m.cfg, publisher: mustHybrid(t), witnessKey: mustHybrid(t), mgrKey: mustHybrid(t), mgrAge: mustAge(t), gen: mustAge(t)}
	var err error
	if v.witness, err = vault.InitializeWitness(t.Context(), filepath.Join(t.TempDir(), "witness.db"), witnessMarker(t), v.witnessKey, v.publisher.Public()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { v.witness.Close() })
	m.cfg.Vault = config.VaultConfig{Publisher: v.publisher, Witness: v.witnessKey.Public()}
	v.srv = api.NewServer(m.cfg, m.st)
	t.Cleanup(v.srv.Close)
	ann, err := m.st.Users().GetUserByUsername(t.Context(), "ann")
	if err != nil {
		t.Fatal(err)
	}
	cookie, err := api.IssueSessionForTest(v.srv, t.Context(), ann)
	if err != nil {
		t.Fatal(err)
	}
	v.mgrA = linkSigned(t, v.srv, cookie, api.DeviceOriginForTest(v.srv))
	key := drive.VaultKey{Recipient: v.mgrAge.Recipient().String(), Signing: v.mgrKey.Public().Bytes()}
	v.call(v.mgrA, "PUT", "/api/vault-keys", vaultJSON(key), 204)
	v.commit(vault.Record{Org: org, Vault: uuid.NewString(), Sequence: 1, Change: "create", Signer: "usr_ann",
		State: vault.State{Generation: 1, Recipient: v.gen.Recipient().String(), NameIndex: v.wrap(v.gen, "index"),
			Members: []vault.Member{{User: "usr_ann", Fingerprint: key.Fingerprint(), Role: vault.Manager, Wrap: v.wrap(v.mgrAge, v.gen.String())}}}})
	return &poolVault{v, m.db}
}

func (v *poolVault) exec(q string, args ...any) {
	v.t.Helper()
	if _, err := v.db.Exec(q, args...); err != nil {
		v.t.Fatal(err)
	}
}

// set changes the organization's row.
func (v *poolVault) set(q string, args ...any) {
	v.t.Helper()
	if _, err := v.db.Exec(`UPDATE drive_orgs SET `+q+` WHERE id=?`, append(args, v.org)...); err != nil {
		v.t.Fatal(err)
	}
}

// freeze sends a storage report without an answer. It says n bytes less than are stored.
func (v *poolVault) freeze(n int64) {
	v.t.Helper()
	v.set("report_due=1")
	if _, _, err := v.st.Drive().BeginReports(v.t.Context(), false, ""); err != nil {
		v.t.Fatal(err)
	}
	v.set("report_used=report_used-?", n)
}

// answer answers the report under way, with room bytes more than it said.
func (v *poolVault) answer(room int64) {
	v.t.Helper()
	reports, _, err := v.st.Drive().BeginReports(v.t.Context(), false, "")
	if err != nil {
		v.t.Fatal(err)
	}
	for _, r := range reports {
		if r.OrgID == v.org {
			if _, err := v.st.Drive().ApplyReports(v.t.Context(), []suitedir.StorageResult{{OrgID: r.OrgID, Result: "ok", Seq: r.Seq, CeilingBytes: r.UsedBytes + room, TTLSeconds: drive.GrantTTL}}); err != nil {
				v.t.Fatal(err)
			}
		}
	}
}

// A new org's first encrypted upload waits for the answer to its first storage report. While that
// doesn't come, it is told to try again, not that the storage is full.
func TestFirstVaultUploadWaitsForTheFirstGrant(t *testing.T) {
	t.Parallel()
	v := newPoolVault(t)
	rev := v.revision("usr_ann", v.mgrKey, uuid.NewString(), 1, strings.Repeat("a", 64), 100)
	start := func(ctx context.Context) *httptest.ResponseRecorder {
		r := v.mgrA.request("POST", "/api/vaults/"+rev.Vault+"/files/"+rev.File+"/uploads", draft(rev))
		return serve(v.srv, r.WithContext(ctx))
	}
	v.set("grant_ceiling=0,grant_expires=0,report_inflight=0") // answered unknown_org
	if w := start(t.Context()); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("no grant for this org: %d %s", w.Code, w.Body)
	}
	v.set("grant_ceiling=NULL,report_due=1") // as a new org is recorded
	started := make(chan *httptest.ResponseRecorder, 1)
	go func() { started <- start(t.Context()) }()
	select {
	case w := <-started:
		t.Fatalf("it did not wait: %d %s", w.Code, w.Body)
	case <-time.After(500 * time.Millisecond):
	}
	v.answer(1000)
	if w := <-started; w.Code != http.StatusCreated {
		t.Fatalf("after the first answer: %d %s", w.Code, w.Body)
	}
}

// TestVaultUploadBeginsOnlyWhileAccessLasts: the session is opened only for a device that is still
// linked and an account that may still edit once its locks have come, however long they took.
func TestVaultUploadBeginsOnlyWhileAccessLasts(t *testing.T) {
	v := newUploadVault(t)
	db, d := testdbOpen(v), v.st.Drive()
	device := func(user string) (id string) {
		if err := db.QueryRow(`SELECT id FROM drive_devices WHERE user_id=? AND revoked_at=0 ORDER BY id LIMIT 1`, user).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	begin := func(user, device string) error {
		r := vault.Revision{Document: vault.Document{Vault: v.head.Vault, File: uuid.NewString()}, Number: 1, Digest: strings.Repeat("a", 64), Size: 4}
		_, err := d.StartVaultUpload(t.Context(), user, device, r, 1<<20)
		return err
	}
	mgr, ed := device("usr_upmgr"), device("usr_upzed")
	if err := begin("usr_upmgr", mgr); err != nil {
		t.Fatal(err)
	}
	if err := begin("usr_upmgr", ed); !errors.Is(err, vault.ErrDenied) {
		t.Fatalf("another account's device: %v", err)
	}
	revoke := `UPDATE drive_devices SET revoked_at=1 WHERE id=?`
	if !testdb.Postgres() {
		if _, err := db.Exec(revoke, mgr); err != nil {
			t.Fatal(err)
		}
		if err := begin("usr_upmgr", mgr); !errors.Is(err, vault.ErrDenied) {
			t.Fatalf("a revoked device: %v", err)
		}
		return
	}
	for user, end := range map[string]func() error{
		"usr_upmgr": func() error { _, err := db.Exec(revoke, mgr); return err },
		"usr_upzed": func() error {
			_, err := db.Exec(`UPDATE users SET status='inactive' WHERE id=?`, "usr_upzed")
			return err
		},
	} {
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		var pid int
		if err := tx.QueryRow(`SELECT pg_backend_pid() FROM (SELECT pg_advisory_xact_lock(hashtextextended('kydrive vault uploads '||?,0))) held`, user).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- begin(user, map[string]string{"usr_upmgr": mgr, "usr_upzed": ed}[user]) }()
		for blocked, stop := false, time.Now().Add(time.Minute); !blocked; time.Sleep(5 * time.Millisecond) {
			if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid)))`, pid).Scan(&blocked); err != nil || time.Now().After(stop) {
				t.Fatalf("%s never waited: %v", user, err)
			}
		}
		if err := end(); err != nil {
			t.Fatal(err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err == nil || !errors.Is(err, vault.ErrDenied) && !errors.Is(err, drive.ErrDenied) && !errors.Is(err, vault.ErrMissing) {
			t.Errorf("%s, whose access ended while it waited: %v", user, err)
		}
	}
}
