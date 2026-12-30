package drive

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log"
	"regexp"
	"slices"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
)

// Public links (docs/PUBLIC-LINKS.md, whole-drive E2E 6 "Guest links A"): the owner's browser
// uploads a copy of a file it encrypted to a key that stays in the URL fragment. The server
// keeps only that ciphertext and the link's limits: no name, no file or vault ID, no digest.
// A link row is also its own upload session (publicUploads), so the resumable staging,
// claim and segment machinery of uploads.go carries the ciphertext.

// The owner's limits. The server enforces each; a client cannot extend them.
const (
	PublicDefaultDays      = 7
	PublicMaxDays          = 30
	PublicMaxDownloads     = 100
	PublicMonthlyBytes     = int64(20_000_000_000) // anonymous bytes per account per UTC month
	publicWarmUp           = 7 * 24 * time.Hour    // multi-tenant: after the org's first payment
	publicSuspension       = 30 * 24 * time.Hour   // strike 2
	strikeWindow           = 365 * 24 * time.Hour  // three strikes in twelve months
	publicReleasedKeptDays = 365
)

// ErrSharingOff refuses a new public link while the account may not create one.
var ErrSharingOff = fmt.Errorf("%w: public sharing is off", ErrDenied)

var publicUploads = uploadTables{"drive_public_links", "drive_public_link_segments"}

// publicLinksSchema is drive schema 47: the org mirror's first payment (KyIdentity's
// first_payment_completed_at, Unix seconds), public links with their staged segments, each
// account's monthly anonymous bytes, and copyright strikes.
func publicLinksSchema(d dialect) string {
	org := `org_id TEXT NOT NULL DEFAULT '` + DefaultOrg + `' REFERENCES drive_orgs(id)`
	ddl := `ALTER TABLE drive_orgs ADD COLUMN first_payment_completed_at BIGINT;
CREATE TABLE drive_public_links(id TEXT PRIMARY KEY,` + org + `,owner TEXT NOT NULL,size BIGINT NOT NULL CHECK(size>0),received BIGINT NOT NULL DEFAULT 0,completing BIGINT NOT NULL DEFAULT 0,upload_expires BIGINT NOT NULL,blob TEXT NOT NULL DEFAULT '',created BIGINT NOT NULL,expires BIGINT NOT NULL,max_downloads BIGINT NOT NULL CHECK(max_downloads BETWEEN 1 AND 100),downloads BIGINT NOT NULL DEFAULT 0,revoked_at BIGINT NOT NULL DEFAULT 0,revoked_by TEXT NOT NULL DEFAULT '',revoke_reason TEXT NOT NULL DEFAULT '',strike TEXT NOT NULL DEFAULT '',released BIGINT NOT NULL DEFAULT 0);
CREATE INDEX drive_public_links_owner ON drive_public_links(owner);
CREATE INDEX drive_public_links_org ON drive_public_links(org_id);
CREATE TABLE drive_public_link_segments(session TEXT NOT NULL REFERENCES drive_public_links(id) ON DELETE CASCADE,start BIGINT NOT NULL,path TEXT NOT NULL,size BIGINT NOT NULL,PRIMARY KEY(session,start));
CREATE TABLE drive_public_link_usage(` + org + `,owner TEXT NOT NULL,month TEXT NOT NULL,bytes BIGINT NOT NULL,PRIMARY KEY(owner,month));
CREATE TABLE drive_public_strikes(id TEXT PRIMARY KEY,` + org + `,account TEXT NOT NULL,notice TEXT NOT NULL,link TEXT NOT NULL DEFAULT '',step BIGINT NOT NULL CHECK(step BETWEEN 1 AND 3),created BIGINT NOT NULL,created_by TEXT NOT NULL,acknowledged BIGINT NOT NULL DEFAULT 0,removed_at BIGINT NOT NULL DEFAULT 0,removed_by TEXT NOT NULL DEFAULT '',removed_notice TEXT NOT NULL DEFAULT '');
CREATE INDEX drive_public_strikes_account ON drive_public_strikes(account);
`
	for _, table := range []string{"drive_public_links", "drive_public_link_usage", "drive_public_strikes"} {
		ddl += d.trigger(table+"_org_exists", "INSERT", table, "NOT EXISTS(SELECT 1 FROM drive_orgs WHERE id=NEW.org_id AND status!='deleted')", errOrg+" no such org")
		ddl += d.trigger(table+"_org_fixed", "UPDATE OF org_id", table, "NEW.org_id"+d.isNot()+"OLD.org_id", errOrg+" org_id is immutable")
	}
	return ddl
}

// PublicLink is a link as its owner and staff see it. RevokedBy and Strike are staff-only.
type PublicLink struct {
	ID           string `json:"id"`
	Status       string `json:"status"` // uploading, active, expired, exhausted, revoked
	Size         int64  `json:"size"`
	Received     int64  `json:"received"`
	Created      int64  `json:"created_at"`
	Expires      int64  `json:"expires_at"`
	MaxDownloads int64  `json:"max_downloads"`
	Downloads    int64  `json:"downloads"`
	RevokedAt    int64  `json:"revoked_at,omitempty"`
	RevokeReason string `json:"revoke_reason,omitempty"` // owner, takedown, strike, credentials
	RevokedBy    string `json:"revoked_by,omitempty"`
	Strike       string `json:"strike,omitempty"`
}

// Strike is a recorded copyright strike.
type Strike struct {
	ID            string `json:"id"`
	Account       string `json:"account,omitempty"`
	Notice        string `json:"notice"`
	Link          string `json:"link,omitempty"`
	Step          int64  `json:"step"`
	Created       int64  `json:"created_at"`
	CreatedBy     string `json:"created_by,omitempty"`
	Acknowledged  bool   `json:"acknowledged"`
	RemovedAt     int64  `json:"removed_at,omitempty"`
	RemovedBy     string `json:"removed_by,omitempty"`
	RemovedNotice string `json:"removed_notice,omitempty"`
}

// PublicStatus says whether an account may create a public link now and, if not, why:
// payment_required (multi-tenant org with no recorded first payment), warm_up (until),
// suspended (strike 2, until) or closed (strike 3). Warnings are unacknowledged strikes.
type PublicStatus struct {
	Allowed  bool     `json:"allowed"`
	Reason   string   `json:"reason,omitempty"`
	Until    int64    `json:"until,omitempty"`
	Warnings []Strike `json:"warnings"`
}

var (
	publicIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{22}$`)
	noticePattern   = regexp.MustCompile(`^[A-Za-z0-9._:/#-]{1,128}$`)
)

// ValidPublicID reports whether id has the shape of a link ID (128 random bits, base64url).
func ValidPublicID(id string) bool { return publicIDPattern.MatchString(id) }

// publicLive is true while link l can be downloaded at Unix time ?now (its one placeholder,
// bound first by every caller): uploaded, not revoked or released, unexpired, under its
// download limit, and its owner an active principal in a served org.
func publicLive(l string) string {
	return publicUsable(l) + ` AND ` + activePrincipal(l+".owner")
}

// publicUsable is publicLive without its owner test: the link's own state.
func publicUsable(l string) string {
	return l + `.blob<>'' AND ` + l + `.revoked_at=0 AND ` + l + `.released=0 AND ` + l + `.expires>? AND ` + l + `.downloads<` + l + `.max_downloads`
}

// publicHeld is true while link l would be live (publicLive) but for a hold of its owner's org
// (cellHolds): the owner active, the org active and enabled as last read, and held. Same
// placeholder as publicLive.
func publicHeld(l string) string {
	return publicUsable(l) + ` AND EXISTS(SELECT 1 FROM users hu JOIN drive_orgs ho ON ho.id=hu.org_id WHERE hu.id=` + l + `.owner AND hu.status='active' AND ho.status='active' AND ho.enabled=1 AND (` + cellServing("ho") + `) AND ` + cellHolds("ho") + `)`
}

// publicHeldOr is ErrHeld for link id when only a hold of its org (publicHeld) keeps it from
// being downloaded at now, its owner's monthly bytes included: such a link is unavailable,
// not gone, and a recipient is told to try again. Any other link, a revoked, expired, used-up
// or unfinished one included, is refusal, as without a hold, so a hold tells a recipient no
// more than a live answer would. Read it in the transaction that read the refusal.
func publicHeldOr(ctx context.Context, q queryer, id string, now time.Time, refusal error) error {
	var held bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM drive_public_links l WHERE `+publicHeld("l")+` AND l.id=? AND l.org_id IS NOT NULL
AND l.size+COALESCE((SELECT bytes FROM drive_public_link_usage u WHERE u.owner=l.owner AND u.org_id=l.org_id AND u.month=?),0)<=?)`, now.Unix(), id, month(now), PublicMonthlyBytes).Scan(&held); err != nil {
		return err
	}
	if held {
		return ErrHeld
	}
	return refusal
}

func month(t time.Time) string { return t.UTC().Format("2006-01") }

// sharingOff is why user (in org) may not create a public link at now, or "".
func (s *Store) sharingOff(ctx context.Context, q queryer, user, org string, now time.Time) (reason string, until int64, err error) {
	var closed int
	var suspended sql.NullInt64
	if err = q.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM drive_public_strikes WHERE account=?1 AND org_id=?2 AND removed_at=0 AND step=3),(SELECT MAX(created) FROM drive_public_strikes WHERE account=?1 AND org_id=?2 AND removed_at=0 AND step=2)`, user, org).Scan(&closed, &suspended); err != nil {
		return "", 0, err
	}
	if closed > 0 {
		return "closed", 0, nil
	}
	if suspended.Valid && suspended.Int64+int64(publicSuspension/time.Second) > now.Unix() {
		return "suspended", suspended.Int64 + int64(publicSuspension/time.Second), nil
	}
	if !s.Multi() {
		return "", 0, nil
	}
	// Fail closed: no recorded first payment, no public links (KyIdentity must publish it).
	var paid sql.NullInt64
	if err = q.QueryRowContext(ctx, `SELECT first_payment_completed_at FROM drive_orgs WHERE id=?`, org).Scan(&paid); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", 0, err
	}
	if !paid.Valid {
		return "payment_required", 0, nil
	}
	if open := paid.Int64 + int64(publicWarmUp/time.Second); open > now.Unix() {
		return "warm_up", open, nil
	}
	return "", 0, nil
}

// OrgDates is what KyIdentity's org list says beside suitedir.Org: the first payments, and when an org
// that waits for its deletion is deleted (Unix seconds; only while its members may still export).
type OrgDates struct {
	Paid    FirstPayments
	Deleted map[string]int64
}

// FirstPayments is the Unix second of each org's first completed payment, 0 for an org that has
// none. An org KyIdentity told nothing about is missing.
type FirstPayments map[string]int64

// firstPaymentsRead is the server_settings key set once the payments of all orgs were read
// (RecordFirstPayments). A poll that lists an org without its state clears it (applyOrgs).
const firstPaymentsRead = "first_payments_read"

// FirstPaymentsRead reports whether the payments of all orgs were read.
func (s *Store) FirstPaymentsRead(ctx context.Context) (bool, error) {
	var done bool
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM server_settings WHERE key=?)`, firstPaymentsRead).Scan(&done)
	return done, err
}

// RecordFirstPayments records the payments of orgs, all that KyIdentity lists. Only an answer with
// the state of each of them ends the reading; until then it is repeated.
func (s *Store) RecordFirstPayments(ctx context.Context, orgs []string, paid FirstPayments) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		all := true
		for _, org := range orgs {
			known, err := paid.record(ctx, tx, org)
			if err != nil {
				return err
			}
			all = all && known
		}
		if !all || len(orgs) == 0 {
			return nil
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO server_settings(key,value,updated_at) VALUES(?,'1',?) ON CONFLICT(key) DO NOTHING`, firstPaymentsRead, time.Now().UTC())
		return err
	})
}

// record stores org's payment, if it has one, and reports whether KyIdentity told its state. The
// payment has happened: a second later than now is only this server's slower clock.
func (p FirstPayments) record(ctx context.Context, tx *sql.Tx, org string) (known bool, err error) {
	at, known := p[org]
	if at > 0 {
		err = recordFirstPayment(ctx, tx, org, min(at, time.Now().Unix()))
	}
	return known, err
}

// RecordFirstPayment mirrors KyIdentity's first_payment_completed_at for org: write-once, a
// positive Unix second no later than now. Multi-tenant only. The org poll records what
// KyIdentity lists with the org itself (applyOrgs).
func (s *Store) RecordFirstPayment(ctx context.Context, org string, at int64) error {
	if !s.Multi() {
		return ErrNotFound
	}
	if at <= 0 || at > time.Now().Unix() {
		return ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx) error { return recordFirstPayment(ctx, tx, org, at) })
}

func recordFirstPayment(ctx context.Context, tx *sql.Tx, org string, at int64) error {
	_, err := tx.ExecContext(ctx, `UPDATE drive_orgs SET first_payment_completed_at=? WHERE id=? AND first_payment_completed_at IS NULL AND seeded=0`, at, org)
	return err
}

// PublicSharing is user's PublicStatus.
func (s *Store) PublicSharing(ctx context.Context, user string) (PublicStatus, error) {
	st := PublicStatus{Warnings: []Strike{}}
	org, err := s.UserOrg(ctx, user)
	if err != nil {
		return st, err
	}
	if st.Reason, st.Until, err = s.sharingOff(ctx, s.db, user, org, time.Now()); err != nil {
		return st, err
	}
	st.Allowed = st.Reason == ""
	all, err := strikes(ctx, s.db, user, org)
	for _, k := range all {
		if !k.Acknowledged && k.RemovedAt == 0 {
			k.CreatedBy, k.Account = "", ""
			st.Warnings = append(st.Warnings, k)
		}
	}
	return st, err
}

// CreatePublicLink opens a public link of size ciphertext bytes (at most max) that lives days
// (1 to PublicMaxDays) and serves maxDownloads (1 to PublicMaxDownloads) downloads once its
// upload completes. The size counts against the owner's My files quota (single-tenant) or
// org pool (multi-tenant) from now until the link's blob is released.
func (s *Store) CreatePublicLink(ctx context.Context, user string, size int64, days, maxDownloads int, max int64) (PublicLink, error) {
	if _, service := ctx.Value(serviceAccessKey{}).(ServiceAccess); service || narrowed(ctx) {
		return PublicLink{}, ErrDenied
	}
	if days < 1 || days > PublicMaxDays || maxDownloads < 1 || maxDownloads > PublicMaxDownloads || size < 1 {
		return PublicLink{}, ErrInvalid
	}
	if size > max {
		return PublicLink{}, ErrTooLarge
	}
	raw := make([]byte, 16)
	rand.Read(raw)
	now := time.Now()
	l := PublicLink{ID: base64.RawURLEncoding.EncodeToString(raw), Status: "uploading", Size: size, Created: now.Unix(),
		Expires: now.Add(time.Duration(days) * 24 * time.Hour).Unix(), MaxDownloads: int64(maxDownloads)}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := s.liveLogin(ctx, tx); err != nil {
			return err
		}
		mine, err := ensurePersonal(ctx, tx, user) // also requires an active principal
		if err != nil {
			return err
		}
		var org string
		if err := tx.QueryRowContext(ctx, `SELECT org_id FROM users WHERE id=?`, user).Scan(&org); err != nil {
			return err
		}
		if reason, _, err := s.sharingOff(ctx, tx, user, org, now); err != nil || reason != "" {
			if err == nil {
				err = fmt.Errorf("%w (%s)", ErrSharingOff, reason)
			}
			return err
		}
		var open int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_public_links WHERE owner=? AND org_id=? AND blob='' AND released=0`, user, org).Scan(&open); err != nil {
			return err
		}
		if open >= uploadsPerUser {
			return ErrUploadSessions
		}
		// Ciphertext only, so an encrypted My files (which refuses plaintext) carries it too.
		if err := quotaFits(ctx, tx, mine, size, true, s.pg, false, true); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_public_links(id,org_id,owner,size,upload_expires,created,expires,max_downloads) VALUES(?,?,?,?,?,?,?,?)`,
			l.ID, org, user, size, now.Add(uploadTTL).Unix(), l.Created, l.Expires, maxDownloads); err != nil {
			return err
		}
		return event(ctx, tx, user, "public_link.created", fmt.Sprintf("%s size=%d days=%d max_downloads=%d", l.ID, size, days, maxDownloads))
	})
	return l, err
}

const publicColumns = `id,size,received,created,expires,max_downloads,downloads,revoked_at,revoke_reason,revoked_by,strike,blob`

// scanPublic reads one row of publicColumns, then whatever columns the caller selects after them.
func scanPublic(row interface{ Scan(...any) error }, now int64, more ...any) (PublicLink, error) {
	var l PublicLink
	var blob string
	err := row.Scan(append([]any{&l.ID, &l.Size, &l.Received, &l.Created, &l.Expires, &l.MaxDownloads, &l.Downloads, &l.RevokedAt, &l.RevokeReason, &l.RevokedBy, &l.Strike, &blob}, more...)...)
	switch {
	case l.RevokedAt > 0:
		l.Status = "revoked"
	case l.Expires <= now:
		l.Status = "expired"
	case blob == "":
		l.Status = "uploading"
	case l.Downloads >= l.MaxDownloads:
		l.Status = "exhausted"
	default:
		l.Status = "active"
	}
	return l, err
}

func publicLinks(ctx context.Context, db *sql.DB, account, org string) ([]PublicLink, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+publicColumns+` FROM drive_public_links WHERE owner=? AND org_id=? ORDER BY created DESC,id`, account, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out, now := []PublicLink{}, time.Now().Unix()
	for rows.Next() {
		l, err := scanPublic(rows, now)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// PublicLinks lists user's own links, newest first, without staff-only fields.
func (s *Store) PublicLinks(ctx context.Context, user string) ([]PublicLink, error) {
	org, err := s.UserOrg(ctx, user)
	if err != nil {
		return nil, err
	}
	out, err := publicLinks(ctx, s.db, user, org)
	for i := range out {
		out[i].RevokedBy, out[i].Strike = "", ""
	}
	return out, err
}

// publicUpload is user's own link id while its upload is open.
func (s *Store) publicUpload(ctx context.Context, user, id string) (PublicLink, error) {
	l := PublicLink{ID: id, Status: "uploading"}
	err := s.db.QueryRowContext(ctx, `SELECT size,received,created,expires,max_downloads FROM drive_public_links WHERE id=? AND owner=? AND org_id=`+userOrg("?")+` AND blob='' AND revoked_at=0 AND released=0 AND upload_expires>?`,
		id, user, user, time.Now().Unix()).Scan(&l.Size, &l.Received, &l.Created, &l.Expires, &l.MaxDownloads)
	if errors.Is(err, sql.ErrNoRows) {
		return l, ErrNotFound
	}
	return l, err
}

// PublicLinkUpload is the upload state of user's link id (ErrNotFound once complete or gone).
func (s *Store) PublicLinkUpload(ctx context.Context, user, id string) (PublicLink, error) {
	return s.publicUpload(ctx, user, id)
}

// AppendPublicLink seals exactly length bytes at offset start, which must be the received count.
func (s *Store) AppendPublicLink(ctx context.Context, staging objects.Tree, user, id string, start, length int64, r io.Reader) (PublicLink, error) {
	l, err := s.publicUpload(ctx, user, id)
	if err != nil {
		return l, err
	}
	if start != l.Received {
		return l, ErrConflict
	}
	if length < 1 || length > l.Size-start {
		return l, ErrInvalid
	}
	k, err := s.UserKeys(ctx, user)
	if err != nil {
		return l, err
	}
	if err = s.appendSegment(ctx, publicUploads, staging, k, user, id, start, length, r); err != nil {
		return l, err
	}
	l.Received += length
	return l, nil
}

// linkSaved is settle's question about the completion of link id with blob.
func linkSaved(id, blob string) func(context.Context, *sql.Tx) (bool, bool, error) {
	return func(ctx context.Context, tx *sql.Tx) (saved, known bool, err error) {
		var named string
		err = tx.QueryRowContext(ctx, `SELECT blob FROM drive_public_links WHERE id=? FOR UPDATE`, id).Scan(&named)
		if errors.Is(err, sql.ErrNoRows) {
			return false, true, nil // gone since, with its blob
		}
		return named == blob, true, err
	}
}

// CompletePublicLink seals the staged ciphertext as the link's blob and opens the link. Like
// CompleteUpload it waits for a completion lease, then ignores cancellation.
func (s *Store) CompletePublicLink(ctx context.Context, staging objects.Tree, blobs objects.Store, user, id string) (PublicLink, error) {
	lookup, stop := s.admissionLookup(ctx)
	defer stop()
	l, err := s.publicUpload(lookup, user, id)
	if errors.Is(err, ErrNotFound) {
		// Sent again after a lost answer: for uploadTTL, an open link answers as its first completion did.
		err = s.db.QueryRowContext(lookup, `SELECT size,created,expires,max_downloads FROM drive_public_links WHERE id=? AND owner=? AND org_id=`+userOrg("?")+` AND blob<>'' AND revoked_at=0 AND released=0 AND upload_expires>?`,
			id, user, user, time.Now().Unix()).Scan(&l.Size, &l.Created, &l.Expires, &l.MaxDownloads)
		if err == nil {
			l.Received, l.Status = l.Size, "active"
			return l, nil
		}
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrNotFound
		}
	}
	if err != nil {
		return l, admissionLookupErr(lookup, err)
	}
	if l.Received != l.Size {
		return l, fmt.Errorf("%w: upload incomplete", ErrConflict)
	}
	k, err := s.UserKeys(lookup, user)
	if err != nil {
		return l, admissionLookupErr(lookup, err)
	}
	ctx, admitted, _, err := s.admit(ctx, k.org, id, l.Size)
	if err != nil {
		return l, err
	}
	defer admitted()
	release, err := s.claimIn(ctx, publicUploads, user, id, completionClaim/3)
	if err != nil {
		return l, err
	}
	done := false
	defer func() { release(done) }()
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(s.readSegments(ctx, publicUploads, pw, staging, k, id)) }()
	v, err := writeBlob(ctx, blobs, k, pr, l.Size)
	pr.Close()
	if err == nil && v.Size != l.Size {
		err = fmt.Errorf("%w: staged %d bytes, expected %d", ErrInvalid, v.Size, l.Size)
		DiscardUnsaved(ctx, objects.Scope(blobs, k.org), v.Blob, err)
	}
	if err != nil {
		return l, err
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		// As when it was created: from here on the link serves. After a sign-in that ended meanwhile
		// the upload waits for its owner to sign in again.
		if err := s.liveLogin(ctx, tx); err != nil {
			return err
		}
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT `+activePrincipal("?"), user).Scan(&active); err != nil || !active {
			return cmp.Or(err, ErrDenied)
		}
		n, err := rowsAffected(tx.ExecContext(ctx, `UPDATE drive_public_links SET blob=?,completing=0,upload_expires=? WHERE id=? AND owner=? AND org_id=`+userOrg("?")+` AND blob='' AND revoked_at=0 AND released=0`, v.Blob, time.Now().Add(uploadTTL).Unix(), id, user, user))
		if err != nil || n != 1 {
			if err == nil {
				err = fmt.Errorf("%w: link revoked or completed", ErrConflict)
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_public_link_segments WHERE session=?`, id); err != nil {
			return err
		}
		return event(ctx, tx, user, "public_link.uploaded", id)
	})
	err = s.settle(ctx, err, linkSaved(id, v.Blob))
	if err != nil {
		DiscardUnsaved(ctx, objects.Scope(blobs, k.org), v.Blob, err)
		return l, err
	}
	done = true
	cleanup, cancel := completionCleanup(ctx)
	defer cancel()
	if err := objects.ScopeTree(staging, k.org).RemoveAll(cleanup, id); err != nil {
		log.Printf("public link %s: uploaded, cleanup failed: %s", id, qmark.LogText(err))
	}
	l.Received, l.Status = l.Size, "active"
	return l, nil
}

// RevokePublicLink revokes user's own link id. Its blob goes at the next sweep.
func (s *Store) RevokePublicLink(ctx context.Context, user, id string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		n, err := rowsAffected(tx.ExecContext(ctx, `UPDATE drive_public_links SET revoked_at=?,revoked_by=?,revoke_reason='owner' WHERE id=? AND owner=? AND org_id=`+userOrg("?")+` AND revoked_at=0 AND released=0`, time.Now().Unix(), user, id, user, user))
		if err := exactlyOne(n, err); err != nil {
			return err
		}
		return event(ctx, tx, user, "public_link.revoked", id)
	})
}

// AcknowledgeStrike marks user's own strike warning seen.
func (s *Store) AcknowledgeStrike(ctx context.Context, user, id string) error {
	return exactlyOne(rowsAffected(s.db.ExecContext(ctx, `UPDATE drive_public_strikes SET acknowledged=1 WHERE id=? AND account=? AND org_id=`+userOrg("?"), id, user, user)))
}

// PublicLinkInfo is a live link's ciphertext size and expiry. Every unusable link, its
// owner's spent monthly bytes included, is ErrNotFound.
func (s *Store) PublicLinkInfo(ctx context.Context, id string) (size, expires int64, err error) {
	now := time.Now()
	// The link and the hold from one snapshot: a hold that ends between two reads never
	// answers a link that works as gone.
	err = s.readTransaction(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT l.size,l.expires FROM drive_public_links l WHERE `+publicLive("l")+` AND l.id=? AND l.org_id IS NOT NULL
AND l.size+COALESCE((SELECT bytes FROM drive_public_link_usage u WHERE u.owner=l.owner AND u.org_id=l.org_id AND u.month=?),0)<=?`, now.Unix(), id, month(now), PublicMonthlyBytes).Scan(&size, &expires)
		if errors.Is(err, sql.ErrNoRows) {
			return publicHeldOr(ctx, tx, id, now, ErrNotFound)
		}
		return err
	})
	return size, expires, err
}

// OpenPublicLink opens a live link's ciphertext for one anonymous download. It counts the
// download and reserves the whole size against the owner's monthly bytes before returning;
// a download that would pass PublicMonthlyBytes is ErrNotFound.
func (s *Store) OpenPublicLink(ctx context.Context, blobs objects.Store, id string) (io.ReadSeekCloser, int64, error) {
	now := time.Now()
	var org, owner, blob string
	var size int64
	err := s.readTransaction(ctx, func(tx *sql.Tx) error {
		err := tx.QueryRowContext(ctx, `SELECT l.org_id,l.owner,l.blob,l.size FROM drive_public_links l WHERE `+publicLive("l")+` AND l.id=?`, now.Unix(), id).Scan(&org, &owner, &blob, &size)
		if errors.Is(err, sql.ErrNoRows) {
			return publicHeldOr(ctx, tx, id, now, ErrNotFound)
		}
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	s.pauseAt("public-open")
	k, err := s.keysOf(ctx, s.db, "CAST(? AS TEXT)", org)
	if err != nil {
		return nil, 0, err
	}
	r, err := OpenBlob(blobs, blob, k, true, size)
	if err != nil {
		return nil, 0, err
	}
	if size > PublicMonthlyBytes {
		r.Close()
		return nil, 0, ErrNotFound
	}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		// The row's limits sit in the outer WHERE too, so they hold at any isolation level:
		// PostgreSQL rechecks a waiting UPDATE's own WHERE against the new row, not its subquery.
		// A hold that began since the read is still a hold, read in this transaction.
		if err := exactlyOne(rowsAffected(tx.ExecContext(ctx, `UPDATE drive_public_links SET downloads=downloads+1 WHERE downloads<max_downloads AND revoked_at=0 AND released=0 AND id IN (SELECT l.id FROM drive_public_links l WHERE `+publicLive("l")+` AND l.id=? AND l.org_id=?)`, now.Unix(), id, org))); errors.Is(err, ErrNotFound) {
			return publicHeldOr(ctx, tx, id, now, ErrNotFound)
		} else if err != nil {
			return err
		}
		// One conditional statement reserves the bytes, so the cap holds at any isolation level.
		return exactlyOne(rowsAffected(tx.ExecContext(ctx, `INSERT INTO drive_public_link_usage(org_id,owner,month,bytes) VALUES(?,?,?,?) ON CONFLICT(owner,month) DO UPDATE SET bytes=drive_public_link_usage.bytes+excluded.bytes WHERE drive_public_link_usage.bytes+excluded.bytes<=?`, org, owner, month(now), size, PublicMonthlyBytes)))
	})
	if err != nil {
		r.Close()
		return nil, 0, err
	}
	return r, size, nil
}

// staffTarget checks that staff administers the org staff act in (WithOrg; their own on a
// single-tenant drive) and that account, or link's owner when account is empty, is in it,
// with link (when named) one of its links. Anything elsewhere is ErrNotFound.
func staffTarget(ctx context.Context, q queryer, staff, account, link string) (string, string, error) {
	if err := admin(ctx, q, staff); err != nil {
		return "", "", err
	}
	org, err := adminOrg(ctx, q, staff)
	if err != nil {
		return "", "", err
	}
	if account == "" && link == "" {
		return "", "", ErrInvalid
	}
	var n int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_public_links WHERE id=? AND org_id=? AND (owner=? OR ?='')`, link, org, account, account).Scan(&n); err != nil {
		return "", "", err
	}
	if link != "" && n != 1 {
		return "", "", ErrNotFound
	}
	if account == "" {
		if err := q.QueryRowContext(ctx, `SELECT owner FROM drive_public_links WHERE id=? AND org_id=?`, link, org).Scan(&account); err != nil {
			return "", "", err
		}
	}
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE id=? AND org_id=?`, account, org).Scan(&n); err != nil {
		return "", "", err
	}
	if n != 1 {
		return "", "", ErrNotFound
	}
	return account, org, nil
}

// StaffPublicLinks lists account's links with staff-only fields.
func (s *Store) StaffPublicLinks(ctx context.Context, staff, account string) ([]PublicLink, error) {
	account, org, err := staffTarget(ctx, s.db, staff, account, "")
	if err != nil {
		return nil, err
	}
	return publicLinks(ctx, s.db, account, org)
}

// StaffLink is a link found by its ID alone, with the org and account it belongs to.
type StaffLink struct {
	PublicLink
	Org   string `json:"org_id"`
	Owner string `json:"owner"`
}

// StaffPublicLink finds link id in whichever org holds it, for a report that names only the link.
// The read is audited in that org, in the transaction that finds it: no audit, no answer. A
// deleted org's link is ErrNotFound, since staff can't act in that org any more; a held one's is
// found, as by every staff read (OrgSelectable).
func (s *Store) StaffPublicLink(ctx context.Context, staff, id string) (StaffLink, error) {
	var out StaffLink
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		out = StaffLink{}
		if err := admin(ctx, tx, staff); err != nil {
			return err
		}
		if !ValidPublicID(id) {
			return ErrNotFound
		}
		var err error
		out.PublicLink, err = scanPublic(tx.QueryRowContext(ctx, `SELECT `+publicColumns+`,org_id,owner FROM drive_public_links WHERE id=? AND EXISTS(SELECT 1 FROM drive_orgs o WHERE o.id=drive_public_links.org_id AND o.status!='deleted')`, id), time.Now().Unix(), &out.Org, &out.Owner)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return event(WithOrg(ctx, out.Org), tx, staff, "staff.read", "GET /api/staff/public-links/{id} link="+id)
	})
	if err != nil {
		return StaffLink{}, err
	}
	return out, nil
}

func strikes(ctx context.Context, db *sql.DB, account, org string) ([]Strike, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,account,notice,link,step,created,created_by,acknowledged,removed_at,removed_by,removed_notice FROM drive_public_strikes WHERE account=? AND org_id=? ORDER BY created,id`, account, org)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Strike{}
	for rows.Next() {
		var k Strike
		var ack int64
		if err := rows.Scan(&k.ID, &k.Account, &k.Notice, &k.Link, &k.Step, &k.Created, &k.CreatedBy, &ack, &k.RemovedAt, &k.RemovedBy, &k.RemovedNotice); err != nil {
			return nil, err
		}
		k.Acknowledged = ack == 1
		out = append(out, k)
	}
	return out, rows.Err()
}

// Strikes lists account's strikes, removed ones included.
func (s *Store) Strikes(ctx context.Context, staff, account string) ([]Strike, error) {
	account, org, err := staffTarget(ctx, s.db, staff, account, "")
	if err != nil {
		return nil, err
	}
	return strikes(ctx, s.db, account, org)
}

// revokeAll revokes account's unrevoked links in org (uploads included) for reason.
func revokeAll(ctx context.Context, tx *sql.Tx, staff, account, org, reason, strike string) (int64, error) {
	return rowsAffected(tx.ExecContext(ctx, `UPDATE drive_public_links SET revoked_at=?,revoked_by=?,revoke_reason=?,strike=? WHERE owner=? AND org_id=? AND revoked_at=0 AND released=0`, time.Now().Unix(), staff, reason, strike, account, org))
}

// TakeDown revokes, for copyright notice, one link (link set; account may be empty) or all of
// account's links.
func (s *Store) TakeDown(ctx context.Context, staff, account, link, notice string) (int64, error) {
	if !noticePattern.MatchString(notice) {
		return 0, ErrInvalid
	}
	var n int64
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		n = 0
		account, org, err := staffTarget(ctx, tx, staff, account, link)
		if err != nil {
			return err
		}
		if err := s.confirmed(ctx); err != nil {
			return err
		}
		// A link a strike already revoked takes the takedown too, so a counter-notice for that
		// strike (RestoreStrike matches strike) cannot bring it back.
		target, arg := "owner=?", account
		if link == "" {
			n, err = revokeAll(ctx, tx, staff, account, org, "takedown", "")
		} else {
			target, arg = "id=?", link
			n, err = rowsAffected(tx.ExecContext(ctx, `UPDATE drive_public_links SET revoked_at=?,revoked_by=?,revoke_reason='takedown' WHERE id=? AND org_id=? AND revoked_at=0 AND released=0`, time.Now().Unix(), staff, link, org))
		}
		if err != nil {
			return err
		}
		struck, err := rowsAffected(tx.ExecContext(ctx, `UPDATE drive_public_links SET revoked_by=?,revoke_reason='takedown',strike='' WHERE `+target+` AND org_id=? AND revoked_at>0 AND strike<>'' AND released=0`, staff, arg, org))
		if err != nil {
			return err
		}
		n += struck
		return event(WithOrg(ctx, org), tx, staff, "public_link.takedown", fmt.Sprintf("account=%s link=%s notice=%s revoked=%d", account, link, notice, n))
	})
	return n, err
}

// RecordStrike records a copyright strike against account (or link's owner) for notice (and
// link, when named)
// and applies the repeat-infringer policy: strikes in the last twelve months that no
// counter-notice removed set the step. 1 revokes the named link and warns the account; 2
// revokes every link and turns public sharing off for 30 days; 3 revokes every link, turns it
// off for good and closes the account: deactivated here on a single-tenant drive, an audited
// account.close_required event for KyIdentity on a multi-tenant one.
func (s *Store) RecordStrike(ctx context.Context, staff, account, link, notice string) (Strike, error) {
	k := Strike{Account: account, Notice: notice, Link: link, CreatedBy: staff}
	if !noticePattern.MatchString(notice) || link != "" && !ValidPublicID(link) {
		return k, ErrInvalid
	}
	raw := make([]byte, 16)
	rand.Read(raw)
	k.ID = base64.RawURLEncoding.EncodeToString(raw)
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		k.Account = account
		account, org, err := staffTarget(ctx, tx, staff, account, link)
		if err != nil {
			return err
		}
		if err := s.confirmed(ctx); err != nil {
			return err
		}
		k.Account = account
		ctx := WithOrg(ctx, org)
		now := time.Now()
		k.Created = now.Unix()
		var prior int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_public_strikes WHERE account=? AND org_id=? AND removed_at=0 AND created>?`, account, org, now.Add(-strikeWindow).Unix()).Scan(&prior); err != nil {
			return err
		}
		k.Step = min(prior+1, 3)
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_public_strikes(id,org_id,account,notice,link,step,created,created_by) VALUES(?,?,?,?,?,?,?,?)`, k.ID, org, account, notice, link, k.Step, k.Created, staff); err != nil {
			return err
		}
		var revoked int64
		if k.Step == 1 && link != "" {
			revoked, err = rowsAffected(tx.ExecContext(ctx, `UPDATE drive_public_links SET revoked_at=?,revoked_by=?,revoke_reason='strike',strike=? WHERE id=? AND org_id=? AND revoked_at=0 AND released=0`, k.Created, staff, k.ID, link, org))
		} else if k.Step > 1 {
			revoked, err = revokeAll(ctx, tx, staff, account, org, "strike", k.ID)
		}
		if err != nil {
			return err
		}
		if err := event(ctx, tx, staff, "public_link.strike", fmt.Sprintf("account=%s strike=%s step=%d link=%s notice=%s revoked=%d", account, k.ID, k.Step, link, notice, revoked)); err != nil {
			return err
		}
		if k.Step < 3 {
			return nil
		}
		if s.Multi() {
			// KyDrive cannot close a KyIdentity account: KyIdentity acts on this event.
			return event(ctx, tx, staff, "account.close_required", fmt.Sprintf("account=%s strike=%s notice=%s", account, k.ID, notice))
		}
		if err := s.DropOldWipes(ctx, tx, account, AllWipes); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET status='inactive' WHERE id=? AND org_id=?`, account, org); err != nil {
			return err
		}
		for _, q := range []string{`DELETE FROM sessions WHERE user_id=?`, `DELETE FROM mfa_challenges WHERE user_id=?`} {
			if _, err := tx.ExecContext(ctx, q, account); err != nil {
				return err
			}
		}
		if err := s.RevokeUserCredentials(ctx, tx, account); err != nil {
			return err
		}
		return event(ctx, tx, staff, "account.closed", fmt.Sprintf("account=%s strike=%s notice=%s", account, k.ID, notice))
	})
	return k, err
}

// RestoreStrike removes strike id after a valid counter-notice and, unless another strike
// still keeps the account's sharing off, restores the unexpired links that strike revoked.
// A single-tenant account closed by it stays deactivated until an administrator reactivates
// it.
func (s *Store) RestoreStrike(ctx context.Context, staff, id, notice string) (int64, error) {
	if !noticePattern.MatchString(notice) {
		return 0, ErrInvalid
	}
	var restored int64
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		restored = 0
		if err := admin(ctx, tx, staff); err != nil {
			return err
		}
		if err := s.confirmed(ctx); err != nil {
			return err
		}
		org, err := adminOrg(ctx, tx, staff)
		if err != nil {
			return err
		}
		ctx := WithOrg(ctx, org)
		var account string
		err = tx.QueryRowContext(ctx, `SELECT account FROM drive_public_strikes WHERE id=? AND org_id=? AND removed_at=0`, id, org).Scan(&account)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		now := time.Now()
		if _, err := tx.ExecContext(ctx, `UPDATE drive_public_strikes SET removed_at=?,removed_by=?,removed_notice=? WHERE id=? AND org_id=?`, now.Unix(), staff, notice, id, org); err != nil {
			return err
		}
		reason, _, err := s.sharingOff(ctx, tx, account, org, now)
		if err != nil {
			return err
		}
		if reason != "closed" && reason != "suspended" {
			if restored, err = rowsAffected(tx.ExecContext(ctx, `UPDATE drive_public_links SET revoked_at=0,revoked_by='',revoke_reason='',strike='' WHERE strike=? AND org_id=? AND revoked_at>0 AND released=0 AND expires>?`, id, org, now.Unix())); err != nil {
				return err
			}
		}
		return event(ctx, tx, staff, "public_link.strike_removed", fmt.Sprintf("account=%s strike=%s notice=%s restored=%d", account, id, notice, restored))
	})
	return restored, err
}

// SweepPublicLinks drops uploads that expired or were revoked before completing, with their
// staging, and releases the blobs of links that expired, ran out of downloads or were revoked
// other than by a strike (a strike's stay until expiry, so a counter-notice can restore them).
// A released link stops counting against quota; its row stays a year for the owner and staff.
// It returns the blobs to remove.
func (s *Store) SweepPublicLinks(ctx context.Context, staging objects.Tree) ([]OrgBlob, error) {
	now := time.Now().Unix()
	claim := now - int64(completionClaim/time.Second)
	var errs []error
	drops, err := column(ctx, s.db, `SELECT id FROM drive_public_links WHERE blob='' AND (upload_expires<=? OR revoked_at>0) AND completing<?`, now, claim)
	if err != nil {
		return nil, err
	}
	for _, id := range drops {
		errs = append(errs, s.dropIn(ctx, publicUploads, staging, id, func(tx *sql.Tx) error {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_public_links WHERE id=? AND blob='' AND (upload_expires<=? OR revoked_at>0) AND completing<?`, id, now, claim).Scan(&n); err != nil {
				return err
			}
			if n != 1 {
				return errGone
			}
			return nil
		}))
	}
	const due = `blob<>'' AND released=0 AND (expires<=?1 OR downloads>=max_downloads OR (revoked_at>0 AND strike=''))`
	rows, err := s.db.QueryContext(ctx, `SELECT id,org_id,blob FROM drive_public_links WHERE `+due, now)
	if err != nil {
		return nil, errors.Join(append(errs, err)...)
	}
	var cands [][3]string
	for rows.Next() {
		var c [3]string
		if err := rows.Scan(&c[0], &c[1], &c[2]); err != nil {
			rows.Close()
			return nil, err
		}
		cands = append(cands, c)
	}
	rows.Close()
	var blobs []OrgBlob
	for _, c := range cands {
		n, err := rowsAffected(s.db.ExecContext(ctx, `UPDATE drive_public_links SET released=1 WHERE id=?2 AND `+due, now, c[0]))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if n == 1 {
			blobs = append(blobs, OrgBlob{c[1], c[2]})
		}
	}
	old := time.Now().AddDate(0, 0, -publicReleasedKeptDays)
	for _, q := range []struct {
		sql string
		arg any
	}{
		{`DELETE FROM drive_public_links WHERE released=1 AND expires<?`, old.Unix()},
		{`DELETE FROM drive_public_link_usage WHERE month<?`, month(time.Now().AddDate(0, -2, 0))},
	} {
		if _, err := s.db.ExecContext(ctx, q.sql, q.arg); err != nil {
			errs = append(errs, err)
		}
	}
	errs = slices.DeleteFunc(errs, func(err error) bool { return errors.Is(err, errGone) })
	return blobs, errors.Join(errs...)
}

// errGone marks a sweep candidate a concurrent change already handled.
var errGone = errors.New("public link changed meanwhile")

// exactlyOne is err, or ErrNotFound when the statement did not change exactly one row.
func exactlyOne(n int64, err error) error {
	if err == nil && n != 1 {
		return ErrNotFound
	}
	return err
}
