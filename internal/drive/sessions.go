package drive

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

func tokenHash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

type loginKey struct{}

// Login is the browser sign-in a request acts through: its session token hash, the identity
// provider's sid ("" for a local sign-in), when its credentials were verified, when its person
// was last confirmed (a step-up, or zero), and its absolute ceiling (zero in single mode).
type Login struct {
	TokenHash, SSOSID string
	At, Proved        time.Time
	HardExpiresAt     time.Time
}

// proved is the last proof of who is behind the sign-in.
func (l Login) proved() time.Time {
	if l.Proved.After(l.At) {
		return l.Proved
	}
	return l.At
}

// grantedAt is the time a credential issued at now counts from for a sign-out everywhere: the
// last proof behind the request. A session can go on after that sign-out until its own logout
// arrives, so the time of the request alone proves nothing. KyIdentity signed that proof's time
// (the ID token's iat or auth_time) as it did the sign-out's, so this server's clock, fast or
// slow, has no part in their order. now is for a request without a sign-in, which issues none.
func grantedAt(ctx context.Context, now time.Time) time.Time {
	login, _ := ctx.Value(loginKey{}).(Login)
	if at := login.proved().UTC(); !at.IsZero() {
		return at
	}
	return now
}

// WithLogin binds the credentials minted through ctx to l: liveLogin refuses them once that
// sign-in has ended.
func WithLogin(ctx context.Context, l Login) context.Context {
	return context.WithValue(ctx, loginKey{}, l)
}

// exportFence begins the sid, or the provider, of a fence that ends export-only sign-ins alone
// (EndExportSID, EndExportSubject). No sign-in or account has such a one, so it fences nothing else.
const exportFence = "export-only/"

// SessionFencedSQL matches a sessions row until the fence and its remaining
// sessions are pruned together. A blank org covers single-mode and legacy SIDs.
const SessionFencedSQL = `(
	(sessions.sso_sid<>'' AND EXISTS (
		SELECT 1 FROM sso_logouts f JOIN users u ON u.id=sessions.user_id
		WHERE f.sid=sessions.sso_sid AND (f.org_id='' OR f.org_id=u.org_id)))
	OR EXISTS (
		SELECT 1 FROM sso_subject_logouts f JOIN users u ON ` + ssoSubjectUserMatch + `
		WHERE u.id=sessions.user_id AND sessions.created_at<f.cutoff)
	OR (sessions.export_only AND EXISTS (
		SELECT 1 FROM sso_logouts f JOIN users u ON u.id=sessions.user_id
		WHERE sessions.sso_sid<>'' AND f.sid='` + exportFence + `'||sessions.sso_sid AND f.org_id=u.org_id))
	OR (sessions.export_only AND EXISTS (
		SELECT 1 FROM sso_subject_logouts f JOIN users u ON u.sso_subject=f.subject
		WHERE u.id=sessions.user_id AND f.provider='` + exportFence + `'||u.org_id AND sessions.created_at<f.cutoff))
)`

// ExportFence is the sid or provider of a fence that ends the export-only sign-ins of sid, or with none of
// a KySignOn subject in org.
func ExportFence(sid, org string) string {
	if sid != "" {
		return exportFence + sid
	}
	return exportFence + org
}

// EndExportSID deletes the export-only sessions of one KyIdentity sign-in in org, and with them what their
// browsers may read (exportSessionSQL). Ordinary sessions of it stay.
func EndExportSID(ctx context.Context, tx *sql.Tx, sid, org string) (int64, error) {
	return deleted(tx.ExecContext(ctx, `DELETE FROM sessions WHERE export_only AND sso_sid<>'' AND sso_sid=? AND user_id IN (SELECT id FROM users WHERE org_id=?)`, sid, org))
}

// EndExportSubject does so for every sign-in of a KySignOn subject in org from before cutoff.
func EndExportSubject(ctx context.Context, tx *sql.Tx, subject, org string, cutoff time.Time) (int64, error) {
	return deleted(tx.ExecContext(ctx, `DELETE FROM sessions WHERE export_only AND created_at<? AND user_id IN (SELECT id FROM users WHERE sso_subject=? AND org_id=?)`, cutoff.UTC(), subject, org))
}

func deleted(res sql.Result, err error) (int64, error) {
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// liveLogin refuses, inside tx, a request whose browser sign-in has ended or expired since it
// was authenticated: a logout or password reset that finds no grant to revoke must not be
// followed by one. Requests without a browser sign-in (service, device) pass.
func (s *Store) liveLogin(ctx context.Context, tx *sql.Tx) error {
	login, _ := ctx.Value(loginKey{}).(Login)
	if login.TokenHash == "" {
		return nil
	}
	now := s.nowTime().UTC()
	var live int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE token_hash=? AND expires_at>? AND (hard_expires_at IS NULL OR hard_expires_at>?) AND NOT `+SessionFencedSQL, login.TokenHash, now, now).Scan(&live); err != nil || live == 0 {
		return cmp.Or(err, ErrDenied)
	}
	return nil
}

// everywhereFence outlives what a sign-out everywhere can still race: a transaction that is open,
// this server's clock running behind KyIdentity's, and the five minutes a step-up from before it
// stays usable in an older session (api.stepUpWindow).
const everywhereFence = 10 * time.Minute

// everywhereProvider is the sso_subject_logouts provider of a sign-out everywhere in org ("" for
// all). No account has such a provider, so the row fences no session or vault browser; the prune
// deletes it with the other expired fences.
func everywhereProvider(provider, org string) string { return "everywhere/" + provider + "/" + org }

// signedOutEverywhere refuses, inside tx, a service token or link code that user issues and that
// counts from a time (grantedAt) a sign-out everywhere already covers. RevokeLinkedDevices ends only the rows it sees; reading
// its fence here makes a serializable database put one of the two transactions first. The
// credential belongs to workspace's org, or to user's own when workspace is "".
func signedOutEverywhere(ctx context.Context, tx *sql.Tx, user, workspace string, at time.Time) error {
	var provider, subject, org string
	if err := tx.QueryRowContext(ctx, `SELECT CASE sso_provider WHEN 'scim' THEN 'kysignon' ELSE sso_provider END,sso_subject,COALESCE(CASE WHEN ?='' THEN org_id ELSE (SELECT org_id FROM drive_workspaces WHERE id=?) END,'') FROM users WHERE id=?`, workspace, workspace, user).Scan(&provider, &subject, &org); errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil || subject == "" {
		return err
	}
	var covered int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sso_subject_logouts WHERE provider IN (?,?) AND subject=? AND cutoff>?`, everywhereProvider(provider, ""), everywhereProvider(provider, org), subject, at.UTC()).Scan(&covered); err != nil {
		return err
	}
	if covered > 0 {
		return ErrDenied
	}
	return nil
}

// The statements a logout and the prune run, each reaching its rows by index
// (TestLogoutStatementsUseIndexes).
const (
	expiredSessionFencesSQL = `SELECT token_hash FROM session_logouts WHERE expires_at<=? ORDER BY expires_at LIMIT ?`
	expiredSIDFencesSQL     = `SELECT sid,org_id FROM sso_logouts WHERE expires_at<=? ORDER BY expires_at LIMIT ?`
	expiredSubjectFencesSQL = `SELECT provider,subject,cutoff FROM sso_subject_logouts WHERE expires_at<=? ORDER BY expires_at LIMIT ?`

	subjectUsersSQL = `SELECT u.id FROM users u WHERE u.sso_subject=? AND (u.sso_provider=? OR (?='kysignon' AND u.sso_provider='scim'))`

	codesOfSessionSQL = `DELETE FROM drive_device_codes WHERE session_hash=?`
	codesOfSIDSQL     = `DELETE FROM drive_device_codes WHERE sso_sid<>'' AND sso_sid=? AND (?='' OR org_id=?)`
	codesOfSubjectSQL = `DELETE FROM drive_device_codes WHERE user_id IN (` + subjectUsersSQL + `) AND (login_at=0 OR login_at<?)`

	browsersOfSessionSQL = `UPDATE drive_devices SET revoked_at=?,wipe=0 WHERE platform=? AND revoked_at=0 AND session_hash<>'' AND session_hash=?`
	browsersOfSIDSQL     = `UPDATE drive_devices SET revoked_at=?,wipe=0 WHERE platform=? AND revoked_at=0 AND sso_sid<>'' AND sso_sid=? AND (?='' OR org_id=?)`
	browsersOfSubjectSQL = `UPDATE drive_devices SET revoked_at=?,wipe=0 WHERE platform=? AND revoked_at=0 AND user_id IN (` + subjectUsersSQL + `) AND ((login_at>0 AND login_at<?) OR (login_at=0 AND julianday(created)<julianday(?)))`

	otherOrgDevicesSQL = `SELECT COUNT(*) FROM drive_devices WHERE platform<>? AND revoked_at=0 AND user_id IN (` + subjectUsersSQL + `) AND org_id<>?`
)

// endLinkedDevicesSQL ends the linked devices of a subject, however many, in one statement. It goes by
// login_at, KyIdentity's time of the proof behind the approval, never by created, this server's. A link
// from before login_at was kept for these has 0 and counts as older than any. Of the two arguments after
// the platform, the first adds the links that expired or that a restore ended, the second all that are
// not yet told to wipe.
const endLinkedDevicesSQL = `UPDATE drive_devices SET revoked_at=?,wipe=? WHERE platform<>? AND (revoked_at=0 OR (? AND wipe IN (6,7) OR ? AND wipe<>1) AND ` + stillTold + `) AND user_id IN (` + subjectUsersSQL + `) AND (?='' OR org_id=?) AND login_at<? RETURNING id,user_id`

// linkCodesOfSubjectSQL deletes the waiting codes of computers and phones approved through a
// sign-in last proved before a time in whole seconds.
var linkCodesOfSubjectSQL = `DELETE FROM drive_device_codes WHERE platform<>? AND user_id IN (` + subjectUsersSQL + `) AND (?='' OR org_id=?) AND login_at<?`

// endServiceTokensSQL ends the service tokens made or renewed before a time in whole
// seconds, expired ones too, so none is left to renew. The time a token counts from is its expiry
// less ServiceTokenMaxTTL (ServiceTokenExpiry). One of an older release is dated by this server's
// clock, which says nothing about the order, so it counts as older than any (provedToken). It
// scans the table, which holds a few rows per workspace and has no index by user.
var endServiceTokensSQL = `UPDATE drive_service_tokens SET revoked=true WHERE revoked=false AND user_id IN (` + subjectUsersSQL + `) AND (?='' OR org_id=?) AND (id NOT LIKE '` + provedToken + `%' OR expires-` + codeLifeSQL(ServiceTokenMaxTTL) + `<?) RETURNING id,user_id`

const otherOrgServiceTokensSQL = `SELECT COUNT(*) FROM drive_service_tokens WHERE revoked=false AND expires>? AND user_id IN (` + subjectUsersSQL + `) AND org_id<>?`

func codeLifeSQL(life time.Duration) string { return strconv.FormatInt(int64(life/time.Second), 10) }

// RevokeSessionGrants ends what one browser session approved, inside the caller's sign-out
// transaction: its pending device codes of every platform and its vault-browser devices.
// Linked native devices stay; only RevokeLinkedDevices ends them. Nil store or empty hash is a no-op.
func (s *Store) RevokeSessionGrants(ctx context.Context, tx *sql.Tx, sessionHash string) error {
	if s == nil || sessionHash == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, codesOfSessionSQL, sessionHash); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, browsersOfSessionSQL, s.nowTime().Unix(), VaultBrowserPlatform, sessionHash)
	return err
}

// RevokeSSOSIDGrants is RevokeSessionGrants for the logins of one SSO sid (scoped to org when
// non-empty), inside the caller's back-channel logout transaction. A phone's sign-in ends too, not its
// link (SignInPhone).
func (s *Store) RevokeSSOSIDGrants(ctx context.Context, tx *sql.Tx, sid, org string) error {
	if s == nil || sid == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, codesOfSIDSQL, sid, org, org); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, browsersOfSIDSQL, s.nowTime().Unix(), VaultBrowserPlatform, sid, org, org); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, signInsOfSIDSQL, sid, org, org)
	return err
}

// RevokeSSOSubjectGrants is RevokeSessionGrants for the logins of provider's subject that
// predate cutoff, inside the caller's back-channel logout transaction. A phone's sign-in ends too.
func (s *Store) RevokeSSOSubjectGrants(ctx context.Context, tx *sql.Tx, provider, subject string, cutoff time.Time) error {
	if s == nil || subject == "" {
		return nil
	}
	cutoff = cutoff.UTC()
	if _, err := tx.ExecContext(ctx, codesOfSubjectSQL, subject, provider, provider, cutoff.Unix()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, browsersOfSubjectSQL, s.nowTime().Unix(), VaultBrowserPlatform, subject, provider, provider, cutoff.Unix(), cutoff.Format(time.RFC3339Nano)); err != nil {
		return err
	}
	// login_at keeps whole seconds: rounded up, this covers just what ssoFencedSQL does.
	_, err := tx.ExecContext(ctx, signInsOfSubjectSQL, subject, provider, provider, cutoff.Add(time.Second-1).Unix())
	return err
}

// LinksEnd is what a sign-out everywhere tells the computers and phones it ends (RevokeLinkedDevices).
type LinksEnd int

const (
	LinksRevoked LinksEnd = iota // they are unlinked, and keep their files
	LinksExpired                 // as if their time were up: a plain 401, which asks to link again (linkExpired)
	LinksWiped                   // they erase their files, as when the account is disabled
)

// RevokeLinkedDevices ends, in the caller's transaction, the computers and phones whose link
// provider's subject approved before cutoff, as end says, and its codes approved before then
// and still waiting: the account signed out everywhere. Vault browsers follow their own sign-in
// instead. The service tokens the account made or renewed before cutoff are revoked too. A
// non-empty org limits it to that org, and other counts the live devices and service tokens it
// left because they belong elsewhere. Its fence refuses what is issued from here on for a time
// before cutoff (signedOutEverywhere).
//
// LinksRevoked and LinksWiped also reach the links that expired, or that a restore ended, before.
// LinksWiped is somebody's own decision about devices they may have lost, so it holds for every computer
// and phone that is still told something about its link, like the end of an account for phones
// (EraseUserAccess). A policy locked to no wipe makes it LinksRevoked.
func (s *Store) RevokeLinkedDevices(ctx context.Context, tx *sql.Tx, provider, subject, org string, cutoff time.Time, end LinksEnd) (other int, err error) {
	if s == nil || subject == "" {
		return 0, nil
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO sso_subject_logouts(provider,subject,cutoff,expires_at) VALUES(?,?,?,?)
ON CONFLICT(provider,subject) DO UPDATE SET cutoff=excluded.cutoff,expires_at=excluded.expires_at WHERE sso_subject_logouts.cutoff<excluded.cutoff`, everywhereProvider(provider, org), subject, cutoff.UTC(), s.nowTime().UTC().Add(everywhereFence)); err != nil {
		return 0, err
	}
	if org != "" {
		if err = tx.QueryRowContext(ctx, otherOrgDevicesSQL, VaultBrowserPlatform, subject, provider, provider, org).Scan(&other); err != nil {
			return 0, err
		}
		var tokens int
		if err = tx.QueryRowContext(ctx, otherOrgServiceTokensSQL, s.nowTime().Unix(), subject, provider, provider, org).Scan(&tokens); err != nil {
			return 0, err
		}
		other += tokens
	}
	// Codes and service tokens keep whole seconds, so one from the cutoff's own second goes too.
	limit := cutoff.Unix()
	if cutoff.Nanosecond() > 0 {
		limit++
	}
	if _, err = tx.ExecContext(ctx, linkCodesOfSubjectSQL, VaultBrowserPlatform, subject, provider, provider, org, org, limit); err != nil {
		return 0, err
	}
	if end == LinksWiped {
		var forbidden bool
		if err = tx.QueryRowContext(ctx, `SELECT `+wipeForbidden).Scan(&forbidden); err != nil {
			return 0, err
		}
		if forbidden {
			end = LinksRevoked
		}
	}
	now := s.nowTime()
	state := map[LinksEnd]int{LinksRevoked: wipeNone, LinksExpired: linkExpired, LinksWiped: wipeNow}[end]
	devices, err := issuedRows(ctx, tx, endLinkedDevicesSQL, now.Unix(), state, VaultBrowserPlatform,
		end != LinksExpired, end == LinksWiped, now.Add(-deviceRevokedKeep).Unix(), now.Add(-deviceEndedKeep).Unix(),
		subject, provider, provider, org, org, limit)
	if err != nil {
		return 0, err
	}
	action, detail := "device.revoked", " wipe="+strconv.FormatBool(state == wipeNow)
	if end == LinksExpired {
		action, detail = "device.expired", ""
	}
	if err = issuedEvents(ctx, tx, action, detail, devices); err != nil {
		return 0, err
	}
	tokens, err := issuedRows(ctx, tx, endServiceTokensSQL, subject, provider, provider, org, org, limit)
	if err != nil {
		return 0, err
	}
	return other, issuedEvents(ctx, tx, "service.token_revoked", "", tokens)
}

// issued is a device or service token with the user who issued it.
type issued struct{ id, user string }

func issuedRows(ctx context.Context, tx *sql.Tx, query string, args ...any) (out []issued, err error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var i issued
		if err = rows.Scan(&i.id, &i.user); err != nil {
			break
		}
		out = append(out, i)
	}
	return out, errors.Join(err, rows.Err(), rows.Close())
}

// InDeletedOrg reports whether user's org is deleted, until its purge: it takes no more log rows.
func InDeletedOrg(ctx context.Context, tx *sql.Tx, user string) (gone bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM users u JOIN drive_orgs o ON o.id=u.org_id WHERE u.id=? AND o.status='deleted')`, user).Scan(&gone)
	return gone, err
}

// issuedEvents records action for each of list, eventBatch rows to a statement; detail follows the ID.
// What belongs to somebody of a deleted org is left out.
func issuedEvents(ctx context.Context, tx *sql.Tx, action, detail string, list []issued) error {
	const eventBatch = 500    // times 7 values, far below what either database takes
	gone := map[string]bool{} // by user, of whom a list has one or two
	for _, i := range list {
		if _, asked := gone[i.user]; asked {
			continue
		}
		var err error
		if gone[i.user], err = InDeletedOrg(ctx, tx, i.user); err != nil {
			return err
		}
	}
	list = slices.DeleteFunc(list, func(i issued) bool { return gone[i.user] })
	org, _ := ctx.Value(orgKey{}).(string)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for part := range slices.Chunk(list, eventBatch) {
		args := make([]any, 0, 7*len(part))
		for _, i := range part {
			args = append(args, uuid.NewString(), i.user, action, i.id+detail, now, org, i.user)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_events(id,user_id,action,resource,created,org_id) VALUES `+
			strings.TrimSuffix(strings.Repeat(eventValues+",", len(part)), ","), args...); err != nil {
			return err
		}
	}
	return nil
}

// fenceBatch bounds the fences of each kind one prune transaction reconciles.
const fenceBatch = 500

// ReconcileLogoutFences ends, in the prune transaction, what up to fenceBatch expired fences of
// each kind still cover (straggler sessions, pending codes, bound browser devices) and deletes
// those fences. It reports whether more expired fences wait. A logout reconciles only its own
// session, sid or subject; this is the only place fences are scanned.
func (s *Store) ReconcileLogoutFences(ctx context.Context, tx *sql.Tx, at time.Time) (more bool, err error) {
	if s == nil {
		return false, nil
	}
	at = at.UTC()
	hashes, err := column(ctx, tx, expiredSessionFencesSQL, at, fenceBatch)
	if err != nil {
		return false, err
	}
	for _, hash := range hashes {
		if err = s.RevokeSessionGrants(ctx, tx, hash); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM session_logouts WHERE token_hash=? AND expires_at<=?`, hash, at); err != nil {
			return false, err
		}
	}
	type sidFence struct{ sid, org string }
	var sids []sidFence
	rows, err := tx.QueryContext(ctx, expiredSIDFencesSQL, at, fenceBatch)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var f sidFence
		if err = rows.Scan(&f.sid, &f.org); err != nil {
			break
		}
		sids = append(sids, f)
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	for _, f := range sids {
		if sid, export := strings.CutPrefix(f.sid, exportFence); export {
			if _, err = EndExportSID(ctx, tx, sid, f.org); err != nil {
				return false, err
			}
		}
		if err = s.RevokeSSOSIDGrants(ctx, tx, f.sid, f.org); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE sso_sid<>'' AND sso_sid=? AND (?='' OR user_id IN (SELECT id FROM users WHERE org_id=?))`, f.sid, f.org, f.org); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM sso_logouts WHERE sid=? AND org_id=? AND expires_at<=?`, f.sid, f.org, at); err != nil {
			return false, err
		}
	}
	type subjectFence struct {
		provider, subject string
		cutoff            time.Time
	}
	var subjects []subjectFence
	rows, err = tx.QueryContext(ctx, expiredSubjectFencesSQL, at, fenceBatch)
	if err != nil {
		return false, err
	}
	for rows.Next() {
		var f subjectFence
		if err = rows.Scan(&f.provider, &f.subject, &f.cutoff); err != nil {
			break
		}
		subjects = append(subjects, f)
	}
	if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
		return false, err
	}
	for _, f := range subjects {
		if org, export := strings.CutPrefix(f.provider, exportFence); export {
			if _, err = EndExportSubject(ctx, tx, f.subject, org, f.cutoff); err != nil {
				return false, err
			}
		}
		if err = s.RevokeSSOSubjectGrants(ctx, tx, f.provider, f.subject, f.cutoff); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM sessions WHERE created_at<? AND user_id IN (`+subjectUsersSQL+`)`, f.cutoff.UTC(), f.subject, f.provider, f.provider); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `DELETE FROM sso_subject_logouts WHERE provider=? AND subject=? AND expires_at<=?`, f.provider, f.subject, at); err != nil {
			return false, err
		}
	}
	return len(hashes) == fenceBatch || len(sids) == fenceBatch || len(subjects) == fenceBatch, nil
}

// RevokeUserCredentials ends, in the caller's transaction, everything that a user whose access ends
// had given out: pending computer links are deleted,
// linked computers revoked (no wipe), what is kept of ended sign-ins deleted, and service tokens, guest links and public links revoked. Nil (no
// drive store) is a no-op.
func (s *Store) RevokeUserCredentials(ctx context.Context, tx *sql.Tx, user string) error {
	if s == nil {
		return nil
	}
	for _, q := range []string{
		`DELETE FROM session_ends WHERE user_id=?`,
		`DELETE FROM drive_device_codes WHERE user_id=?`,
		`UPDATE drive_service_tokens SET revoked=true WHERE user_id=? AND revoked=false`,
		`UPDATE drive_links SET revoked=1 WHERE created_by=? AND scope='guest' AND revoked=0`,
	} {
		if _, err := tx.ExecContext(ctx, q, user); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE drive_public_links SET revoked_at=?,revoked_by=?,revoke_reason='credentials' WHERE owner=? AND revoked_at=0 AND released=0`, s.nowTime().Unix(), user, user); err != nil {
		return err
	}
	// A link a strike revoked is now revoked for good too: a later counter-notice must not
	// revive it (RestoreStrike matches strike), and the sweep may release its blob.
	if _, err := tx.ExecContext(ctx, `UPDATE drive_public_links SET revoke_reason='credentials',strike='' WHERE owner=? AND revoked_at>0 AND strike<>'' AND released=0`, user); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=0 WHERE user_id=? AND revoked_at=0`, s.nowTime().Unix(), user)
	return err
}

// RequireSignInAgain ends, in the caller's transaction, what user must set up anew after signing in
// again, and deletes nothing: a changed or reset local password, or KyIdentity's word that an account
// only has to sign in again. Computers and phones end as expired and waiting codes and service tokens
// go, as when a password changes in KyIdentity (RevokeLinkedDevices), which a two-step reset there uses.
// Guest and public links stay: they end with the account (EndUserAccess), and serve nothing while it
// isn't active. Nil (no drive store) is a no-op.
func (s *Store) RequireSignInAgain(ctx context.Context, tx *sql.Tx, user string) error {
	if s == nil {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM drive_device_codes WHERE user_id=?`, user); err != nil {
		return err
	}
	now := s.nowTime().Unix()
	if _, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=? WHERE user_id=? AND platform=? AND revoked_at=0`, now, wipeNone, user, VaultBrowserPlatform); err != nil {
		return err
	}
	devices, err := issuedRows(ctx, tx, `UPDATE drive_devices SET revoked_at=?,wipe=? WHERE user_id=? AND revoked_at=0 RETURNING id,user_id`, now, linkExpired, user)
	if err != nil {
		return err
	}
	if err = issuedEvents(ctx, tx, "device.expired", "", devices); err != nil {
		return err
	}
	tokens, err := issuedRows(ctx, tx, `UPDATE drive_service_tokens SET revoked=true WHERE user_id=? AND revoked=false RETURNING id,user_id`, user)
	if err != nil {
		return err
	}
	return issuedEvents(ctx, tx, "service.token_revoked", "", tokens)
}
