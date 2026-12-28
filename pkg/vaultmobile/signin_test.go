package vaultmobile

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/Busnes-app/ky-primitives/keyringhandoff"
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/google/uuid"
)

const (
	testRedirect = "https://drive.example/auth/android/callback"
	testTrust    = `{"identity_origin":"https://id.example","client_id":"kydrive","redirect_uri":"` + testRedirect + `"}`
)

// authorizePage is the page KyDrive answers a sign-in start with, after change.
func authorizePage(s *SignIn, change func(url.Values)) string {
	q := url.Values{"response_type": {"code"}, "client_id": {"kydrive"}, "redirect_uri": {testRedirect}, "scope": {"openid"}, "state": {"state-1"}, "nonce": {"nonce-1"},
		"code_challenge": {s.Challenge()}, "code_challenge_method": {"S256"}, "keyring_pk": {s.PublicKey()}}
	if change != nil {
		change(q)
	}
	return "https://id.example/authorize?" + q.Encode()
}

func TestSignInAuthorize(t *testing.T) {
	t.Parallel()
	s, other := must(NewSignIn([]byte(testTrust))), must(NewSignIn([]byte(testTrust)))
	if s.PublicKey() == other.PublicKey() || s.Verifier() == other.Verifier() {
		t.Fatal("two sign-ins share a key")
	}
	if _, err := s.Save(); err == nil {
		t.Fatal("saved before its page was checked")
	}
	set := func(k string, v ...string) func(url.Values) { return func(q url.Values) { q[k] = v } }
	good := authorizePage(s, nil)
	for name, page := range map[string]string{
		"another keyring_pk":  authorizePage(s, set("keyring_pk", other.PublicKey())),
		"two keyring_pk":      authorizePage(s, set("keyring_pk", s.PublicKey(), other.PublicKey())),
		"no keyring_pk":       authorizePage(s, set("keyring_pk")),
		"another challenge":   authorizePage(s, set("code_challenge", other.Challenge())),
		"a plain challenge":   authorizePage(s, set("code_challenge_method", "plain")),
		"another redirect":    authorizePage(s, set("redirect_uri", testRedirect+"/x")),
		"another client":      authorizePage(s, set("client_id", "kypost")),
		"two states":          authorizePage(s, set("state", "a", "b")),
		"no state":            authorizePage(s, set("state")),
		"no nonce":            authorizePage(s, set("nonce", "")),
		"no unlock page":      authorizePage(s, set("prompt", "login None")),
		"a request object":    authorizePage(s, set("request", "x")),
		"another way back":    authorizePage(s, set("response_mode", "query")),
		"a fragment":          good + "#x",
		"an empty fragment":   good + "#",
		"another issuer":      strings.Replace(good, "id.example", "id.example.test", 1),
		"credentials":         strings.Replace(good, "https://", "https://id.example@", 1),
		"no encryption":       strings.Replace(good, "https://", "http://", 1),
		"an unreadable query": good + "&x=%zz",
	} {
		if err := s.Authorize(page); err != errAuthorizeURL {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.Authorize(good); err != nil {
		t.Fatal(err)
	}
}

func sealEnvelope(t *testing.T, subkey []byte, org, user, purpose string, version int, plain []byte) []byte {
	t.Helper()
	info := strings.Join([]string{"kydrive/keyring-wrap/v1", org, user, purpose, "1"}, "\x00")
	gcm := must(cipher.NewGCM(must(aes.NewCipher(must(hkdf.Key(sha256.New, subkey, make([]byte, 32), info, 32))))))
	head := binary.BigEndian.AppendUint32([]byte{1}, uint32(version))
	nonce := make([]byte, 12)
	return gcm.Seal(append(head, nonce...), nonce, plain, []byte(info))
}

// The whole way back from the browser: the link, KyDrive's binding and the account's copy become the
// identity, and nothing else does.
func TestSignInIdentity(t *testing.T) {
	t.Parallel()
	org, user, version := uuid.NewString(), "usr_1", uuid.NewString()
	id, recovery, subkey := must(vaultclient.GenerateIdentity()), must(vaultclient.GenerateRecoveryKey()), bytes.Repeat([]byte{7}, 32)
	begun := must(NewSignIn([]byte(testTrust)))
	if err := begun.Authorize(authorizePage(begun, nil)); err != nil {
		t.Fatal(err)
	}
	saved := must(begun.Save())
	binding := keyringhandoff.Binding{HandoffExpected: true, Issuer: "https://id.example", OrgID: org, UserID: "subject", ClientID: "kydrive",
		RedirectURI: testRedirect, Code: "code-1", Nonce: "nonce-1", KeyringPK: begun.PublicKey()}
	info, aad, err := keyringhandoff.HandoffTranscript(binding, 1, version)
	if err != nil {
		t.Fatal(err)
	}
	packet := base64.RawURLEncoding.EncodeToString(must(xwing.Seal(begun.key.Public(), info, aad, subkey)))
	upload := func(envelope []byte) []byte {
		var m map[string]any
		if err := json.Unmarshal(must(json.Marshal(must(vaultclient.RegisterRecovery(org, user, id, recovery)))), &m); err != nil {
			t.Fatal(err)
		}
		if envelope != nil {
			m["keyring_envelope"] = envelope
		}
		return must(json.Marshal(m))
	}
	secret := []byte(recovery.String())
	copy := upload(sealEnvelope(t, subkey, org, "subject", "recovery", 1, secret))
	print := id.PublicKey().Fingerprint()
	const back = testRedirect + "?code=code-1&state=state-1"
	key := "#kh=" + packet + "&kh_pk=xwing:1&kh_kv=1&kh_rv=" + version

	type try struct {
		link    string
		binding func(*keyringhandoff.Binding)
		org     string
		copy    []byte
		print   string
		want    error
	}
	run := func(c try) ([]byte, error) {
		s := must(RestoreSignIn([]byte(testTrust), saved))
		if l := s.land(c.link); !l.Mine || l.Code != "code-1" || l.State != "state-1" {
			t.Fatalf("landing %+v of %s", l, c.link)
		}
		b := binding
		if c.binding != nil {
			c.binding(&b)
		}
		seed := s.saved.Seed
		out, err := s.Identity(must(json.Marshal(b)), c.org, user, c.copy, c.print)
		signInGone(t, s, seed)
		return out, err
	}
	sealed, err := run(try{link: back + key, org: org, copy: copy, print: print})
	if err != nil {
		t.Fatal(err)
	}
	if a, err := OpenAccount(sealed, &memory{}); err != nil || must(a.secrets().Identity()).PublicKey().Fingerprint() != print {
		t.Fatalf("the identity does not open: %v", err)
	}

	flipped := must(base64.RawURLEncoding.DecodeString(packet))
	flipped[len(flipped)/2] ^= 1
	changed := base64.RawURLEncoding.EncodeToString(flipped)
	for name, c := range map[string]try{
		"no key in the link":         {link: back, want: errNoKey},
		"an unreadable fragment":     {link: back + "#%zz", want: errDecrypt},
		"another kind of key":        {link: back + strings.Replace(key, "xwing:1", "p256:1", 1), want: errDowngrade},
		"a shortened packet":         {link: back + strings.Replace(key, packet, packet[:len(packet)-4], 1), want: errDowngrade},
		"a changed packet":           {link: back + strings.Replace(key, packet, changed, 1), want: errDecrypt},
		"two packets":                {link: back + key + "&kh=" + packet, want: errDecrypt},
		"another key version":        {link: back + strings.Replace(key, "kh_kv=1", "kh_kv=2", 1), want: errDecrypt},
		"another keyring":            {link: back + strings.Replace(key, version, uuid.NewString(), 1), want: errDecrypt},
		"another person":             {binding: func(b *keyringhandoff.Binding) { b.UserID = "someone" }, want: errDecrypt},
		"another nonce":              {binding: func(b *keyringhandoff.Binding) { b.Nonce = "nonce-2" }, want: errDecrypt},
		"another code":               {binding: func(b *keyringhandoff.Binding) { b.Code = "code-2" }, want: errDecrypt},
		"another issuer":             {binding: func(b *keyringhandoff.Binding) { b.Issuer = "https://id.example.test" }, want: errDecrypt},
		"another organisation":       {org: uuid.NewString(), want: errDecrypt},
		"a copy without envelope":    {copy: upload(nil), want: errNoEnvelope},
		"an envelope for the page":   {copy: upload(sealEnvelope(t, subkey, org, "subject", "local", 1, secret)), want: errDecrypt},
		"an envelope of a later key": {copy: upload(sealEnvelope(t, subkey, org, "subject", "recovery", 2, secret)), want: errDecrypt},
		"another enrolled key":       {print: strings.Repeat("0", 64)},
	} {
		if c.link == "" {
			c.link = back + key
		}
		if c.org == "" {
			c.org = org
		}
		if c.copy == nil {
			c.copy = copy
		}
		if c.print == "" {
			c.print = print
		}
		if out, err := run(c); out != nil || err == nil || c.want != nil && err != c.want {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
}

// signInGone fails unless the sign-in is over and holds nothing secret.
func signInGone(t *testing.T, s *SignIn, seed []byte) {
	t.Helper()
	if !bytes.Equal(seed, make([]byte, xwing.SeedBytes)) || s.saved.Seed != nil || s.Verifier() != "" || s.saved.State+s.saved.Nonce+s.code != "" || s.fragment != nil ||
		s.key.Seed() != nil && !bytes.Equal(s.key.Seed(), make([]byte, xwing.SeedBytes)) {
		t.Error("the sign-in kept a secret")
	}
	_, saveErr := s.Save()
	_, identityErr := s.Identity(nil, "", "", nil, "")
	for name, err := range map[string]error{"save": saveErr, "identity": identityErr, "authorize": s.Authorize("https://id.example/authorize")} {
		if !errors.Is(err, errSignInOver) {
			t.Errorf("%s after the end: %v", name, err)
		}
	}
}

func TestSignInEnds(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(*SignIn){
		"given up": (*SignIn).Close,
		"declined": func(s *SignIn) { s.land(testRedirect + "?error=access_denied&state=state-1") },
		"no code":  func(s *SignIn) { s.land(testRedirect + "?state=state-1") },
	} {
		t.Run(name, func(t *testing.T) {
			s := must(NewSignIn([]byte(testTrust)))
			if err := s.Authorize(authorizePage(s, nil)); err != nil {
				t.Fatal(err)
			}
			seed := s.saved.Seed
			if s.land(testRedirect+"?error=access_denied&state=other").Mine || s.Verifier() == "" {
				t.Fatal("another app's link ended the sign-in")
			}
			end(s)
			signInGone(t, s, seed)
		})
	}
}

// Any app can open a link in this one: only the answer with this sign-in's state counts.
func TestSignInLanding(t *testing.T) {
	t.Parallel()
	s := must(NewSignIn([]byte(testTrust)))
	if s.land(testRedirect + "?code=c&state=").Mine {
		t.Fatal("a link before the sign-in began")
	}
	if err := s.Authorize(authorizePage(s, nil)); err != nil {
		t.Fatal(err)
	}
	for _, link := range []string{"", testRedirect, testRedirect + "?code=c", testRedirect + "?code=c&state=other", testRedirect + "?code=c&state=state-1&state=state-1",
		testRedirect + "?error=access_denied&state=other", testRedirect + "/?code=c&state=state-1", "http" + testRedirect[5:] + "?code=c&state=state-1",
		testRedirect + "?code=c&state=state-1&x=%zz", testRedirect + "#?code=c&state=state-1"} {
		if l := s.land(link); l.Mine {
			t.Errorf("%q counted: %+v", link, l)
		}
	}
	if l := s.land(testRedirect + "?error=access_denied&state=state-1"); !l.Mine || l.Error != "access_denied" || l.Code != "" {
		t.Errorf("declined: %+v", l)
	}
	s = must(NewSignIn([]byte(testTrust)))
	if err := s.Authorize(authorizePage(s, nil)); err != nil {
		t.Fatal(err)
	}
	if l := s.land(testRedirect + "?code=a&code=b&state=state-1"); l.Error == "" || l.Code != "" {
		t.Errorf("two codes: %+v", l)
	}
}

// The vectors every Krotri app's keyring code is held to: a packet a browser sealed, and envelopes.
func TestKeyringVectors(t *testing.T) {
	t.Parallel()
	var v struct {
		Handoff struct {
			Seed    string                 `json:"seed"`
			Keyring string                 `json:"keyring_version"`
			Version int                    `json:"key_version"`
			Binding keyringhandoff.Binding `json:"binding"`
			Packet  string                 `json:"sealed"`
			Subkey  string                 `json:"subkey"`
		}
		Envelopes []struct {
			App      string `json:"app"`
			Org      string `json:"org_id"`
			User     string `json:"user_id"`
			Purpose  string `json:"purpose"`
			Version  int    `json:"key_version"`
			Subkey   string `json:"subkey_hex"`
			Plain    string `json:"plaintext_hex"`
			Envelope string `json:"envelope_hex"`
		}
	}
	if err := json.Unmarshal(must(os.ReadFile("testdata/keyring.json")), &v); err != nil || len(v.Envelopes) == 0 {
		t.Fatal(err)
	}
	h := v.Handoff
	s := &SignIn{key: must(xwing.FromSeed(must(base64.RawURLEncoding.DecodeString(h.Seed)))),
		fragment: url.Values{"kh": {h.Packet}, "kh_pk": {xwingMarker}, "kh_kv": {"1"}, "kh_rv": {h.Keyring}}}
	if subkey, version, err := s.open(h.Binding); err != nil || version != h.Version || base64.RawURLEncoding.EncodeToString(subkey) != h.Subkey {
		t.Fatalf("handoff: %v", err)
	}
	for _, e := range v.Envelopes {
		plain, err := openEnvelope(must(hex.DecodeString(e.Subkey)), e.App, e.Org, e.User, e.Purpose, e.Version, must(hex.DecodeString(e.Envelope)))
		if err != nil || hex.EncodeToString(plain) != e.Plain {
			t.Errorf("%s %s: %v", e.App, e.Purpose, err)
		}
	}
}
