package backup

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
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

// RestorePinned makes every blob a verified capsule pins current again in the bucket, by
// copying each pinned version over its name. With check (a drill) it confirms each pinned
// version is there at its size and restores one still-current blob to a scratch name, which
// it hides again: a drill never writes a name the drive uses, and never copies a deleted
// blob. Blobs are not decrypted here.
func RestorePinned(ctx context.Context, openedDir string, s3 objects.S3Config, check bool) error {
	m, err := readManifest(openedDir)
	if err != nil {
		return err
	}
	if m.Version != pinnedManifest || m.Snapshot != "" || m.Root != "" || len(m.Files) == 0 {
		return errors.New("invalid bulk manifest")
	}
	dbBytes, err := os.ReadFile(filepath.Join(openedDir, dbPath))
	if err != nil {
		return err
	}
	refs, prefixes, err := pinnedFiles(ctx, dbBytes, openedDir)
	if err != nil {
		return err
	}
	if len(refs) != len(m.Files) {
		return errors.New("bulk manifest differs from database")
	}
	for i, f := range m.Files {
		if f.Version == "" {
			return errors.New("invalid bulk file reference")
		}
		refs[i].Version = f.Version
		if f != refs[i] {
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
		if check {
			err = bucket.CheckPin(ctx, prefixes[f.Org], pinOf(f))
		} else {
			err = bucket.RestorePin(ctx, prefixes[f.Org], pinOf(f))
		}
		if err != nil {
			return err
		}
	}
	if !check {
		return nil
	}
	// The drill restores one blob, the smallest whose pinned version is still current, as a
	// restore does: copied from its pinned version to a fresh name beside the org's blobs,
	// then hidden. A blob deleted since the backup is never copied (DrillPin); with none
	// current, the drill only checks.
	files := slices.Clone(m.Files)
	slices.SortStableFunc(files, func(a, b BulkFile) int { return cmp.Compare(a.Size, b.Size) })
	for _, f := range files {
		scratch := strings.TrimSuffix(prefixes[f.Org], "blobs/") + "restore-drill/" + uuid.NewString() + "/"
		if err := bucket.DrillPin(ctx, prefixes[f.Org], scratch, pinOf(f)); !errors.Is(err, objects.ErrPinNotCurrent) {
			return err
		}
	}
	return nil
}
