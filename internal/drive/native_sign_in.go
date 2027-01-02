package drive

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
)

// A hosted phone signs in at KyIdentity in the browser and gets a link that only reads
// (SignInPhone). The link and the sign-in are separate. The link is an ordinary device row with the
// limits of a phone, so that a lost phone is still told to erase long after its sign-in ended. The
// sign-in opens files for NativeSignInLife at most, and KyIdentity's logouts end it. The person
// signs in again on the same row, which swaps its token and key.

// nativeSignInSchema is drive schema 67: read_only marks such a link for good; sign_in_until is when
// its sign-in ends (Unix seconds, 0 once ended); sign_in_binding is its keyring handoff binding, to be
// claimed once before sign_in_binding_until; old_hash and old_pubkey are the token and key the last
// renewal replaced, until the new ones are first used. sso_sid and login_at are the sign-in's.
//
// The triggers end the sign-ins that a logout covers when its record is deleted. A release before 67
// that shares the database during a rollout deletes those records too and knows nothing of these
// links, so without them a sign-in would open again. They must stay in step with ssoFencedSQL. The last
// one is for the same release: it records what a deleted device is told under its token only, so the
// token that a renewal replaced, which may be all the phone holds, gets the same record.
func nativeSignInSchema(d dialect) string {
	before := `julianday(login_at,'unixepoch')<julianday(REPLACE(OLD.cutoff,' +0000 UTC','Z'))`
	if d.pg {
		before = `to_timestamp(login_at)<OLD.cutoff`
	}
	const end = `UPDATE drive_devices SET sign_in_until=0,sign_in_binding='' WHERE read_only=1 AND revoked_at=0 AND `
	return nativeSignInColumns +
		d.afterTrigger("drive_phone_sid_logout", "DELETE", "sso_logouts", "OLD.sid<>''",
			end+`sso_sid<>'' AND sso_sid=OLD.sid AND (OLD.org_id='' OR org_id=OLD.org_id);`) +
		d.afterTrigger("drive_phone_subject_logout", "DELETE", "sso_subject_logouts", "OLD.subject<>''",
			end+`user_id IN (SELECT u.id FROM users u WHERE u.sso_subject=OLD.subject AND (u.sso_provider=OLD.provider OR (OLD.provider='kysignon' AND u.sso_provider='scim'))) AND `+before+`;`) +
		d.afterTrigger("drive_phone_replaced_ended", "DELETE", "drive_devices", "OLD.old_hash<>''",
			`INSERT INTO drive_ended_devices(hash,ended,wipe) SELECT OLD.old_hash,e.ended,e.wipe FROM drive_ended_devices e WHERE e.hash=OLD.hash ON CONFLICT(hash) DO UPDATE SET ended=excluded.ended,wipe=excluded.wipe;`)
}

const nativeSignInColumns = `
ALTER TABLE drive_devices ADD COLUMN read_only BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_devices ADD COLUMN sign_in_until BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_devices ADD COLUMN sign_in_binding TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_devices ADD COLUMN sign_in_binding_until BIGINT NOT NULL DEFAULT 0;
ALTER TABLE drive_devices ADD COLUMN old_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE drive_devices ADD COLUMN old_pubkey TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX drive_devices_old_hash ON drive_devices(old_hash) WHERE old_hash<>'';
`

// readOnlyPrefix starts the token of a read-only link. The dot is in no other device token.
const readOnlyPrefix = DevicePrefix + "ro."

const readOnlyMark = "ro:"

// deviceHash is how a device token is stored. That of a read-only link is marked, so that a release
// before schema 67, which looks for the bare hash and would take the link for an ordinary one, never
// finds it and refuses the token.
func deviceHash(token string) string {
	if strings.HasPrefix(token, readOnlyPrefix) {
		return readOnlyMark + tokenHash(token)
	}
	return tokenHash(token)
}

// NativeSignInLife is how long one sign-in opens files, counted from KyIdentity's own time of it.
const NativeSignInLife = 24 * time.Hour

var (
	// ErrReadOnly refuses a read-only link on any route but those marked WithReadOnly.
	ErrReadOnly = errors.New("drive: this link only reads")
	// ErrSignInAgain is a read-only link whose sign-in is over, or that has been renewed since. The
	// link itself goes on, so nothing on the phone is to be erased for it.
	ErrSignInAgain = errors.New("drive: the sign-in of this link is over")
)

type readOnlyKey struct{}
type signedOutKey struct{}
type personalWriteKey struct{}
type readOnlyLinkKey struct{}

// WithReadOnly admits a read-only link to DeviceAuth while its sign-in lasts. Only a route that such
// a phone needs passes it: every other one, new ones included, refuses the link.
func WithReadOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyKey{}, true)
}

// WithReadOnlySignedOut is WithReadOnly for a route that also answers once the sign-in is over.
func WithReadOnlySignedOut(ctx context.Context) context.Context {
	return context.WithValue(WithReadOnly(ctx), signedOutKey{}, true)
}

// WithPersonalWrite admits a phone's read-only link while its sign-in lasts, restricted to writes
// inside the caller's own personal encrypted workspace (My files) and never for a purge.
func WithPersonalWrite(ctx context.Context) context.Context {
	return context.WithValue(WithReadOnly(ctx), personalWriteKey{}, true)
}

// IsPersonalWrite reports whether ctx came from a route marked WithPersonalWrite.
func IsPersonalWrite(ctx context.Context) bool {
	ok, _ := ctx.Value(personalWriteKey{}).(bool)
	return ok
}

// WithReadOnlyLink marks ctx as authenticated by a read-only phone link (DevicePrincipal.ReadOnly),
// so vault write methods enforce personal-workspace scope and refuse purge inside the store.
func WithReadOnlyLink(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyLinkKey{}, true)
}

func isReadOnlyLink(ctx context.Context) bool {
	ok, _ := ctx.Value(readOnlyLinkKey{}).(bool)
	return ok
}

// ssoFencedSQL is true when a logout covers the sign-in of device row dev: that of its SID in its
// org, or one of its subject from after the sign-in.
func (s *Store) ssoFencedSQL(dev string) string {
	return `((` + dev + `.sso_sid<>'' AND EXISTS(SELECT 1 FROM sso_logouts f WHERE f.sid=` + dev + `.sso_sid AND (f.org_id='' OR f.org_id=` + dev + `.org_id))) OR ` +
		`EXISTS(SELECT 1 FROM sso_subject_logouts f JOIN users u ON ` + ssoSubjectUserMatch + ` WHERE u.id=` + dev + `.user_id AND u.org_id=` + dev + `.org_id AND ` + s.deviceBeforeSubjectCutoff(dev, "f") + `))`
}

// The statements by which a KyIdentity logout ends the sign-in of read-only links, never the link.
const (
	signInsOfSIDSQL     = `UPDATE drive_devices SET sign_in_until=0,sign_in_binding='' WHERE read_only=1 AND revoked_at=0 AND sso_sid<>'' AND sso_sid=? AND (?='' OR org_id=?)`
	signInsOfSubjectSQL = `UPDATE drive_devices SET sign_in_until=0,sign_in_binding='' WHERE read_only=1 AND revoked_at=0 AND user_id IN (` + subjectUsersSQL + `) AND login_at<?`
)

// PhoneSignIn is a sign-in on a phone that KyIdentity confirmed for User.
type PhoneSignIn struct {
	User, SID      string
	IssuedAt       time.Time // KyIdentity's, never this server's
	Name, Platform string
	Key            []byte // the key that signs the phone's requests from now on (ParseDeviceKey)
	Binding        string // the keyring handoff binding, "" for none
	BindingUntil   time.Time
	// Renew is the link to renew, "" for none, and RenewKey the key its request was verified with
	// (RenewablePhone).
	Renew    string
	RenewKey *DeviceKey
}

// ValidPhoneLink reports whether a phone may be linked under this name and platform.
func ValidPhoneLink(name, platform string) bool {
	return validPhone(platform) && ValidName(name) && len(name) <= 100
}

// SignInPhone gives a confirmed sign-in its read-only link and returns the link's new token. It
// renews the one that in names, or an unrevoked one of the same user with the same key (the answer
// to an earlier try was lost), and makes a new one when there is none or its time is up. The token
// and key that a renewal replaces open nothing from then on, but are still told of a revocation until
// the new ones are first used. If a pair was never used, the one before it is kept instead: the
// phone may never have got it.
//
// ErrSignInAgain: the sign-in was ended meanwhile, or the link to renew was revoked or renewed.
func (s *Store) SignInPhone(ctx context.Context, in PhoneSignIn) (token, device string, err error) {
	if _, err := ParseDeviceKey(in.Key); err != nil {
		return "", "", err
	}
	if !s.Multi() || !ValidPhoneLink(in.Name, in.Platform) || in.SID == "" || in.IssuedAt.IsZero() {
		return "", "", fmt.Errorf("%w: phone sign-in", ErrInvalid)
	}
	pubkey := base64.StdEncoding.EncodeToString(in.Key)
	var made bool
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		token, device, made = readOnlyPrefix+secret256(), "", false
		if live, err := s.phoneSignInLive(ctx, tx, in); err != nil {
			return err
		} else if !live {
			return ErrSignInAgain
		}
		if err := signedOutEverywhere(ctx, tx, in.User, "", in.IssuedAt); errors.Is(err, ErrDenied) {
			return ErrSignInAgain
		} else if err != nil {
			return err
		}
		now := s.nowTime().UTC()
		var err error
		if device, err = s.phoneToRenew(ctx, tx, in, pubkey, now); err != nil {
			return err
		}
		from := now
		if in.IssuedAt.Before(from) {
			from = in.IssuedAt
		}
		until, hard := from.Add(NativeSignInLife).Unix(), now.Add(HostedNativeDeviceHard).Unix()
		var bindingUntil int64
		if in.Binding != "" {
			bindingUntil = in.BindingUntil.Unix()
		}
		if device != "" {
			var active bool
			var bar Bar
			if err := tx.QueryRowContext(ctx, `SELECT `+activePrincipal("?1")+`,`+userBar("?1"), in.User).Scan(&active, &bar); err != nil {
				return err
			}
			if !active {
				return bar.Or(ErrDenied)
			}
			_, err := tx.ExecContext(ctx, `UPDATE drive_devices SET
old_hash=CASE WHEN old_hash='' THEN hash ELSE old_hash END,old_pubkey=CASE WHEN old_hash='' THEN pubkey ELSE old_pubkey END,
hash=?,pubkey=?,name=?,last_used=?,hard_expires_at=?,sso_sid=?,login_at=?,sign_in_until=?,sign_in_binding=?,sign_in_binding_until=? WHERE id=?`,
				deviceHash(token), pubkey, in.Name, now.Unix(), hard, in.SID, in.IssuedAt.Unix(), until, in.Binding, bindingUntil, device)
			return err
		}
		if err := s.deviceSlot(ctx, tx, in.User, ""); err != nil {
			return err
		}
		device, made = uuid.NewString(), true
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used,pubkey,sso_sid,login_at,hard_expires_at,org_id,read_only,sign_in_until,sign_in_binding,sign_in_binding_until) VALUES(?,?,?,?,?,?,?,?,?,?,?,`+userOrg("?")+`,1,?,?,?)`,
			device, in.User, in.Name, in.Platform, deviceHash(token), now.Format(time.RFC3339Nano), now.Unix(), pubkey, in.SID, in.IssuedAt.Unix(), hard, in.User, until, in.Binding, bindingUntil); err != nil {
			return err
		}
		return event(ctx, tx, in.User, "device.linked", device)
	})
	if err != nil {
		return "", "", err
	}
	if s.afterRedeem != nil {
		s.afterRedeem()
	}
	// As in redeem: a logout that raced the commit wins. DeviceAuth reads its fence too, so a failure
	// here leaves no sign-in open either.
	if live, err := s.phoneSignInLive(ctx, s.db, in); err != nil || !live {
		if made {
			_, _ = s.db.ExecContext(ctx, `DELETE FROM drive_devices WHERE id=? AND hash=? AND revoked_at=0`, device, deviceHash(token))
		} else {
			_, _ = s.db.ExecContext(ctx, `UPDATE drive_devices SET sign_in_until=0,sign_in_binding='' WHERE id=? AND hash=?`, device, deviceHash(token))
		}
		if err != nil {
			return "", "", err
		}
		return "", "", ErrSignInAgain
	}
	return token, device, nil
}

// phoneToRenew is the ID of the live link that in renews, "" if it needs a new one.
func (s *Store) phoneToRenew(ctx context.Context, tx *sql.Tx, in PhoneSignIn, pubkey string, now time.Time) (string, error) {
	clause, args := s.deviceLiveClause(now)
	if in.Renew == "" {
		var id string
		err := tx.QueryRowContext(ctx, `SELECT id FROM drive_devices WHERE user_id=? AND read_only=1 AND pubkey=? AND `+clause+` ORDER BY id LIMIT 1`, append([]any{in.User, pubkey}, args...)...).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return id, err
	}
	var live bool
	var have string
	var revokedAt, wipe int64
	err := tx.QueryRowContext(ctx, `SELECT CASE WHEN `+clause+` THEN 1 ELSE 0 END=1,pubkey,revoked_at,wipe FROM drive_devices WHERE id=? AND user_id=? AND read_only=1`, append(args, in.Renew, in.User)...).Scan(&live, &have, &revokedAt, &wipe)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if revokedAt != 0 && wipe != linkExpired && wipe != linkRestored {
		return "", ErrSignInAgain // revoked since RenewablePhone: the phone hears so when it asks
	}
	if !live {
		return "", nil
	}
	if key, err := s.cachedDeviceKey(in.Renew, have); err != nil {
		return "", err
	} else if !key.Equal(in.RenewKey) {
		return "", ErrSignInAgain
	}
	return in.Renew, nil
}

// phoneSignInLive reports whether no logout covers the sign-in in.
func (s *Store) phoneSignInLive(ctx context.Context, q queryer, in PhoneSignIn) (bool, error) {
	var fenced bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sso_logouts f JOIN users u ON u.id=? WHERE f.sid=? AND (f.org_id='' OR f.org_id=u.org_id))
 OR EXISTS(SELECT 1 FROM sso_subject_logouts f JOIN users u ON `+ssoSubjectUserMatch+` WHERE u.id=? AND f.cutoff>?)`, in.User, in.SID, in.User, in.IssuedAt.UTC()).Scan(&fenced)
	return !fenced, err
}

// RenewablePhone verifies a request to renew the read-only link device, before the sign-in behind it
// is spent. verify is as for DeviceAuth. A revoked link is ErrDeviceRevoked, as when it asks with its
// token, and is never renewed. The principal is empty when the link's time is up, so that the
// sign-in makes a new one. An unknown link is ErrNotFound.
func (s *Store) RenewablePhone(ctx context.Context, device string, verify func(id string, key *DeviceKey) error) (DevicePrincipal, *DeviceKey, error) {
	var proved *DeviceKey
	p, err := s.authDevice(ctx, byID, device, func(id string, key *DeviceKey) error {
		if key == nil {
			return ErrDenied
		}
		if err := verify(id, key); err != nil {
			return err
		}
		proved = key
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return DevicePrincipal{}, nil, ErrNotFound
	}
	var revoked ErrDeviceRevoked
	if proved != nil && errors.Is(err, ErrDenied) && !errors.As(err, &revoked) {
		return DevicePrincipal{}, nil, nil
	}
	return p, proved, err
}

// ClaimPhoneBinding returns the keyring handoff binding of the sign-in token came from, once.
// ErrNotFound: there is none, or it was claimed, ran out or was ended.
func (s *Store) ClaimPhoneBinding(ctx context.Context, token string) (string, error) {
	var binding string
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		now := s.nowTime().Unix()
		err := tx.QueryRowContext(ctx, `SELECT sign_in_binding FROM drive_devices WHERE hash=? AND revoked_at=0 AND sign_in_binding<>'' AND sign_in_binding_until>?`, deviceHash(token), now).Scan(&binding)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE drive_devices SET sign_in_binding='' WHERE hash=? AND revoked_at=0 AND sign_in_binding=?`, deviceHash(token), binding)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	return binding, nil
}
