package backup_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/Busnes-app/ky-primitives/recoveryclient"
	"github.com/Busnes-app/kydrive-server/internal/backup"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/google/uuid"
)

type bulkFixture struct {
	dir, repo string
	key       []byte
	st        store.Store
	cfg       *config.Config
	workspace string
}

// newBulkFixture is a SQLite drive with an initialized independent Restic repository.
func newBulkFixture(t *testing.T) *bulkFixture {
	t.Helper()
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("restic CLI required")
	}
	ctx := context.Background()
	f := &bulkFixture{dir: t.TempDir(), repo: filepath.Join(t.TempDir(), "independent-repo"), key: make([]byte, 32)}
	backup.SetTestRepository(t, f.dir, f.repo)
	f.key[0] = 12
	testdb.SQLiteOnly(t, "a backup is SQLite-only until R3")
	dbCfg := testdb.Config(t)
	dbCfg.DataDir = f.dir
	st, err := store.Open(ctx, dbCfg, f.key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f.st = st
	if err = st.Users().CreateUser(ctx, &store.User{ID: "admin", Username: "admin", Role: "admin", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	g := &store.Group{ID: "team", DisplayName: "Team", Members: []string{"admin"}}
	if err = st.Groups().ReplaceGroup(ctx, g, true); err != nil {
		t.Fatal(err)
	}
	w, err := st.Drive().CreateWorkspace(ctx, "admin", "Team", 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Drive().Grant(ctx, "admin", w.ID, g.ID, "manager"); err != nil {
		t.Fatal(err)
	}
	f.workspace = w.ID
	f.cfg = &config.Config{Database: dbCfg, Security: config.SecurityConfig{EncryptionKey: f.key},
		Server: config.ServerConfig{AppName: "KyDrive"}, Backup: config.BackupConfig{Keep: 1}}
	if err = backup.InitBulkRepository(ctx, f.dir, f.key); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *bulkFixture) publish(t *testing.T, name, content string) (drive.File, drive.Version) {
	t.Helper()
	v, err := drive.WriteBlob(objects.Dir(filepath.Join(f.dir, "blobs")), drive.Deployment(f.key), strings.NewReader(content), 1024)
	if err != nil {
		t.Fatal(err)
	}
	file, err := f.st.Drive().Publish(context.Background(), "admin", drive.File{Workspace: f.workspace, Name: name}, v, 0)
	if err != nil {
		t.Fatal(err)
	}
	return file, v
}

func (f *bulkFixture) collect(t *testing.T, purpose backup.Purpose) recoveryclient.Payload {
	t.Helper()
	payload, err := backup.Collect(context.Background(), f.cfg, "test", purpose)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// restic runs the real CLI against the fixture repository with the derived password.
func (f *bulkFixture) restic(t *testing.T, args ...string) []byte {
	t.Helper()
	out, err := f.resticAs(f.password(t), "", args...)
	if err != nil {
		t.Fatalf("restic %v: %v %s", args, err, out)
	}
	return out
}

func (f *bulkFixture) password(t *testing.T) []byte {
	t.Helper()
	pw, err := crypto.DeriveKey(f.key, "kydrive:restic")
	if err != nil {
		t.Fatal(err)
	}
	return pw
}

// resticAs runs restic with an explicit password and stdin.
func (f *bulkFixture) resticAs(password []byte, stdin string, args ...string) ([]byte, error) {
	cmd := exec.Command("restic", append([]string{"--repo", f.repo, "--no-cache", "-q"}, args...)...)
	cmd.Env = append(os.Environ(), "RESTIC_PASSWORD="+hex.EncodeToString(password))
	cmd.Stdin = strings.NewReader(stdin)
	return cmd.Output()
}

// opens reports whether password opens the fixture repository.
func (f *bulkFixture) opens(password []byte) bool {
	_, err := f.resticAs(password, "", "cat", "config")
	return err == nil
}

// snapshots returns each snapshot's tags joined, newest last.
func (f *bulkFixture) snapshots(t *testing.T) []string {
	t.Helper()
	var list []struct {
		Tags []string `json:"tags"`
	}
	if err := json.Unmarshal(f.restic(t, "snapshots", "--json"), &list); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range list {
		out = append(out, strings.Join(s.Tags, ","))
	}
	return out
}

// legacy adds a snapshot tagged only "kydrive", as every snapshot was before purpose tags.
func (f *bulkFixture) legacy(t *testing.T, content string, age time.Duration) {
	t.Helper()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "blob"), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	f.restic(t, "backup", "--tag", "kydrive", "--time", time.Now().Add(-age).Format("2006-01-02 15:04:05"), src)
}

// hasBlob reports whether the repository still stores content. A file this small is one
// Restic data blob whose ID is the SHA-256 of its bytes.
func (f *bulkFixture) hasBlob(t *testing.T, digest string) bool {
	t.Helper()
	return slices.Contains(strings.Split(string(f.restic(t, "list", "blobs")), "\n"), "data "+digest)
}

func digest(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// stored is the digest of v's bytes on disk, which is what Restic stores for a sealed blob.
func (f *bulkFixture) stored(t *testing.T, v drive.Version) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dir, "blobs", v.Blob))
	if err != nil {
		t.Fatal(err)
	}
	return digest(string(raw))
}

// read returns the plaintext of v restored under dir.
func (f *bulkFixture) read(t *testing.T, dir string, v drive.Version, sealed bool) string {
	t.Helper()
	r, err := drive.OpenBlob(objects.Dir(dir), v.Blob, drive.Deployment(f.key), sealed, v.Size)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(got)
}

// openCapsule writes a payload's files as a custodian-opened capsule would leave them.
func openCapsule(t *testing.T, payload recoveryclient.Payload) string {
	t.Helper()
	opened := t.TempDir()
	for _, file := range payload.Files {
		p := filepath.Join(opened, file.Path)
		os.MkdirAll(filepath.Dir(p), 0700)
		if err := os.WriteFile(p, file.Data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return opened
}

func restoreInto(t *testing.T, f *bulkFixture, payload recoveryclient.Payload) (string, string, error) {
	t.Helper()
	opened := openCapsule(t, payload)
	target := filepath.Join(t.TempDir(), "restored")
	return opened, target, backup.RestoreBulk(context.Background(), opened, backup.Repository{URL: f.repo}, target)
}

func TestBulkBackupRestoreAndMissingBytes(t *testing.T) {
	t.Parallel()
	f := newBulkFixture(t)
	_, v := f.publish(t, "important.txt", "important bytes")
	opened, target, err := restoreInto(t, f, f.collect(t, backup.PurposeDeposit))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, target, v, true); got != "important bytes" {
		t.Fatalf("restore: %q", got)
	}
	if tags := f.snapshots(t); len(tags) != 1 || tags[0] != "kydrive,deposit" {
		t.Fatalf("snapshot tags: %v", tags)
	}
	// Wrong restored key and missing repository must each fail before publishing files.
	os.WriteFile(filepath.Join(opened, "data/encryption.key"), []byte(hex.EncodeToString(make([]byte, 32))), 0600)
	if err = backup.RestoreBulk(context.Background(), opened, backup.Repository{URL: f.repo}, filepath.Join(t.TempDir(), "bad")); err == nil {
		t.Fatal("wrong key accepted")
	}
	os.Remove(filepath.Join(f.dir, "blobs", v.Blob))
	if _, err = backup.Collect(context.Background(), f.cfg, "test", backup.PurposeDeposit); err == nil {
		t.Fatal("missing live blob accepted as backup")
	}
}

// A repository whose password is the raw deployment key, as before "kydrive:restic": restore
// opens it unchanged, the next backup moves it to the derived password, and a capsule sealed
// before the move still restores after it.
func TestBulkRawKeyRepositoryIsMoved(t *testing.T) {
	t.Parallel()
	f := newBulkFixture(t)
	_, v := f.publish(t, "old.txt", "old bytes")
	old := f.collect(t, backup.PurposeDeposit)
	// Put the repository back to the raw key alone.
	if out, err := f.resticAs(f.password(t), hex.EncodeToString(f.key), "key", "add", "--new-password-file", "/dev/stdin"); err != nil {
		t.Fatalf("key add: %v %s", err, out)
	}
	var keys []struct {
		Current bool   `json:"current"`
		ID      string `json:"id"`
	}
	out, err := f.resticAs(f.key, "", "key", "list", "--json")
	if err != nil || json.Unmarshal(out, &keys) != nil || len(keys) != 2 {
		t.Fatalf("key list: %v %s", err, out)
	}
	for _, k := range keys {
		if !k.Current {
			if out, err := f.resticAs(f.key, "", "key", "remove", k.ID); err != nil {
				t.Fatalf("key remove: %v %s", err, out)
			}
		}
	}
	if f.opens(f.password(t)) || !f.opens(f.key) {
		t.Fatal("fixture is not a raw-key repository")
	}

	if _, target, err := restoreInto(t, f, old); err != nil || f.read(t, target, v, true) != "old bytes" {
		t.Fatalf("restore from a raw-key repository: %v", err)
	}
	if f.opens(f.password(t)) {
		t.Fatal("restore changed the repository's keys")
	}

	f.collect(t, backup.PurposeDeposit)
	if !f.opens(f.password(t)) || f.opens(f.key) {
		t.Fatal("backup did not move the repository to the derived password")
	}
	if _, target, err := restoreInto(t, f, old); err != nil || f.read(t, target, v, true) != "old bytes" {
		t.Fatalf("restore after the move: %v", err)
	}
}

// A drive holding a plaintext blob from before sealing beside a sealed one: version 1
// capsules (plaintext only) still restore, version 1 cannot carry sealed blobs, sealed blobs
// restore as ciphertext that decrypts, and a sealed blob failing authentication is never
// backed up.
func TestBulkManifestVersionsAndSealedBlobs(t *testing.T) {
	t.Parallel()
	f := newBulkFixture(t)
	ctx := context.Background()
	body := "legacy bytes"
	legacy := drive.Version{Blob: uuid.NewString(), Digest: digest(body), Size: int64(len(body))}
	os.MkdirAll(filepath.Join(f.dir, "blobs"), 0700)
	if err := os.WriteFile(filepath.Join(f.dir, "blobs", legacy.Blob), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Drive().Publish(ctx, "admin", drive.File{Workspace: f.workspace, Name: "legacy.txt"}, legacy, 0); err != nil {
		t.Fatal(err)
	}
	manifest := func(opened string) backup.BulkManifest {
		var m backup.BulkManifest
		raw, _ := os.ReadFile(filepath.Join(opened, backup.BulkManifestPath))
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	setVersion := func(opened string, m backup.BulkManifest, version int) {
		m.Version = version
		raw, _ := json.Marshal(m)
		os.WriteFile(filepath.Join(opened, backup.BulkManifestPath), raw, 0600)
	}
	opened, _, err := restoreInto(t, f, f.collect(t, backup.PurposeDeposit))
	if err != nil {
		t.Fatal(err)
	}
	m := manifest(opened)
	if m.Version != 2 || len(m.Files) != 1 || m.Files[0].Sealed {
		t.Fatalf("legacy manifest %+v", m)
	}
	setVersion(opened, m, 1)
	target := filepath.Join(t.TempDir(), "restored-v1")
	if err = backup.RestoreBulk(ctx, opened, backup.Repository{URL: f.repo}, target); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, target, legacy, false); got != body {
		t.Fatalf("v1 restore: %q", got)
	}

	_, v := f.publish(t, "important.txt", "important bytes")
	opened, target, err = restoreInto(t, f, f.collect(t, backup.PurposeDeposit))
	if err != nil {
		t.Fatal(err)
	}
	if m = manifest(opened); m.Version != 2 || len(m.Files) != 2 {
		t.Fatalf("mixed manifest %+v", m)
	}
	raw, err := os.ReadFile(filepath.Join(target, v.Blob))
	if err != nil || strings.Contains(string(raw), "important") || int64(len(raw)) != drive.SealedSize(v.Size) {
		t.Fatalf("sealed blob restored as %q %v", raw, err)
	}
	if got := f.read(t, target, v, true); got != "important bytes" {
		t.Fatalf("restore: %q", got)
	}
	if got := f.read(t, target, legacy, false); got != body {
		t.Fatalf("legacy restore: %q", got)
	}
	setVersion(opened, m, 1)
	if err = backup.RestoreBulk(ctx, opened, backup.Repository{URL: f.repo}, filepath.Join(t.TempDir(), "v1-sealed")); err == nil {
		t.Fatal("version 1 manifest with sealed blobs accepted")
	}
	live := filepath.Join(f.dir, "blobs", v.Blob)
	raw, _ = os.ReadFile(live)
	raw[len(raw)-1] ^= 1
	os.WriteFile(live, raw, 0600)
	if _, err = backup.Collect(ctx, f.cfg, "test", backup.PurposeDeposit); err == nil {
		t.Fatal("tampered sealed blob accepted as backup")
	}
}

// A KYB1 blob (testdata/kyb1.blob, written by the last KYB1 release under the fixture key)
// backs up and restores beside KYB2 blobs until the format migration rewrites it.
func TestBulkKeepsKYB1Blobs(t *testing.T) {
	t.Parallel()
	f := newBulkFixture(t)
	ctx := context.Background()
	raw, err := os.ReadFile("testdata/kyb1.blob")
	if err != nil {
		t.Fatal(err)
	}
	body := "kyb1 bytes from the last KYB1 release"
	old := drive.Version{Blob: uuid.NewString(), Digest: digest(body), Size: int64(len(body)), Sealed: true}
	os.MkdirAll(filepath.Join(f.dir, "blobs"), 0700)
	if err = os.WriteFile(filepath.Join(f.dir, "blobs", old.Blob), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = f.st.Drive().Publish(ctx, "admin", drive.File{Workspace: f.workspace, Name: "old.txt"}, old, 0); err != nil {
		t.Fatal(err)
	}
	_, v := f.publish(t, "new.txt", "new bytes")
	_, target, err := restoreInto(t, f, f.collect(t, backup.PurposeDeposit))
	if err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, target, old, true); got != body {
		t.Fatalf("KYB1 restore: %q", got)
	}
	if got := f.read(t, target, v, true); got != "new bytes" {
		t.Fatalf("KYB2 restore: %q", got)
	}
}

// Three deposits with a purge between them, beside two month-old legacy snapshots: an off
// policy forgets nothing; a one-day policy leaves only the newest deposit, the purged bytes
// and the legacy bytes leave the repository, and the newest capsule still restores.
func TestPruneBulkForgetsPurgedBytes(t *testing.T) {
	t.Parallel()
	f := newBulkFixture(t)
	ctx := context.Background()
	_, kept := f.publish(t, "kept.txt", "bytes every capsule keeps")
	secret, purged := f.publish(t, "secret.txt", "secret bytes the manager purged")
	purgedStored := f.stored(t, purged)
	f.legacy(t, "legacy-only bytes", 60*24*time.Hour)
	f.legacy(t, "legacy-only bytes", 59*24*time.Hour)
	oldest := f.collect(t, backup.PurposeDeposit)
	if err := f.st.Drive().SetTrash(ctx, "admin", secret.ID, secret.Revision, true); err != nil {
		t.Fatal(err)
	}
	blobs, err := f.st.Drive().PurgeFile(ctx, "admin", secret.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err = drive.RemoveBlobs(objects.Dir(filepath.Join(f.dir, "blobs")), blobs); err != nil {
		t.Fatal(err)
	}
	f.collect(t, backup.PurposeDeposit)
	newest := f.collect(t, backup.PurposeDeposit)
	if !f.hasBlob(t, purgedStored) || !f.hasBlob(t, digest("legacy-only bytes")) {
		t.Fatal("positive control: purged and legacy bytes are in the repository before prune")
	}

	n, err := backup.PruneBulk(ctx, f.dir, f.key, backup.BulkPolicy{}, 1)
	if err != nil || n != 0 || len(f.snapshots(t)) != 5 {
		t.Fatalf("off policy: forgot %d, %v, left %v", n, err, f.snapshots(t))
	}
	n, err = backup.PruneBulk(ctx, f.dir, f.key, backup.BulkPolicy{Daily: 1}, 1)
	if err != nil || n != 4 {
		t.Fatalf("prune: forgot %d, %v", n, err)
	}
	if tags := f.snapshots(t); len(tags) != 1 || tags[0] != "kydrive,deposit" {
		t.Fatalf("left %v, want the newest deposit", tags)
	}
	if f.hasBlob(t, purgedStored) || f.hasBlob(t, digest("legacy-only bytes")) {
		t.Fatal("purged or legacy bytes survived prune")
	}
	f.restic(t, "check", "--read-data")
	_, target, err := restoreInto(t, f, newest)
	if err != nil {
		t.Fatalf("newest capsule no longer restores: %v", err)
	}
	if got := f.read(t, target, kept, true); got != "bytes every capsule keeps" {
		t.Fatalf("restored %q", got)
	}
	if _, _, err = restoreInto(t, f, oldest); err == nil || !strings.Contains(err.Error(), "restic restore failed") {
		t.Fatalf("a capsule naming a forgotten snapshot: %v", err)
	}
}

// The newest keepLast snapshots of any kind survive, so an untagged one a retained local copy
// names is kept. Drill snapshots go after a day even under a longer policy. The scheduled
// entry point runs at most once a day and records each run.
func TestPruneBulkKeepsNewestLegacyAndAgesDrills(t *testing.T) {
	t.Parallel()
	f := newBulkFixture(t)
	ctx := context.Background()
	f.publish(t, "kept.txt", "bytes every capsule keeps")
	f.legacy(t, "legacy-only bytes", 30*24*time.Hour)
	f.collect(t, backup.PurposeDeposit)
	if n, err := backup.PruneBulk(ctx, f.dir, f.key, backup.BulkPolicy{Daily: 1}, 2); err != nil || n != 0 {
		t.Fatalf("keepLast 2 forgot %d legacy snapshots: %v", n, err)
	}
	if n, err := backup.PruneBulk(ctx, f.dir, f.key, backup.BulkPolicy{Daily: 1}, 1); err != nil || n != 1 {
		t.Fatalf("keepLast 1: forgot %d, %v", n, err)
	}

	f.restic(t, "backup", "--tag", "kydrive,drill", "--time", time.Now().Add(-72*time.Hour).Format("2006-01-02 15:04:05"), t.TempDir())
	f.collect(t, backup.PurposeDrill)
	f.collect(t, backup.PurposeExport)
	settings := backup.Settings(ctx, f.st.Settings())
	now := time.Now()
	if _, ran, err := backup.PruneBulkIfDue(ctx, f.cfg, settings, now); ran || err != nil {
		t.Fatalf("off policy ran: %v", err)
	}
	if err := backup.SetBulkPolicy(settings, backup.BulkPolicy{Daily: 30}); err != nil {
		t.Fatal(err)
	}
	res, ran, err := backup.PruneBulkIfDue(ctx, f.cfg, settings, now)
	if !ran || err != nil || res.Forgotten != 1 {
		t.Fatalf("due prune: %+v %v %v", res, ran, err)
	}
	if tags := f.snapshots(t); strings.Join(tags, " ") != "kydrive,deposit kydrive,drill kydrive,export" {
		t.Fatalf("left %v", tags)
	}
	if last, ok, err := backup.LastBulkPrune(settings); !ok || err != nil || !last.At.Equal(now.UTC()) || last.Forgotten != 1 {
		t.Fatalf("last prune %+v %v %v", last, ok, err)
	}
	if _, ran, _ := backup.PruneBulkIfDue(ctx, f.cfg, settings, now.Add(23*time.Hour)); ran {
		t.Fatal("ran twice in a day")
	}
	if _, ran, err := backup.PruneBulkIfDue(ctx, f.cfg, settings, now.Add(25*time.Hour)); !ran || err != nil {
		t.Fatalf("not due after a day: %v", err)
	}
}

// A failed prune is recorded with restic's reason, so it is retried tomorrow, not every deposit.
func TestPruneBulkIfDueRecordsFailure(t *testing.T) {
	t.Parallel()
	f := newBulkFixture(t)
	ctx := context.Background()
	settings := backup.Settings(ctx, f.st.Settings())
	if err := backup.SetBulkPolicy(settings, backup.BulkPolicy{Weekly: 4}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(f.repo); err != nil {
		t.Fatal(err)
	}
	res, ran, err := backup.PruneBulkIfDue(ctx, f.cfg, settings, time.Now())
	// restic's wording varies by version; its "Fatal:" prefix shows stderr was kept.
	if !ran || err == nil || !strings.Contains(res.Error, "Fatal:") {
		t.Fatalf("failure not recorded: %+v %v %v", res, ran, err)
	}
	if last, ok, _ := backup.LastBulkPrune(settings); !ok || last.Error != res.Error {
		t.Fatalf("last prune %+v", last)
	}
}

// startLockHolder runs TestDrillLockProcess in a child holding <dir>/name until killed.
func startLockHolder(t *testing.T, dir, name string) func() {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDrillLockProcess$")
	cmd.Env = append(os.Environ(), "KY_DRILL_LOCK_HELPER=1", "KY_DRILL_LOCK_DIR="+dir, "KY_DRILL_LOCK_NAME="+name)
	cmd.Stderr = os.Stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop := func() { stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() }
	t.Cleanup(stop)
	if line, err := bufio.NewReader(stdout).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatalf("helper did not acquire lock: %q %v", line, err)
	}
	return stop
}

// Another process holding bulk.lock skips the prune without recording a run, and a backup
// waits for the lock instead of failing.
func TestBulkLockContention(t *testing.T) {
	t.Parallel()
	f := newBulkFixture(t)
	ctx := context.Background()
	f.publish(t, "kept.txt", "bytes every capsule keeps")
	settings := backup.Settings(ctx, f.st.Settings())
	if err := backup.SetBulkPolicy(settings, backup.BulkPolicy{Daily: 1}); err != nil {
		t.Fatal(err)
	}
	stop := startLockHolder(t, f.dir, "bulk.lock")
	if _, err := backup.PruneBulk(ctx, f.dir, f.key, backup.BulkPolicy{Daily: 1}, 1); !errors.Is(err, backup.ErrBulkBusy) {
		t.Fatalf("prune under contention: %v", err)
	}
	if _, ran, err := backup.PruneBulkIfDue(ctx, f.cfg, settings, time.Now()); ran || !errors.Is(err, backup.ErrBulkBusy) {
		t.Fatalf("scheduled prune under contention: ran=%v %v", ran, err)
	}
	if _, ok, _ := backup.LastBulkPrune(settings); ok {
		t.Fatal("a skipped prune was recorded")
	}
	done := make(chan error, 1)
	go func() {
		_, err := backup.Collect(ctx, f.cfg, "test", backup.PurposeDeposit)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("backup did not wait for the lock: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	stop()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("backup still blocked after the holder exited")
	}
	if _, ran, err := backup.PruneBulkIfDue(ctx, f.cfg, settings, time.Now()); !ran || err != nil {
		t.Fatalf("prune after release: %v", err)
	}
	// The drill holds bulk.lock around its own bulk restore without deadlocking on it.
	result, err := backup.RunDrill(ctx, f.cfg, f.collect(t, backup.PurposeDrill))
	if err != nil || !result.Passed || !slices.ContainsFunc(result.Checks, func(c recoveryclient.Check) bool { return c.Name == "Drive bulk restore" && c.Passed }) {
		t.Fatalf("drill with bulk restore: %+v %v", result, err)
	}
}

// Blobs are immutable: a second collection only size-checks a blob it verified before, and the
// weekly full pass reads it again.
func TestBulkUnchangedBlobsAreNotReverified(t *testing.T) {
	t.Parallel()
	f := newBulkFixture(t)
	_, v := f.publish(t, "doc.txt", "verified once")
	f.collect(t, backup.PurposeDeposit)
	live := filepath.Join(f.dir, "blobs", v.Blob)
	info, err := os.Stat(live)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(live)
	if err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 1
	if err = os.Chmod(live, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(live, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(live, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	// Same size and mtime: the cached verification stands, so the flipped byte goes unread.
	f.collect(t, backup.PurposeDeposit)
	cache := filepath.Join(f.dir, "bulk-verified.json")
	var c map[string]any
	if raw, err = os.ReadFile(cache); err != nil || json.Unmarshal(raw, &c) != nil {
		t.Fatalf("verification cache: %v", err)
	}
	c["full"] = time.Now().Add(-8 * 24 * time.Hour)
	raw, _ = json.Marshal(c)
	if err = os.WriteFile(cache, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = backup.Collect(context.Background(), f.cfg, "test", backup.PurposeDeposit); err == nil {
		t.Fatal("weekly full verification missed a corrupted blob")
	}
}

// A hung restic is killed when the collection timeout expires.
func TestCollectTimeoutKillsHungRestic(t *testing.T) {
	f := newBulkFixture(t)
	f.publish(t, "doc.txt", "bytes")
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "restic"), []byte("#!/bin/sh\nexec tail -f /dev/null\n"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fake+":"+os.Getenv("PATH"))
	f.cfg.Backup.CollectTimeout = time.Second
	done := make(chan error, 1)
	go func() {
		_, err := backup.Collect(context.Background(), f.cfg, "test", backup.PurposeDeposit)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("hung restic reported success")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("collection timeout did not stop a hung restic")
	}
}

func TestRestoreRefusesWithoutFreeSpace(t *testing.T) {
	f := newBulkFixture(t)
	f.publish(t, "doc.txt", "needs room")
	var asked string
	backup.SetFreeSpace(t, func(dir string) (uint64, error) { asked = dir; return 1 << 20, nil })
	_, target, err := restoreInto(t, f, f.collect(t, backup.PurposeDeposit))
	if err == nil || !strings.Contains(err.Error(), "free") || asked != filepath.Dir(target) {
		t.Fatalf("restore with no room: %v (checked %q)", err, asked)
	}
	if _, err = os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("refused restore published a target")
	}
}

// A fresh host restores from the opened capsule alone: with no repository or credentials
// configured, the capsule names both and every blob comes back verified. It uses the local
// fixture repository, or the offsite one KYDRIVE_LIVE_BULK_REPOSITORY names (with
// KYDRIVE_LIVE_BULK_CREDENTIALS_FILE), which scripts/accept-offsite-backup.sh starts.
func TestRestoreFromTheCapsuleAlone(t *testing.T) {
	f := newBulkFixture(t)
	ctx := context.Background()
	configured := f.repo
	if live := os.Getenv("KYDRIVE_LIVE_BULK_REPOSITORY"); live != "" {
		backup.ClearTestRepository(f.dir)
		t.Setenv("KYDRIVE_BULK_BACKUP_REPOSITORY", live)
		t.Setenv("KYDRIVE_BULK_BACKUP_CREDENTIALS_FILE", os.Getenv("KYDRIVE_LIVE_BULK_CREDENTIALS_FILE"))
		configured = live
		if err := backup.InitBulkRepository(ctx, f.dir, f.key); err != nil {
			t.Fatal(err)
		}
	}
	_, v := f.publish(t, "far.txt", "kept far away")
	opened := openCapsule(t, f.collect(t, backup.PurposeDeposit))
	if err := backup.CheckBulk(ctx, f.dir, f.key); err != nil {
		t.Fatalf("integrity check: %v", err)
	}

	backup.ClearTestRepository(f.dir)
	t.Setenv("KYDRIVE_BULK_BACKUP_REPOSITORY", "")
	t.Setenv("KYDRIVE_BULK_BACKUP_CREDENTIALS_FILE", "")
	repo, ok, err := backup.CapsuleRepository(opened)
	if err != nil || !ok || repo.URL != configured {
		t.Fatalf("capsule names %q (%v %v), want %q", repo.URL, ok, err, configured)
	}
	target := filepath.Join(t.TempDir(), "blobs")
	if err = backup.RestoreBulk(ctx, opened, repo, target); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, target, v, true); got != "kept far away" {
		t.Fatalf("restored %q", got)
	}
}

func TestBulkRestoresVaultCiphertext(t *testing.T) {
	t.Parallel()
	f := newBulkFixture(t)
	ctx := t.Context()
	identity, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatal(err)
	}
	var ciphertext bytes.Buffer
	seal, err := age.Encrypt(&ciphertext, identity.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	const payload = "saved Office data in the vault"
	if _, err := io.WriteString(seal, payload); err != nil {
		t.Fatal(err)
	}
	if err := seal.Close(); err != nil {
		t.Fatal(err)
	}
	v, err := drive.WriteBlob(objects.Dir(filepath.Join(f.dir, "blobs")), drive.Deployment(f.key), bytes.NewReader(ciphertext.Bytes()), 4096)
	if err != nil {
		t.Fatal(err)
	}
	db := testdb.Open(t, f.cfg.Database)
	id := uuid.NewString()
	if _, err := db.ExecContext(ctx, `INSERT INTO drive_vaults(org_id,id,log_id,sequence,hash) VALUES(?,?,?,1,?)`, drive.DefaultOrg, id, "fixture-log", "fixture-head"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest)
		VALUES(?,?,?,1,?,?,?,'fixture-manifest')`, drive.DefaultOrg, id, uuid.NewString(), v.Blob, v.Digest, v.Size); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := drive.WriteBlob(objects.Dir(filepath.Join(f.dir, "blobs")), drive.Deployment(f.key), strings.NewReader("opaque editor checkpoint"), 4096)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO drive_vault_bindings(org_id,vault_id,file_id,head_hash,binding_id,binding)
VALUES(?,?,?,'fixture-head','fixture-binding','{}')`, drive.DefaultOrg, id, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO drive_vault_editor_blobs(blob,binding_id,checkpoint_object,checkpoint_size,checkpoint_digest)
VALUES('saved','fixture-binding',?,?,?),('pending','fixture-binding',?,17,NULL)`,
		checkpoint.Blob, checkpoint.Size, checkpoint.Digest, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	if n, err := f.st.Drive().SweepOrphans(ctx, objects.Dir(filepath.Join(f.dir, "blobs")), 0); n != 0 || err != nil {
		t.Fatalf("sweep removed vault ciphertext: %d %v", n, err)
	}
	opened := openCapsule(t, f.collect(t, backup.PurposeDeposit))
	repo, ok, err := backup.CapsuleRepository(opened)
	if err != nil || !ok {
		t.Fatalf("missing repository: %v", err)
	}
	target := filepath.Join(t.TempDir(), "blobs")
	if err := backup.RestoreBulk(ctx, opened, repo, target); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, target, checkpoint, true); got != "opaque editor checkpoint" {
		t.Fatal("restore changed checkpoint ciphertext")
	}
	got := f.read(t, target, v, true)
	if got != ciphertext.String() {
		t.Fatal("restore changed ciphertext")
	}
	r, err := age.Decrypt(strings.NewReader(got), identity)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	if err != nil || string(data) != payload {
		t.Fatalf("restored vault export: %v", err)
	}
}

// The weekly check passes on a sound repository, runs at most weekly, and records a repository
// whose packs were damaged.
func TestCheckBulkIfDue(t *testing.T) {
	t.Parallel()
	f := newBulkFixture(t)
	ctx := context.Background()
	settings := backup.Settings(ctx, f.st.Settings())
	f.publish(t, "a.txt", "alpha")
	f.collect(t, backup.PurposeDeposit)
	now := time.Now()
	res, ran, err := backup.CheckBulkIfDue(ctx, f.cfg, settings, now)
	if !ran || err != nil || res.Error != "" {
		t.Fatalf("sound repository: %+v %v %v", res, ran, err)
	}
	if _, ran, _ = backup.CheckBulkIfDue(ctx, f.cfg, settings, now.Add(6*24*time.Hour)); ran {
		t.Fatal("checked again within the week")
	}
	// Damage every pack, so the 5% sample cannot miss one.
	packs, _ := filepath.Glob(filepath.Join(f.repo, "data", "*", "*"))
	if len(packs) == 0 {
		t.Fatal("no packs in the repository")
	}
	for _, p := range packs {
		os.Chmod(p, 0o600)
		if err = os.WriteFile(p, []byte("corrupted"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	res, ran, err = backup.CheckBulkIfDue(ctx, f.cfg, settings, now.Add(8*24*time.Hour))
	if !ran || err == nil || res.Error == "" {
		t.Fatalf("damaged repository passed: %+v %v %v", res, ran, err)
	}
	if last, ok, _ := backup.LastBulkCheck(settings); !ok || last.Error != res.Error {
		t.Fatalf("last check %+v", last)
	}
}

// repoDigest hashes every file name and content under dir.
func repoDigest(t *testing.T, dir string) string {
	t.Helper()
	h := sha256.New()
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		h.Write([]byte(path + "\x00"))
		h.Write(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestBulkInitRerun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newBulkFixture(t)
	before := repoDigest(t, f.repo)
	if err := backup.InitBulkRepository(ctx, f.dir, f.key); err != nil {
		t.Fatalf("rerun on an initialized repository: %v", err)
	}
	if repoDigest(t, f.repo) != before {
		t.Fatal("rerun changed the repository")
	}

	f.repo = filepath.Join(t.TempDir(), "foreign-repo")
	if out, err := f.resticAs([]byte("another deployment"), "", "init"); err != nil {
		t.Fatalf("init foreign: %v %s", err, out)
	}
	backup.SetTestRepository(t, f.dir, f.repo)
	before = repoDigest(t, f.repo)
	if err := backup.InitBulkRepository(ctx, f.dir, f.key); !errors.Is(err, backup.ErrForeignBulkRepository) {
		t.Fatalf("got %v, want ErrForeignBulkRepository", err)
	}
	if repoDigest(t, f.repo) != before {
		t.Fatal("a foreign repository was changed")
	}
}

// A bulk manifest past one capsule member is sealed as ordered parts, like the database, and
// the restore reassembles it (pass 4 O-R4, the "Large databases in backups" decision).
func TestBulkManifestSplitsAcrossMembers(t *testing.T) {
	f := newBulkFixture(t)
	_, v := f.publish(t, "many.txt", "kept in parts")
	backup.SetDBPartBytes(t, 128)
	payload := f.collect(t, backup.PurposeDeposit)
	// At this part size the database is hundreds of parts; lay it down whole.
	var parts, files []recoveryclient.File
	var db []byte
	for _, m := range payload.Files {
		switch {
		case m.Path == backup.BulkManifestPath:
			t.Fatal("manifest sealed whole past the part size")
		case strings.HasPrefix(m.Path, backup.BulkManifestPath+"."):
			parts = append(parts, m)
		case strings.HasPrefix(m.Path, "data/ky_server.db."):
			db = append(db, m.Data...)
		default:
			files = append(files, m)
		}
	}
	if len(parts) < 2 || parts[0].Path != backup.BulkManifestPath+".000-of-"+fmt.Sprintf("%03d", len(parts)) {
		t.Fatalf("manifest members %d, first %q", len(parts), parts[0].Path)
	}
	files = append(append(files, parts...), recoveryclient.File{Path: "data/ky_server.db", Data: db})
	opened := openCapsule(t, recoveryclient.Payload{Files: files})
	target := filepath.Join(t.TempDir(), "blobs")
	if err := backup.RestoreBulk(context.Background(), opened, backup.Repository{URL: f.repo}, target); err != nil {
		t.Fatal(err)
	}
	if got := f.read(t, target, v, true); got != "kept in parts" {
		t.Fatalf("restored %q", got)
	}
	if left, _ := filepath.Glob(filepath.Join(opened, backup.BulkManifestPath+".*")); len(left) != 0 {
		t.Fatalf("parts left after joining: %v", left)
	}
}
