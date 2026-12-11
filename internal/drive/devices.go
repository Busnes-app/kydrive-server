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
	DevicePrefix         = "kyd_"
	VaultBrowserPlatform = "vault-browser"
	devicesPerUser       = 20
	deviceCodeLife       = 60 * time.Second
	phoneCodeLife        = 120 * time.Second
	deviceIdle           = 90 * 24 * time.Hour
	deviceRevokedKeep    = 30 * 24 * time.Hour
	deviceTouch          = 5 * time.Minute
)

type Device struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Platform string `json:"platform"`
	Created  string `json:"created"`
	LastUsed int64  `json:"last_used"`
}

// ErrDeviceRevoked answers a revoked token for 30 days, telling the device whether to wipe.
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
	code := secret256()
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := liveLogin(ctx, tx); err != nil {
			return err
		}
		if err := deviceSlot(ctx, tx, user); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO drive_device_codes(code_hash,user_id,name,platform,challenge,expires,org_id) VALUES(?,?,?,?,?,?,`+userOrg("?")+`)`, tokenHash(code), user, name, platform, challenge, time.Now().Add(deviceCodeLife).Unix(), user)
		return err
	})
	return code, err
}

// ApprovePhone returns a one-time code, valid 120 seconds, that the signed-in user shows as a
// QR code for a phone to scan. A phone code carries no challenge: whoever holds it first links.
func (s *Store) ApprovePhone(ctx context.Context, user string) (string, error) {
	if _, service := ctx.Value(serviceAccessKey{}).(ServiceAccess); service || narrowed(ctx) {
		return "", ErrDenied
	}
	code := secret256()
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := liveLogin(ctx, tx); err != nil {
			return err
		}
		if err := deviceSlot(ctx, tx, user); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO drive_device_codes(code_hash,user_id,name,platform,challenge,expires,org_id) VALUES(?,?,'','','',?,`+userOrg("?")+`)`, tokenHash(code), user, time.Now().Add(phoneCodeLife).Unix(), user)
		return err
	})
	return code, err
}

// RedeemLink spends a computer's code once, checks the verifier against its S256 challenge and
// returns a new device token and its user. Any failure is ErrDenied and burns the code.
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

// RedeemPhone spends a phone code from ApprovePhone once and links the named phone. Any failure
// is ErrDenied and burns the code.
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
	denied := false
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		denied = false
		token = ""
		var name, platform, challenge string
		var expires int64
		err := tx.QueryRowContext(ctx, `SELECT user_id,name,platform,challenge,expires FROM drive_device_codes WHERE code_hash=?`, tokenHash(code)).Scan(&user, &name, &platform, &challenge, &expires)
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
		} else if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.Join(err, ErrDenied)
		}
		if time.Now().Unix() >= expires || !proven(challenge) {
			denied = true // commit the burn
			return nil
		}
		if platform == "" {
			name, platform = phoneName, phonePlatform
		}
		if err := deviceSlot(ctx, tx, user); err != nil {
			return err
		}
		token = DevicePrefix + secret256()
		id := uuid.NewString()
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_devices(id,user_id,name,platform,hash,created,last_used,pubkey,org_id) VALUES(?,?,?,?,?,?,?,?,`+userOrg("?")+`)`, id, user, name, platform, tokenHash(token), now(), time.Now().Unix(), base64.StdEncoding.EncodeToString(key), user); err != nil {
			return err
		}
		return event(ctx, tx, user, "device.linked", id)
	})
	if err != nil || denied {
		return "", "", errors.Join(err, ErrDenied)
	}
	return token, user, nil
}

// deviceSlot requires an active principal with fewer than 20 live devices.
func deviceSlot(ctx context.Context, tx *sql.Tx, user string) error {
	var active bool
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT `+activePrincipal("?"), user).Scan(&active); err != nil {
		return err
	}
	if !active {
		return ErrDenied
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM drive_devices WHERE user_id=? AND revoked_at=0`, user).Scan(&count); err != nil {
		return err
	}
	if count >= devicesPerUser {
		return fmt.Errorf("%w: at most %d linked devices", ErrQuota, devicesPerUser)
	}
	return nil
}

// DeviceUser returns the active principal a live device token belongs to. verify gets the device's
// ID and enrolled key (nil for an unsigned device) and runs before anything else is revealed or
// written, so a token without its key learns nothing and keeps nothing alive; its error is
// returned as is. A token revoked in the last 30 days is ErrDeviceRevoked; anything else
// unusable is ErrDenied.
func (s *Store) DeviceUser(ctx context.Context, token string, verify func(id string, key *DeviceKey) error) (string, error) {
	if !strings.HasPrefix(token, DevicePrefix) {
		return "", ErrDenied
	}
	var id, user, status, pubkey, platform string
	var lastUsed, revokedAt int64
	var wipe int64
	err := s.db.QueryRowContext(ctx, `SELECT d.id,d.user_id,d.last_used,d.revoked_at,d.wipe,d.pubkey,d.platform,CASE WHEN `+activePrincipal("d.user_id")+` THEN 'active' ELSE '' END FROM drive_devices d WHERE d.hash=?`, tokenHash(token)).Scan(&id, &user, &lastUsed, &revokedAt, &wipe, &pubkey, &platform, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrDenied
	}
	if err != nil {
		return "", err
	}
	if (platform == VaultBrowserPlatform) != vaultBrowserDevice(ctx) {
		return "", ErrDenied
	}
	var key *DeviceKey
	if pubkey != "" {
		raw, err := base64.StdEncoding.DecodeString(pubkey)
		if err != nil {
			return "", err
		}
		if key, err = ParseDeviceKey(raw); err != nil {
			return "", err
		}
	}
	// A keyed device proves its key before anything is revealed. A device linked before signing
	// has only its token: it is still told it was revoked, so it wipes, and refused after that.
	if key != nil {
		if err := verify(id, key); err != nil {
			return "", err
		}
	}
	t := time.Now()
	if revokedAt != 0 {
		if t.Sub(time.Unix(revokedAt, 0)) < deviceRevokedKeep {
			return "", ErrDeviceRevoked{Wipe: wipe == wipeNow, WipePending: wipe == wipeQueued}
		}
		return "", ErrDenied
	}
	if status != "active" || t.Sub(time.Unix(lastUsed, 0)) >= deviceIdle {
		return "", ErrDenied
	}
	if key == nil {
		if err := verify(id, nil); err != nil {
			return "", err
		}
	}
	if t.Sub(time.Unix(lastUsed, 0)) >= deviceTouch {
		if _, err = s.db.ExecContext(ctx, `UPDATE drive_devices SET last_used=? WHERE id=?`, t.Unix(), id); err != nil {
			return "", err
		}
	}
	return user, nil
}

// Devices lists the user's live (unrevoked) devices.
func (s *Store) Devices(ctx context.Context, user string) ([]Device, error) {
	if isPeer(ctx) {
		return nil, ErrDenied
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,platform,created,last_used FROM drive_devices WHERE user_id=? AND revoked_at=0 ORDER BY created`, user)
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

// The drive_devices.wipe states: a revoked device is told to wipe only in wipeNow. wipeQueued is
// a wipe the user asked for and has not yet confirmed with a step-up.
const (
	wipeNone   = 0
	wipeNow    = 1
	wipeQueued = 2
)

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
		res, err := tx.ExecContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=? WHERE id=? AND user_id=? AND revoked_at=0`, time.Now().Unix(), state, id, user)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.Join(err, ErrDenied)
		}
		return event(ctx, tx, user, "device.revoked", fmt.Sprintf("%s wipe=%v queued=%v", id, wipe, queued))
	})
}

// PendingWipes lists the user's devices revoked in the last 30 days whose wipe is queued.
func (s *Store) PendingWipes(ctx context.Context, user string) ([]Device, error) {
	if isPeer(ctx) {
		return nil, ErrDenied
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,name,platform,created,last_used FROM drive_devices WHERE user_id=? AND wipe=? AND revoked_at>? ORDER BY created`, user, wipeQueued, time.Now().Add(-deviceRevokedKeep).Unix())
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

// WipeRevokedDevice confirms a queued wipe: the device, revoked in the last 30 days, is told to
// wipe when its token next answers. ErrDenied when no such wipe is queued.
func (s *Store) WipeRevokedDevice(ctx context.Context, user, id string) error {
	if narrowed(ctx) {
		return ErrDenied
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE drive_devices SET wipe=1 WHERE id=? AND user_id=? AND revoked_at>? AND wipe=?`, id, user, time.Now().Add(-deviceRevokedKeep).Unix(), wipeQueued)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errors.Join(err, ErrDenied)
		}
		return event(ctx, tx, user, "device.wipe_confirmed", id)
	})
}

// UnlinkDevice revokes the device that token belongs to, without wipe: the user unlinked it
// from the computer itself, which keeps its files.
func (s *Store) UnlinkDevice(ctx context.Context, user, token string) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var id string
		err := tx.QueryRowContext(ctx, `UPDATE drive_devices SET revoked_at=?,wipe=0 WHERE hash=? AND user_id=? AND revoked_at=0 RETURNING id`, time.Now().Unix(), tokenHash(token), user).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDenied
		}
		if err != nil {
			return err
		}
		return event(ctx, tx, user, "device.revoked", id+" wipe=false")
	})
}

// PruneDevices deletes devices revoked 30 days before at or idle for 90, and expired codes.
func (s *Store) PruneDevices(ctx context.Context, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM drive_devices WHERE (revoked_at>0 AND revoked_at<?) OR (revoked_at=0 AND last_used<?)`, at.Add(-deviceRevokedKeep).Unix(), at.Add(-deviceIdle).Unix()); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM drive_device_codes WHERE expires<?`, at.Unix())
	return err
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
