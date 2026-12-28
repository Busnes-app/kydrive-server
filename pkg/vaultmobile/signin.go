package vaultmobile

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/google/uuid"
)

// signInError is a sign-in that has to start again. Its text is one of these codes, for the app to
// word; ky-ui's keyring.js has the same ones.
type signInError string

func (e signInError) Error() string { return string(e) }

const (
	errAuthorizeURL = signInError("invalid_authorize_url") // KyDrive's answer is not this sign-in's page
	errNoKey        = signInError("continued_without_key") // the person went on without unlocking
	errDowngrade    = signInError("downgrade_refused")     // not an X-Wing handoff
	errDecrypt      = signInError("decrypt_failed")        // the handoff or the copy does not open
	errNoEnvelope   = signInError("no_keyring_envelope")   // the account's recovery key is not under its keyring
)

var errSignInOver = errors.New("The sign-in is over")

const (
	keyringApp      = "kydrive"
	xwingMarker     = "xwing:1"
	packetBytes     = 1 + 1120 + 32 + 16 // version, encapsulation, subkey, tag
	envelopeVersion = 1
	envelopeHeader  = 1 + 4 + 12 // version, key version, nonce
)

// SignIn is one sign-in through the browser: its one-time keyring key and PKCE verifier, which never
// leave the phone, and the checks of what comes back (KyIdentity's docs/KEYRING.md).
type SignIn struct {
	mu       sync.Mutex
	over     bool // its secrets are gone
	saved    savedSignIn
	issuer   string
	client   string
	redirect string
	key      xwing.PrivateKey
	pk       string
	code     string
	fragment url.Values
}

type savedSignIn struct {
	Seed     []byte `json:"seed"`
	Verifier string `json:"verifier"`
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
}

// signInTrust is what the app is built with for signing in, in the same JSON as Trust.
type signInTrust struct {
	Issuer   string `json:"identity_origin"`
	Client   string `json:"client_id"`
	Redirect string `json:"redirect_uri"`
}

// NewSignIn begins a sign-in with fresh keys. trust is Trust as JSON with client_id and redirect_uri.
func NewSignIn(trust []byte) (_ *SignIn, err error) {
	defer caught(&err)
	key, err := xwing.Generate()
	if err != nil {
		return nil, err
	}
	verifier := make([]byte, 32)
	if _, err := rand.Read(verifier); err != nil {
		return nil, err
	}
	return newSignIn(trust, savedSignIn{Seed: key.Seed(), Verifier: base64.RawURLEncoding.EncodeToString(verifier)})
}

// RestoreSignIn continues the sign-in Save returned: the app may have been stopped behind the browser.
func RestoreSignIn(trust, saved []byte) (_ *SignIn, err error) {
	defer caught(&err)
	var s savedSignIn
	if json.Unmarshal(saved, &s) != nil || s.Verifier == "" || s.State == "" || s.Nonce == "" {
		return nil, errors.New("Invalid saved sign-in")
	}
	return newSignIn(trust, s)
}

func newSignIn(trust []byte, s savedSignIn) (*SignIn, error) {
	var t signInTrust
	if json.Unmarshal(trust, &t) != nil || !httpsOrigin(t.Issuer) || t.Client == "" || !strings.HasPrefix(t.Redirect, "https://") {
		return nil, errors.New("Invalid sign-in configuration")
	}
	key, err := xwing.FromSeed(s.Seed)
	if err != nil {
		return nil, errors.New("Invalid saved sign-in")
	}
	return &SignIn{saved: s, issuer: t.Issuer, client: t.Client, redirect: t.Redirect, key: key,
		pk: base64.RawURLEncoding.EncodeToString(key.Public().Bytes())}, nil
}

// httpsOrigin accepts https://host[:port] and nothing after it.
func httpsOrigin(s string) bool {
	rest, ok := strings.CutPrefix(s, "https://")
	return ok && rest != "" && !strings.ContainsAny(rest, "/?#|@")
}

// PublicKey is keyring_pk for KyDrive's sign-in start.
func (s *SignIn) PublicKey() string { return s.pk }

// Challenge is the PKCE code_challenge (S256) for KyDrive's sign-in start.
func (s *SignIn) Challenge() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.challenge()
}

func (s *SignIn) challenge() string {
	sum := sha256.Sum256([]byte(s.saved.Verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// Verifier is the PKCE code_verifier for the exchange, "" once the sign-in is over.
func (s *SignIn) Verifier() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saved.Verifier
}

// Close ends a sign-in the person gave up. One that Identity answered, or that came back with an error, is
// over already. Every function refuses from then on; the app deletes what Save returned.
func (s *SignIn) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finish()
}

// finish clears the seed and lets go of the rest, which Go cannot overwrite.
func (s *SignIn) finish() {
	clear(s.saved.Seed)
	s.over, s.saved, s.key, s.code, s.fragment = true, savedSignIn{}, xwing.PrivateKey{}, "", nil
}

// Authorize checks the page KyDrive wants opened before the browser goes there. It must be
// KyIdentity's and carry this sign-in's own values, each once: another keyring_pk would hand the
// account's keyring to whoever holds its key. The app saves the sign-in after it.
func (s *SignIn) Authorize(page string) (err error) {
	defer caught(&err)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		return errSignInOver
	}
	u, err := url.Parse(page)
	if err != nil || !strings.HasPrefix(page, s.issuer+"/") || u.User != nil || u.Fragment != "" || strings.Contains(page, "#") {
		return errAuthorizeURL
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return errAuthorizeURL
	}
	for _, v := range q {
		if len(v) != 1 {
			return errAuthorizeURL
		}
	}
	for name, want := range map[string]string{"response_type": "code", "client_id": s.client, "redirect_uri": s.redirect,
		"code_challenge": s.challenge(), "code_challenge_method": "S256", keyringhandoff.Param: s.pk} {
		if q.Get(name) != want {
			return errAuthorizeURL
		}
	}
	// These would replace what was just compared, or where the answer goes.
	if q.Has("request") || q.Has("request_uri") || q.Has("response_mode") || q.Get("state") == "" || q.Get("nonce") == "" {
		return errAuthorizeURL
	}
	for _, p := range strings.Fields(q.Get("prompt")) {
		if strings.EqualFold(p, "none") {
			return errAuthorizeURL
		}
	}
	s.saved.State, s.saved.Nonce = q.Get("state"), q.Get("nonce")
	return nil
}

// Save returns the sign-in for the app to seal with its own key while the browser is open.
func (s *SignIn) Save() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		return nil, errSignInOver
	}
	if s.saved.State == "" {
		return nil, errAuthorizeURL
	}
	return json.Marshal(s.saved)
}

// Landing is what a link opened in the app is to this sign-in.
type Landing struct {
	// Mine is false for a link that is not this sign-in's answer. Any app can send one, so it
	// changes nothing: the sign-in goes on waiting.
	Mine bool `json:"mine"`
	// Code is for the exchange; State goes with it.
	Code  string `json:"code,omitempty"`
	State string `json:"state,omitempty"`
	// Error is KyIdentity's error code when the person did not sign in.
	Error string `json:"error,omitempty"`
}

// Land reads the link KyIdentity returned to, and returns a Landing as JSON.
func (s *SignIn) Land(link string) (_ []byte, err error) {
	defer caught(&err)
	s.mu.Lock()
	defer s.mu.Unlock()
	return json.Marshal(s.land(link))
}

func (s *SignIn) land(link string) Landing {
	base, fragment, _ := strings.Cut(link, "#")
	address, query, _ := strings.Cut(base, "?")
	q, err := url.ParseQuery(query)
	if err != nil || address != s.redirect || s.saved.State == "" || len(q["state"]) != 1 ||
		subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(s.saved.State)) != 1 {
		return Landing{}
	}
	if q.Has("error") {
		s.finish()
		return Landing{Mine: true, Error: q.Get("error")}
	}
	if len(q["code"]) != 1 || q.Get("code") == "" {
		s.finish()
		return Landing{Mine: true, Error: "invalid_request"}
	}
	s.code = q.Get("code")
	if s.fragment, err = url.ParseQuery(fragment); err != nil {
		s.fragment = url.Values{"kh": nil} // there, and not readable
	}
	return Landing{Mine: true, Code: s.code, State: s.saved.State}
}

// Identity opens the account's vault identity for the app to seal (OpenAccount). binding is KyDrive's
// answer to the claim after the exchange; org, user and fingerprint are the account's at KyDrive, and stored is
// GET /api/vault-recovery. The keyring's key itself is kept nowhere. The sign-in is over after it, whatever it
// returns: the binding was given out once.
func (s *SignIn) Identity(binding []byte, org, user string, stored []byte, fingerprint string) (_ []byte, err error) {
	defer caught(&err)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.over {
		return nil, errSignInOver
	}
	defer s.finish()
	var b keyringhandoff.Binding
	if json.Unmarshal(binding, &b) != nil || s.code == "" || b.Issuer != s.issuer || b.ClientID != s.client || b.RedirectURI != s.redirect ||
		b.KeyringPK != s.pk || b.Code != s.code || b.Nonce != s.saved.Nonce || org == "" || b.OrgID != org || b.UserID == "" {
		return nil, errDecrypt
	}
	subkey, version, err := s.open(b)
	if err != nil {
		return nil, err
	}
	defer clear(subkey)
	var up struct {
		Envelope []byte `json:"keyring_envelope"`
	}
	if json.Unmarshal(stored, &up) != nil {
		return nil, errDecrypt
	}
	if len(up.Envelope) == 0 {
		return nil, errNoEnvelope
	}
	recovery, err := openEnvelope(subkey, keyringApp, b.OrgID, b.UserID, "recovery", version, up.Envelope)
	if err != nil {
		return nil, err
	}
	defer clear(recovery)
	return restoreIdentity(org, user, string(recovery), stored, fingerprint)
}

// open opens the handoff: KyDrive's subkey of the account's keyring, and the keyring's key version.
func (s *SignIn) open(b keyringhandoff.Binding) ([]byte, int, error) {
	if !s.fragment.Has("kh") {
		return nil, 0, errNoKey
	}
	for _, name := range []string{"kh", "kh_pk", "kh_kv", "kh_rv"} {
		if len(s.fragment[name]) != 1 {
			return nil, 0, errDecrypt
		}
	}
	packet, err := base64.RawURLEncoding.Strict().DecodeString(s.fragment.Get("kh"))
	if s.fragment.Get("kh_pk") != xwingMarker || err != nil || len(packet) != packetBytes || packet[0] != 1 {
		return nil, 0, errDowngrade
	}
	version, err := strconv.ParseUint(s.fragment.Get("kh_kv"), 10, 31)
	id, idErr := uuid.Parse(s.fragment.Get("kh_rv"))
	if err != nil || version < 1 || idErr != nil || !strings.EqualFold(id.String(), s.fragment.Get("kh_rv")) {
		return nil, 0, errDecrypt
	}
	info, aad, err := keyringhandoff.HandoffTranscript(b, int(version), s.fragment.Get("kh_rv"))
	if err != nil {
		return nil, 0, errDecrypt
	}
	subkey, err := xwing.Open(s.key, info, aad, packet)
	if err != nil || len(subkey) != 32 {
		return nil, 0, errDecrypt
	}
	return subkey, int(version), nil
}

// openEnvelope opens a keyring/1 envelope, as ky-ui's keyring.js seals it.
func openEnvelope(subkey []byte, app, org, user, purpose string, version int, envelope []byte) ([]byte, error) {
	if len(envelope) < envelopeHeader+16 || envelope[0] != envelopeVersion || version < 1 || version > math.MaxInt32 ||
		binary.BigEndian.Uint32(envelope[1:5]) != uint32(version) {
		return nil, errDecrypt
	}
	parts := []string{app + "/keyring-wrap/v1", org, user, purpose, strconv.Itoa(version)}
	for _, p := range parts {
		if p == "" || strings.Contains(p, "\x00") {
			return nil, errDecrypt
		}
	}
	info := strings.Join(parts, "\x00")
	key, err := hkdf.Key(sha256.New, subkey, make([]byte, 32), info, 32)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := gcm.Open(nil, envelope[5:envelopeHeader], envelope[envelopeHeader:], []byte(info))
	if err != nil {
		return nil, errDecrypt
	}
	return plain, nil
}
