package backup

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/google/uuid"
)

// A multi-tenant install keeps blobs in its cell's versioned bucket, under each org's prefix
// (finding 5). Its capsule pins the S3 version of every blob the database references, in a
// version 3 bulk manifest; Restic stays single-tenant.
const pinnedManifest = 3

var homeRegion = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

// pinnedFiles is every blob the snapshot references, with its org and that org's blob prefix.
func pinnedFiles(ctx context.Context, dbBytes []byte, dataDir string) ([]BulkFile, map[string]string, error) {
	dir, err := os.MkdirTemp(dataDir, "bulk-db-*")
	if err != nil {
		return nil, nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "snapshot.db")
	if err = os.WriteFile(path, dbBytes, 0600); err != nil {
		return nil, nil, err
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro"}).String())
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT w.org_id,o.home_region,v.blob,v.digest,v.size,v.sealed FROM drive_versions v
JOIN drive_files f ON f.id=v.file_id JOIN drive_workspaces w ON w.id=f.workspace JOIN drive_orgs o ON o.id=w.org_id
UNION ALL SELECT v.org_id,o.home_region,v.blob,v.digest,v.size,1 FROM drive_vault_versions v JOIN drive_orgs o ON o.id=v.org_id
UNION ALL SELECT b.org_id,o.home_region,x.checkpoint_object,x.checkpoint_digest,x.checkpoint_size,1 FROM drive_vault_editor_blobs x
JOIN drive_vault_bindings b ON b.binding_id=x.binding_id JOIN drive_orgs o ON o.id=b.org_id WHERE x.checkpoint_digest IS NOT NULL
ORDER BY 3`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var files []BulkFile
	prefixes := map[string]string{}
	for rows.Next() {
		var f BulkFile
		var home string
		if err = rows.Scan(&f.Org, &home, &f.Blob, &f.Digest, &f.Size, &f.Sealed); err != nil {
			return nil, nil, err
		}
		if id, err := uuid.Parse(f.Org); err != nil || id.String() != f.Org || !homeRegion.MatchString(home) || !f.Sealed {
			return nil, nil, errors.New("bulk: a referenced blob has no valid org, cell or seal")
		}
		prefixes[f.Org] = fmt.Sprintf("cells/%s/orgs/%s/blobs/", home, f.Org)
		files = append(files, f)
	}
	return files, prefixes, rows.Err()
}

func pinOf(f BulkFile) objects.Pin {
	return objects.Pin{Name: f.Blob, Version: f.Version, Size: drive.OrgSealedSize(f.Org, f.Size)}
}

// CollectPinned is CollectBulk for a multi-tenant install: it records the current S3 version
// of every referenced blob, refusing an unversioned bucket and a blob that is missing or the
// wrong size.
func CollectPinned(ctx context.Context, s3 objects.S3Config, dataDir string, dbBytes []byte) ([]byte, error) {
	files, prefixes, err := pinnedFiles(ctx, dbBytes, dataDir)
	if err != nil || len(files) == 0 {
		return nil, err
	}
	bucket, err := objects.NewBucket(s3, filepath.Join(dataDir, "object-spool"))
	if err != nil {
		return nil, err
	}
	if err = bucket.Versioned(ctx); err != nil {
		return nil, err
	}
	current := map[string]objects.Pin{} // by org and blob
	for org, prefix := range prefixes {
		if err = bucket.Pins(ctx, prefix, func(p objects.Pin) error {
			current[org+"/"+p.Name] = p
			return nil
		}); err != nil {
			return nil, err
		}
	}
	for i, f := range files {
		p, ok := current[f.Org+"/"+f.Blob]
		if !ok || p.Size != pinOf(f).Size || p.Version == "" {
			return nil, errors.New("bulk object missing or size differs")
		}
		files[i].Version = p.Version
	}
	return json.Marshal(BulkManifest{Version: pinnedManifest, Files: files})
}

// Pinned reports whether an opened capsule's bulk manifest pins S3 versions.
func Pinned(openedDir string) (bool, error) {
	m, err := readManifest(openedDir)
	return err == nil && m.Version == pinnedManifest, err
}

func readManifest(openedDir string) (BulkManifest, error) {
	var m BulkManifest
	// A large manifest is sealed as parts, like the database.
	if err := JoinDatabase(filepath.Join(openedDir, "data")); err != nil {
		return m, err
	}
	raw, err := os.ReadFile(filepath.Join(openedDir, BulkManifestPath))
	if err != nil {
		return m, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	err = dec.Decode(&m)
	return m, err
}

// RestorePinned brings back every blob a verified capsule pins. With check (a drill) it writes
// nothing: it confirms each pinned version is there at its size and reads the smallest one
// back whole. Without check (bulk-restore) it never writes a name the drive already uses, so
// it cannot replace, revive or hide anything a live writer did meanwhile. For each pinned blob
// it:
//   - decrypts the pinned version under the org key the capsule's database holds, and seals the
//     plaintext again under a fresh blob name (a sealed blob opens only under the name it was
//     written for);
//   - checks the plaintext's digest and size against the manifest;
//   - in one transaction, repoints every reference in the opened capsule's database from the
//     old name to the new one, only if that database still references the old name exactly as
//     often as it did before the copy (compare and swap); otherwise it keeps the database as it
//     is, hides the new object, and reports the blob as skipped.
//
// The opened database is then what migrate-postgres imports (RESTORE.md). A journal beside it
// (restoreJournalPath) records each finished blob, so a rerun skips it. A failure leaves at most
// an unreferenced new object, which the orphan sweep removes.
func RestorePinned(ctx context.Context, openedDir string, s3 objects.S3Config, check bool) error {
	m, err := readManifest(openedDir)
	if err != nil {
		return err
	}
	if m.Version != pinnedManifest || m.Snapshot != "" || m.Root != "" || len(m.Files) == 0 {
		return errors.New("invalid bulk manifest")
	}
	journal, err := readRestoreJournal(openedDir)
	if err != nil {
		return err
	}
	dbBytes, err := os.ReadFile(filepath.Join(openedDir, dbPath))
	if err != nil {
		return err
	}
	refs, prefixes, err := pinnedFiles(ctx, dbBytes, openedDir)
	if err != nil {
		return err
	}
	// The database must still match the manifest, read through the journal: a blob a previous
	// run restored is referenced under its new name.
	restored := map[string]string{} // new name to old
	for old, nu := range journal {
		restored[nu] = old
	}
	want := map[string]BulkFile{}
	for _, f := range m.Files {
		if f.Version == "" {
			return errors.New("invalid bulk file reference")
		}
		want[f.Blob] = f
	}
	if len(refs) != len(m.Files) {
		return errors.New("bulk manifest differs from database")
	}
	for _, r := range refs {
		if old, ok := restored[r.Blob]; ok {
			r.Blob = old
		}
		f, ok := want[r.Blob]
		r.Version = f.Version
		if !ok || f != r {
			return errors.New("bulk manifest differs from database")
		}
	}
	spool := filepath.Join(openedDir, "object-spool")
	defer os.RemoveAll(spool)
	bucket, err := objects.NewBucket(s3, spool)
	if err != nil {
		return err
	}
	for _, f := range m.Files {
		if err := bucket.CheckPin(ctx, prefixes[f.Org], pinOf(f)); err != nil {
			return err
		}
	}
	if check {
		// The drill proves one blob, the smallest, restorable without writing: it reads the
		// whole pinned version back (Bucket.ReadPin). Only bulk-restore writes.
		smallest := slices.MinFunc(m.Files, func(a, b BulkFile) int { return cmp.Compare(a.Size, b.Size) })
		return bucket.ReadPin(ctx, prefixes[smallest.Org], pinOf(smallest))
	}
	keyHex, err := os.ReadFile(filepath.Join(openedDir, encryptionKeyPath))
	if err != nil {
		return err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(keyHex)))
	if err != nil || len(key) != 32 {
		return errors.New("bulk restore: the capsule's encryption key is invalid")
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.Join(openedDir, dbPath)}).String())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var skipped []string
	for _, f := range m.Files {
		if _, done := journal[f.Blob]; done {
			continue
		}
		nu, err := resealPin(ctx, db, bucket, key, prefixes[f.Org], f)
		if errors.Is(err, errReferenceChanged) {
			skipped = append(skipped, f.Blob)
			continue
		}
		if err != nil {
			return fmt.Errorf("bulk restore %s: %w", f.Blob, err)
		}
		journal[f.Blob] = nu
		if err := writeRestoreJournal(openedDir, journal); err != nil {
			return err
		}
	}
	if len(skipped) > 0 {
		return fmt.Errorf("bulk restore: %d blobs skipped, their database references changed: %s", len(skipped), strings.Join(skipped, " "))
	}
	return nil
}

// errReferenceChanged skips a blob whose references in the opened database changed while it
// was copied.
var errReferenceChanged = errors.New("database references changed")

// pinnedRefs are the opened database's references to a pinned blob, by table and column.
var pinnedRefs = [][2]string{{"drive_versions", "blob"}, {"drive_vault_versions", "blob"}, {"drive_vault_editor_blobs", "checkpoint_object"}}

func countRefs(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, blob string) (int64, error) {
	var total int64
	for _, r := range pinnedRefs {
		var n int64
		if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+r[0]+` WHERE `+r[1]+`=?`, blob).Scan(&n); err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// resealPin copies f's pinned version to a fresh name, sealed again under its org key, and
// repoints the opened database to it. It returns the new name.
func resealPin(ctx context.Context, db *sql.DB, bucket *objects.Bucket, deploymentKey []byte, prefix string, f BulkFile) (string, error) {
	before, err := countRefs(ctx, db, f.Blob)
	if err != nil {
		return "", err
	}
	if before == 0 {
		return "", errReferenceChanged
	}
	keys, err := drive.OrgKeysIn(ctx, db, deploymentKey, f.Org)
	if err != nil {
		return "", err
	}
	src, err := drive.OpenBlob(bucket.PinStore(prefix, map[string]string{f.Blob: f.Version}), f.Blob, keys, true, f.Size)
	if err != nil {
		return "", err
	}
	dst := bucket.Store(prefix)
	v, err := drive.WriteBlobContext(ctx, dst, keys, src, max(f.Size, 1))
	src.Close()
	if err != nil {
		return "", err
	}
	hide := func() { _ = dst.Remove(context.WithoutCancel(ctx), v.Blob) } // unreferenced: never current for long
	if v.Digest != f.Digest || v.Size != f.Size {
		hide()
		return "", errors.New("restored content differs from the manifest")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		hide()
		return "", err
	}
	defer tx.Rollback()
	now, err := countRefs(ctx, tx, f.Blob)
	if err == nil && now != before {
		err = errReferenceChanged
	}
	for _, r := range pinnedRefs {
		if err != nil {
			break
		}
		_, err = tx.ExecContext(ctx, `UPDATE `+r[0]+` SET `+r[1]+`=? WHERE `+r[1]+`=?`, v.Blob, f.Blob)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		hide()
		return "", err
	}
	return v.Blob, nil
}

// restoreJournalPath records, in the opened directory, each blob bulk-restore finished: its
// old name and the new one the database now references.
const restoreJournalPath = "data/drive-bulk-restore.json"

func readRestoreJournal(openedDir string) (map[string]string, error) {
	j := map[string]string{}
	raw, err := os.ReadFile(filepath.Join(openedDir, restoreJournalPath))
	if errors.Is(err, fs.ErrNotExist) {
		return j, nil
	}
	if err != nil {
		return nil, err
	}
	return j, json.Unmarshal(raw, &j)
}

func writeRestoreJournal(openedDir string, j map[string]string) error {
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	path := filepath.Join(openedDir, restoreJournalPath)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
