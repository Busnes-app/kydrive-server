package drive

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// GrantingMembers is what counts as membership in a server (not test) binary.
func GrantingMembers() string { return grantingMembers(false) }

func PurgeFileUnauthorized(ctx context.Context, s *Store, id string) ([]string, error) {
	var blobs []string
	err := s.transaction(ctx, func(tx *sql.Tx) (err error) {
		blobs, err = purgeFile(ctx, tx, id)
		return
	})
	return blobs, err
}

// SchemaVersion is the version a fully migrated database records.
var SchemaVersion = len(schema)

// PostgresVersion is the schema version a PostgreSQL drive is created at.
const PostgresVersion = postgresVersion

// KYB1SchemaVersion queues KYB1 blobs; LoginSchemaVersion binds editor sessions to sign-ins.
const KYB1SchemaVersion, LoginSchemaVersion = 16, 17

// ServiceTokenSchemaVersion binds editor sessions to the service token that opened them;
// ClashSchemaVersion forbids a file and a folder sharing a name.
const ServiceTokenSchemaVersion, ClashSchemaVersion = 19, clashVersion

// TenancySchemaVersion adds the org registry and org_id.
const TenancySchemaVersion = 27

func Scrub(ctx context.Context, s *Store) error { return scrub(ctx, s.db) }

// MoveFileFrom is MoveFile with the file as the caller loaded it, possibly before another move:
// the race between MoveFile's first read and its transaction, made deterministic.
func MoveFileFrom(ctx context.Context, s *Store, user string, f File, expected int64, to Location) (File, error) {
	return s.moveFile(ctx, user, f, expected, to)
}

// GuestPath is the breadcrumb walk GuestView runs over the ancestors it loaded.
func GuestPath(chain []Folder, folder, root string) ([]GuestItem, error) {
	return guestPath(chain, folder, root)
}

// SeedFiles inserts n live files named file-<i>.txt at the root of workspace in one transaction.
func SeedFiles(ctx context.Context, s *Store, workspace string, n int) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		for i := range n {
			id := fmt.Sprintf("seed-%d", i)
			stored, mac, err := s.names.seal("drive_files", id, fmt.Sprintf("file-%d.txt", i))
			if err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO drive_files(id,workspace,parent,name,name_hmac,revision) VALUES(?,?,'',?,?,1)`, id, workspace, stored, mac); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO drive_versions(file_id,revision,blob,digest,size,created,sealed) VALUES(?,1,?,?,0,?,1)`, id, id, strings.Repeat("0", 64), now()); err != nil {
				return err
			}
		}
		return nil
	})
}

// ChangesAfter lists change rows after seq in order, as "workspace kind item".
func ChangesAfter(ctx context.Context, s *Store, seq int64) ([]string, error) {
	return column(ctx, s.db, `SELECT workspace||' '||kind||' '||item FROM drive_changes WHERE seq>? ORDER BY seq`, seq)
}

// ChangeSeqs lists the seq of each published file's change row in the order the version
// events were inserted, which is commit order under the one writer.
func ChangeSeqs(ctx context.Context, s *Store) ([]string, error) {
	return column(ctx, s.db, `SELECT printf('%020d',c.seq) FROM drive_events e JOIN drive_changes c ON c.item=e.resource WHERE e.action='file.version_created' ORDER BY e.rowid`)
}

// RefuseSQL is DDL for a trigger refusing every row of table before event, with msg.
func RefuseSQL(s *Store, name, event, table, msg string) string {
	return dialect{s.pg}.trigger(name, event, table, "true", msg)
}

// AfterDeleteSQL is DDL for a trigger running statement (which may read OLD) after each
// row of table is deleted.
func AfterDeleteSQL(s *Store, name, table, statement string) string {
	if !s.pg {
		return `CREATE TRIGGER ` + name + ` AFTER DELETE ON ` + table + ` BEGIN ` + statement + `; END`
	}
	return `CREATE FUNCTION ` + name + `() RETURNS trigger LANGUAGE plpgsql AS $t$BEGIN ` + statement + `; RETURN OLD; END$t$;
CREATE TRIGGER ` + name + ` AFTER DELETE ON ` + table + ` FOR EACH ROW EXECUTE FUNCTION ` + name + `()`
}

// DB is the store's database handle.
func DB(s *Store) *sql.DB { return s.db }

// TxIsolation is the isolation level a store transaction runs at on PostgreSQL.
func TxIsolation(ctx context.Context, s *Store) (level string, err error) {
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SHOW transaction_isolation`).Scan(&level)
	})
	return level, err
}

// DanglingRefs counts rows whose foreign keys name no row. PostgreSQL refuses such a row
// at commit, so there it is 0.
func DanglingRefs(ctx context.Context, s *Store) (int, error) {
	if s.pg {
		return 0, nil
	}
	return QueryInt(ctx, s, `SELECT COUNT(*) FROM pragma_foreign_key_check`)
}

func ExecSQL(ctx context.Context, s *Store, q string, args ...any) error {
	_, err := s.db.ExecContext(ctx, q, args...)
	return err
}

// EndAccess disables user as ApplyDirectoryUser does.
func EndAccess(ctx context.Context, s *Store, user string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if err := s.DropOldWipes(ctx, tx, user, ForbiddenWipes); err != nil {
			return err
		}
		first, err := s.Unread(ctx, tx, user)
		if err == nil && !first {
			err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users WHERE id=? AND status<>'inactive')`, user).Scan(&first)
		}
		if err != nil {
			return err
		}
		if err := s.AccessRead(ctx, tx, user); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET status='inactive' WHERE id=?`, user); err != nil {
			return err
		}
		return s.EndUserAccess(ctx, tx, user, first)
	})
}

// EraseAccess ends user's access as store.EraseDirectoryUser does, when it reads the erasure first or again.
func EraseAccess(ctx context.Context, s *Store, user string, first bool) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if err := s.DropOldWipes(ctx, tx, user, ComputerWipes); err != nil {
			return err
		}
		if err := s.AccessRead(ctx, tx, user); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET status='inactive' WHERE id=?`, user); err != nil {
			return err
		}
		return s.EraseUserAccess(ctx, tx, user, first)
	})
}

// RetainFile and RetainVersion run one retention step in its own transaction, as ApplyRetention does.
func RetainFile(ctx context.Context, s *Store, id string, at time.Time) ([]string, error) {
	var blobs []string
	err := s.transaction(ctx, func(tx *sql.Tx) (err error) {
		blobs, err = retainFile(ctx, tx, id, at.UTC().Format(time.RFC3339Nano), 0)
		return
	})
	return blobs, err
}

func RetainVersion(ctx context.Context, s *Store, id string, revision int64) ([]string, error) {
	var blobs []string
	err := s.transaction(ctx, func(tx *sql.Tx) (err error) {
		blobs, err = retainVersion(ctx, tx, id, revision)
		return
	})
	return blobs, err
}

// SetTrashAs runs the trash step with a workspace resolved earlier, as a caller holding a stale lookup would.
func SetTrashAs(ctx context.Context, s *Store, user, id, workspace string, expected int64, trash bool) error {
	return s.transaction(ctx, func(tx *sql.Tx) error { return setTrash(ctx, tx, user, id, workspace, expected, trash) })
}

// SealUntilCommit runs one legacy swap up to its commit and stops, as a crash before cleanup would.
func SealUntilCommit(ctx context.Context, s *Store, root string, key []byte, id string) error {
	v, err := s.sealCopy(ctx, root, key, id)
	if err != nil {
		return err
	}
	return s.swapBlob(ctx, root, id, v)
}

// SealCopy and SwapBlob are the two halves of one legacy swap, so tests can interleave a purge.
func SealCopy(ctx context.Context, s *Store, root string, key []byte, id string) (Version, error) {
	return s.sealCopy(ctx, root, key, id)
}

func SwapBlob(ctx context.Context, s *Store, root, old string, v Version) error {
	return s.swapBlob(ctx, root, old, v)
}

func QueryInt(ctx context.Context, s *Store, q string, args ...any) (n int, err error) {
	err = s.db.QueryRowContext(ctx, q, args...).Scan(&n)
	return
}

// RawNames returns the stored name and name_hmac of every row in table.
func RawNames(ctx context.Context, s *Store, table string) ([]string, error) {
	return column(ctx, s.db, `SELECT name||' '||name_hmac FROM `+table)
}

// UsedQuery is the per-workspace usage sum fits checks under every publish.
const UsedQuery = usedBytes

// QueryPlan returns the EXPLAIN QUERY PLAN details for q.
func QueryPlan(ctx context.Context, s *Store, q string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `EXPLAIN QUERY PLAN `+q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
			return nil, err
		}
		out = append(out, detail)
	}
	return out, rows.Err()
}

// WriteBlobV1 stores r as a KYB1 blob, as releases before KYB2 did.
func WriteBlobV1(root string, key []byte, r io.Reader) (Version, error) {
	h := sha256.New()
	var buf bytes.Buffer
	n, err := sealV1(&buf, key, io.TeeReader(r, h))
	if err != nil {
		return Version{}, err
	}
	v := Version{Blob: uuid.NewString(), Digest: hex.EncodeToString(h.Sum(nil)), Size: n, Sealed: true}
	return v, os.WriteFile(filepath.Join(root, v.Blob), buf.Bytes(), 0600)
}

// sealV1 is the KYB1 writer this package shipped before KYB2.
func sealV1(w io.Writer, key []byte, r io.Reader) (int64, error) {
	header := make([]byte, headerV1)
	copy(header, blobMagicV1)
	rand.Read(header[len(blobMagicV1):])
	aead, err := aeadV1(key, header[len(blobMagicV1):])
	if err != nil {
		return 0, err
	}
	if _, err = w.Write(header); err != nil {
		return 0, err
	}
	cur, next := make([]byte, blobChunk), make([]byte, blobChunk)
	m, err := io.ReadFull(r, cur)
	var total int64
	for i := int64(0); ; i++ {
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return total, err
		}
		final, k := m < blobChunk, 0
		if !final {
			k, err = io.ReadFull(r, next)
			if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
				return total, err
			}
			final = k == 0
		}
		if _, err = w.Write(aead.Seal(nil, nonceV1(i, final), cur[:m], header)); err != nil {
			return total, err
		}
		total += int64(m)
		if final {
			return total, nil
		}
		cur, next, m = next, cur, k
	}
}

// StageUpgrade and CommitUpgrade are the two halves of one KYB2 rewrite.
func StageUpgrade(ctx context.Context, s *Store, root string, key []byte, id string) (string, error) {
	tmp, _, err := s.stageUpgrade(ctx, root, key, id)
	return tmp, err
}

func CommitUpgrade(ctx context.Context, s *Store, root, id, tmp string) error {
	return s.commitUpgrade(ctx, root, id, tmp)
}

// Migrate reruns every schema step not recorded in drive_schema.
func Migrate(ctx context.Context, s *Store) error { return s.migrate(ctx) }

// OpenAt opens the drive store migrated only to schema version, as an older release left it.
func OpenAt(ctx context.Context, db *sql.DB, key []byte, version int) (*Store, error) {
	return open(ctx, db, key, version, Tenancy{Mode: TenancySingle})
}

// TestStaffOrg is the staff org of OpenMulti's stores.
const TestStaffOrg = "5ea1f000-0000-4000-8000-000000000001"

// OpenMulti opens db, already holding the main schema, as a multi-tenant drive store: no
// default org, so every org-owned row must name its org.
func OpenMulti(ctx context.Context, db *sql.DB, key []byte) (*Store, error) {
	return Open(ctx, db, key, Tenancy{Mode: TenancyMulti, StaffOrg: TestStaffOrg})
}

// ExecTx runs q in a store transaction, so its error is reported as the store reports it.
func ExecTx(ctx context.Context, s *Store, q string, args ...any) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	})
}

// CheckStaged is the decrypt check a staged rewrite must pass before it replaces its blob.
func CheckStaged(tmp string, key []byte, id string, size int64, digest string) error {
	return checkStaged(tmp, key, id, size, digest)
}

// ExpireUpload is one session's expiry, as ExpireUploads runs it after its selection.
func ExpireUpload(ctx context.Context, s *Store, staging, id string, now int64) error {
	return s.expireUpload(ctx, objects.DirTree(staging), id, now)
}

// ClaimCompletion is CompleteUpload's claim, renewed every interval until release.
func ClaimCompletion(ctx context.Context, s *Store, user, id string, interval time.Duration) (func(bool), error) {
	return s.claimCompletion(ctx, user, id, interval)
}

// TokenHash is how device and session tokens are stored.
func TokenHash(token string) string { return tokenHash(token) }

// QueryRow runs one query against the store's database.
func QueryRow(ctx context.Context, s *Store, q string, args ...any) *sql.Row {
	return s.db.QueryRowContext(ctx, q, args...)
}

// QueryString scans one text column into out.
func QueryString(ctx context.Context, s *Store, q string, out *string, args ...any) error {
	return s.db.QueryRowContext(ctx, q, args...).Scan(out)
}

// SealName is name sealed for table's row id, as the store stores it, and its lookup MAC.
func SealName(s *Store, table, id, name string) (string, string, error) {
	return s.names.seal(table, id, name)
}

// NameFree is nameFree for a new shared workspace called name in org.
func NameFree(ctx context.Context, s *Store, org, name string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error { return nameFree(ctx, tx, org, name, "") })
}

// RecordEvent records an action as event does, in its own transaction.
func RecordEvent(ctx context.Context, s *Store, user, action, resource string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error { return event(ctx, tx, user, action, resource) })
}

// CreateOrgKey gives org a data key, as recording it from the poll does.
func CreateOrgKey(ctx context.Context, s *Store, org string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error { return s.createOrgKey(ctx, tx, org) })
}

// OrgKeys is org's Keys, through the replica's cache.
func OrgKeys(ctx context.Context, s *Store, org string) (Keys, error) {
	k, err := s.unwrap(ctx, s.db, org)
	return k.keys, err
}

// ExpireOrgKeys ages out every key s has cached, as orgKeyLife does.
func ExpireOrgKeys(s *Store) {
	s.orgKeys.expireAll()
}

// BackfillVaultFeed runs schema 38's feed backfill again on a migrated database.
func BackfillVaultFeed(ctx context.Context, s *Store) error {
	return s.transaction(ctx, func(tx *sql.Tx) error { return backfillVaultFeed(ctx, tx) })
}

// FillVaultFeedLinks runs schema 52's link fill again on a migrated database.
func FillVaultFeedLinks(ctx context.Context, s *Store) error {
	return s.transaction(ctx, func(tx *sql.Tx) error { return fillVaultFeedLinks(ctx, tx) })
}

// VaultFits is vaultFits in a transaction of its own.
func VaultFits(ctx context.Context, s *Store, org, id string, extra int64) error {
	return s.transaction(ctx, func(tx *sql.Tx) error { return s.vaultFits(ctx, tx, org, id, extra, false, true) })
}

// Admit is the completion admission CompleteUpload and CompleteVaultUpload wait in.
func Admit(ctx context.Context, s *Store, org, session string, size int64) (context.Context, func(), error) {
	ctx, done, _, err := s.admit(ctx, org, session, size)
	return ctx, done, err
}

// AdmissionLookupErr exposes admissionLookupErr for unit testing. Test-only.
func AdmissionLookupErr(lookup context.Context, err error) error {
	return admissionLookupErr(lookup, err)
}

// SetCompletionBudget replaces the completions' wall-time budget until the returned restore.
func SetCompletionBudget(budget time.Duration) (restore func()) {
	old := completionBudget
	completionBudget = func(int64) time.Duration { return budget }
	return func() { completionBudget = old }
}

// FillRecoveryEras runs schema 40's fill of the recovery chain's columns again.
func FillRecoveryEras(ctx context.Context, s *Store) error {
	return s.transaction(ctx, func(tx *sql.Tx) error { return fillRecoveryEras(ctx, tx) })
}

// ChargeVault is the metering a vault metadata write runs, in a transaction of its own.
func ChargeVault(ctx context.Context, s *Store, org, vault, user, kind string, items, bytes int64) error {
	return s.transaction(ctx, func(tx *sql.Tx) error { return s.chargeVault(ctx, tx, org, vault, user, kind, items, bytes) })
}

// OrgTurnForTest is orgTurn. Test-only.
var OrgTurnForTest = orgTurn

// BoundMembership is boundMembership on the store's database.
func BoundMembership(ctx context.Context, s *Store, org string, r vault.Record) error {
	return boundMembership(ctx, s.db, org, r)
}

// NoKeyForTheGone is noKeyForTheGone after the statements set, none of which stays.
func NoKeyForTheGone(ctx context.Context, s *Store, before, after vault.Record, set ...string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range set {
		if q == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return err
		}
	}
	return noKeyForTheGone(ctx, tx, before, after)
}

// LogoutStatements are the statements one logout runs, keyed by name.
var LogoutStatements = map[string]string{
	"codes of session":       codesOfSessionSQL,
	"codes of sid":           codesOfSIDSQL,
	"codes of subject":       codesOfSubjectSQL,
	"browsers of session":    browsersOfSessionSQL,
	"browsers of sid":        browsersOfSIDSQL,
	"browsers of subject":    browsersOfSubjectSQL,
	"sign-ins of sid":        signInsOfSIDSQL,
	"sign-ins of subject":    signInsOfSubjectSQL,
	"link codes of subject":  linkCodesOfSubjectSQL,
	"devices of subject":     endLinkedDevicesSQL,
	"devices elsewhere":      otherOrgDevicesSQL,
	"expired session fences": expiredSessionFencesSQL,
	"expired sid fences":     expiredSIDFencesSQL,
	"expired subject fences": expiredSubjectFencesSQL,
}

// Plan is SQLite's query plan for q, one line per step.
func Plan(ctx context.Context, s *Store, q string, args ...any) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err = rows.Scan(&id, &parent, &unused, &detail); err != nil {
			return nil, err
		}
		out = append(out, detail)
	}
	return out, rows.Err()
}

// ReconcileOnce runs one bounded batch of ReconcileLogoutFences in its own transaction.
func ReconcileOnce(ctx context.Context, s *Store, at time.Time) (more bool, err error) {
	err = s.transaction(ctx, func(tx *sql.Tx) (err error) {
		more, err = s.ReconcileLogoutFences(ctx, tx, at)
		return err
	})
	return more, err
}

// LeftBatch is how many rows one statement of the purge pass's leftover cleanup deletes.
const LeftBatch = leftBatch

// FenceBatch is how many fences of each kind one prune transaction reconciles.
const FenceBatch = fenceBatch

// BusyBudget is how long one BeginReports call waits on busy orgs in all, BusyWait on one,
// and PageWait the deadline of one page's transaction; PageAttempts is the most pages a call
// tries, and TxGrace how far past a freeze's deadline its transaction_timeout lies.
const (
	BusyBudget   = busyBudget
	BusyWait     = busyWait
	PageWait     = pageWait
	PageAttempts = pageAttempts
	TxGrace      = txGrace
)

// SetTxTimeoutForTest turns the freezes' transaction_timeout off, so only the client's
// deadline bounds them, or back on where the server has it.
func SetTxTimeoutForTest(s *Store, on bool) { s.txTimeout = on && s.pg && serverHasTxTimeout(s) }

func serverHasTxTimeout(s *Store) bool {
	var v int
	return s.db.QueryRow(`SELECT CAST(current_setting('server_version_num') AS INTEGER)`).Scan(&v) == nil && v >= 170000
}

// OrgBytes is orgBytes for org, read on its own.
func OrgBytes(ctx context.Context, s *Store, org string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, orgBytes, org).Scan(&n)
	return n, err
}

// OrgUsages is orgBytes through orgUsageJoin: for every org, as BeginReports's full pass reads
// it, or limited to orgs, as freezeReports reads a page.
func OrgUsages(ctx context.Context, s *Store, orgs ...string) (map[string]int64, error) {
	query, args := `SELECT o.id,`+orgUsageJoined+` FROM drive_orgs o`+orgUsageJoin(""), []any(nil)
	if len(orgs) > 0 {
		in := `?` + strings.Repeat(`,?`, len(orgs)-1)
		for range 3 {
			for _, org := range orgs {
				args = append(args, org)
			}
		}
		query = `SELECT o.id,` + orgUsageJoined + ` FROM drive_orgs o` + orgUsageJoin(in) + ` WHERE o.id IN (` + in + `)`
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var org string
		var n int64
		if err := rows.Scan(&org, &n); err != nil {
			return nil, err
		}
		out[org] = n
	}
	return out, rows.Err()
}

// OrgPurgeTables are the tables purgeOrg deletes an org's rows from by org_id: each orgRows
// step, the org key, and drive_workspaces, each through purgeWorkspace.
func OrgPurgeTables() map[string]bool {
	out := map[string]bool{"drive_org_keys": true, "drive_workspaces": true}
	byOrg := regexp.MustCompile(`DELETE FROM ([a-z_]+) WHERE org_id=\?`)
	for _, st := range orgRows {
		if m := byOrg.FindStringSubmatch(st.query); m != nil {
			out[m[1]] = true
		}
	}
	return out
}

// FilesPausing is Files with between run after the authorization, inside its transaction.
func FilesPausing(ctx context.Context, s *Store, user, workspace string, between func()) ([]File, error) {
	var out []File
	err := s.authorizedRead(ctx, user, workspace, 1, func(tx *sql.Tx) (err error) {
		between()
		out, err = s.queryFiles(ctx, tx, `f.workspace=? AND f.trashed=?`, workspace, false)
		return err
	})
	return out, err
}

// SetSettleFor sets how long an unclear commit is asked about.
func SetSettleFor(s *Store, d time.Duration) { s.settleFor = d }

// CommitErr is what a transaction on s returns when its COMMIT fails with err.
func CommitErr(s *Store, err error) error { return s.commitErr(err) }

// EraseBatch is how many files one transaction of an erasure deletes.
const EraseBatch = eraseBatch

// ExpireLink ends one linked device as a logout that only asks for a new sign-in does.
func ExpireLink(ctx context.Context, s *Store, id string) error {
	return ExecSQL(ctx, s, `UPDATE drive_devices SET revoked_at=?,wipe=? WHERE id=?`, s.nowTime().Unix(), linkExpired, id)
}

// Now is the store's time.
func Now(s *Store) time.Time { return s.nowTime() }

// The editor's waits for a storage report.
const (
	CheckpointPoolWait = checkpointPoolWait
	HistoryPoolWait    = historyPoolWait
)

// FeedAfter is the hash of a vault's feed head: the place its next change is signed for.
func FeedAfter(ctx context.Context, s *Store, org, id string) (string, error) {
	head, _, _, err := vaultFeedHead(ctx, s.db, org, id)
	return head.Hash, err
}

// SetUnplacedPage makes PurgeUnplaced read its files n at a time, until the test ends.
func SetUnplacedPage(t interface{ Cleanup(func()) }, n int) {
	old := unplacedPage
	unplacedPage = n
	t.Cleanup(func() { unplacedPage = old })
}

// PurgeListedUnplaced deletes one file as PurgeUnplaced does once it has listed it.
func PurgeListedUnplaced(ctx context.Context, s *Store, at time.Time, org, id, file string) ([]string, error) {
	return s.purgeUnplaced(ctx, at, vault.Document{Org: org, Vault: id, File: file})
}

// NextPoll is how long a waiting completion waits before it asks again (admission.go).
var NextPoll = nextPoll

// WaiterLive is how long a waiting completion that stopped asking still counts (admission.go).
const WaiterLive = waiterLive

// StoreGivenKeys stores keys as GiveVaultKeys does once it has checked them.
func StoreGivenKeys(ctx context.Context, s *Store, user, org, id string, keys ...GivenKey) error {
	return s.storeGivenKeys(ctx, user, org, id, keys)
}
