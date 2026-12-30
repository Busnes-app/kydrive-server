package drive

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/google/uuid"
)

// Device credentials are a client's own bearer tokens. A computer links through the browser:
// it receives a one-time code on its loopback listener and redeems it with its PKCE verifier.
// A phone scans a one-time code the signed-in user shows as a QR code. Codes and tokens are
// 256 random bits, stored as SHA-256 only. A device enrols an ML-DSA-65+Ed25519 hybrid or P-256
// signing key when it links, and only then: DeviceUser hands it to the caller to check the
// request's signature.
const (
	DevicePrefix           = "kyd_"
	VaultBrowserPlatform   = "vault-browser"
	devicesPerUser         = 20
	deviceCodeLife         = 60 * time.Second
	phoneCodeLife          = 120 * time.Second
	deviceIdle             = 90 * 24 * time.Hour
	deviceRevokedKeep      = 30 * 24 * time.Hour
	deviceEndedKeep        = 365 * 24 * time.Hour // a device that is to wipe is told for this long
	deviceTouch            = 5 * time.Minute
	HostedVaultBrowserIdle = 8 * time.Hour
	HostedVaultBrowserHard = 24 * time.Hour
	HostedNativeDeviceIdle = 14 * 24 * time.Hour
	HostedNativeDeviceHard = 30 * 24 * time.Hour
)

type Device struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Platform string `json:"platform"`
	Created  string `json:"created"`
	LastUsed int64  `json:"last_used"`
}

// ErrDeviceRevoked answers a revoked token for 30 days (365 if the device is to wipe), telling
// the device whether to wipe.
// WipePending is true while a queued wipe still awaits step-up confirmation: access is
// denied immediately, and the API holds off sending final device_revoked with wipe=false so
// the client retains its credential and retries until the wipe is confirmed.
type ErrDeviceRevoked struct {
	Wipe        bool
	WipePending bool
}

func (ErrDeviceRevoked) Error() string { return "device revoked" }

// Is lets a revoked token count as denied wherever its wipe flag is not needed.
func (ErrDeviceRevoked) Is(target error) bool { return target == ErrDenied }

type deviceKey struct{}

// WithDevice marks ctx as acting through a device token, which syncs files and nothing more:
// every method that creates or changes access, or mints a session or credential, refuses it
// (admin() included), so revoking a device leaves nothing of it behind.
// devices_access_test.go classifies every exported Store method.
func WithDevice(ctx context.Context) context.Context {
	return context.WithValue(ctx, deviceKey{}, true)
}

func isDevice(ctx context.Context) bool { return ctx.Value(deviceKey{}) != nil }

type vaultBrowserDeviceKey struct{}

// WithVaultBrowserDevice limits token exchange and authentication to vault-browser devices.
func WithVaultBrowserDevice(ctx context.Context) context.Context {
	return context.WithValue(ctx, vaultBrowserDeviceKey{}, true)
}

func vaultBrowserDevice(ctx context.Context) bool { return ctx.Value(vaultBrowserDeviceKey{}) != nil }

// ErrProgramNotSupported refuses a linked program on a hosted server, which admits only its own web
// page and phones that only read (SignInPhone). It is no ErrDenied: the link itself stays, so the person
// sees it and can revoke it, and an ordered erase still arrives.
var ErrProgramNotSupported = errors.New("drive: this program can't be linked with a hosted server")

// programRefused is the rule for a link of platform: a hosted server refuses every program that writes,
// until it keeps the complete rollback protection of the native client spec (§4.4). It must decide from
// the server's own row, or from what the approval is about to write there, and never from a name,
// platform or header that a linked program sends.
func (s *Store) programRefused(platform string, readOnly bool) bool {
	return s.Multi() && platform != VaultBrowserPlatform && !readOnly && !s.olderPrograms.Load()
}

// AdmitOlderProgramsForTest lets a hosted store in a test binary link and use programs, as hosted servers
// did before programRefused. Anywhere else it panics.
func AdmitOlderProgramsForTest(s *Store, on bool) {
	if !testing.Testing() {
		panic("AdmitOlderProgramsForTest outside a test")
	}
	s.olderPrograms.Store(on)
}

// ApproveLink records the signed-in user's approval. Native clients supply their loopback
// redirect. The API owns the configured redirect for a vault browser.
func (s *Store) ApproveLink(ctx context.Context, user, name, platform, challenge, redirect string) (string, error) {
	validReturn := validPlatform(platform) && loopbackRedirect(redirect) ||
		platform == VaultBrowserPlatform && redirect == ""
	if !ValidName(name) || len(name) > 100 || !validChallenge(challenge) || !validReturn {
		return "", ErrInvalid
	}
	if _, service := ctx.Value(serviceAccessKey{}).(ServiceAccess); service || narrowed(ctx) {
		return "", ErrDenied
	}
	if s.programRefused(platform, false) {
		return "", ErrProgramNotSupported
	}
	login, err := approvingLogin(ctx)
	if err != nil {
		return "", err
	}
	loginAt := unixOrZero(login.proved())
	if platform == VaultBrowserPlatform {
		loginAt = unixOrZero(login.At)
	}
	var hardExp int64
	if platform == VaultBrowserPlatform && s.Multi() {
		capAt := s.nowTime().UTC().Add(HostedVaultBrowserHard)
		if !login.HardExpiresAt.IsZero() && login.HardExpiresAt.Before(capAt) {
			capAt = login.HardExpiresAt
		}
		hardExp = capAt.Unix()
	}
	code := secret256()
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if err := s.liveLogin(ctx, tx); err != nil {
			return err
		}
		if err := s.deviceSlot(ctx, tx, user, approver(platform, login.TokenHash)); err != nil {
			return err
		}
		now := s.nowTime().UTC()
		if platform != VaultBrowserPlatform { // a vault browser follows its own sign-in
			if err := signedOutEverywhere(ctx, tx, user, "", grantedAt(ctx, now)); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO drive_device_codes(code_hash,user_id,name,platform,challenge,expires,sso_sid,login_at,session_hash,hard_expires_at,org_id) VALUES(?,?,?,?,?,?,?,?,?,?,`+userOrg("?")+`)`, tokenHash(code), user, name, platform, challenge, now.Add(deviceCodeLife).Unix(), login.SSOSID, loginAt, login.TokenHash, hardExp, user)
		return err
	})
	return code, err
}

// approvingLogin is the browser sign-in a device code binds to, so a logout of it deletes the
// code and redemption needs it live. A code without one is never issued.
func approvingLogin(ctx context.Context) (Login, error) {
	login, _ := ctx.Value(loginKey{}).(Login)
	if login.TokenHash == "" {
		return Login{}, ErrDenied
	}
	return login, nil
}

func unixOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

// ApprovePhone returns a one-time code, valid 120 seconds, that the signed-in user shows as a
// QR code for a phone to scan. A phone code carries no challenge: whoever holds it first links,
// while the approving sign-in lasts.
func (s *Store) ApprovePhone(ctx context.Context, user string) (string, error) {
	if _, service := ctx.Value(serviceAccessKey{}).(ServiceAccess); service || narrowed(ctx) {
		return "", ErrDenied
	}
	if s.programRefused("", false) {
		return "", ErrProgramNotSupported
	}
	login, err := approvingLogin(ctx)
	if err != nil {
		return "", err
	}
	code := secret256()
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if err := s.liveLogin(ctx, tx); err != nil {
			return err
		}
		if err := s.deviceSlot(ctx, tx, user, ""); err != nil {
			return err
		}
		now := s.nowTime().UTC()
		if err := signedOutEverywhere(ctx, tx, user, "", grantedAt(ctx, now)); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO drive_device_codes(code_hash,user_id,name,platform,challenge,expires,sso_sid,login_at,session_hash,org_id) VALUES(?,?,'','','',?,?,?,?,`+userOrg("?")+`)`, tokenHash(code), user, now.Add(phoneCodeLife).Unix(), login.SSOSID, unixOrZero(login.proved()), login.TokenHash, user)
		return err
	})
	return code, err
}

// RedeemLink spends a computer's code once, checks the verifier against its S256 challenge and
// returns a new device token and its user. Any refusal is ErrDenied and burns the code; a
// store error is returned as itself.
func (s *Store) RedeemLink(ctx context.Context, code, verifier string, key []byte) (token, user string, err error) {
	if code == "" || !validVerifier(verifier) {
		return "", "", ErrDenied
	}
	sum := sha256.Sum256([]byte(verifier))
	want := []byte(base64.RawURLEncoding.EncodeToString(sum[:]))
	return s.redeem(ctx, code, "", "", key, func(challenge string) bool {
		return challenge != "" && subtle.ConstantTimeCompare(want, []byte(challenge)) == 1
	})
}

// RedeemPhone spends a phone code from ApprovePhone once and links the named phone. Any refusal
// is ErrDenied and burns the code; a store error is returned as itself.
func (s *Store) RedeemPhone(ctx context.Context, code, name, platform string, key []byte) (token, user string, err error) {
	if code == "" || !ValidName(name) || len(name) > 100 || !validPhone(platform) {
		return "", "", ErrDenied
	}
	return s.redeem(ctx, code, name, platform, key, func(challenge string) bool { return challenge == "" })
}

// DeviceKey is a linked device's enrolled request-signing public key: either an
// ML-DSA-65+Ed25519 hybrid key (software clients) or a P-256 ECDSA key
// (hardware-backed mobile keystores and legacy clients).
type DeviceKey struct {
	Hybrid *hybridsig.PublicKey
	P256   *ecdsa.PublicKey
}

// Verify checks sig over msg using the enrolled key. For a hybrid key, label is
// the domain-separation label passed to hybridsig.PublicKey.Verify; for P-256,
// sig is ASN.1 DER ECDSA over SHA-256(msg).
func (k *DeviceKey) Verify(label string, msg, sig []byte) bool {
	if k == nil {
		return false
	}
	if k.Hybrid != nil {
		return k.Hybrid.Verify(label, msg, sig) == nil
	}
	if k.P256 != nil {
		sum := sha256.Sum256(msg)
		return ecdsa.VerifyASN1(k.P256, sum[:], sig)
	}
	return false
}

// Equal reports whether k and other represent the same device public key.
func (k *DeviceKey) Equal(other *DeviceKey) bool {
	if k == nil || other == nil {
		return k == other
	}
	if k.Hybrid != nil || other.Hybrid != nil {
		if k.Hybrid == nil || other.Hybrid == nil {
			return false
		}
		return bytes.Equal(k.Hybrid.Bytes(), other.Hybrid.Bytes())
	}
	if k.P256 != nil && other.P256 != nil {
		return k.P256.Equal(other.P256)
	}
	return k.P256 == nil && other.P256 == nil
}

// ParseDeviceKey accepts an ML-DSA-65+Ed25519 hybrid public key (ky-primitives/hybridsig)
// or a P-256 public key as SPKI DER.
func ParseDeviceKey(raw []byte) (*DeviceKey, error) {
	if len(raw) == hybridsig.PublicKeyBytes {
		if pub, err := hybridsig.ParsePublicKey(raw); err == nil {
			return &DeviceKey{Hybrid: pub}, nil
		}
		return nil, fmt.Errorf("%w: device key must be ML-DSA-65+Ed25519 or P-256 SPKI", ErrInvalid)
	}
	k, err := x509.ParsePKIXPublicKey(raw)
	if pub, ok := k.(*ecdsa.PublicKey); err == nil && ok && pub.Curve == elliptic.P256() {
		return &DeviceKey{P256: pub}, nil
	}
	return nil, fmt.Errorf("%w: device key must be ML-DSA-65+Ed25519 or P-256 SPKI", ErrInvalid)
}

// redeem burns code, then mints a token if it is unexpired and proven. A computer's code holds
// its name and platform; a phone's are empty and come from the redeeming request.
// key is the device's ML-DSA-65+Ed25519 or P-256 SPKI DER signing key.
func (s *Store) redeem(ctx context.Context, code, phoneName, phonePlatform string, key []byte, proven func(challenge string) bool) (token, user string, err error) {
	if _, err := ParseDeviceKey(key); err != nil {
		return "", "", err
	}
	var denied, refused bool
	var deviceID, ssoSID, sessionHash string
	var loginAt int64
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		denied, refused = false, false
		token = ""
		user = ""
		deviceID = ""
		ssoSID = ""
		sessionHash = ""
		loginAt = 0
		var name, platform, challenge string
		var expires, codeHardExp int64
		err := tx.QueryRowContext(ctx, `SELECT user_id,name,platform,challenge,expires,sso_sid,login_at,session_hash,hard_expires_at FROM drive_device_codes WHERE code_hash=?`, tokenHash(code)).Scan(&user, &name, &platform, &challenge, &expires, &ssoSID, &loginAt, &sessionHash, &codeHardExp)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		}
		if err != nil {
			return err
		}
		if (platform == VaultBrowserPlatform) != vaultBrowserDevice(ctx) {
			return ErrDenied
		}
		if res, err := tx.ExecContext(ctx, `UPDATE drive_device_codes SET used=1 WHERE code_hash=? AND used=0`, tokenHash(code)); err != nil {
			return err
		} else if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrDenied
		}
		nowT := s.nowTime().UTC()
		if nowT.Unix() >= expires || !proven(challenge) {
			denied = true // commit the burn
			return nil
		}
		if s.programRefused(platform, false) { // a code approved before the server refused programs
			refused = true
			return nil
		}
		if platform == "" {
			name, platform = phoneName, phonePlatform
		}
		if live, err := s.approverLive(ctx, tx, sessionHash, nowT); err != nil {
			return err
		} else if !live {
			denied = true
			return nil
		}
		if err := s.deviceSlot(ctx, tx, user, approver(platform, sessionHash)); err != nil {
			return err
		}
		var hardExp int64
		if s.Multi() {
			if platform == VaultBrowserPlatform {
				capAt := nowT.Add(HostedVaultBrowserHard).Unix()
				if codeHardExp > 0 && codeHardExp < capAt {
					capAt = codeHardExp
				}
				if capAt <= nowT.Unix() {
					denied = true
					return nil
				}
				hardExp = capAt
			} else {
				hardExp = nowT.Add(HostedNativeDeviceHard).Unix()
			}
		}
		// A device counts from its approval, not its redemption: signing out everywhere in between
		// then disconnects it, however late the notice arrives. Codes keep whole seconds, so one
		// spent within the second it was approved in counts from now.
		life := deviceCodeLife
		if challenge == "" {
			life = phoneCodeLife
		}
		created := nowT
		if approved := time.Unix(expires, 0).Add(-life).UTC(); nowT.Sub(approved) >= time.Second {
			created = approved
		}
		token = DevicePrefix + secret256()
		deviceID = uuid.NewString()
		// Only a vault browser lives and dies with the sign-in; a linked computer or phone outlives
		// it. Their login_at only tells a sign-out everywhere when that sign-in was last proved.
		bindSID, bindHash := ssoSID, sessionHash
		if platform != VaultBrowserPlatform {
			bindSID, bindHash = "", ""
		} else if _, err := tx.ExecContext(ctx, `DELETE FROM drive_devices WHERE session_hash=? AND export_only=1`, bindHash); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used,pubkey,sso_sid,login_at,session_hash,hard_expires_at,export_only,org_id) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,CASE WHEN `+exportSessionSQL("?")+` THEN 1 ELSE 0 END,`+userOrg("?")+`)`, deviceID, user, name, platform, tokenHash(token), created.Format(time.RFC3339Nano), nowT.Unix(), base64.StdEncoding.EncodeToString(key), bindSID, loginAt, bindHash, hardExp, bindHash, user); err != nil {
			return err
		}
		return event(ctx, tx, user, "device.linked", deviceID)
	})
	if err != nil && !errors.Is(err, ErrDenied) && !errors.Is(err, ErrQuota) {
		// The store failed, which is not a refusal: the caller answers it as an outage, and the
		// token is never returned.
		return "", "", err
	}
	if err != nil || denied {
		return "", "", errors.Join(err, ErrDenied)
	}
	if refused {
		return "", "", ErrProgramNotSupported
	}
	if s.afterRedeem != nil {
		s.afterRedeem()
	}
	// Check the approving sign-in again once the insert has committed, matching CreateSession's
	// read-committed race fence: a logout racing the redemption takes the new device back. This
	// fails closed either way: no token, and the new device is taken back. The code is spent by
	// now, so after a store error here the device starts linking again with a new code.
	if live, err := s.approverLive(ctx, s.db, sessionHash, s.nowTime().UTC()); err != nil || !live {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM drive_devices WHERE id=?`, deviceID)
		if err != nil {
			return "", "", err
		}
		return "", "", ErrDenied
	}
	return token, user, nil
}

// approverLive reports whether the browser session that approved a device code is unexpired,
// unfenced and not signed out. A code without one (hash "") never is.
func (s *Store) approverLive(ctx context.Context, q queryer, hash string, now time.Time) (bool, error) {
	if hash == "" {
		return false, nil
	}
	var live, fenced int
	err := q.QueryRowContext(ctx, `SELECT
 (SELECT COUNT(*) FROM sessions WHERE token_hash=? AND expires_at>? AND (hard_expires_at IS NULL OR hard_expires_at>?) AND NOT `+SessionFencedSQL+`),
 (SELECT COUNT(*) FROM session_logouts WHERE token_hash=?)`, hash, now, now, hash).Scan(&live, &fenced)
	return live > 0 && fenced == 0, err
}

// ssoSubjectUserMatch joins a subject logout fence f to accounts u matching its subject.
// Like store.DirectorySubject, a KySignOn subject also matches the SCIM account with that subject.
const ssoSubjectUserMatch = `u.sso_subject=f.subject AND (u.sso_provider=f.provider OR (f.provider='kysignon' AND u.sso_provider='scim'))`

// deviceBeforeSubjectCutoff matches a drive_devices row alias whose SSO login (or creation time
// when login_at is zero) predates subject logout fence f.cutoff.
func (s *Store) deviceBeforeSubjectCutoff(dev, f string) string {
	if s.pg {
		return `((` + dev + `.login_at>0 AND to_timestamp(` + dev + `.login_at)<` + f + `.cutoff) OR (` + dev + `.login_at=0 AND ` + dev + `.created<>'' AND ` + dev + `.created::timestamptz<` + f + `.cutoff))`
	}
	cutoff := `julianday(REPLACE(` + f + `.cutoff,' +0000 UTC','Z'))`
	return `((` + dev + `.login_at>0 AND julianday(` + dev + `.login_at,'unixepoch')<` + cutoff + `) OR (` + dev + `.login_at=0 AND ` + dev + `.created<>'' AND julianday(` + dev + `.created)<` + cutoff + `))`
}

// vaultBrowserFencedSQL reports whether a vault-browser drive_devices row lacks a session binding
// or matches any durable session, SSO sid, or SSO subject logout fence. Unbound and fenced rows
// stay rejected until pruning reconciles and removes them, so an interrupted logout never revives
// a stranded device.
func (s *Store) vaultBrowserFencedSQL(dev string) (string, []any) {
	return `(` + dev + `.platform=? AND (` +
			dev + `.session_hash='' OR ` +
			`EXISTS(SELECT 1 FROM session_logouts f WHERE f.token_hash=` + dev + `.session_hash) OR ` +
			s.ssoFencedSQL(dev) + `))`,
		[]any{VaultBrowserPlatform}
}

func (s *Store) deviceLimits(platform string) (idle, hard time.Duration) {
	if !s.Multi() {
		return deviceIdle, 0
	}
	if platform == VaultBrowserPlatform {
		return HostedVaultBrowserIdle, HostedVaultBrowserHard
	}
	return HostedNativeDeviceIdle, HostedNativeDeviceHard
}

func (s *Store) deviceLiveClause(at time.Time) (string, []any) {
	fencedSQL, fencedArgs := s.vaultBrowserFencedSQL("drive_devices")
	notFenced := `NOT ` + fencedSQL
	if !s.Multi() {
		return `revoked_at=0 AND ` + notFenced, fencedArgs
	}
	nowUnix := at.Unix()
	vbIdle := at.Add(-HostedVaultBrowserIdle).Unix()
	vbCreated := at.Add(-HostedVaultBrowserHard).UTC().Format(time.RFC3339Nano)
	natIdle := at.Add(-HostedNativeDeviceIdle).Unix()
	natCreated := at.Add(-HostedNativeDeviceHard).UTC().Format(time.RFC3339Nano)
	args := append(fencedArgs, VaultBrowserPlatform, vbIdle, nowUnix, vbCreated, VaultBrowserPlatform, natIdle, nowUnix, natCreated)
	return `revoked_at=0 AND ` + notFenced + ` AND ((platform=? AND last_used>? AND ((hard_expires_at>0 AND hard_expires_at>?) OR (hard_expires_at=0 AND julianday(created)>julianday(?)))) OR (platform<>? AND last_used>? AND ((hard_expires_at>0 AND hard_expires_at>?) OR (hard_expires_at=0 AND julianday(created)>julianday(?)))))`, args
}

func parseDeviceCreated(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339, raw)
	return t.UTC(), err
}

// approver is session for a vault browser, the one platform an export-only sign-in may link.
func approver(platform, session string) string {
	if platform == VaultBrowserPlatform {
		return session
	}
	return ""
}

// deviceSlot requires an active principal with fewer than 20 live devices, or an export principal
// when session (approver) is an export-only one. The browser of such a session takes no slot: it has one
// (redeem), which ends with it, and nobody could unlink another device to make room.
func (s *Store) deviceSlot(ctx context.Context, tx *sql.Tx, user, session string) error {
	var active, export bool
	var bar Bar
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT CASE WHEN `+exportSessionSQL("?2")+` THEN `+exportPrincipal("?1")+` ELSE `+activePrincipal("?1")+` END,`+exportSessionSQL("?2")+`,`+userBar("?1"), user, session).Scan(&active, &export, &bar); err != nil {
		return err
	}
	if !active {
		return bar.Or(ErrDenied)
	}
	if export {
		return nil
	}
	clause, args := s.deviceLiveClause(s.nowTime().UTC())
	qArgs := append([]any{user}, args...)
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_devices WHERE user_id=? AND export_only=0 AND `+clause, qArgs...).Scan(&count); err != nil {
		return err
	}
	if count >= devicesPerUser {
		return fmt.Errorf("%w: at most %d linked devices", ErrQuota, devicesPerUser)
	}
	return nil
}

// deviceKeyCacheCap bounds the per-Store LRU cache of parsed device signing keys.
const deviceKeyCacheCap = 16384

type deviceKeyCacheKey struct {
	deviceID   string
	pubkeyHash [32]byte
}

// DevicePrincipal is the authenticated identity of a live linked device.
type DevicePrincipal struct {
	UserID   string
	DeviceID string
	OrgID    string
	// ExportOnly: it was linked from an export-only sign-in and may only read (WithExportReads).
	ExportOnly bool
	// ReadOnly: it was linked by a sign-in on a phone (SignInPhone), which lasts until SignInUntil.
	ReadOnly    bool
	SignInUntil time.Time
}

func (s *Store) cachedDeviceKey(id, pubkey string) (*DeviceKey, error) {
	ck := deviceKeyCacheKey{deviceID: id, pubkeyHash: sha256.Sum256([]byte(pubkey))}
	if key, ok := s.deviceKeys.get(ck); ok {
		return key, nil
	}
	raw, err := base64.StdEncoding.DecodeString(pubkey)
	if err != nil {
		return nil, err
	}
	key, err := ParseDeviceKey(raw)
	if err != nil {
		return nil, err
	}
	s.deviceKeys.put(ck, key, deviceKeyCacheCap)
	return key, nil
}

// DeviceUser returns the active principal a live device token belongs to. verify gets the device's
// ID and enrolled key (nil for an unsigned device) and runs before anything else is revealed or
// written, so a token without its key learns nothing and keeps nothing alive; its error is
// returned as is. A token revoked in the last 30 days, or in the last 365 if the device is to
// wipe, is ErrDeviceRevoked; anything else unusable is ErrDenied.
func (s *Store) DeviceUser(ctx context.Context, token string, verify func(id string, key *DeviceKey) error) (string, error) {
	p, err := s.DeviceAuth(ctx, token, verify)
	return p.UserID, err
}

// DeviceAuth authenticates a live linked device token and returns its user, device and org IDs.
// It shares the exact verification order and revocation semantics of DeviceUser while avoiding
// follow-up UserOrg lookups on every authenticated request. A read-only link is ErrReadOnly or
// ErrSignInAgain unless ctx and its sign-in admit it (WithReadOnly), once it is known not to be revoked.
func (s *Store) DeviceAuth(ctx context.Context, token string, verify func(id string, key *DeviceKey) error) (DevicePrincipal, error) {
	if !strings.HasPrefix(token, DevicePrefix) {
		return DevicePrincipal{}, ErrDenied
	}
	hash := deviceHash(token)
	p, err := s.authDevice(ctx, byToken, hash, verify)
	if !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	if p, err = s.authDevice(ctx, byOldToken, hash, verify); !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	return DevicePrincipal{}, s.endedDevice(ctx, hash, s.nowTime().UTC())
}

// How authDevice finds a device row: by its token, by the token its last renewal replaced
// (SignInPhone), or by its ID, which proves nothing by itself, so only for a read-only link that is
// about to be renewed (RenewablePhone).
const (
	byToken    = `d.hash=?`
	byOldToken = `d.old_hash<>'' AND d.old_hash=?`
	byID       = `d.read_only=1 AND d.id=?`
)

// authDevice is DeviceAuth for the one row that by finds with value; sql.ErrNoRows if there is none.
func (s *Store) authDevice(ctx context.Context, by, value string, verify func(id string, key *DeviceKey) error) (DevicePrincipal, error) {
	t := s.nowTime().UTC()
	var id, user, org, pubkey, platform, created string
	var lastUsed, revokedAt, hardExpiresAt, wipe, signInUntil int64
	var active, fenced, ended, accountUnread, exportOnly, signedIn, readOnly, renewed, signInFenced bool
	var bar Bar
	keyColumn := `d.pubkey`
	if by == byOldToken {
		keyColumn = `d.old_pubkey`
	}
	fencedSQL, fencedArgs := s.vaultBrowserFencedSQL("d")
	qArgs := append(fencedArgs, value)
	err := s.db.QueryRowContext(ctx, `SELECT d.id,d.user_id,d.org_id,d.created,d.last_used,d.revoked_at,d.wipe,`+keyColumn+`,d.platform,d.hard_expires_at,d.export_only,CASE WHEN d.export_only=1 THEN `+liveExportSQL("d.session_hash")+` AND `+exportPrincipal("d.user_id")+` ELSE `+activePrincipal("d.user_id")+` END,d.export_only=0 OR `+liveExportSQL("d.session_hash")+`,`+fencedSQL+`,`+userBar("d.user_id")+`,`+accessEnded("d.user_id")+`,`+unread("d.user_id")+`,d.read_only=1,d.sign_in_until,d.old_hash<>'',d.read_only=1 AND `+s.ssoFencedSQL("d")+` FROM drive_devices d WHERE `+by, qArgs...).Scan(&id, &user, &org, &created, &lastUsed, &revokedAt, &wipe, &pubkey, &platform, &hardExpiresAt, &exportOnly, &active, &signedIn, &fenced, &bar, &ended, &accountUnread, &readOnly, &signInUntil, &renewed, &signInFenced)
	if err != nil {
		return DevicePrincipal{}, err
	}
	if (platform == VaultBrowserPlatform) != vaultBrowserDevice(ctx) {
		return DevicePrincipal{}, ErrDenied
	}
	var key *DeviceKey
	if pubkey != "" {
		if key, err = s.cachedDeviceKey(id, pubkey); err != nil {
			return DevicePrincipal{}, err
		}
	}
	// A keyed device proves its key before anything is revealed. A device linked before signing
	// has only its token: it is still told it was revoked, so it wipes, and refused after that.
	if key != nil {
		if err := verify(id, key); err != nil {
			return DevicePrincipal{}, err
		}
	}
	if revokedAt != 0 {
		atEnd := wipe == wipeEnded || wipe == wipeQueuedEnded
		if t.Sub(time.Unix(revokedAt, 0)) >= revokedKeep(wipe) {
			return DevicePrincipal{}, ErrDenied
		}
		// Whether the access has ended cannot be told now, or a link that only the restore ended is paused.
		if accountUnread && (atEnd || wipe == wipeNone || wipe == linkExpired) || bar == HeldByCell && atEnd || wipe == linkRestored && (accountUnread || bar != NotBarred) {
			return DevicePrincipal{}, ErrHeld
		}
		if wipe == linkRestored || wipe == linkExpired {
			return DevicePrincipal{}, ErrDenied
		}
		return DevicePrincipal{}, ErrDeviceRevoked{Wipe: wipe == wipeNow || atEnd && ended, WipePending: wipe == wipeQueued || wipe == wipeQueuedKept || wipe == wipeQueuedEnded && !ended}
	}
	idleLimit, hardLimit := s.deviceLimits(platform)
	// An export-only sign-in that is gone is the person's own end, whatever stopped the org.
	if fenced || !signedIn {
		return DevicePrincipal{}, ErrDenied
	}
	// A bar is not the person's: the device is refused with it below, once its use is recorded.
	if (!active && bar == NotBarred) || t.Sub(time.Unix(lastUsed, 0)) >= idleLimit {
		return DevicePrincipal{}, ErrDenied
	}
	if hardLimit > 0 {
		createdAt, err := parseDeviceCreated(created)
		if err != nil {
			return DevicePrincipal{}, ErrDenied
		}
		absDeadline := createdAt.Add(hardLimit)
		if hardExpiresAt > 0 {
			// A read-only link starts anew with each sign-in, and keeps the date it was linked.
			if rowHard := time.Unix(hardExpiresAt, 0).UTC(); readOnly || rowHard.Before(absDeadline) {
				absDeadline = rowHard
			}
		}
		if !t.Before(absDeadline) {
			return DevicePrincipal{}, ErrDenied
		}
	}
	if key == nil {
		if err := verify(id, nil); err != nil {
			return DevicePrincipal{}, err
		}
	}
	p := DevicePrincipal{UserID: user, DeviceID: id, OrgID: org, ExportOnly: exportOnly, ReadOnly: readOnly}
	if by != byToken {
		// This is no use of the link: neither its clock nor the replaced token is touched.
		if !active {
			return DevicePrincipal{}, bar.Or(ErrDenied)
		}
		if by == byOldToken {
			return DevicePrincipal{}, ErrSignInAgain
		}
		return p, nil
	}
	if renewed {
		// The phone has its new token and key, so the ones before them are over.
		if _, err = s.db.ExecContext(ctx, `UPDATE drive_devices SET old_hash='',old_pubkey='' WHERE id=? AND hash=?`, id, value); err != nil {
			return DevicePrincipal{}, err
		}
	}
	// A barred device that keeps asking is in use: its idle clock, and PruneDevices, never end it
	// for a bar it could not get past.
	if t.Sub(time.Unix(lastUsed, 0)) >= deviceTouch {
		if _, err = s.db.ExecContext(ctx, `UPDATE drive_devices SET last_used=? WHERE id=?`, t.Unix(), id); err != nil {
			return DevicePrincipal{}, err
		}
	}
	// Before the bar, so that a paused organization changes nothing in what the program is told. Its use
	// is recorded above: the person sees the link, and can revoke it, for as long as it keeps asking.
	if s.programRefused(platform, readOnly) {
		return DevicePrincipal{}, ErrProgramNotSupported
	}
	if !active {
		return DevicePrincipal{}, bar.Or(ErrDenied)
	}
	if exportOnly && ctx.Value(exportReadsKey{}) == nil {
		return DevicePrincipal{}, ErrExportOnly
	}
	if readOnly {
		if ctx.Value(readOnlyKey{}) == nil {
			return DevicePrincipal{}, ErrReadOnly
		}
		if !signInFenced && t.Unix() < signInUntil {
			p.SignInUntil = time.Unix(signInUntil, 0).UTC()
		} else if ctx.Value(signedOutKey{}) == nil {
			return DevicePrincipal{}, ErrSignInAgain
		}
	}
	return p, nil
}

// Devices lists the user's live (unrevoked and unexpired) devices.
func (s *Store) Devices(ctx context.Context, user string) ([]Device, error) {
	if isPeer(ctx) {
		return nil, ErrDenied
	}
	clause, args := s.deviceLiveClause(s.nowTime().UTC())
	qArgs := append([]any{user}, args...)
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,platform,created,last_used FROM drive_devices WHERE user_id=? AND `+clause+` ORDER BY created`, qArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Device{}
	for rows.Next() {
		var d Device
		if err = rows.Scan(&d.ID, &d.Name, &d.Platform, &d.Created, &d.LastUsed); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// The drive_devices.wipe states, and what a revoked device is told when it asks. "ended" is an
// account that is inactive or gone (accessEnded); "wait" is WipePending, which the user can still
// confirm (PendingWipes) while their account is active.
//
//	state                                                account active  ended      told for
//	wipeNone         unlinked                            keep files      keep       30 days
//	wipeNow          unlinked with a wipe                wipe            wipe       365 days
//	wipeQueued       a wipe asked for, not confirmed     wait            wait       30 days
//	wipeEnded        unlinked, then access ended         keep files      wipe       365 days
//	wipeQueuedEnded  asked for, then access ended        wait            wipe       365 days
//	wipeQueuedKept   the same, but that end wipes nothing  wait          wait       365 days
//
// An end of access that wipes (EndUserAccess) turns the first and fourth into wipeEnded and those
// asked for into wipeQueuedEnded. One that wipes nothing (a policy locked to that, KeepFiles, a
// strike) takes such a mark back (DropOldWipes): what the end of access says is fixed then, not when
// the device asks. What the person asked for is never lost on the way, however often access ends and
// comes back. While the cell holds the account, the two that depend on it answer "try again".
//
// A deleted account's rows are recorded as "ended" says (recordEndedDevices), with "wait" as "keep",
// as nobody is left to confirm. If the member deleted it, their phones become wipeNow, and
// so do those of an org that is gone (endGoneOrg). TestWhatARevokedDeviceIsTold has it all.
//
// linkRestored is a link that restoring a multi-tenant database ended (FenceDevices). It is as unknown as if
// its row were gone, which stays for 365 days only so that a later sign-out everywhere, or the end of the account
// or org, still reaches the device, as with linkExpired. Until KyIdentity has sent the account anew, or for
// unreadKept (forgetUnread), it, linkExpired, wipeNone and the two that depend on the account, which an end of
// access since the backup makes of the others, answer "try again"; what was asked for can be confirmed meanwhile.
// linkRestored answers so during a pause too, as the link would have been paused, but for 30 days at most
// (revokedKeep).
//
// linkExpired is a link that ran out, or that ended only to have the person sign in again
// (RevokeLinkedDevices, RequireSignInAgain). It gets the plain refusal of an unknown token, for 365 days, so that a later sign-out
// everywhere, or the end of the account or org, still reaches the device: that makes it wipeNone first, as if
// the link had been live. Nothing makes a revoked link an expired one.
const (
	wipeNone        = 0
	wipeNow         = 1
	wipeQueued      = 2
	wipeEnded       = 3
	wipeQueuedEnded = 4
	wipeQueuedKept  = 5
	linkRestored    = 6
	linkExpired     = 7
)

// confirmable matches the rows whose wipe the user can still confirm; its arguments are the starts of
// revokedKeep for wipeQueued and for the other two.
const confirmable = `(wipe=2 AND revoked_at>? OR wipe IN (4,5) AND revoked_at>?)`

// revokedKeep is how long a revoked device is told so. One whose link a restore ended may be told to try
// again as long; its row stays for deviceEndedKeep.
func revokedKeep(wipe int64) time.Duration {
	if wipe == wipeNone || wipe == wipeQueued || wipe == linkRestored {
		return deviceRevokedKeep
	}
	return deviceEndedKeep
}

// revokedOut matches the rows to delete, past revokedKeep; its arguments are the two starts of it.
const revokedOut = `(revoked_at>0 AND revoked_at<CASE WHEN wipe IN (0,2) THEN CAST(? AS BIGINT) ELSE CAST(? AS BIGINT) END)`

// stillTold matches the revoked rows that are kept; its arguments are the two starts of revokedKeep.
const stillTold = `(revoked_at>CASE WHEN wipe IN (0,2) THEN CAST(? AS BIGINT) ELSE CAST(? AS BIGINT) END)`

// RevokeDevice stops one of the user's devices at once; the token keeps answering with wipe
// for 30 days. A queued wipe revokes without wiping until WipeRevokedDevice confirms it.
func (s *Store) RevokeDevice(ctx context.Context, user, id string, wipe, queued bool) error {
	if narrowed(ctx) {
		return ErrDenied
	}
	state := wipeNone
	if wipe {
		state = wipeNow
	} else if queued {
		state = wipeQueued
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=? WHERE id=? AND user_id=? AND revoked_at=0`, s.nowTime().Unix(), state, id, user)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrDenied
		}
		return event(ctx, tx, user, "device.revoked", fmt.Sprintf("%s wipe=%v queued=%v", id, wipe, queued))
	})
}

// PendingWipes lists the user's revoked devices whose wipe is queued and can still be confirmed.
func (s *Store) PendingWipes(ctx context.Context, user string) ([]Device, error) {
	if isPeer(ctx) {
		return nil, ErrDenied
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,platform,created,last_used FROM drive_devices WHERE user_id=? AND `+confirmable+` ORDER BY created`, user, s.nowTime().Add(-deviceRevokedKeep).Unix(), s.nowTime().Add(-deviceEndedKeep).Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Device{}
	for rows.Next() {
		var d Device
		if err = rows.Scan(&d.ID, &d.Name, &d.Platform, &d.Created, &d.LastUsed); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// WipeRevokedDevice confirms a queued wipe (PendingWipes), once: the device is told
// to wipe when its token next answers, for 365 days from now. ErrDenied when no such wipe is queued.
func (s *Store) WipeRevokedDevice(ctx context.Context, user, id string) error {
	if narrowed(ctx) {
		return ErrDenied
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=1,revoked_at=? WHERE id=? AND user_id=? AND `+confirmable, s.nowTime().Unix(), id, user, s.nowTime().Add(-deviceRevokedKeep).Unix(), s.nowTime().Add(-deviceEndedKeep).Unix())
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n != 1 {
			return ErrDenied
		}
		return event(ctx, tx, user, "device.wipe_confirmed", id)
	})
}

// UnlinkDevice revokes the device that token belongs to, without wipe: the user unlinked it
// from the computer itself, which keeps its files.
func (s *Store) UnlinkDevice(ctx context.Context, user, token string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var id string
		err := tx.QueryRowContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=0 WHERE hash=? AND user_id=? AND revoked_at=0 RETURNING id`, s.nowTime().Unix(), deviceHash(token), user).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		}
		if err != nil {
			return err
		}
		return event(ctx, tx, user, "device.revoked", id+" wipe=false")
	})
}

// maxFenceBatches bounds the batches one prune reconciles; the next prune continues.
const maxFenceBatches = 20

// ranOut matches the live links past their idle or hard limit at a time: of vault browsers, or of computers
// and phones.
func (s *Store) ranOut(at time.Time, browsers bool) (string, []any) {
	of, idle, hard := `<>`, HostedNativeDeviceIdle, HostedNativeDeviceHard
	if browsers {
		of, idle, hard = `=`, HostedVaultBrowserIdle, HostedVaultBrowserHard
	}
	if !s.Multi() {
		return `(revoked_at=0 AND platform` + of + `? AND last_used<?)`, []any{VaultBrowserPlatform, at.Add(-deviceIdle).Unix()}
	}
	return `(revoked_at=0 AND platform` + of + `? AND (last_used<=? OR (hard_expires_at>0 AND hard_expires_at<=?) OR (hard_expires_at=0 AND julianday(created)<=julianday(?))))`,
		[]any{VaultBrowserPlatform, at.Add(-idle).Unix(), at.Unix(), at.Add(-hard).Format(time.RFC3339Nano)}
}

// PruneDevices deletes devices past revocation retention, vault browsers past their idle or hard limit
// and expired device codes. A computer or phone past its limit becomes linkExpired. Before it removes
// an expired logout fence it ends what the fence still covers, in bounded batches
// (ReconcileLogoutFences), so an interrupted logout never revives a stranded device or code. What a device of a deleted org is told stays (recordGoneDevices).
func (s *Store) PruneDevices(ctx context.Context, at time.Time) error {
	at = at.UTC()
	for more, i := true, 0; more && i < maxFenceBatches; i++ {
		err := s.transaction(ctx, func(tx *sql.Tx) (err error) {
			more, err = s.ReconcileLogoutFences(ctx, tx, at)
			return err
		})
		if err != nil {
			return err
		}
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		ranOut, args := s.ranOut(at, false)
		if _, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=? WHERE `+ranOut, append([]any{at.Unix(), linkExpired}, args...)...); err != nil {
			return err
		}
		if err := s.endOlderGoneOrgs(ctx, tx); err != nil {
			return err
		}
		out, args := s.ranOut(at, true)
		out, args = revokedOut+` OR `+out, append([]any{at.Add(-deviceRevokedKeep).Unix(), at.Add(-deviceEndedKeep).Unix()}, args...)
		// The purge that records what a deleted org's devices are told may still be waiting.
		if err := s.recordGoneDevices(ctx, tx, out, args...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_devices WHERE `+out, args...); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_ended_devices WHERE ended<?`, at.Add(-deviceEndedKeep).Unix()); err != nil {
			return err
		}
		if err := forgetUnread(ctx, tx, at.Add(-unreadKept)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_orgs SET resync_since=0 WHERE resync_since>0 AND restored_at<?`, at.Add(-unreadKept).Unix()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM drive_removals WHERE until<?`, at.UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_devices SET sign_in_binding='' WHERE sign_in_binding<>'' AND sign_in_binding_until<=?`, at.Unix()); err != nil {
			return err
		}
		// The trigger of schema 68 drops the tokens of a sign-in that was ended; this one ran out.
		if _, err := tx.ExecContext(ctx, `UPDATE drive_devices SET `+dropPhoneTokens+` WHERE identity_tokens<>'' AND sign_in_until<=?`, at.Unix()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM drive_device_codes WHERE expires<?`, at.Unix())
		return err
	})
}

func secret256() string {
	raw := make([]byte, 32)
	rand.Read(raw)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func validPlatform(p string) bool { return p == "windows" || p == "macos" || p == "linux" }

func validPhone(p string) bool { return p == "android" || p == "ios" }

// validChallenge is an S256 PKCE challenge: base64url of 32 bytes, unpadded.
func validChallenge(c string) bool {
	b, err := base64.RawURLEncoding.Strict().DecodeString(c)
	return err == nil && len(b) == sha256.Size
}

// validVerifier is RFC 7636's code_verifier: 43-128 unreserved characters.
func validVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-._~", r)) {
			return false
		}
	}
	return true
}

// loopbackRedirect accepts only http://127.0.0.1:<port> or http://[::1]:<port> with an
// optional path (RFC 8252 §7.3): no names, userinfo, query or fragment, and only the canonical
// spelling, so no parser can read it as another host.
func loopbackRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 200 || u.Scheme != "http" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || u.String() != raw {
		return false
	}
	host, port := u.Hostname(), u.Port()
	n, err := strconv.Atoi(port)
	return (host == "127.0.0.1" || host == "::1") && u.Host == net.JoinHostPort(host, port) && err == nil && n > 0 && n < 65536 && strconv.Itoa(n) == port
}
