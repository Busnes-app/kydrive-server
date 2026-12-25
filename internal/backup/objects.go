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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/store"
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

// Ledger is the cell's authoritative erasure state, read from its live database
// (ReadLedger): every member erasure KyIdentity reported, and every org it reports deleted.
// bulk-restore applies it to the opened capsule before it writes anything, so a capsule taken
// before an erasure or an org purge never brings the erased data back.
type Ledger struct {
	Erasures    []LedgerErasure
	DeletedOrgs []string
	Orgs        []string // every org the cell knows, to check the ledger is this cell's
}

func (l *Ledger) equal(o *Ledger) bool {
	return slices.Equal(l.Erasures, o.Erasures) && slices.Equal(l.DeletedOrgs, o.DeletedOrgs) && slices.Equal(l.Orgs, o.Orgs)
}

// errLedgerChanged stops a repoint when the ledger changed since it was last applied.
var errLedgerChanged = errors.New("the erasure ledger changed")

// LedgerErasure is one recorded Delete everything.
type LedgerErasure struct {
	Subject, Org string
	Revision     int64
}

// ReadLedger reads the erasure ledger from the cell's live KyDrive PostgreSQL database, in one
// repeatable-read transaction (one consistent snapshot) that writes nothing, and refuses a
// standby: a replica can lag the primary, so only the primary holds every erasure. It first
// locks drive_erasures and drive_orgs in SHARE mode, which waits for every recorder already
// writing them (they take ROW EXCLUSIVE before they read the restore fence), so after the fence
// is taken no erasure is recorded unseen (drive/restorefence.go). The lock is its first
// statement: the snapshot is taken by the first query, so it includes every recorder the lock
// waited for. Its errors name no database detail.
func ReadLedger(ctx context.Context, live *sql.DB) (*Ledger, error) {
	tx, err := live.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, errors.New("erasure ledger: cannot open a transaction")
	}
	defer tx.Rollback()
	standby := errors.New("erasure ledger: the database is a standby; name the cell's primary, which holds every erasure")
	if _, err := tx.ExecContext(ctx, `LOCK TABLE drive_erasures, drive_orgs IN SHARE MODE`); err != nil {
		// A standby refuses the lock; say so rather than a bare lock failure.
		var recovery bool
		if live.QueryRowContext(ctx, `SELECT pg_is_in_recovery()`).Scan(&recovery) == nil && recovery {
			return nil, standby
		}
		return nil, errors.New("erasure ledger: cannot lock the cell's erasures and orgs")
	}
	var recovery bool
	if err := tx.QueryRowContext(ctx, `SELECT pg_is_in_recovery()`).Scan(&recovery); err != nil {
		return nil, errors.New("erasure ledger: not a PostgreSQL database")
	}
	if recovery {
		return nil, standby
	}
	l, err := readLedger(ctx, tx)
	if err != nil {
		return nil, errors.New("erasure ledger: cannot read the cell's erasures and orgs")
	}
	return l, nil
}

func readLedger(ctx context.Context, live *sql.Tx) (*Ledger, error) {
	l := &Ledger{}
	rows, err := live.QueryContext(ctx, `SELECT subject,org_id,revision FROM drive_erasures ORDER BY subject`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var e LedgerErasure
		if err := rows.Scan(&e.Subject, &e.Org, &e.Revision); err != nil {
			rows.Close()
			return nil, err
		}
		l.Erasures = append(l.Erasures, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if l.DeletedOrgs, err = column(ctx, live, `SELECT id FROM drive_orgs WHERE status='deleted' ORDER BY id`); err != nil {
		return nil, err
	}
	if l.Orgs, err = column(ctx, live, `SELECT id FROM drive_orgs ORDER BY id`); err != nil {
		return nil, err
	}
	return l, nil
}

func column(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, q string) ([]string, error) {
	rows, err := db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// RestorePinned brings back every blob a verified capsule pins. With check (a drill) it writes
// nothing: it confirms each pinned version is there at its size and reads the smallest one
// back whole; ledger may be nil. Without check (bulk-restore) it needs the cell's ledger:
//   - Under an exclusive lock on the opened directory, it first applies the ledger to the
//     opened database: an org the ledger reports deleted is marked deleted and none of its
//     blobs is restored; each erased member is erased there as on the live cell (their
//     shared items handed on, the rest removed). A member the ledger erased whose account the
//     opened database still holds afterwards refuses the restore.
//   - It never writes a name the drive already uses, so it cannot replace, revive or hide
//     anything a live writer did meanwhile. For each blob still referenced it decrypts the
//     pinned version under the org key the capsule's database holds, seals the plaintext
//     again under a fresh name, and checks its digest and size against the manifest.
//   - In one immediate (write-locked) transaction it repoints exactly the rows that
//     referenced the old name before the copy, all in the blob's org, only if that set is
//     unchanged (compare and swap); otherwise the blob is skipped and reported.
//   - Every S3 write is journalled in the opened database's drive_unresolved_writes before it
//     is sent (#305's write journal); a copy that is not referenced (failed, uncertain,
//     unwanted) stays recorded, and the restore hides each one, confirming it is no longer
//     current, before it reports success. The records stay for the cell's ReconcileWrites to
//     recheck once the database is imported.
//
// The opened database is then what migrate-postgres imports (RESTORE.md). A journal beside it
// (restoreJournalPath) records each finished blob, so a rerun skips it.
func RestorePinned(ctx context.Context, openedDir string, s3 objects.S3Config, live *sql.DB, check bool) error {
	readLedger := func(ctx context.Context) (*Ledger, error) { return ReadLedger(ctx, live) }
	m, err := readManifest(openedDir)
	if err != nil {
		return err
	}
	if m.Version != pinnedManifest || m.Snapshot != "" || m.Root != "" || len(m.Files) == 0 {
		return errors.New("invalid bulk manifest")
	}
	if !check && live == nil {
		return errors.New("bulk restore needs the cell's erasure ledger (KY_RESTORE_LEDGER_DSN): without it a restore could bring back erased data")
	}
	if !check {
		unlock, err := lockOpened(openedDir)
		if err != nil {
			return err
		}
		defer unlock()
	}
	journal, err := readRestoreJournal(openedDir)
	if err != nil {
		return err
	}
	if !check && journal.Aborted {
		return errors.New("bulk restore: this restore was aborted when its fence lapsed; open the capsule again")
	}
	want := map[string]BulkFile{}
	for _, f := range m.Files {
		if f.Version == "" {
			return errors.New("invalid bulk file reference")
		}
		want[f.Blob] = f
	}
	spool := filepath.Join(openedDir, "object-spool")
	defer os.RemoveAll(spool)
	bucket, err := objects.NewBucket(s3, spool)
	if err != nil {
		return err
	}
	if check {
		dbBytes, err := os.ReadFile(filepath.Join(openedDir, dbPath))
		if err != nil {
			return err
		}
		refs, prefixes, err := pinnedFiles(ctx, dbBytes, openedDir)
		if err != nil {
			return err
		}
		if err := matchManifest(refs, want, journal.Done, true); err != nil {
			return err
		}
		for _, f := range m.Files {
			if err := bucket.CheckPin(ctx, prefixes[f.Org], pinOf(f)); err != nil {
				return err
			}
		}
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
	// Immediate transactions take the write lock when they begin, so the repoint's check and
	// update see no other writer in between.
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", Path: filepath.Join(openedDir, dbPath), RawQuery: "_txlock=immediate"}).String())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	d, err := openedDrive(ctx, db, key)
	if err != nil {
		return err
	}
	rj := &restoreWrites{d: d, db: db, live: live, dir: openedDir, journal: journal}
	bucket.SetJournal(rj)
	// A repoint records its blob done in its own transaction (resealPin), so a stop before the
	// file journal caught up loses nothing.
	if err := loadDone(ctx, db, journal); err != nil {
		return err
	}
	// The ledger database must be this capsule's cell before anything is fenced there.
	if l, err := readLedger(ctx); err != nil {
		return err
	} else if err := sameCell(ctx, db, l); err != nil {
		return err
	}
	// The fence: taken (or renewed) before the ledger is read, so the live cell records no
	// erasure from here until the import, or until the lease lapses, which aborts the restore.
	// Its holder is journalled before it is taken, so a run that stops after taking it renews it.
	// A refused acquire forgets it, so a retry takes a fresh fence instead of aborting.
	if journal.Fence == "" {
		journal.Fence = uuid.NewString()
		if err := writeRestoreJournal(openedDir, journal); err != nil {
			return err
		}
		if err = acquireFence(ctx, live, journal.Fence); err != nil {
			journal.Fence = ""
			return errors.Join(err, writeRestoreJournal(openedDir, journal))
		}
	} else {
		err = renewFence(ctx, live, journal.Fence)
	}
	abort := func() error {
		if err := orphanAll(ctx, db, rj, journal, want, openedDir); err != nil {
			return err
		}
		journal.Aborted = true
		return errors.Join(rj.settle(ctx, bucket, false), writeRestoreJournal(openedDir, journal),
			errors.New("bulk restore: the restore fence lapsed, so the live cell may have resumed erasures; the restore is aborted and its copies hidden. Open the capsule again"))
	}
	if errors.Is(err, errFenceLapsed) {
		return abort()
	}
	if err != nil {
		return err
	}
	// Copies an earlier run left unreferenced are hidden before anything new is written.
	if err := rj.settle(ctx, bucket, false); err != nil {
		return err
	}
	ledger, err := readLedger(ctx)
	if err != nil {
		return err
	}
	deleted, err := applyLedger(ctx, db, d, ledger)
	if err != nil {
		return err
	}
	// refresh re-reads the ledger and, if it changed, applies it and hides every copy the
	// change left unreferenced.
	refresh := func() error {
		l, err := readLedger(ctx)
		if err != nil || l.equal(ledger) {
			return err
		}
		if deleted, err = applyLedger(ctx, db, d, l); err != nil {
			return err
		}
		ledger = l
		return orphanDone(ctx, db, rj, journal, want, deleted, openedDir)
	}
	if err := orphanDone(ctx, db, rj, journal, want, deleted, openedDir); err != nil {
		return err
	}
	dbBytes, err := snapshotOpened(ctx, db, openedDir)
	if err != nil {
		return err
	}
	refs, prefixes, err := pinnedFiles(ctx, dbBytes, openedDir)
	if err != nil {
		return err
	}
	if err := matchManifest(refs, want, journal.Done, false); err != nil {
		return err
	}
	// Every pin the restore still needs is checked before anything is written.
	var todo []BulkFile
	restored := reverse(journal.Done)
	for _, r := range refs {
		f := want[cmp.Or(restored[r.Blob], r.Blob)]
		if deleted[f.Org] {
			continue
		}
		if err := bucket.CheckPin(ctx, prefixes[f.Org], pinOf(f)); err != nil {
			return err
		}
		if _, done := journal.Done[f.Blob]; !done {
			todo = append(todo, f)
		}
	}
	var skipped []string
	restoreErr := func() error {
		for _, f := range todo {
			if err := renewFence(ctx, live, journal.Fence); err != nil {
				return err
			}
			// Before each copy, and again inside its repoint, the ledger is read afresh.
			if err := refresh(); err != nil {
				return err
			}
			nu, err := "", errLedgerChanged
			for attempt := 0; errors.Is(err, errLedgerChanged) && attempt < 3; attempt++ {
				if deleted[f.Org] {
					err = nil
					break
				}
				if refs, rerr := refsOf(ctx, db, f.Blob); rerr != nil || len(refs) == 0 {
					err = rerr // erased since the ledger was first applied: nothing to restore
					break
				}
				nu, err = resealPin(ctx, db, bucket, key, prefixes[f.Org], f, func() error {
					l, err := readLedger(ctx)
					if err == nil && !l.equal(ledger) {
						err = errLedgerChanged
					}
					return err
				})
				if errors.Is(err, errLedgerChanged) {
					if rerr := refresh(); rerr != nil {
						return rerr
					}
				}
			}
			if nu == "" && err == nil {
				continue
			}
			if errors.Is(err, errReferenceChanged) {
				skipped = append(skipped, f.Blob)
				continue
			}
			if err != nil {
				return fmt.Errorf("bulk restore %s: %w", f.Blob, err)
			}
			journal.Done[f.Blob] = nu
			if err := writeRestoreJournal(openedDir, journal); err != nil {
				return err
			}
		}
		// A final read: an erasure during the last copy is applied before success.
		return refresh()
	}()
	if errors.Is(restoreErr, errFenceLapsed) {
		return abort()
	}
	// Whatever happened, no copy of this run stays current unreferenced. Before reporting
	// success, a copy whose write was not confirmed is checked again after its deadline has
	// settled, for a late commit; a failed run leaves that to the run that succeeds (only a
	// finished restore may be imported).
	if err := errors.Join(restoreErr, rj.settle(ctx, bucket, restoreErr == nil && len(skipped) == 0)); err != nil {
		return err
	}
	if len(skipped) > 0 {
		return fmt.Errorf("bulk restore: %d blobs skipped, their database references changed: %s", len(skipped), strings.Join(skipped, " "))
	}
	if err := renewFence(ctx, live, journal.Fence); errors.Is(err, errFenceLapsed) {
		return abort()
	} else if err != nil {
		return err
	}
	// The restored cell reads KyIdentity's erasures and orgs again from the start (as
	// restore-reset also ensures), so the erasures the fence holds back reach the restored data.
	for _, k := range []string{store.ErasedSince, drive.OrgsFreshUntil, "orgs_since"} {
		if _, err := db.ExecContext(ctx, `DELETE FROM server_settings WHERE key=?`, k); err != nil {
			return err
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`,
		drive.RestoreReplaySetting, strconv.FormatInt(time.Now().Unix(), 10), time.Now().UTC()); err != nil {
		return err
	}
	journal.Ledger, journal.Finished = ledgerHash(ledger), true
	if err := writeRestoreJournal(openedDir, journal); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM server_settings WHERE key LIKE ?`, doneSetting+"%")
	return err
}

// doneSetting prefixes the opened database's server_settings key that records, in the
// repoint's own transaction, a blob's new name.
const doneSetting = "bulk_restore_done:"

// loadDone adds the opened database's done records to the journal.
func loadDone(ctx context.Context, db *sql.DB, journal *restoreJournal) error {
	rows, err := db.QueryContext(ctx, `SELECT key,value FROM server_settings WHERE key LIKE ?`, doneSetting+"%")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return err
		}
		journal.Done[strings.TrimPrefix(k, doneSetting)] = v
	}
	return rows.Err()
}

func reverse(m map[string]string) map[string]string {
	r := make(map[string]string, len(m))
	for k, v := range m {
		r[v] = k
	}
	return r
}

// matchManifest checks the opened database's references against the manifest, read through
// the journal (a blob a previous run restored is referenced under its new name). A drill wants
// them equal; a restore, after the ledger removed erased data, a subset.
func matchManifest(refs []BulkFile, want map[string]BulkFile, done map[string]string, equal bool) error {
	if equal && len(refs) != len(want) || len(refs) > len(want) {
		return errors.New("bulk manifest differs from database")
	}
	restored := reverse(done)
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
	return nil
}

// lockOpened takes an exclusive lock on the opened directory for one bulk-restore at a time.
func lockOpened(openedDir string) (func(), error) {
	f, err := os.OpenFile(filepath.Join(openedDir, "data", ".bulk-restore.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, errors.New("bulk restore: another bulk-restore holds this opened directory")
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// openedDrive opens the opened capsule's database as a drive store, in the tenancy it records.
func openedDrive(ctx context.Context, db *sql.DB, key []byte) (*drive.Store, error) {
	t, err := store.RecordedTenancy(ctx, db)
	if err != nil {
		return nil, err
	}
	if t.Mode != drive.TenancyMulti {
		return nil, errors.New("bulk restore: the capsule is not multi-tenant")
	}
	return drive.Open(ctx, db, key, t)
}

// applyLedger applies the cell's erasure ledger to the opened database and returns the orgs it
// reports deleted. It refuses if an erased member's account survives.
func applyLedger(ctx context.Context, db *sql.DB, d *drive.Store, l *Ledger) (map[string]bool, error) {
	deleted := map[string]bool{}
	for _, org := range l.DeletedOrgs {
		deleted[org] = true
		if _, err := db.ExecContext(ctx, `UPDATE drive_orgs SET status='deleted' WHERE id=? AND status<>'deleted'`, org); err != nil {
			return nil, err
		}
	}
	for _, e := range l.Erasures {
		if _, err := db.ExecContext(ctx, `INSERT INTO drive_erasures(subject,org_id,revision) VALUES(?,?,?) ON CONFLICT(subject) DO NOTHING`, e.Subject, e.Org, e.Revision); err != nil {
			return nil, err
		}
	}
	if _, err := d.EraseMembers(ctx); err != nil {
		return nil, fmt.Errorf("bulk restore: applying the erasure ledger: %w", err)
	}
	var left int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users u JOIN drive_erasures e ON u.sso_subject=e.subject AND u.org_id=e.org_id
JOIN drive_orgs o ON o.id=u.org_id WHERE u.sso_provider='kysignon' AND o.status<>'deleted'`).Scan(&left); err != nil {
		return nil, err
	}
	if left > 0 {
		return nil, fmt.Errorf("bulk restore: %d erased members could not be erased in the opened database (org not active?); refusing to restore their data", left)
	}
	return deleted, nil
}

// snapshotOpened is the opened database's bytes after the ledger, as pinnedFiles reads them.
func snapshotOpened(ctx context.Context, db *sql.DB, openedDir string) ([]byte, error) {
	dir, err := os.MkdirTemp(openedDir, "bulk-ledger-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "applied.db")
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// repointHook runs between a confirmed copy and its repoint, repointedHook after the repoint
// commits (tests only).
var repointHook, repointedHook func()

// errReferenceChanged skips a blob whose references in the opened database changed while it
// was copied.
var errReferenceChanged = errors.New("database references changed")

// ref is one opened-database row that references a pinned blob, with the org it is in.
type ref struct {
	table string
	row   int64
	org   string
}

// pinnedRefs are the opened database's references to a pinned blob, by table and column, with
// the query that names each row and its org.
var pinnedRefs = []struct{ table, column, rows string }{
	{"drive_versions", "blob", `SELECT v.rowid,COALESCE(w.org_id,'') FROM drive_versions v LEFT JOIN drive_files f ON f.id=v.file_id LEFT JOIN drive_workspaces w ON w.id=f.workspace WHERE v.blob=? ORDER BY v.rowid`},
	{"drive_vault_versions", "blob", `SELECT rowid,org_id FROM drive_vault_versions WHERE blob=? ORDER BY rowid`},
	{"drive_vault_editor_blobs", "checkpoint_object", `SELECT x.rowid,COALESCE(b.org_id,'') FROM drive_vault_editor_blobs x LEFT JOIN drive_vault_bindings b ON b.binding_id=x.binding_id WHERE x.checkpoint_object=? ORDER BY x.rowid`},
}

func refsOf(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, blob string) ([]ref, error) {
	var out []ref
	for _, p := range pinnedRefs {
		rows, err := q.QueryContext(ctx, p.rows, blob)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			r := ref{table: p.table}
			if err := rows.Scan(&r.row, &r.org); err != nil {
				rows.Close()
				return nil, err
			}
			out = append(out, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// resealPin copies f's pinned version to a fresh name, sealed again under its org key, and
// repoints the opened database to it. It returns the new name.
func resealPin(ctx context.Context, db *sql.DB, bucket *objects.Bucket, deploymentKey []byte, prefix string, f BulkFile, fresh func() error) (string, error) {
	before, err := refsOf(ctx, db, f.Blob)
	if err != nil {
		return "", err
	}
	if len(before) == 0 || slices.ContainsFunc(before, func(r ref) bool { return r.org != f.Org }) {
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
	// A copy ends as a request's write does. Its journal record holds the date of every erasure in its org
	// until then.
	write, cancel := context.WithTimeout(ctx, drive.MaxWriteAge)
	v, err := drive.WriteBlobContext(write, dst, keys, src, max(f.Size, 1))
	cancel()
	src.Close()
	if err != nil {
		return "", err // a failed or uncertain write stays journalled; settle hides it
	}
	// The copy's journal record stays until the repoint below deletes it in its own
	// transaction (restoreWrites.End clears nothing), so a copy that is not wanted, or whose
	// process stops before the repoint commits, stays recorded for settle to hide.
	unwanted := func(err error) (string, error) { return "", err }
	if repointHook != nil {
		repointHook() // tests: the process stops between the copy and its repoint
	}
	if v.Digest != f.Digest || v.Size != f.Size {
		return unwanted(errors.New("restored content differs from the manifest"))
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return unwanted(err)
	}
	defer tx.Rollback()
	now, err := refsOf(ctx, tx, f.Blob)
	if err == nil && !slices.Equal(now, before) {
		err = errReferenceChanged
	}
	for _, r := range before {
		if err != nil {
			break
		}
		col := ""
		for _, p := range pinnedRefs {
			if p.table == r.table {
				col = p.column
			}
		}
		var n int64
		if n, err = rowsAffected(tx.ExecContext(ctx, `UPDATE `+r.table+` SET `+col+`=? WHERE rowid=? AND `+col+`=?`, v.Blob, r.row, f.Blob)); err == nil && n != 1 {
			err = errReferenceChanged
		}
	}
	if err == nil {
		var n int64
		if n, err = rowsAffected(tx.ExecContext(ctx, `DELETE FROM drive_unresolved_writes WHERE key=? AND hidden=0`, prefix+v.Blob)); err == nil && n != 1 {
			err = errors.New("the copy's journal record is missing")
		}
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, doneSetting+f.Blob, v.Blob, time.Now().UTC())
	}
	if err == nil {
		err = fresh() // the ledger, read again just before the commit
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return unwanted(err)
	}
	if repointedHook != nil {
		repointedHook() // tests: the process stops after the repoint, before the file journal
	}
	return v.Blob, nil
}

func rowsAffected(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// restoreWrites journals bulk-restore's S3 writes (objects.WriteJournal) in the opened
// database's drive_unresolved_writes, through #305's RecordPendingWrite and ClearPendingWrite,
// and lists each key it began in the restore journal first, so settle finds this run's
// records and no others.
type restoreWrites struct {
	d       *drive.Store
	db      *sql.DB // the opened database d is over
	live    *sql.DB // the live cell's database, which records every copy too
	dir     string
	journal *restoreJournal
}

func (w *restoreWrites) Begin(ctx context.Context, key string, deadline time.Time) error {
	if !slices.Contains(w.journal.Own, key) {
		w.journal.Own = append(w.journal.Own, key)
		if err := writeRestoreJournal(w.dir, w.journal); err != nil {
			return err
		}
	}
	if err := w.d.RecordPendingWrite(ctx, key, deadline); err != nil {
		return err
	}
	// The live cell records it too: if the fence lapses, its ReconcileWrites hides the copy
	// (unreferenced there) before any storage date in its org.
	parts := strings.SplitN(key, "/", 5)
	if len(parts) < 5 || parts[0] != "cells" || parts[2] != "orgs" {
		return nil
	}
	if _, err := w.live.ExecContext(ctx, `INSERT INTO drive_unresolved_writes(key,org,at,hidden) VALUES(?,?,?,0) ON CONFLICT(key) DO UPDATE SET at=excluded.at,hidden=0`, key, parts[3], deadline.UnixMilli()); err != nil {
		return errors.New("bulk restore: cannot record the copy on the live cell")
	}
	return nil
}

// End clears nothing: a restore copy's record goes only in the transaction that repoints the
// database to it (resealPin), so a copy whose repoint never commits stays recorded. It notes
// the write confirmed: such a copy cannot be committed again later, so one hide suffices.
func (w *restoreWrites) End(_ context.Context, key string) error {
	w.journal.Confirmed = append(w.journal.Confirmed, key)
	return writeRestoreJournal(w.dir, w.journal)
}

// commitSettle is how long after its latest hide an unconfirmed copy is checked again for a
// late commit by the service, before a restore reports success.
var commitSettle = 5 * time.Minute

// settle hides every write this restore began whose record is still unresolved (failed,
// uncertain or unwanted), confirming each is no longer current, with bounded retries. Its
// record stays, marked hidden, for the cell's ReconcileWrites to recheck after import. It
// fails while any stays unresolved, so a restore never reports success over a current copy.
func (w *restoreWrites) settle(ctx context.Context, bucket *objects.Bucket, final bool) error {
	var left []string
	for _, key := range w.journal.Own {
		var hidden, at int64
		err := w.db.QueryRowContext(ctx, `SELECT hidden,at FROM drive_unresolved_writes WHERE key=?`, key).Scan(&hidden, &at)
		if errors.Is(err, sql.ErrNoRows) {
			continue // its repoint committed: referenced
		}
		// A write never confirmed may still be committed by the service after the client gave
		// up: the final check waits a settling time past its latest hide, then hides again.
		if wait := time.Until(time.UnixMilli(hidden).Add(commitSettle)); final && err == nil && hidden != 0 && wait > 0 && !slices.Contains(w.journal.Confirmed, key) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		// A key already hidden is checked again: the service may have committed it late.
		if err != nil {
			return err
		}
		for attempt := range 3 {
			if _, err = bucket.HideKey(ctx, key); err == nil {
				break
			}
			time.Sleep(time.Duration(attempt+1) * time.Second)
		}
		if err == nil {
			// The latest hide: a final check waits a settling time past it.
			_, err = w.db.ExecContext(ctx, `UPDATE drive_unresolved_writes SET hidden=? WHERE key=?`, time.Now().UnixMilli(), key)
		}
		if err != nil {
			left = append(left, key)
		}
	}
	if len(left) > 0 {
		return fmt.Errorf("bulk restore: %d copies are not confirmed hidden; rerun bulk-restore before importing: %s", len(left), strings.Join(left, " "))
	}
	return nil
}

// restoreJournalPath records, in the opened directory, each blob bulk-restore finished (its
// old name and the new one the database now references) and every key it began writing.
const restoreJournalPath = "data/drive-bulk-restore.json"

type restoreJournal struct {
	Done      map[string]string `json:"done"`
	Own       []string          `json:"own"`
	Confirmed []string          `json:"confirmed,omitempty"`
	Fence     string            `json:"fence,omitempty"`    // this restore's hold on the live cell's fence
	Ledger    string            `json:"ledger,omitempty"`   // the ledger it applied last (ledgerHash)
	Finished  bool              `json:"finished,omitempty"` // done; migrate-postgres may import
	Aborted   bool              `json:"aborted,omitempty"`  // the fence lapsed: copies hidden, never import
}

func readRestoreJournal(openedDir string) (*restoreJournal, error) {
	j := &restoreJournal{Done: map[string]string{}}
	raw, err := os.ReadFile(filepath.Join(openedDir, restoreJournalPath))
	if errors.Is(err, fs.ErrNotExist) {
		return j, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, j); err != nil {
		return nil, err
	}
	if j.Done == nil {
		j.Done = map[string]string{}
	}
	return j, nil
}

func writeRestoreJournal(openedDir string, j *restoreJournal) error {
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	path := filepath.Join(openedDir, restoreJournalPath)
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// sameCell refuses a ledger database that is not this capsule's cell: every org the opened
// database holds must be one the ledger's cell knows.
func sameCell(ctx context.Context, db *sql.DB, l *Ledger) error {
	orgs, err := column(ctx, db, `SELECT id FROM drive_orgs ORDER BY id`)
	if err != nil {
		return err
	}
	for _, org := range orgs {
		if _, ok := slices.BinarySearch(l.Orgs, org); !ok {
			return errors.New("bulk restore: the erasure ledger database is not this capsule's cell (it does not know one of its orgs)")
		}
	}
	return nil
}

// orphanDone puts back into the journal every copy a previous repoint made that the opened
// database no longer references (its member was erased since) or whose org the ledger now
// reports deleted, and forgets it as done, so settle hides it.
func orphanDone(ctx context.Context, db *sql.DB, rj *restoreWrites, journal *restoreJournal, want map[string]BulkFile, deleted map[string]bool, openedDir string) error {
	changed := false
	for old, nu := range journal.Done {
		refs, err := refsOf(ctx, db, nu)
		if err != nil {
			return err
		}
		if len(refs) > 0 && !deleted[want[old].Org] {
			continue // still referenced, in an org not deleted
		}
		var home string
		if err := db.QueryRowContext(ctx, `SELECT home_region FROM drive_orgs WHERE id=?`, want[old].Org).Scan(&home); err != nil {
			return err
		}
		key := fmt.Sprintf("cells/%s/orgs/%s/blobs/%s", home, want[old].Org, nu)
		if !slices.Contains(journal.Own, key) {
			journal.Own = append(journal.Own, key)
		}
		if err := rj.d.RecordPendingWrite(ctx, key, time.Now()); err != nil {
			return err
		}
		if len(refs) == 0 {
			delete(journal.Done, old) // erased: nothing references it
		} // a deleted org's rows still name it: hidden, but still the restored name
		changed = true
	}
	if !changed {
		return nil
	}
	return writeRestoreJournal(openedDir, journal)
}

// orphanAll puts every copy a repoint made back into the journal, for settle to hide: an
// aborted restore leaves none current.
func orphanAll(ctx context.Context, db *sql.DB, rj *restoreWrites, journal *restoreJournal, want map[string]BulkFile, openedDir string) error {
	for old, nu := range journal.Done {
		var home string
		if err := db.QueryRowContext(ctx, `SELECT home_region FROM drive_orgs WHERE id=?`, want[old].Org).Scan(&home); err != nil {
			return err
		}
		key := fmt.Sprintf("cells/%s/orgs/%s/blobs/%s", home, want[old].Org, nu)
		if !slices.Contains(journal.Own, key) {
			journal.Own = append(journal.Own, key)
		}
		if err := rj.d.RecordPendingWrite(ctx, key, time.Now()); err != nil {
			return err
		}
		delete(journal.Done, old)
	}
	return writeRestoreJournal(openedDir, journal)
}
