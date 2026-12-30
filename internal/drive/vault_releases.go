package drive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// A release lets one manager read a workspace that stays closed after a restore of a hosted server
// (vaultReadable), to save its files (rollback spec 2026-12-17 §5.4). Staff open it. It opens two routes
// for that person's browser and nothing else: no other read asks for it.
const (
	releaseLasts = 24 * time.Hour      // at most
	releaseKept  = 90 * 24 * time.Hour // after its end, with its reason
)

// Why a release ended.
const (
	releaseRevoked   = "revoked"   // by staff
	releaseExpired   = "expired"   // its time is over
	releaseAccess    = "access"    // KyDrive: no longer a manager with access
	releaseDirectory = "directory" // KyIdentity said no
	releaseChanged   = "changed"   // the workspace was repaired
	releaseRestored  = "restored"  // a later restore (also store.resetRestored)
)

// ErrNoRelease: the person has no open release for the workspace.
var ErrNoRelease = errors.New("no release is open")

// vaultReleasesSchema is drive schema 69. restored and feed_restored are the workspace's marks as the
// release found them. Times are Unix ms by the database's clock; ended is 0 while it is open.
const vaultReleasesSchema = `
CREATE TABLE IF NOT EXISTS drive_vault_releases (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, release_id TEXT NOT NULL,
 user_id TEXT NOT NULL, staff TEXT NOT NULL, confirmed_by TEXT NOT NULL, reason TEXT NOT NULL,
 restored BIGINT NOT NULL, feed_restored BIGINT NOT NULL,
 opened BIGINT NOT NULL, until BIGINT NOT NULL, ended BIGINT NOT NULL DEFAULT 0, why TEXT NOT NULL DEFAULT '',
 PRIMARY KEY(org_id,release_id),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE UNIQUE INDEX IF NOT EXISTS drive_vault_releases_open ON drive_vault_releases(org_id,vault_id) WHERE ended=0;
`

// VaultRelease is one release, as staff see it.
type VaultRelease struct {
	ID          string `json:"id"`
	Vault       string `json:"vault"`
	User        string `json:"user"`
	Staff       string `json:"staff"`
	ConfirmedBy string `json:"confirmed_by"`
	Reason      string `json:"reason"`
	Opened      int64  `json:"opened_ms"`
	Until       int64  `json:"until_ms"`
	Ended       int64  `json:"ended_ms,omitempty"`
	Why         string `json:"why,omitempty"`
	Org         string `json:"-"`
	Subject     string `json:"-"` // the person's at KyIdentity
}

// VaultReleaseRequest is what staff send. ConfirmedBy is the KyIdentity subject of the administrator who
// confirmed the person. Administrators is the staff member's word on the notice: administratorsTold, or
// administratorsNone. Until is the end that the notice names, at most releaseLasts from now.
type VaultReleaseRequest struct {
	Vault          string    `json:"vault"`
	User           string    `json:"user"`
	ConfirmedBy    string    `json:"confirmed_by"`
	Reason         string    `json:"reason"`
	Until          time.Time `json:"until"`
	Administrators string    `json:"administrators"`
}

const (
	administratorsTold = "told"             // every active one at KyIdentity
	administratorsNone = "only_the_manager" // there is none but the person of the release
)

func (in VaultReleaseRequest) valid() bool {
	return vault.ID(in.Vault) && vault.ValidUserID(in.User) && noticePattern.MatchString(in.ConfirmedBy) &&
		(in.Administrators == administratorsTold || in.Administrators == administratorsNone) &&
		utf8.ValidString(in.Reason) && strings.TrimSpace(in.Reason) != "" && utf8.RuneCountInString(in.Reason) <= 500 &&
		!strings.ContainsFunc(in.Reason, unicode.IsControl)
}

// clockMS is the time in Unix ms by the database's clock.
func (s *Store) clockMS(ctx context.Context, q queryer) (int64, error) {
	if !s.pg {
		return time.Now().UnixMilli(), nil
	}
	var now int64
	err := q.QueryRowContext(ctx, `SELECT CAST(EXTRACT(EPOCH FROM clock_timestamp())*1000 AS BIGINT)`).Scan(&now)
	return now, err
}

// closedMarks are the vault's restore marks and whether they close it.
func closedMarks(ctx context.Context, q queryer, org, id string) (restored, feed int64, closed bool, err error) {
	var read int64
	err = q.QueryRowContext(ctx, `SELECT restored,feed_restored,feed_read FROM drive_vaults WHERE org_id=? AND id=?`, org, id).Scan(&restored, &feed, &read)
	if errors.Is(err, sql.ErrNoRows) {
		err = vault.ErrMissing
	}
	return restored, feed, restored != 0 || feed != 0 && feed != read, err
}

// closedManager refuses a person who isn't, by the restored data and their live access, a manager of
// the vault.
func closedManager(ctx context.Context, q queryer, user, id string) error {
	a, err := vaultStanding(ctx, q, user, id, vaultPrincipal)
	if err == nil && a.rank < roleRank[vault.Manager] {
		err = vault.ErrDenied
	}
	return err
}

// releaseOf is the vault's open release, and why it has to end now, if it does. An error says neither:
// it only holds the release up.
func (s *Store) releaseOf(ctx context.Context, q queryer, org, id string) (rel VaultRelease, lost string, err error) {
	var restored, feed int64
	err = q.QueryRowContext(ctx, `SELECT r.release_id,r.user_id,r.staff,r.confirmed_by,r.reason,r.opened,r.until,r.restored,r.feed_restored,
COALESCE((SELECT u.sso_subject FROM users u WHERE u.id=r.user_id AND u.org_id=r.org_id AND u.sso_provider IN ('kysignon','scim')),'')
FROM drive_vault_releases r WHERE r.org_id=? AND r.vault_id=? AND r.ended=0`, org, id).
		Scan(&rel.ID, &rel.User, &rel.Staff, &rel.ConfirmedBy, &rel.Reason, &rel.Opened, &rel.Until, &restored, &feed, &rel.Subject)
	if errors.Is(err, sql.ErrNoRows) {
		return rel, "", ErrNoRelease
	}
	if err != nil {
		return rel, "", err
	}
	rel.Org, rel.Vault = org, id
	now, err := s.clockMS(ctx, q)
	if err != nil {
		return rel, "", err
	}
	if now >= rel.Until {
		return rel, releaseExpired, nil
	}
	r, f, closed, err := closedMarks(ctx, q, org, id)
	if err != nil {
		return rel, "", err
	}
	if !closed || r != restored || f != feed {
		return rel, releaseChanged, nil
	}
	switch err := closedManager(ctx, q, rel.User, id); {
	case errors.Is(err, vault.ErrDenied), errors.Is(err, vault.ErrMissing):
		return rel, releaseAccess, nil
	case err != nil:
		return rel, "", err
	}
	return rel, "", nil
}

// releaseFor is releaseOf for the person it was opened for.
func (s *Store) releaseFor(ctx context.Context, q queryer, user, id string) (VaultRelease, string, error) {
	if !s.Multi() || Exporting(ctx) {
		return VaultRelease{}, "", ErrNoRelease
	}
	var org sql.NullString
	if err := q.QueryRowContext(ctx, `SELECT `+userOrg("?"), user).Scan(&org); err != nil {
		return VaultRelease{}, "", err
	}
	rel, lost, err := s.releaseOf(ctx, q, org.String, id)
	if err == nil && rel.User != user {
		return VaultRelease{}, "", ErrNoRelease
	}
	return rel, lost, err
}

// endRelease ends an open release in tx; one that has ended keeps its end.
func (s *Store) endRelease(ctx context.Context, tx *sql.Tx, by string, rel VaultRelease, why string) error {
	now, err := s.clockMS(ctx, tx)
	if err != nil {
		return err
	}
	n, err := rowsAffected(tx.ExecContext(ctx, `UPDATE drive_vault_releases SET ended=?,why=? WHERE org_id=? AND release_id=? AND ended=0`, now, why, rel.Org, rel.ID))
	if err != nil || n == 0 {
		return err
	}
	return event(WithOrg(ctx, rel.Org), tx, by, "vault.release_ended", fmt.Sprintf("release=%s vault=%s user=%s why=%s", rel.ID, rel.Vault, rel.User, why))
}

// loseRelease stores the end of a release, also when the request that found it is over.
func (s *Store) loseRelease(ctx context.Context, rel VaultRelease, why string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return s.transaction(ctx, func(tx *sql.Tx) error { return s.endRelease(ctx, tx, "system", rel, why) })
}

// UserVaultRelease is the user's open release of vault id, every condition of KyDrive's checked. It
// ends one that lost a condition: ErrNoRelease then, as without one.
func (s *Store) UserVaultRelease(ctx context.Context, user, id string) (VaultRelease, error) {
	var rel VaultRelease
	var lost string
	err := s.readTransaction(ctx, func(tx *sql.Tx) (err error) {
		rel, lost, err = s.releaseFor(ctx, tx, user, id)
		return err
	})
	return rel, s.settleRelease(ctx, rel, lost, err)
}

func (s *Store) settleRelease(ctx context.Context, rel VaultRelease, lost string, err error) error {
	if err != nil || lost == "" {
		return err
	}
	if err := s.loseRelease(ctx, rel, lost); err != nil {
		return err
	}
	return ErrNoRelease
}

// DirectoryEndsRelease ends a release after KyIdentity's complete no about the person.
func (s *Store) DirectoryEndsRelease(ctx context.Context, rel VaultRelease) error {
	return s.loseRelease(ctx, rel, releaseDirectory)
}

// OtherVaultRelease is the open release of vault id that another person has, for a manager of the
// closed vault: they hear who reads it, and until when.
func (s *Store) OtherVaultRelease(ctx context.Context, user, id string) (VaultRelease, error) {
	var rel VaultRelease
	err := s.readTransaction(ctx, func(tx *sql.Tx) error {
		rel = VaultRelease{}
		if !s.Multi() {
			return ErrNoRelease
		}
		a, err := vaultStanding(ctx, tx, user, id, vaultPrincipal)
		if err != nil {
			return err
		}
		if a.rank < roleRank[vault.Manager] {
			return ErrNoRelease
		}
		found, lost, err := s.releaseOf(ctx, tx, a.record.Org, id)
		if err != nil {
			return err
		}
		if lost != "" {
			return ErrNoRelease
		}
		rel = found
		return nil
	})
	return rel, err
}

// ReadReleasedVersion is ReadVaultVersion for a closed vault under the user's open release.
func (s *Store) ReadReleasedVersion(ctx context.Context, st objects.Store, user, id, file string, number int64) (io.ReadSeekCloser, vault.Revision, error) {
	var rel VaultRelease
	var lost string
	src, r, err := s.readVersion(ctx, st, user, id, file, number, func(tx *sql.Tx) (org string, err error) {
		if rel, lost, err = s.releaseFor(ctx, tx, user, id); err == nil && lost != "" {
			err = ErrNoRelease
		}
		return rel.Org, err
	})
	if lost != "" {
		err = s.settleRelease(ctx, rel, lost, nil)
	}
	return src, r, err
}

// staffOrg is the organisation a confirmed staff administrator acts in, on a hosted server.
func (s *Store) staffOrg(ctx context.Context, tx *sql.Tx, staff string) (string, error) {
	if err := admin(ctx, tx, staff); err != nil {
		return "", err
	}
	if !s.Multi() {
		return "", ErrNotFound
	}
	return adminOrg(ctx, tx, staff)
}

// releasable refuses what KyDrive's data doesn't let staff release, and answers the person's subject
// at KyIdentity.
func (s *Store) releasable(ctx context.Context, tx *sql.Tx, org string, in VaultReleaseRequest) (subject string, restored, feed int64, err error) {
	err = tx.QueryRowContext(ctx, `SELECT sso_subject FROM users WHERE id=? AND org_id=? AND sso_provider IN ('kysignon','scim') AND sso_subject<>''`, in.User, org).Scan(&subject)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, 0, ErrNotFound
	}
	if err != nil {
		return "", 0, 0, err
	}
	if in.Administrators == administratorsNone && in.ConfirmedBy != subject {
		return "", 0, 0, fmt.Errorf("%w: another administrator confirmed this, so the administrators have to be told", ErrConflict)
	}
	now, err := s.clockMS(ctx, tx)
	if err != nil {
		return "", 0, 0, err
	}
	if until := in.Until.UnixMilli(); until <= now || until > now+releaseLasts.Milliseconds() {
		return "", 0, 0, fmt.Errorf("%w: the end has to be within the next 24 hours", ErrConflict)
	}
	restored, feed, closed, err := closedMarks(ctx, tx, org, in.Vault)
	if err == nil {
		err = closedManager(ctx, tx, in.User, in.Vault)
	}
	switch {
	case errors.Is(err, vault.ErrMissing):
		err = ErrNotFound
	case errors.Is(err, vault.ErrDenied):
		err = ErrDenied
	case err == nil && !closed:
		err = fmt.Errorf("%w: the workspace is not closed", ErrConflict)
	}
	return subject, restored, feed, err
}

// VaultReleaseSubject checks a release staff want to open, before KyIdentity is asked, and answers the
// organisation and the person's subject there.
func (s *Store) VaultReleaseSubject(ctx context.Context, staff string, in VaultReleaseRequest) (org, subject string, err error) {
	if !in.valid() {
		return "", "", ErrInvalid
	}
	err = s.readTransaction(ctx, func(tx *sql.Tx) (err error) {
		if org, err = s.staffOrg(ctx, tx, staff); err != nil {
			return err
		}
		subject, _, _, err = s.releasable(ctx, tx, org, in)
		return err
	})
	return org, subject, err
}

// OpenVaultRelease opens a release for the person of that subject. The caller has just had KyIdentity's
// complete and good answer for them and for the administrator. ErrConflict: one is open already, or the vault isn't closed.
func (s *Store) OpenVaultRelease(ctx context.Context, staff, subject string, in VaultReleaseRequest) (VaultRelease, error) {
	var rel VaultRelease
	if !in.valid() {
		return rel, ErrInvalid
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		rel = VaultRelease{}
		org, err := s.staffOrg(ctx, tx, staff)
		if err != nil {
			return err
		}
		if err := s.confirmed(ctx); err != nil {
			return err
		}
		known, restored, feed, err := s.releasable(ctx, tx, org, in)
		if err != nil {
			return err
		}
		if known != subject {
			return ErrConflict // KyIdentity was asked about somebody else
		}
		switch old, lost, err := s.releaseOf(ctx, tx, org, in.Vault); {
		case errors.Is(err, ErrNoRelease):
		case err != nil:
			return err
		case lost == "":
			return fmt.Errorf("%w: a release is open for this workspace", ErrConflict)
		default:
			if err := s.endRelease(ctx, tx, "system", old, lost); err != nil {
				return err
			}
		}
		now, err := s.clockMS(ctx, tx)
		if err != nil {
			return err
		}
		rel = VaultRelease{ID: uuid.NewString(), Vault: in.Vault, User: in.User, Staff: staff, ConfirmedBy: in.ConfirmedBy, Reason: in.Reason,
			Opened: now, Until: in.Until.UnixMilli(), Org: org, Subject: subject}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_releases(org_id,vault_id,release_id,user_id,staff,confirmed_by,reason,restored,feed_restored,opened,until) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
			org, rel.Vault, rel.ID, rel.User, staff, rel.ConfirmedBy, rel.Reason, restored, feed, rel.Opened, rel.Until); err != nil {
			if uniqueViolation(err) {
				return fmt.Errorf("%w: a release is open for this workspace", ErrConflict)
			}
			return err
		}
		return event(WithOrg(ctx, org), tx, staff, "vault.release_opened", fmt.Sprintf("release=%s vault=%s user=%s confirmed_by=%s administrators=%s until=%s", rel.ID, rel.Vault, rel.User, rel.ConfirmedBy, in.Administrators, in.Until.UTC().Format(time.RFC3339)))
	})
	return rel, err
}

// RevokeVaultRelease ends an open release.
func (s *Store) RevokeVaultRelease(ctx context.Context, staff, release string) error {
	if !vault.ID(release) {
		return ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		org, err := s.staffOrg(ctx, tx, staff)
		if err != nil {
			return err
		}
		if err := s.confirmed(ctx); err != nil {
			return err
		}
		rel := VaultRelease{ID: release, Org: org}
		err = tx.QueryRowContext(ctx, `SELECT vault_id,user_id FROM drive_vault_releases WHERE org_id=? AND release_id=?`, org, release).Scan(&rel.Vault, &rel.User)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return s.endRelease(ctx, tx, staff, rel, releaseRevoked)
	})
}

// ClosedVault is a workspace that stays closed after a restore, and who can be named for a release.
type ClosedVault struct {
	Vault     string   `json:"vault"`
	Workspace string   `json:"workspace,omitempty"`
	Members   bool     `json:"members_unconfirmed"` // else only its files are
	Managers  []string `json:"managers"`
}

// StaffVaultReleases are the organisation's closed workspaces and its releases, newest first.
func (s *Store) StaffVaultReleases(ctx context.Context, staff string) (closed []ClosedVault, releases []VaultRelease, err error) {
	err = s.readTransaction(ctx, func(tx *sql.Tx) error {
		closed, releases = []ClosedVault{}, []VaultRelease{}
		org, err := s.staffOrg(ctx, tx, staff)
		if err != nil {
			return err
		}
		ids, workspaces, members, err := vaultHeads(ctx, tx, org)
		if err != nil {
			return err
		}
		for i, id := range ids {
			restored, _, shut, err := closedMarks(ctx, tx, org, id)
			if err != nil {
				return err
			}
			if !shut {
				continue
			}
			v := ClosedVault{Vault: id, Workspace: workspaces[i], Members: restored != 0, Managers: []string{}}
			for _, m := range members[i] {
				if m.Role != vault.Manager {
					continue
				}
				switch err := closedManager(ctx, tx, m.User, id); {
				case err == nil:
					v.Managers = append(v.Managers, m.User)
				case !errors.Is(err, vault.ErrDenied) && !errors.Is(err, vault.ErrMissing) && !errors.Is(err, ErrOrgNotActive): // paused: nobody to name now
					return err
				}
			}
			closed = append(closed, v)
		}
		now, err := s.clockMS(ctx, tx)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT release_id,vault_id,user_id,staff,confirmed_by,reason,opened,until,ended,why FROM drive_vault_releases WHERE org_id=? ORDER BY opened DESC,release_id`, org)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var r VaultRelease
			if err := rows.Scan(&r.ID, &r.Vault, &r.User, &r.Staff, &r.ConfirmedBy, &r.Reason, &r.Opened, &r.Until, &r.Ended, &r.Why); err != nil {
				return err
			}
			if r.Ended == 0 && r.Until <= now {
				r.Ended, r.Why = r.Until, releaseExpired // nobody asked since
			}
			releases = append(releases, r)
		}
		return rows.Err()
	})
	return closed, releases, err
}

// SweepVaultReleases removes the releases that ended releaseKept ago.
func (s *Store) SweepVaultReleases(ctx context.Context) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		now, err := s.clockMS(ctx, tx)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM drive_vault_releases WHERE CASE WHEN ended=0 THEN until ELSE ended END<?`, now-releaseKept.Milliseconds())
		return err
	})
}
