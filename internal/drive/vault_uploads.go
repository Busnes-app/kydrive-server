package drive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// VaultUpload is a resumable upload of one signed ciphertext revision (decision 11A). It is
// bound to the org, vault, file, revision, account and linked device that opened it, and its
// size is reserved against the vault's quota until it commits, is cancelled or expires.
type VaultUpload struct {
	ID       string `json:"id,omitempty"`
	Vault    string `json:"vault"`
	File     string `json:"file"`
	Revision int64  `json:"revision"`
	Size     int64  `json:"size"`
	Received int64  `json:"received"`
	Expires  int64  `json:"expires,omitempty"`
	// Committed answers a retry of a stored revision; no session is opened.
	Committed bool `json:"committed,omitempty"`
}

// StartVaultUpload checks the signed revision as a single-request write would, against the
// file size limit max, and opens a session for it.
func (s *Store) StartVaultUpload(ctx context.Context, user, device string, r vault.Revision, cp vault.Checkpoint, witness *hybridsig.PublicKey, clock func() time.Time, max int64) (VaultUpload, error) {
	u := VaultUpload{ID: uuid.NewString(), Vault: r.Vault, File: r.File, Revision: r.Number, Size: r.Size, Expires: time.Now().Add(uploadTTL).Unix()}
	if device == "" {
		return u, vault.ErrDenied
	}
	manifest, _ := json.Marshal(r)
	stored, _, err := s.preflightVaultRevision(ctx, user, r, cp, witness, clock, max, true, func(tx *sql.Tx) error {
		if s.pg {
			if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('kydrive vault uploads '||?,0))`, user); err != nil {
				return err
			}
		}
		var open int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_vault_uploads WHERE owner=? AND expires>?`, user, time.Now().Unix()).Scan(&open); err != nil {
			return err
		}
		if open >= uploadsPerUser {
			return fmt.Errorf("%w: too many uploads in progress", ErrQuota)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_uploads(id,org_id,vault_id,file_id,revision,owner,device,manifest,size,expires) VALUES(?,?,?,?,?,?,?,?,?,?)`,
			u.ID, r.Org, r.Vault, r.File, r.Number, user, device, string(manifest), r.Size, u.Expires); err != nil {
			return err
		}
		return event(WithOrg(ctx, r.Org), tx, user, "vault.upload_started", r.File)
	})
	if err != nil {
		return VaultUpload{}, err
	}
	if stored {
		return VaultUpload{Vault: r.Vault, File: r.File, Revision: r.Number, Size: r.Size, Received: r.Size, Committed: true}, nil
	}
	return u, nil
}

// vaultUpload returns the caller's unexpired session opened by this device in their own org.
// edit also requires the caller to still be an editor of the vault.
func vaultUpload(ctx context.Context, q queryer, user, device, id string, edit bool) (VaultUpload, vault.Revision, error) {
	u := VaultUpload{ID: id}
	var r vault.Revision
	var org, opener, manifest string
	err := q.QueryRowContext(ctx, `SELECT org_id,vault_id,file_id,revision,device,manifest,size,received,expires FROM drive_vault_uploads WHERE id=? AND owner=? AND expires>?`,
		id, user, time.Now().Unix()).Scan(&org, &u.Vault, &u.File, &u.Revision, &opener, &manifest, &u.Size, &u.Received, &u.Expires)
	if errors.Is(err, sql.ErrNoRows) {
		return u, r, vault.ErrMissing
	}
	if err != nil {
		return u, r, err
	}
	principal, err := vaultPrincipal(ctx, q, user)
	if err != nil {
		return u, r, err
	}
	if device == "" || opener != device || principal != org {
		return u, r, vault.ErrDenied
	}
	if edit {
		if _, _, err := vaultDocumentScope(ctx, q, user, u.Vault, true); err != nil {
			return u, r, err
		}
	}
	err = vault.Decode(strings.NewReader(manifest), &r)
	return u, r, err
}

func (s *Store) VaultUploadStatus(ctx context.Context, user, device, id string) (VaultUpload, error) {
	u, _, err := vaultUpload(ctx, s.db, user, device, id, true)
	return u, err
}

// AppendVaultUpload seals exactly length bytes at offset start, which must be the received count.
func (s *Store) AppendVaultUpload(ctx context.Context, staging objects.Tree, user, device, id string, start, length int64, body io.Reader) (VaultUpload, error) {
	u, _, err := vaultUpload(ctx, s.db, user, device, id, true)
	if err != nil {
		return u, err
	}
	if start != u.Received {
		return u, vault.ErrConflict
	}
	if length < 1 || length > u.Size-start {
		return u, vault.ErrInvalid
	}
	keys, err := s.UserKeys(ctx, user)
	if err != nil {
		return u, err
	}
	if err := s.appendSegment(ctx, vaultUploads, staging, keys, user, id, start, length, body); err != nil {
		return u, err
	}
	u.Received += length
	return u, nil
}

// CompleteVaultUpload streams the staged ciphertext through sealVaultVersion and publishVaultVersion, which commits
// it only if its SHA-256 and size match the signed revision and the caller, their edit role and
// the head named by a fresh checkpoint cp all still hold. The session is consumed in that
// commit. Bytes that cannot match, a quota refusal and a cancelled intent
// drop the session and its reservation; any other refusal keeps it for a retry with a fresh
// checkpoint. With a write intent the version commits only on the intent's base feed head
// (vault_intents.go). Like CompleteUpload it waits for a completion lease, then ignores
// cancellation until its budget ends.
func (s *Store) CompleteVaultUpload(ctx context.Context, staging objects.Tree, blobs objects.Store, user, device, id string, in VaultIntent, cp vault.Checkpoint, witness *hybridsig.PublicKey, clock func() time.Time) error {
	lookup, stopLookup := s.admissionLookup(ctx)
	defer stopLookup()
	u, r, err := vaultUpload(lookup, s.db, user, device, id, true)
	if err != nil {
		return admissionLookupErr(lookup, err)
	}
	if u.Received != u.Size {
		return fmt.Errorf("%w: upload incomplete", vault.ErrConflict)
	}
	ctx, admitted, free, err := s.admit(ctx, r.Org, id, u.Size)
	if err != nil {
		return err
	}
	defer admitted()
	release, err := s.claimIn(ctx, vaultUploads, user, id, completionClaim/3)
	if err != nil {
		return err
	}
	done := false
	defer func() { release(done) }()
	drop := func() error {
		done = true
		return s.dropIn(ctx, vaultUploads, staging, id, nil)
	}
	// Refuse a stale checkpoint before re-sealing the whole file; a stored revision ends the session.
	var stored bool
	var verified verifiedVaultRevision
	if err := s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
		stored = false
		verified = verifiedVaultRevision{}
		var err error
		if verified, err = verifyVaultRevision(ctx, tx, user, r, cp, witness, clock, nil); err != nil {
			return err
		}
		if err := vaultIntentOpen(ctx, tx, r.Org, r.Vault, in, clock()); err != nil {
			return err
		}
		if stored, err = vaultCommitted(ctx, tx, r); err != nil || stored {
			return err
		}
		// A file trashed since the upload started would refuse the commit after a full blob write.
		return vaultRevisionReady(ctx, tx, r)
	}); err != nil {
		if errors.Is(err, ErrIntentCancelled) {
			return errors.Join(err, drop())
		}
		return err
	}
	if stored {
		return drop()
	}
	keys, err := s.UserKeys(ctx, user)
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(s.readSegments(ctx, vaultUploads, pw, staging, keys, id)) }()
	blob, sealed, err := s.sealVaultVersion(ctx, blobs, user, r, pr)
	pr.Close()
	if err == nil {
		free() // what follows can wait for a storage report, and needs no slot
		err = s.publishVaultVersion(ctx, sealed, user, r, in, cp, witness, &verified, blob, poolRetryCap, clock, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM drive_vault_upload_segments WHERE session=?`, id); err != nil {
				return err
			}
			n, err := rowsAffected(tx.ExecContext(ctx, `DELETE FROM drive_vault_uploads WHERE id=? AND owner=? AND device=?`, id, user, device))
			if err == nil && n != 1 {
				err = vault.ErrConflict
			}
			return err
		})
	}
	switch {
	case err == nil:
		done = true
		if err := objects.ScopeTree(staging, r.Org).RemoveAll(ctx, id); err != nil {
			log.Printf("vault upload %s: committed, cleanup failed: %s", id, qmark.LogText(err))
		}
		return nil
	case ctx.Err() != nil:
		// A timeout must leave the staged ciphertext retryable, not consume it.
		return ctx.Err()
	case errors.Is(err, ErrQuota), errors.Is(err, vault.ErrInvalid), errors.Is(err, ErrIntentCancelled):
		return errors.Join(err, drop())
	default:
		return err
	}
}

// CancelVaultUpload discards the session and releases its reservation. A demoted member may
// still cancel their own session.
func (s *Store) CancelVaultUpload(ctx context.Context, staging objects.Tree, user, device, id string) error {
	u, r, err := vaultUpload(ctx, s.db, user, device, id, false)
	if err != nil {
		return err
	}
	return s.dropIn(ctx, vaultUploads, staging, id, func(tx *sql.Tx) error {
		if err := unclaimed(ctx, tx, vaultUploads, id); err != nil {
			return err
		}
		return event(WithOrg(ctx, r.Org), tx, user, "vault.upload_cancelled", u.File)
	})
}
