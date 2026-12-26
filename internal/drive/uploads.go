package drive

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/google/uuid"
)

// An upload session stages one large upload as sealed segments under <staging>/<session>/,
// one per request, so a dropped connection loses only the request in flight. CompleteUpload
// streams the segments through WriteBlob, which hashes and seals the final blob.
const (
	uploadTTL      = 24 * time.Hour
	uploadsPerUser = 8
	// completionClaim is how long a completion's claim holds; a running completion renews it
	// every third of that (completion has no time limit), so only a crashed one's lapses.
	completionClaim = 30 * time.Minute
)

// uploadTables names a session table and its segments. Vault uploads (vault_uploads.go) use the
// same staging, claim and expiry machinery with their own tables; both have id, owner, size,
// received, expires and completing columns.
type uploadTables struct{ sessions, segments string }

var (
	fileUploads  = uploadTables{"drive_upload_sessions", "drive_upload_segments"}
	vaultUploads = uploadTables{"drive_vault_uploads", "drive_vault_upload_segments"}
	allUploads   = []uploadTables{fileUploads, vaultUploads}
)

// Older sessions did not reserve bytes and still have to acquire space at completion.
const fileReservationSchema = `ALTER TABLE drive_upload_sessions ADD COLUMN reserved BOOLEAN NOT NULL DEFAULT false;
CREATE INDEX drive_upload_reserved_workspace ON drive_upload_sessions(workspace) WHERE reserved=true;`

// uploadReceiptSchema is drive schema 58: what a completed upload saved, so a completion whose
// answer was lost can be sent again. A receipt is no session: replicas of an older release count,
// cancel and expire sessions, and never see these. ticket, token_hash and pairing are the spent
// KyPost ticket's, ” for any other upload.
const uploadReceiptSchema = `
CREATE TABLE drive_upload_receipts(session TEXT PRIMARY KEY,owner TEXT NOT NULL,workspace TEXT NOT NULL REFERENCES drive_workspaces(id) ON DELETE CASCADE,parent TEXT NOT NULL,name TEXT NOT NULL,file TEXT NOT NULL,revision BIGINT NOT NULL,saved BIGINT NOT NULL,ticket TEXT NOT NULL DEFAULT '',token_hash TEXT NOT NULL DEFAULT '',pairing TEXT NOT NULL DEFAULT '');
CREATE INDEX drive_upload_receipts_workspace ON drive_upload_receipts(workspace);
CREATE INDEX drive_upload_receipts_saved ON drive_upload_receipts(saved);
CREATE INDEX drive_upload_receipts_token ON drive_upload_receipts(token_hash) WHERE token_hash<>'';
`

var ErrUploadSessions = fmt.Errorf("%w: too many uploads in progress", ErrQuota)

type UploadSession struct {
	ID        string `json:"id"`
	Workspace string `json:"workspace"`
	Parent    string `json:"parent"`
	Name      string `json:"name"`
	File      string `json:"file"`
	Expected  int64  `json:"revision"`
	Size      int64  `json:"size"`
	Received  int64  `json:"received"`
	Expires   int64  `json:"expires"`
	Mtime     string `json:"mtime"` // applied to the published version
}

// StartUpload opens a session for a new file (File empty, Expected 0) or a new version of
// File at revision Expected. Hosted sessions reserve their size against the org grant;
// single-tenant sessions only check workspace quota. Both recheck at completion.
func (s *Store) StartUpload(ctx context.Context, user string, u UploadSession, max int64) (UploadSession, error) {
	return s.startUpload(ctx, user, u, max, time.Now().Add(uploadTTL))
}

func (s *Store) startUpload(ctx context.Context, user string, u UploadSession, max int64, expires time.Time) (UploadSession, error) {
	u.ID, u.Received, u.Expires = uuid.NewString(), 0, expires.Unix()
	if u.File == "" {
		ctx = peerOp(ctx, peerAdd)
	}
	if u.Size < 0 || u.Expected < 0 || (u.File == "") != (u.Expected == 0) || (u.File == "" && !ValidName(u.Name)) {
		return u, ErrInvalid
	}
	if u.Size > max {
		return u, ErrTooLarge
	}
	var err error
	if u.Mtime, err = Mtime(u.Mtime); err != nil {
		return u, err
	}
	u0 := u
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		u = u0
		var stored string
		var revision int64
		if u.File != "" {
			// A new version keeps the file's place and name.
			err := tx.QueryRowContext(ctx, `SELECT parent,name,revision FROM drive_files WHERE id=? AND workspace=? AND trashed=false`, u.File, u.Workspace).Scan(&u.Parent, &stored, &revision)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrDenied
			}
			if err != nil {
				return err
			}
		}
		if err := authorizeItem(ctx, tx, user, u.Workspace, u.Parent, u.File, 2); err != nil {
			return err
		}
		if u.File != "" {
			var err error
			if revision != u.Expected {
				return ErrConflict
			}
			if u.Name, err = s.wsNames(ctx, tx).open("drive_files", u.File, u.Workspace, stored); err != nil {
				return err
			}
		}
		if err := parentOK(ctx, tx, u.Workspace, u.Parent); err != nil {
			return err
		}
		if err := s.fits(ctx, tx, u.Workspace, u.Size); err != nil {
			return err
		}
		var open int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_upload_sessions WHERE owner=? AND expires>?`, user, time.Now().Unix()).Scan(&open); err != nil {
			return err
		}
		if open >= uploadsPerUser {
			return ErrUploadSessions
		}
		stored, mac, err := s.sealName(ctx, tx, "drive_upload_sessions", u.ID, u.Workspace, u.Name)
		if err != nil {
			return err
		}
		if u.File == "" {
			// Refuse a name a live file or folder holds before the bytes are sent; Publish still decides.
			var taken int
			if err = tx.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM drive_files WHERE workspace=?1 AND parent=?2 AND name_hmac=?3 AND trashed=false)+(SELECT COUNT(*) FROM drive_folders WHERE workspace=?1 AND parent=?2 AND name_hmac=?3 AND trashed=false)`, u.Workspace, u.Parent, mac).Scan(&taken); err != nil {
				return err
			}
			if taken > 0 {
				return errNameTaken
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO drive_upload_sessions(id,owner,workspace,parent,name,name_hmac,file,expected,size,expires,mtime,reserved) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
			u.ID, user, u.Workspace, u.Parent, stored, mac, u.File, u.Expected, u.Size, u.Expires, u.Mtime, s.Multi()); err != nil {
			return err
		}
		return event(ctx, tx, user, "upload.started", u.ID)
	})
	return u, err
}

// Upload returns the caller's own unexpired session, rechecking edit access to its workspace.
func (s *Store) Upload(ctx context.Context, user, id string) (UploadSession, error) {
	u := UploadSession{ID: id}
	var stored string
	err := s.db.QueryRowContext(ctx, `SELECT workspace,parent,name,file,expected,size,received,expires,mtime FROM drive_upload_sessions WHERE id=? AND owner=? AND expires>?`, id, user, time.Now().Unix()).
		Scan(&u.Workspace, &u.Parent, &stored, &u.File, &u.Expected, &u.Size, &u.Received, &u.Expires, &u.Mtime)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrDenied
	}
	if err != nil {
		return u, err
	}
	if u.Name, err = s.wsNames(ctx, s.db).open("drive_upload_sessions", id, u.Workspace, stored); err != nil {
		return u, err
	}
	if u.File == "" {
		ctx = peerOp(ctx, peerAdd)
	}
	return u, authorizeItem(ctx, s.db, user, u.Workspace, u.Parent, u.File, 2)
}

// AppendUpload seals exactly length bytes of r as the segment starting at start, which must be
// the session's received count. Concurrent appends at one offset: one wins, the rest ErrConflict.
func (s *Store) AppendUpload(ctx context.Context, staging objects.Tree, user, id string, start, length int64, r io.Reader) (UploadSession, error) {
	u, err := s.Upload(ctx, user, id)
	if err != nil {
		return u, err
	}
	if err = plaintextOK(ctx, s.db, u.Workspace); err != nil {
		return u, err
	}
	if start != u.Received {
		return u, ErrConflict
	}
	if length < 1 || length > u.Size-start {
		return u, ErrInvalid
	}
	k, err := s.KeysFor(ctx, u.Workspace)
	if err != nil {
		return u, err
	}
	if err = s.appendSegment(ctx, fileUploads, staging, k, user, id, start, length, r); err != nil {
		return u, s.encryptedNow(ctx, u.Workspace, err)
	}
	u.Received += length
	return u, nil
}

// appendSegment seals one chunk into staging and records it at offset start of session id.
func (s *Store) appendSegment(ctx context.Context, t uploadTables, staging objects.Tree, k Keys, user, id string, start, length int64, r io.Reader) error {
	segments, name := objects.ScopeTree(staging, k.org).Sub(id), uuid.NewString()
	if err := writeSegment(ctx, segments, name, k, r, length); err != nil {
		return err
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE `+t.sessions+` SET received=received+? WHERE id=? AND owner=? AND received=?`, length, id, user, start)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return cmp.Or(err, ErrConflict)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO `+t.segments+`(session,start,path,size) VALUES(?,?,?,?)`, id, start, name, length)
		return err
	})
	DiscardUnsaved(ctx, segments, name, err)
	return err
}

// writeSegment seals exactly length bytes of r as segments' object name. A client that goes
// away does not stop it, but the request's write fence does (fenceWrite).
func writeSegment(ctx context.Context, segments objects.Store, name string, k Keys, r io.Reader, length int64) error {
	segments = objects.Scope(segments, k.org)
	ctx, cancel, inTime := fenceWrite(context.WithoutCancel(ctx))
	defer cancel()
	w, err := segments.Create(ctx, name)
	if err != nil {
		return err
	}
	defer w.Discard()
	n, err := seal(w, k, blobBinding(name), io.LimitReader(r, length+1))
	if err != nil {
		return err
	}
	if n != length {
		return fmt.Errorf("%w: chunk is %d bytes, not %d", ErrInvalid, n, length)
	}
	if err := inTime(); err != nil {
		return err
	}
	return w.Publish()
}

// CompleteUpload publishes a fully received session as a file version and removes it. It waits
// for a completion lease (admission.go), then ignores cancellation: a proxy that times out on a
// long re-seal drops the connection, and stopping then would only make every Retry re-seal the
// whole file again. The completion's budget bounds the work; past it the session stays.
func (s *Store) CompleteUpload(ctx context.Context, staging objects.Tree, blobs objects.Store, user, id string) (File, error) {
	lookup, stopLookup := s.admissionLookup(ctx)
	defer stopLookup()
	u, err := s.Upload(lookup, user, id)
	if errors.Is(err, ErrDenied) {
		if f, ferr := s.completedUpload(lookup, user, id); !errors.Is(ferr, ErrDenied) {
			return f, admissionLookupErr(lookup, ferr)
		}
	}
	if err != nil {
		return File{}, admissionLookupErr(lookup, err)
	}
	if err := plaintextOK(lookup, s.db, u.Workspace); err != nil {
		return File{}, admissionLookupErr(lookup, err)
	}
	key, err := s.KeysFor(lookup, u.Workspace)
	if err != nil {
		return File{}, admissionLookupErr(lookup, err)
	}
	ctx, admitted, _, err := s.admit(ctx, key.org, id, u.Size)
	if err != nil {
		return File{}, err
	}
	defer admitted()
	release, err := s.claimCompletion(ctx, user, id, completionClaim/3)
	if err != nil {
		return File{}, err
	}
	published := false
	defer func() { release(published) }()
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(s.readSegments(ctx, fileUploads, pw, staging, key, id)) }()
	v, err := writeBlob(ctx, blobs, key, pr, max(u.Size, 1))
	pr.Close()
	if err == nil && v.Size != u.Size {
		err = fmt.Errorf("%w: staged %d bytes, expected %d", ErrInvalid, v.Size, u.Size)
		DiscardUnsaved(ctx, objects.Scope(blobs, key.org), v.Blob, err)
	}
	if err != nil {
		return File{}, s.encryptedNow(ctx, u.Workspace, err)
	}
	v.Mtime = u.Mtime
	var f File
	err = RetryPool(ctx, func() error {
		var publishErr error
		f, publishErr = s.publish(ctx, user, File{ID: u.File, Workspace: u.Workspace, Parent: u.Parent, Name: u.Name}, v, u.Expected, id)
		return publishErr
	})
	if err != nil {
		DiscardUnsaved(ctx, objects.Scope(blobs, key.org), v.Blob, err)
		return f, s.encryptedNow(ctx, u.Workspace, err)
	}
	published = true
	// The file is published: a failed cleanup must not tell the client otherwise, or its
	// retry publishes again. ExpireUploads removes what is left.
	cleanup, cancel := completionCleanup(ctx)
	defer cancel()
	err = objects.ScopeTree(staging, key.org).RemoveAll(cleanup, id)
	if err != nil {
		log.Printf("upload %s: published, cleanup failed: %s", id, qmark.LogText(err))
	}
	return f, nil
}

// completedUpload is the file user's session id saved, as its completion answered: for uploadTTL
// after it was saved, a completion whose answer was lost can be sent again and never saves twice.
// The file may have moved since: user needs edit access where it is now, and a peer finds it only
// while it is live in the peer folder.
func (s *Store) completedUpload(ctx context.Context, user, id string) (File, error) {
	var f File
	var stored, workspace, parent string // the last two: where it is now
	var trashed bool
	err := s.db.QueryRowContext(ctx, `SELECT r.file,r.workspace,r.parent,r.name,r.revision,v.size,v.digest,v.blob,v.sealed,v.created,COALESCE(NULLIF(v.mtime,''),v.created),f.workspace,f.parent,f.trashed
FROM drive_upload_receipts r JOIN drive_versions v ON v.file_id=r.file AND v.revision=r.revision JOIN drive_files f ON f.id=r.file
WHERE r.session=? AND r.owner=? AND r.saved>?`, id, user, time.Now().Add(-uploadTTL).Unix()).
		Scan(&f.ID, &f.Workspace, &f.Parent, &stored, &f.Revision, &f.Size, &f.Digest, &f.Blob, &f.Sealed, &f.Modified, &f.Mtime, &workspace, &parent, &trashed)
	if errors.Is(err, sql.ErrNoRows) {
		return File{}, ErrDenied
	}
	if err != nil {
		return File{}, err
	}
	if f.Name, err = s.wsNames(ctx, s.db).open("drive_upload_receipts", id, f.Workspace, stored); err != nil {
		return File{}, err
	}
	file := f.ID
	if isPeer(ctx) { // it adds files, so it is asked as if to add this one here
		if trashed {
			return File{}, ErrDenied
		}
		ctx, file = peerOp(ctx, peerAdd), ""
	}
	if err := authorizeItem(ctx, s.db, user, workspace, parent, file, 2); err != nil {
		return File{}, err
	}
	return f, nil
}

// claimCompletion claims a fully received session before its file-sized re-seal, so concurrent
// completions cannot each write a full copy, and renews the claim every interval until release,
// so a long completion is not mistaken for an abandoned one by another request or cleanup.
// release(published) stops the renewal and, unless the file was published, gives the claim up.
func (s *Store) claimCompletion(ctx context.Context, user, id string, every time.Duration) (release func(published bool), err error) {
	return s.claimIn(ctx, fileUploads, user, id, every)
}

func (s *Store) claimIn(ctx context.Context, t uploadTables, user, id string, every time.Duration) (release func(published bool), err error) {
	claim := time.Now().Unix()
	n, err := rowsAffected(s.db.ExecContext(ctx, `UPDATE `+t.sessions+` SET completing=? WHERE id=? AND owner=? AND received=size AND completing<?`, claim, id, user, claim-int64(completionClaim/time.Second)))
	if err != nil || n != 1 {
		return nil, cmp.Or(err, fmt.Errorf("%w: upload incomplete or already completing", ErrConflict))
	}
	done, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				now := time.Now().Unix()
				renew, cancel := context.WithTimeout(ctx, 5*time.Second)
				n, _ := rowsAffected(s.db.ExecContext(renew, `UPDATE `+t.sessions+` SET completing=? WHERE id=? AND completing=?`, now, id, claim))
				cancel()
				if n == 1 {
					claim = now
				}
			}
		}
	}()
	return func(published bool) {
		close(done)
		<-stopped
		if !published {
			cleanup, cancel := completionCleanup(ctx)
			defer cancel()
			_, _ = s.db.ExecContext(cleanup, `UPDATE `+t.sessions+` SET completing=0 WHERE id=? AND completing=?`, id, claim)
		}
	}, nil
}

func rowsAffected(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s *Store) readSegments(ctx context.Context, t uploadTables, w io.Writer, staging objects.Tree, key Keys, id string) error {
	rows, err := s.db.QueryContext(ctx, `SELECT path,size FROM `+t.segments+` WHERE session=? ORDER BY start`, id)
	if err != nil {
		return err
	}
	type segment struct {
		path string
		size int64
	}
	var segments []segment
	for rows.Next() {
		var g segment
		if err = rows.Scan(&g.path, &g.size); err != nil {
			rows.Close()
			return err
		}
		segments = append(segments, g)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, g := range segments {
		r, err := openObject(ctx, staging.Sub(id), g.path, key, true, g.size, blobBinding(g.path))
		if err != nil {
			return err
		}
		_, err = io.Copy(w, ctxReader{ctx, r})
		r.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

// CancelUpload discards the caller's session and its staged bytes.
func (s *Store) CancelUpload(ctx context.Context, staging objects.Tree, user, id string) error {
	if isPeer(ctx) {
		return ErrDenied
	}
	if _, err := s.Upload(ctx, user, id); err != nil {
		return err
	}
	return s.dropIn(ctx, fileUploads, staging, id, func(tx *sql.Tx) error {
		if err := unclaimed(ctx, tx, fileUploads, id); err != nil {
			return err
		}
		return event(ctx, tx, user, "upload.cancelled", id)
	})
}

// unclaimed refuses while a completion holds id's claim (or crashed less than a claim ago): it
// owns the staged bytes, which may yet be published or completed by a retry.
func unclaimed(ctx context.Context, tx *sql.Tx, t uploadTables, id string) error {
	var claimed int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+t.sessions+` WHERE id=? AND completing>=?`, id, time.Now().Unix()-int64(completionClaim/time.Second)).Scan(&claimed); err != nil {
		return err
	}
	if claimed > 0 {
		return fmt.Errorf("%w: upload is completing", ErrConflict)
	}
	return nil
}

// dropUpload removes a session and its staging; check, when set, runs first in the same
// transaction and can refuse.
func (s *Store) dropUpload(ctx context.Context, staging objects.Tree, id string, check func(*sql.Tx) error) error {
	return s.dropIn(ctx, fileUploads, staging, id, check)
}

func (s *Store) dropIn(ctx context.Context, t uploadTables, staging objects.Tree, id string, check func(*sql.Tx) error) error {
	var org string
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := sessionOrg(ctx, tx, t, id, &org); err != nil {
			return err
		}
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+t.segments+` WHERE session=?`, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM `+t.sessions+` WHERE id=?`, id)
		return err
	})
	if err != nil {
		return err
	}
	if org == "" {
		return staging.RemoveAll(ctx, id) // dropped already: wherever residue may be
	}
	return objects.ScopeTree(staging, org).RemoveAll(ctx, id)
}

// sessionOrg reads upload session id's org, so its staging is removed in that org alone (F12).
// A session already gone keeps org empty.
func sessionOrg(ctx context.Context, tx *sql.Tx, t uploadTables, id string, org *string) error {
	q := `SELECT org_id FROM ` + t.sessions + ` WHERE id=?`
	if t == fileUploads { // a file session's org is its workspace's
		q = `SELECT w.org_id FROM drive_upload_sessions u JOIN drive_workspaces w ON w.id=u.workspace WHERE u.id=?`
	}
	err := tx.QueryRowContext(ctx, q, id).Scan(org)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}

// expireUpload drops one session only if the deleting transaction still finds it expired and
// unclaimed, so a completion that claimed it after the selection keeps its bytes.
func (s *Store) expireUpload(ctx context.Context, staging objects.Tree, id string, now int64) error {
	return s.expireIn(ctx, fileUploads, staging, id, now)
}

func (s *Store) expireIn(ctx context.Context, t uploadTables, staging objects.Tree, id string, now int64) error {
	gone, org := false, ""
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		gone = false
		if err := sessionOrg(ctx, tx, t, id, &org); err != nil {
			return err
		}
		// Segments reference the session, so they go first; the session delete decides.
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+t.segments+` WHERE session=? AND session IN (SELECT id FROM `+t.sessions+` WHERE expires<=? AND completing<?)`, id, now, now-int64(completionClaim/time.Second)); err != nil {
			return err
		}
		n, err := rowsAffected(tx.ExecContext(ctx, `DELETE FROM `+t.sessions+` WHERE id=? AND expires<=? AND completing<?`, id, now, now-int64(completionClaim/time.Second)))
		gone = n == 1
		return err
	})
	if err != nil || !gone {
		return err
	}
	return objects.ScopeTree(staging, org).RemoveAll(ctx, id)
}

// ExpireUploads removes expired file and vault sessions and receipts, then staging directories with no
// session that are an hour old (crash residue; the hour keeps a session that is starting up
// safe). Staging is not user data.
func (s *Store) ExpireUploads(ctx context.Context, staging objects.Tree) (int, error) {
	// A completion in progress holds its claim; expiring it would delete the bytes it is sealing.
	now := time.Now().Unix()
	var errs []error
	count := 0
	for _, t := range allUploads {
		expired, err := column(ctx, s.db, `SELECT id FROM `+t.sessions+` WHERE expires<=? AND completing<?`, now, now-int64(completionClaim/time.Second))
		if err != nil {
			return count, err
		}
		for _, id := range expired {
			errs = append(errs, s.expireIn(ctx, t, staging, id, now))
		}
		count += len(expired)
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM drive_upload_receipts WHERE saved<=?`, time.Now().Add(-uploadTTL).Unix())
	errs = append(errs, err)
	cutoff := time.Now().Add(-time.Hour)
	// Residue is removed in the org it was listed in.
	err = objects.EachTree(ctx, staging, func(staging objects.Tree) error {
		return staging.List(ctx, func(name string, modified time.Time) error {
			if modified.After(cutoff) {
				return nil
			}
			var n int
			if err := s.db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM drive_upload_sessions WHERE id=?1)+(SELECT COUNT(*) FROM drive_vault_uploads WHERE id=?1)+(SELECT COUNT(*) FROM drive_public_links WHERE id=?1)`, name).Scan(&n); err != nil || n > 0 {
				errs = append(errs, err)
				return nil
			}
			errs = append(errs, staging.RemoveAll(ctx, name))
			return nil
		})
	})
	errs = append(errs, err) // after the callbacks' own appends
	return count, errors.Join(errs...)
}
