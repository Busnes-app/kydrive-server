package drive

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

func vaultDocumentScope(ctx context.Context, q queryer, user, id string, editable bool) (vault.Record, vault.Head, error) {
	need := roleRank[vault.Reader]
	if editable {
		need = roleRank[vault.Editor]
	}
	return vaultAccess(ctx, q, user, id, need)
}

// vaultContentScope is vaultDocumentScope for whoever reads what the vault holds, which a restored
// vault does not give out yet (vaultReadable).
func (s *Store) vaultContentScope(ctx context.Context, q queryer, user, id string) (vault.Record, vault.Head, error) {
	record, head, err := vaultDocumentScope(ctx, q, user, id, false)
	if err == nil {
		err = s.vaultReadable(ctx, q, record.Org, id)
	}
	return record, head, err
}

// vaultAccess is where every ciphertext, tree and editor route resolves vault access: user is
// an active member whose role, capped by their workspace role while the vault is bound
// (vaultCeiling), ranks at least need. A member without workspace access is refused here, for
// the membership records too (VaultRecords). Editing needs a writable vault, and in a people
// folder no key change due (peopleMember).
func vaultAccess(ctx context.Context, q queryer, user, id string, need int) (vault.Record, vault.Head, error) {
	principal := vaultViewer
	if need >= roleRank[vault.Editor] {
		principal = vaultPrincipal
	}
	a, err := vaultStanding(ctx, q, user, id, principal)
	if err != nil {
		return vault.Record{}, vault.Head{}, err
	}
	if a.rank < need {
		return vault.Record{}, vault.Head{}, vault.ErrDenied
	}
	if need >= roleRank[vault.Editor] {
		if err := vaultWritable(ctx, q, a.record.Org, id); err != nil {
			return vault.Record{}, vault.Head{}, err
		}
		if a.keyChange {
			return vault.Record{}, vault.Head{}, vault.ErrKeyChange
		}
	}
	return a.record, a.head, nil
}

// vaultRole is what a member may do in a vault: rank is their role, capped by their workspace role.
type vaultRole struct {
	record    vault.Record
	head      vault.Head
	rank      int
	keyChange bool // a people folder waits for new keys
}

// vaultStanding is the vaultRole of a member that principal admits, a closed vault's too: what they
// may read there is the caller's to decide.
func vaultStanding(ctx context.Context, q queryer, user, id string, principal func(context.Context, queryer, string) (string, error)) (vaultRole, error) {
	org, err := principal(ctx, q, user)
	if err != nil {
		return vaultRole{}, err
	}
	head, state, err := vaultHead(ctx, q, org, id)
	if err != nil {
		return vaultRole{}, err
	}
	member, found := state.State.Member(user)
	if !found {
		return vaultRole{}, vault.ErrMissing
	}
	// Before the role: a folder they left, or a deleted one, is missing for everybody.
	due, err := peopleMember(ctx, q, org, id, user)
	if err != nil {
		return vaultRole{}, err
	}
	ceiling, err := vaultCeiling(ctx, q, org, id, user)
	if err != nil {
		return vaultRole{}, err
	}
	return vaultRole{record: state, head: head, rank: min(roleRank[member.Role], ceiling), keyChange: due}, nil
}

// VaultWitnessLog lets user ask the witness about log as one of vault id: the log of its members,
// which every member reads, or one of its feed's epochs, for those who reach its files. The epoch
// after the last can be asked for, as a device checks that no restart is hidden from it.
func (s *Store) VaultWitnessLog(ctx context.Context, user, id, log string) error {
	return s.readTransaction(ctx, func(tx *sql.Tx) error {
		org, err := vaultViewer(ctx, tx, user)
		if err != nil {
			return err
		}
		head, state, err := vaultHead(ctx, tx, org, id)
		if err != nil {
			return err
		}
		if _, ok := state.State.Member(user); !ok {
			return vault.ErrMissing
		}
		if _, err := peopleMember(ctx, tx, org, id, user); err != nil {
			return err
		}
		if log == head.Log {
			return nil
		}
		for epoch := range int64(vault.MaxFeedEpochs + 1) {
			if log == vault.FeedLog(head.Log, epoch) {
				_, _, err = vaultAccess(ctx, tx, user, id, roleRank[vault.Reader])
				return err
			}
		}
		return vault.ErrMissing
	})
}

// verifiedVaultRevision records cryptographic proofs already verified for an immutable
// (revision, checkpoint, witness) tuple during preflight so publishVaultRow only re-checks
// live DB state, head equality, checkpoint freshness, and signer key fingerprint.
type verifiedVaultRevision struct {
	signerFingerprint  string
	checkpointVerified bool
}

func vaultDocumentSigner(ctx context.Context, q queryer, user string, doc vault.Document, cp vault.Checkpoint, witness *hybridsig.PublicKey, clock func() time.Time) (*hybridsig.PublicKey, error) {
	signer, _, err := vaultDocumentSignerChecked(ctx, q, user, doc, cp, witness, clock, nil)
	return signer, err
}

func vaultDocumentSignerChecked(ctx context.Context, q queryer, user string, doc vault.Document, cp vault.Checkpoint, witness *hybridsig.PublicKey, clock func() time.Time, pre *verifiedVaultRevision) (*hybridsig.PublicKey, string, error) {
	record, head, err := vaultDocumentScope(ctx, q, user, doc.Vault, true)
	if err != nil {
		return nil, "", err
	}
	if err := requirePersonalVault(ctx, q, record.Org, user, doc.Vault); err != nil {
		return nil, "", err
	}
	if doc.Signer != user || doc.Org != record.Org {
		return nil, "", vault.ErrDenied
	}
	if doc.Generation != record.State.Generation || doc.Head != head {
		return nil, "", vault.ErrConflict
	}
	if pre != nil && pre.checkpointVerified {
		if witness == nil || cp.Head != head || cp.CheckAge(clock()) != nil {
			return nil, "", vault.ErrConflict
		}
	} else if vault.VerifyCheckpoint(witness, cp, head, clock()) != nil {
		return nil, "", vault.ErrConflict
	}
	if err := noteWitnessRestore(ctx, q, record.Org, doc.Vault, cp); err != nil {
		return nil, "", err
	}
	key, err := vaultUserKey(ctx, q, record.Org, user)
	if err != nil {
		return nil, "", err
	}
	fp := key.Fingerprint()
	if member, _ := record.State.Member(user); member.Fingerprint != fp {
		return nil, "", vault.ErrConflict // replaced key: wait for a rekey record
	}
	if pre != nil && pre.signerFingerprint != "" && pre.signerFingerprint == fp {
		return nil, fp, nil
	}
	signer, err := hybridsig.ParsePublicKey(key.Signing)
	return signer, fp, err
}

func vaultLatest(ctx context.Context, q queryer, org, id, file string) (int64, error) {
	var revision int64
	err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(revision),0) FROM drive_vault_versions WHERE org_id=? AND vault_id=? AND file_id=?`, org, id, file).Scan(&revision)
	return revision, err
}

// vaultRevisionReady: r is its file's next version and names the open editor's rooms, if any.
func vaultRevisionReady(ctx context.Context, q queryer, r vault.Revision) error {
	if err := vaultNumberReady(ctx, q, r); err != nil {
		return err
	}
	var active string
	err := q.QueryRowContext(ctx, `SELECT binding_id FROM drive_vault_bindings WHERE org_id=? AND vault_id=? AND file_id=? AND head_hash=?`,
		r.Org, r.Vault, r.File, r.Head.Hash).Scan(&active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if active != r.Binding {
		return vault.ErrConflict
	}
	return nil
}

// vaultNumberReady: the file takes a version with this number now.
func vaultNumberReady(ctx context.Context, q queryer, r vault.Revision) error {
	current, err := vaultLatest(ctx, q, r.Org, r.Vault, r.File)
	if err != nil {
		return err
	}
	if current != r.Number-1 {
		return vault.ErrConflict
	}
	if r.Number == 1 {
		if gone, err := cleanedUp(ctx, q, r.Org, r.Vault, r.File); err != nil || gone {
			return cmp.Or(err, vault.ErrConflict)
		}
	}
	// A trashed or purged file, or one inside a trashed folder, takes no new version until it
	// is restored. A folder takes none.
	item, _, err := vaultItemRow(ctx, q, r.Org, r.Vault, r.File)
	if err != nil || item.state != vaultLive || item.kind == vault.FolderItem {
		return cmp.Or(err, vault.ErrConflict)
	}
	if live, _, err := vaultPath(ctx, q, r.Org, r.Vault, item.parent, r.File); err != nil || !live {
		return cmp.Or(err, vault.ErrConflict)
	}
	return nil
}

// verifyVaultRevision checks the signer's edit role, the exact current head and generation,
// a fresh witness checkpoint naming that head, and the revision signature. When pre carries
// already-verified cryptographic proofs for the same immutable revision and checkpoint, it
// re-verifies all live DB state, freshness and key fingerprint without repeating PQC Verify.
func verifyVaultRevision(ctx context.Context, q queryer, user string, r vault.Revision, cp vault.Checkpoint, witness *hybridsig.PublicKey, clock func() time.Time, pre *verifiedVaultRevision) (verifiedVaultRevision, error) {
	signer, fp, err := vaultDocumentSignerChecked(ctx, q, user, r.Document, cp, witness, clock, pre)
	if err != nil {
		return verifiedVaultRevision{}, err
	}
	if signer != nil {
		if err := r.Verify(signer); err != nil {
			return verifiedVaultRevision{}, err
		}
	}
	return verifiedVaultRevision{signerFingerprint: fp, checkpointVerified: true}, nil
}

// vaultCommitted reports whether r is already stored; a different revision at its number conflicts.
func vaultCommitted(ctx context.Context, q queryer, r vault.Revision) (bool, error) {
	var existing string
	err := q.QueryRowContext(ctx, `SELECT manifest FROM drive_vault_versions WHERE org_id=? AND vault_id=? AND file_id=? AND revision=?`,
		r.Org, r.Vault, r.File, r.Number).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var committed vault.Revision
	if err := vault.Decode(strings.NewReader(existing), &committed); err != nil {
		return false, err
	}
	if !bytes.Equal(committed.Unsigned(), r.Unsigned()) {
		return false, vault.ErrConflict
	}
	return true, nil
}

// preflightVaultRevision checks a signed revision and its write intent before its file is stored:
// rights, freshness, its place and its number. then runs in the same transaction, unless stored
// reports a retry of the committed revision.
func (s *Store) preflightVaultRevision(ctx context.Context, user string, r vault.Revision, in VaultIntent, cp vault.Checkpoint, witness *hybridsig.PublicKey, clock func() time.Time, then func(*sql.Tx) error) (stored bool, verified verifiedVaultRevision, err error) {
	err = s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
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
		if err := vaultFeedOpen(ctx, tx, r.Org, r.Vault); err != nil {
			return err
		}
		// A signed time is the signer's present, so an editor cannot date an automatic export
		// into another day and so change what a manager's client thins.
		if d := time.UnixMilli(r.TimeMS).Sub(clock()); r.TimeMS != 0 && (d > vault.MaxCheckpointAge || d < -vault.MaxCheckpointAge) {
			return vault.ErrInvalid
		}
		if err := vaultPlaceOpen(ctx, tx, r.Org, r.Vault, vault.FeedEntry{Revision: &r}); err != nil {
			return err
		}
		// A file trashed since its upload started would refuse the commit after a full blob write.
		if err := vaultRevisionReady(ctx, tx, r); err != nil {
			return err
		}
		return then(tx)
	})
	return stored, verified, err
}

// WriteVaultVersion stores one single-request ciphertext version of at most
// vault.MaxDocumentBytes; larger ones use a resumable upload (vault_uploads.go). With a write
// intent it commits only on the intent's base feed head (vault_intents.go).
func (s *Store) WriteVaultVersion(ctx context.Context, st objects.Store, user string, r vault.Revision, in VaultIntent, cp vault.Checkpoint, witness *hybridsig.PublicKey, body io.Reader, clock func() time.Time) error {
	if r.Size > vault.MaxDocumentBytes {
		return ErrQuota
	}
	var stored bool
	var verified verifiedVaultRevision
	asked := time.Now()
	err := RetryPool(ctx, func() (err error) {
		stored, verified, err = s.preflightVaultRevision(ctx, user, r, in, cp, witness, clock, func(tx *sql.Tx) error {
			return s.vaultFits(ctx, tx, r.Org, r.Vault, r.Size, s.pg, false)
		})
		return err
	})
	if err != nil || stored {
		return err
	}
	wait := poolRetryCap - time.Since(asked) // for a storage report, before the body and after it together
	blob, st, err := s.sealVaultVersion(ctx, st, user, r, body)
	if err != nil {
		return err
	}
	return s.publishVaultVersion(ctx, st, user, r, in, cp, witness, &verified, blob, wait, clock, nil)
}

// sealVaultVersion streams age ciphertext into the normal sealed blob store. It keeps it only when its
// streamed SHA-256 and size match the signed revision, and returns the organization's store it is in.
func (s *Store) sealVaultVersion(ctx context.Context, st objects.Store, user string, r vault.Revision, body io.Reader) (Version, objects.Store, error) {
	const header = "age-encryption.org/v1\n"
	buffer := bufio.NewReader(body)
	if prefix, err := buffer.Peek(len(header)); err != nil || string(prefix) != header {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return Version{}, nil, err
		}
		return Version{}, nil, vault.ErrInvalid
	}
	keys, err := s.UserKeys(ctx, user)
	if err != nil {
		return Version{}, nil, err
	}
	blob, err := writeBlob(ctx, st, keys, buffer, r.Size)
	if errors.Is(err, ErrTooLarge) {
		return Version{}, nil, vault.ErrInvalid
	}
	if err != nil {
		return Version{}, nil, err
	}
	st = objects.Scope(st, keys.org)
	if blob.Digest != r.Digest || blob.Size != r.Size {
		// No commit was attempted, so nothing can name this blob.
		DiscardUnsaved(ctx, st, blob.Blob, vault.ErrInvalid)
		return Version{}, nil, vault.ErrInvalid
	}
	return blob, st, nil
}

// publishVaultVersion commits a version sealed into st if the signed state still holds, and waits for a storage
// report at most wait. consume runs first in the commit, so an upload session's own reservation leaves
// the quota sum it is checked against, and a session commits at most once.
func (s *Store) publishVaultVersion(ctx context.Context, st objects.Store, user string, r vault.Revision, in VaultIntent, cp vault.Checkpoint, witness *hybridsig.PublicKey, pre *verifiedVaultRevision, blob Version, wait time.Duration, clock func() time.Time, consume func(*sql.Tx) error) error {
	manifest, _ := json.Marshal(r)
	// A refused attempt leaves nothing behind, and each one checks everything again: the version, the
	// intent and its place in the feed, and the checkpoint's age.
	err := retryPool(ctx, wait, func() error {
		return s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
			return s.publishVaultRow(ctx, tx, user, r, in, cp, witness, pre, clock, consume, blob, string(manifest))
		})
	})
	DiscardUnsaved(ctx, st, blob.Blob, err)
	return err
}

func (s *Store) publishVaultRow(ctx context.Context, tx *sql.Tx, user string, r vault.Revision, in VaultIntent, cp vault.Checkpoint, witness *hybridsig.PublicKey, pre *verifiedVaultRevision, clock func() time.Time, consume func(*sql.Tx) error, blob Version, manifest string) error {
	if s.pg {
		principal, err := vaultPrincipal(ctx, tx, user)
		if err != nil {
			return err
		}
		if r.Signer != user || r.Org != principal {
			return vault.ErrDenied
		}
		// The quota lock before drive_vaults, as an erasure takes them (chargeAnew, leaveVaults), and
		// before the upload session goes: its trigger's updates to drive_org_usage_buckets always
		// follow the quota lock.
		if r.Size > 0 {
			if err := s.lockVaultQuota(ctx, tx, r.Org, r.Vault); err != nil {
				return err
			}
		}
		// Lock drive_vaults before reading any vault state or consuming upload sessions so
		// concurrent saves, membership changes, tree ops, editor bindings, intent cancels
		// and purges on this vault strictly serialize even under READ COMMITTED.
		var one int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM drive_vaults WHERE org_id=? AND id=? FOR UPDATE`, r.Org, r.Vault).Scan(&one); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
	}
	if consume != nil {
		if err := consume(tx); err != nil {
			return err
		}
	}
	// The device may have been removed while the version was sealed, or waited for a storage report. After
	// consume: on SQLite a transaction that reads before it writes fails when another one writes between.
	if err := liveVaultDevice(ctx, tx, user); err != nil {
		return err
	}
	if _, err := verifyVaultRevision(ctx, tx, user, r, cp, witness, clock, pre); err != nil {
		return err
	}
	if err := vaultRevisionReady(ctx, tx, r); err != nil {
		return err
	}
	if !s.pg {
		// Fence quota accounting and membership races on SQLite even when different files are saved.
		result, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET hash=hash WHERE org_id=? AND id=? AND sequence=? AND hash=?`,
			r.Org, r.Vault, r.Head.Sequence, r.Head.Hash)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil || n != 1 {
			if err != nil {
				return err
			}
			return vault.ErrConflict
		}
	}
	if err := s.vaultFits(ctx, tx, r.Org, r.Vault, r.Size, s.pg, true); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_versions(org_id,vault_id,file_id,revision,blob,digest,size,manifest)
VALUES(?,?,?,?,?,?,?,?)`, r.Org, r.Vault, r.File, r.Number, blob.Blob, blob.Digest, blob.Size, manifest)
	if uniqueViolation(err) {
		return vault.ErrConflict
	}
	if err != nil {
		return err
	}
	if r.Number == 1 {
		if err := markUnplaced(ctx, tx, r.Org, r.Vault, r.File, clock()); err != nil {
			return err
		}
	}
	if err := s.appendVaultFeed(ctx, tx, r.Org, r.Vault, user, "version", manifest, &vault.FeedEntry{Revision: &r}, in, clock()); err != nil {
		return err
	}
	return event(WithOrg(ctx, r.Org), tx, user, "vault.version_published", r.File)
}

// vaultWorkspace is the workspace whose quota a vault is charged to: its founder's My files
// until the workspace itself becomes a vault (S2). A vault created before schema 37 is charged
// on its first write. A people folder has none ("", and NULL in its row): its org's pool pays for it,
// and no member's My files counts it.
func vaultWorkspace(ctx context.Context, tx *sql.Tx, org, id string) (string, error) {
	var ws sql.NullString
	var kind vault.Kind
	if err := tx.QueryRowContext(ctx, `SELECT workspace,kind FROM drive_vaults WHERE org_id=? AND id=?`, org, id).Scan(&ws, &kind); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", vault.ErrMissing
		}
		return "", err
	}
	if kind == vault.People {
		return "", nil
	}
	if ws.String != "" {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_workspaces WHERE id=? AND org_id=?`, ws.String, org).Scan(&n); err != nil || n == 1 {
			return ws.String, err
		}
		return rehomeVault(ctx, tx, org, id, "", activePrincipal("u.id")) // F9: its My files went with its owner
	}
	var data []byte
	if err := tx.QueryRowContext(ctx, `SELECT body FROM drive_vault_records WHERE org_id=? AND vault_id=? AND sequence=1`, org, id).Scan(&data); err != nil {
		return "", err
	}
	var genesis vault.Record
	if err := json.Unmarshal(data, &genesis); err != nil {
		return "", err
	}
	err := tx.QueryRowContext(ctx, `SELECT workspace FROM drive_personal_workspaces WHERE owner=?`, genesis.Signer).Scan(&ws)
	if errors.Is(err, sql.ErrNoRows) {
		// A paused founder keeps the charge: a move is for good, a pause is not.
		ws.String, err = ensurePersonalIf(ctx, tx, genesis.Signer, keepsFiles)
		if errors.Is(err, ErrDenied) {
			return rehomeVault(ctx, tx, org, id, "", activePrincipal("u.id")) // the founder has no account to charge
		}
	}
	if err != nil {
		return "", err
	}
	_, err = tx.ExecContext(ctx, `UPDATE drive_vaults SET workspace=? WHERE org_id=? AND id=?`, ws.String, org, id)
	return ws.String, err
}

type vaultDeviceKey struct{}

// WithVaultDevice names the linked device that sent the request, for liveVaultDevice.
func WithVaultDevice(ctx context.Context, device string) context.Context {
	return context.WithValue(ctx, vaultDeviceKey{}, device)
}

// liveVaultDevice refuses, inside tx, a request whose device was removed since it was authenticated.
// Requests without one pass (tests).
func liveVaultDevice(ctx context.Context, tx *sql.Tx, user string) error {
	device, ok := ctx.Value(vaultDeviceKey{}).(string)
	if !ok {
		return nil
	}
	var live bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_devices WHERE id=? AND user_id=? AND revoked_at=0)`, device, user).Scan(&live); err != nil || !live {
		return cmp.Or(err, vault.ErrDenied)
	}
	return nil
}

// lockVaultQuota acquires the PostgreSQL quota advisory lock for a vault's quota scope
// (org pool in multi-tenant, owning workspace in single-tenant).
func (s *Store) lockVaultQuota(ctx context.Context, tx *sql.Tx, org, id string) error {
	if !s.pg {
		return nil // one writer at a time
	}
	var multi bool
	if err := tx.QueryRowContext(ctx, `SELECT `+multiTenantSQL).Scan(&multi); err != nil {
		return err
	}
	if multi {
		return lockOrgQuota(ctx, tx, org)
	}
	ws, err := vaultWorkspace(ctx, tx, org, id)
	if errors.Is(err, vault.ErrMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	return lockWorkspaceQuota(ctx, tx, ws)
}

// lockVault has no save run beside the rest of tx. In a save's order: the quota lock, then the vault's
// row. A vault that nobody can be charged for has no quota to lock.
func (s *Store) lockVault(ctx context.Context, tx *sql.Tx, org, id string) error {
	if err := s.lockVaultQuota(ctx, tx, org, id); err != nil && !errors.Is(err, ErrQuota) {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET hash=hash WHERE org_id=? AND id=?`, org, id)
	return err
}

// vaultFits charges extra ciphertext bytes to the vault's workspace quota (single-tenant) or
// its org's storage pool (multi-tenant), exactly as an ordinary file version.
func (s *Store) vaultFits(ctx context.Context, tx *sql.Tx, org, id string, extra int64, readCommitted, commit bool) error {
	var multi bool
	if err := tx.QueryRowContext(ctx, `SELECT `+multiTenantSQL).Scan(&multi); err != nil {
		return err
	}
	if multi { // F9: the org pool, by org_id, whoever founded the vault
		if extra <= 0 {
			return nil
		}
		return poolFits(ctx, tx, org, extra, s.pg, readCommitted, commit)
	}
	ws, err := vaultWorkspace(ctx, tx, org, id)
	if err != nil {
		return err
	}
	return quotaFits(ctx, tx, ws, extra, true, s.pg, readCommitted, commit) // ciphertext: a bound workspace takes it
}

func (s *Store) ReadVaultVersion(ctx context.Context, st objects.Store, user, id, file string, number int64) (io.ReadSeekCloser, vault.Revision, error) {
	return s.readVersion(ctx, st, user, id, file, number, func(tx *sql.Tx) (string, error) {
		record, _, err := s.vaultContentScope(ctx, tx, user, id)
		return record.Org, err
	})
}

// readVersion opens a version, the latest for number 0, in the org scope answers: scope is what refuses
// whoever may not read it, in the transaction that reads.
func (s *Store) readVersion(ctx context.Context, st objects.Store, user, id, file string, number int64, scope func(*sql.Tx) (string, error)) (io.ReadSeekCloser, vault.Revision, error) {
	var r vault.Revision
	var blob string
	var size int64
	if err := s.readTransaction(ctx, func(tx *sql.Tx) error {
		r, blob, size = vault.Revision{}, "", 0
		org, err := scope(tx)
		if err != nil {
			return err
		}
		var manifest string
		err = tx.QueryRowContext(ctx, `SELECT blob,size,manifest FROM drive_vault_versions WHERE org_id=? AND vault_id=? AND file_id=?
AND (?=0 OR revision=?) ORDER BY revision DESC LIMIT 1`, org, id, file, number, number).Scan(&blob, &size, &manifest)
		if errors.Is(err, sql.ErrNoRows) {
			return vault.ErrMissing
		}
		if err != nil {
			return err
		}
		return vault.Decode(strings.NewReader(manifest), &r)
	}); err != nil {
		return nil, r, err
	}
	k, err := s.UserKeys(ctx, user)
	if err != nil {
		return nil, r, err
	}
	src, err := OpenBlob(st, blob, k, true, size)
	return src, r, err
}

func (s *Store) BindVaultEditor(ctx context.Context, user string, b vault.Binding, cp vault.Checkpoint, witness *hybridsig.PublicKey, clock func() time.Time) error {
	encoded, _ := json.Marshal(b)
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if s.pg {
			principal, err := vaultPrincipal(ctx, tx, user)
			if err != nil {
				return err
			}
			if b.Signer != user || b.Org != principal {
				return vault.ErrDenied
			}
			var one int
			if err := tx.QueryRowContext(ctx, `SELECT 1 FROM drive_vaults WHERE org_id=? AND id=? FOR UPDATE`, b.Org, b.Vault).Scan(&one); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		signer, err := vaultDocumentSigner(ctx, tx, user, b.Document, cp, witness, clock)
		if err != nil {
			return err
		}
		if err := vaultFeedOpen(ctx, tx, b.Org, b.Vault); err != nil {
			return err
		}
		if err := b.Verify(signer); err != nil {
			return err
		}
		_, record, err := vaultHead(ctx, tx, b.Org, b.Vault)
		if err != nil {
			return err
		}
		if len(b.Grants) != len(record.State.Members) {
			return vault.ErrConflict
		}
		for i, member := range record.State.Members {
			if b.Grants[i].User != member.User || b.Grants[i].Role != member.Role {
				return vault.ErrConflict
			}
		}
		var existing string
		err = tx.QueryRowContext(ctx, `SELECT binding_id FROM drive_vault_bindings WHERE org_id=? AND vault_id=? AND file_id=? AND head_hash=?`,
			b.Org, b.Vault, b.File, b.Head.Hash).Scan(&existing)
		if err == nil {
			if existing == b.ID() {
				return nil
			}
			return vault.ErrConflict
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		current, err := vaultLatest(ctx, tx, b.Org, b.Vault, b.File)
		if err != nil {
			return err
		}
		if current != b.Source {
			return vault.ErrConflict
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_bindings(org_id,vault_id,file_id,head_hash,binding_id,binding) VALUES(?,?,?,?,?,?)`,
			b.Org, b.Vault, b.File, b.Head.Hash, b.ID(), string(encoded)); err != nil {
			if uniqueViolation(err) {
				return vault.ErrConflict
			}
			return err
		}
		for _, room := range b.Rooms {
			var retired int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_vault_retired_rooms WHERE room=?`, room).Scan(&retired); err != nil {
				return err
			}
			if retired > 0 {
				return vault.ErrConflict
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_rooms(room,binding_id) VALUES(?,?)`, room, b.ID()); err != nil {
				if uniqueViolation(err) {
					return vault.ErrConflict
				}
				return err
			}
		}
		for _, blob := range b.Blobs {
			if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_editor_blobs(blob,binding_id) VALUES(?,?)`, blob, b.ID()); err != nil {
				if uniqueViolation(err) {
					return vault.ErrConflict
				}
				return err
			}
		}
		// The binding, its rooms (retired, never freed, after a purge) and blob reservations.
		if err := s.chargeVault(ctx, tx, b.Org, b.Vault, user, vaultBinding, int64(1+len(b.Rooms)+len(b.Blobs)), int64(len(encoded))); err != nil {
			return err
		}
		return event(WithOrg(ctx, b.Org), tx, user, "vault.editor_bound", b.File)
	})
}

func (s *Store) VaultEditorBinding(ctx context.Context, user, id, file string) (vault.Binding, error) {
	var binding vault.Binding
	err := s.readTransaction(ctx, func(tx *sql.Tx) error {
		binding = vault.Binding{}
		record, head, err := s.vaultContentScope(ctx, tx, user, id)
		if err != nil {
			return err
		}
		var data string
		err = tx.QueryRowContext(ctx, `SELECT binding FROM drive_vault_bindings WHERE org_id=? AND vault_id=? AND file_id=? AND head_hash=?`,
			record.Org, id, file, head.Hash).Scan(&data)
		if errors.Is(err, sql.ErrNoRows) {
			return vault.ErrMissing
		}
		if err != nil {
			return err
		}
		return vault.Decode(strings.NewReader(data), &binding)
	})
	return binding, err
}

// CheckVaultRelay is called at the forwarding boundary with claims from a
// verified short-lived relay session. It checks revocation without reading wraps; edit
// marks a write, which needs the member's current workspace editor rank.
func (s *Store) CheckVaultRelay(ctx context.Context, org, id, file, user, device, binding, room, blob string, edit bool) error {
	return checkVaultRelay(ctx, s.db, org, id, file, user, device, binding, room, blob, edit)
}

func checkVaultRelay(ctx context.Context, q queryer, org, id, file, user, device, binding, room, blob string, edit bool) error {
	var ok bool
	var bar Bar
	// A session opened before still ends here: with leaving, for the person who left, and with a key
	// change due or a feed confirmed for reading only, for every write.
	content, people := `(v.feed_restored=0 OR v.feed_read=v.feed_restored)`, `f.deleted_at<>0`
	if edit {
		content, people = `v.feed_restored=0`, `f.deleted_at<>0 OR `+keyChangeDue("f")
	}
	// The bar in the same statement: CheckVaultRelay reads on the pool, so a second statement
	// could see a bar that ended and answer a refusal.
	err := q.QueryRowContext(ctx, `SELECT EXISTS(
 SELECT 1 FROM drive_vault_bindings b
 JOIN drive_vaults v ON v.org_id=b.org_id AND v.id=b.vault_id AND v.hash=b.head_hash AND v.restored=0 AND `+content+`
 JOIN drive_devices d ON d.org_id=b.org_id AND d.user_id=? AND d.id=?
 WHERE b.org_id=? AND b.vault_id=? AND b.file_id=? AND b.binding_id=?
 AND (EXISTS(SELECT 1 FROM drive_vault_rooms r WHERE r.binding_id=b.binding_id AND r.room=?)
   OR EXISTS(SELECT 1 FROM drive_vault_editor_blobs x WHERE x.binding_id=b.binding_id AND x.blob=?))
 AND NOT EXISTS(SELECT 1 FROM drive_people_folders f WHERE f.org_id=b.org_id AND f.vault_id=b.vault_id AND (`+people+`
   OR EXISTS(SELECT 1 FROM drive_people_members m WHERE m.org_id=f.org_id AND m.vault_id=f.vault_id AND m.user_id=d.user_id AND m.left_at<>0)))
 AND d.revoked_at=0 AND d.last_used>? AND `+activePrincipal("d.user_id")+`),`+userBar("?"),
		user, device, org, id, file, binding, room, blob, time.Now().Add(-deviceIdle).Unix(), user).Scan(&ok, &bar)
	if err != nil {
		return err
	}
	if !ok {
		if edit {
			// So the editor can say what it waits for, and keep what was typed; only to who may read here.
			if due, err := peopleMember(ctx, q, org, id, user); err == nil && due && checkVaultRelay(ctx, q, org, id, file, user, device, binding, room, blob, false) == nil {
				return vault.ErrKeyChange
			}
		}
		return bar.Or(vault.ErrDenied)
	}
	// A member who lost the bound workspace, or was demoted below editor for a write, is
	// refused at once, as vaultAccess refuses them, whatever grant they still hold.
	need := roleRank[vault.Reader]
	if edit {
		need = roleRank[vault.Editor]
	}
	if ceiling, err := vaultCeiling(ctx, q, org, id, user); err != nil || ceiling < need {
		return cmp.Or(err, vault.ErrDenied)
	}
	return nil
}
