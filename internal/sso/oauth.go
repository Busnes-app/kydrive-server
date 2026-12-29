package sso

import (
	"cmp"
	"context"
	"crypto/fips140"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type oauthFlow struct {
	issuer       string
	clientID     string
	clientSecret string
	mu           sync.Mutex
	provider     *oidc.Provider
	verifier     *oidc.IDTokenVerifier
}

func newOAuthFlow(issuer, clientID, clientSecret string) *oauthFlow {
	return &oauthFlow{issuer: strings.TrimRight(issuer, "/"), clientID: clientID, clientSecret: clientSecret}
}

func (f *oauthFlow) getProvider(ctx context.Context) (*oidc.Provider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.provider != nil {
		return f.provider, nil
	}
	if err := requireStrongOIDCHTTPS(f.issuer); err != nil {
		return nil, err
	}
	ctx = strongOIDCContext(ctx)
	provider, err := oidc.NewProvider(ctx, f.issuer)
	if err != nil {
		return nil, err
	}
	var metadata struct {
		Issuer                           string   `json:"issuer"`
		JWKSURI                          string   `json:"jwks_uri"`
		IDTokenSigningAlgValuesSupported []string `json:"id_token_signing_alg_values_supported"`
	}
	if err := provider.Claims(&metadata); err != nil {
		return nil, err
	}
	if err := requireStrongOIDCHTTPS(provider.Endpoint().AuthURL, provider.Endpoint().TokenURL, metadata.JWKSURI); err != nil {
		return nil, err
	}
	algs, err := supportedSigningAlgs(metadata.IDTokenSigningAlgValuesSupported)
	if err != nil {
		return nil, err
	}
	jwksClient := *contextClient(ctx)
	if jwksClient.Transport == nil {
		jwksClient.Transport = http.DefaultTransport
	}
	jwksClient.Transport = strongJWKSTransport{base: jwksClient.Transport}
	if jwksClient.Timeout == 0 {
		jwksClient.Timeout = 20 * time.Second
	}
	issuer := metadata.Issuer
	if issuer == "" {
		issuer = f.issuer
	}
	// The verifier keeps key caching and rotation behind the JWKS key floor
	// while retaining RFC 9964 ML-DSA-65 AKP keys that go-oidc v3.21.0 skips.
	keySet := newRemoteJWKSKeySet(metadata.JWKSURI, &jwksClient, algs)
	f.verifier = oidc.NewVerifier(issuer, keySet, &oidc.Config{
		ClientID:             f.clientID,
		SupportedSigningAlgs: algs,
	})
	f.provider = provider
	return provider, nil
}

// allowedOIDCSigningAlgs mirrors coreos/go-oidc's asymmetric allowlist plus RFC 9964 ML-DSA-65.
var allowedOIDCSigningAlgs = map[string]bool{
	"ML-DSA-65": true,
	oidc.RS256:  true,
	oidc.RS384:  true,
	oidc.RS512:  true,
	oidc.ES256:  true,
	oidc.ES384:  true,
	oidc.ES512:  true,
	oidc.PS256:  true,
	oidc.PS384:  true,
	oidc.PS512:  true,
	oidc.EdDSA:  true,
}

func supportedSigningAlgs(advertised []string) ([]string, error) {
	if len(advertised) == 0 {
		return []string{oidc.RS256}, nil
	}
	seen := make(map[string]struct{}, len(advertised))
	out := make([]string, 0, len(advertised))
	for _, alg := range advertised {
		if !allowedOIDCSigningAlgs[alg] {
			continue
		}
		if _, dup := seen[alg]; dup {
			continue
		}
		seen[alg] = struct{}{}
		out = append(out, alg)
	}
	if len(out) == 0 {
		return nil, errors.New("OIDC provider advertises no supported asymmetric signing algorithms")
	}
	return out, nil
}

func (f *oauthFlow) config(ctx context.Context, redirectURI string) (*oauth2.Config, *oidc.Provider, error) {
	if f.issuer == "" || f.clientID == "" {
		return nil, nil, ErrProviderDisabled
	}
	provider, err := f.getProvider(ctx)
	if err != nil {
		return nil, nil, err
	}
	return &oauth2.Config{ClientID: f.clientID, ClientSecret: f.clientSecret, Endpoint: provider.Endpoint(), RedirectURL: redirectURI, Scopes: []string{oidc.ScopeOpenID, "profile", "email"}}, provider, nil
}

func (f *oauthFlow) authCodeURL(ctx context.Context, redirectURI, state, verifier, nonce string, extra ...oauth2.AuthCodeOption) (string, error) {
	return f.challengeURL(ctx, redirectURI, state, oauth2.S256ChallengeFromVerifier(verifier), nonce, extra...)
}

// challengeURL is authCodeURL for an S256 PKCE challenge whose verifier is elsewhere.
func (f *oauthFlow) challengeURL(ctx context.Context, redirectURI, state, challenge, nonce string, extra ...oauth2.AuthCodeOption) (string, error) {
	config, _, err := f.config(ctx, redirectURI)
	if err != nil {
		return "", err
	}
	return config.AuthCodeURL(state, append([]oauth2.AuthCodeOption{
		oauth2.SetAuthURLParam("code_challenge", challenge), oauth2.SetAuthURLParam("code_challenge_method", "S256"), oauth2.SetAuthURLParam("nonce", nonce)}, extra...)...), nil
}

func (f *oauthFlow) exchange(ctx context.Context, code, verifier, redirectURI, expectedNonce string) (*IdentityClaims, error) {
	config, _, err := f.config(ctx, redirectURI)
	if err != nil {
		return nil, err
	}
	ctx = strongOIDCContext(ctx)
	token, err := config.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, err
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		return nil, errors.New("missing id_token in token response")
	}
	idToken, err := f.verifier.Verify(ctx, rawIDToken)
	if err != nil || expectedNonce == "" || idToken.Nonce != expectedNonce {
		return nil, ErrInvalidIDToken
	}
	claims, err := claimsFromIDToken(idToken)
	if err != nil {
		return nil, err
	}
	claims.Tokens = Tokens{Access: token.AccessToken, Refresh: token.RefreshToken, Expiry: token.Expiry}
	return claims, nil
}

// refresh redeems a refresh token for new tokens. The provider rotates refresh tokens, so the
// caller keeps the returned one; one it omits keeps the old.
func (f *oauthFlow) refresh(ctx context.Context, refresh string) (Tokens, error) {
	config, _, err := f.config(ctx, "")
	if err != nil {
		return Tokens{}, errors.Join(errRefreshNotSent, err)
	}
	// A refresh token is presented once. When the provider advertises both client
	// authentication methods (KyIdentity does), oauth2 detects the style by sending a refused
	// request again in the other one, which would present the refresh token a second time;
	// client_secret_basic is the default (RFC 8414 §2).
	if config.Endpoint.AuthStyle == oauth2.AuthStyleAutoDetect {
		config.Endpoint.AuthStyle = oauth2.AuthStyleInHeader
	}
	token, err := presentRefresh(strongOIDCContext(ctx), config, refresh)
	if err != nil {
		return Tokens{}, err
	}
	return Tokens{Access: token.AccessToken, Refresh: cmp.Or(token.RefreshToken, refresh), Expiry: token.Expiry}, nil
}

// presentRefresh sends the refresh grant once. A failure is marked errRefreshNotSent only when
// net/http's trace shows the transport started to get a connection for the token request and
// never got one (a failed lookup, dial, proxy tunnel or TLS handshake): no byte of the request
// was written. Once a connection is handed over, the request may have reached the provider, and
// every outcome after that (any status, an unreadable body, a reset) leaves the token's fate
// unknown. A transport that does not report the trace is never marked.
func presentRefresh(ctx context.Context, config *oauth2.Config, refresh string) (*oauth2.Token, error) {
	var getting, got atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn: func(string) { getting.Store(true) },
		GotConn: func(httptrace.GotConnInfo) { got.Store(true) },
	})
	token, err := config.TokenSource(ctx, &oauth2.Token{RefreshToken: refresh}).Token()
	if err != nil && getting.Load() && !got.Load() {
		return nil, errors.Join(errRefreshNotSent, err)
	}
	return token, err
}

// RefreshRevoked reports whether err is the provider's OAuth invalid_grant answer to a refresh
// (RFC 6749 §5.2): the refresh token is spent, expired or revoked. KyIdentity answers it, without
// saying which, when a spent token comes back and it has revoked the whole family. Presenting the
// token again can never succeed; only a new sign-in can.
func RefreshRevoked(err error) bool {
	var re *oauth2.RetrieveError
	return errors.As(err, &re) && re.ErrorCode == "invalid_grant"
}

// CodeRefused is RefreshRevoked for the exchange of an authorization code: it is spent, expired or
// not this sign-in's, and only a new sign-in gets another.
func CodeRefused(err error) bool { return RefreshRevoked(err) }

// RefreshClientRefused reports whether err is the provider's 401 invalid_client answer to a
// refresh (RFC 6749 §5.2): it refused KyDrive's own credentials. KyIdentity checks the client
// before it looks at the refresh token, so the token is unspent and works once the client secret
// is right again. Both the status and the code are required: neither alone says that.
func RefreshClientRefused(err error) bool {
	var re *oauth2.RetrieveError
	return errors.As(err, &re) && re.ErrorCode == "invalid_client" && re.Response != nil && re.Response.StatusCode == http.StatusUnauthorized
}

// RefreshRateLimited reports whether err is KyIdentity's own 429 to a refresh: a JSON body with the
// code rate_limit_exceeded. KyIdentity counts the request before its token endpoint reads the
// refresh token, so the token is unspent. It labels that body text/plain, from which oauth2 reads
// no code, so the body is read here. Any other 429 may be a proxy's and proves nothing.
func RefreshRateLimited(err error) bool {
	code, _ := refreshAnswer(err, http.StatusTooManyRequests)
	return code == "rate_limit_exceeded"
}

// RefreshTryLater returns the code of a KyIdentity 503 after which a refresh is to be tried again
// with the same token, and how long to wait first (its Retry-After, but 5 to 30 seconds); the code is
// empty for any other err. KyIdentity sends database_busy before its token endpoint runs. It sends
// temporarily_unavailable when its database failed before the token was spent, or while that was
// being committed, so the token may be spent: the retry then gets invalid_grant. Its
// request_timeout, and a 503 without one of these codes, may be a proxy's or come after a rotation.
func RefreshTryLater(err error) (code string, after time.Duration) {
	code, header := refreshAnswer(err, http.StatusServiceUnavailable)
	if code != "temporarily_unavailable" && code != "database_busy" {
		return "", 0
	}
	s, _ := strconv.Atoi(header.Get("Retry-After"))
	return code, time.Duration(min(max(s, 5), 30)) * time.Second
}

// refreshAnswer is the error code in the token endpoint's JSON answer to a refresh, however it is
// labelled, and the answer's header; the code is empty unless the answer has that status.
func refreshAnswer(err error, status int) (code string, header http.Header) {
	var re *oauth2.RetrieveError
	if !errors.As(err, &re) || re.Response == nil || re.Response.StatusCode != status {
		return "", nil
	}
	var answer struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(re.Body, &answer) != nil {
		return "", nil
	}
	return answer.Error, re.Response.Header
}

// errRefreshNotSent: the refresh failed before any byte of its token request was sent.
var errRefreshNotSent = errors.New("refresh token request not sent")

// RefreshNotPresented reports whether a refresh's err proves the provider never received the
// refresh token, so presenting it again is safe: discovery failed, or no connection to the token
// endpoint was established (see presentRefresh). An answer from the token endpoint does not prove
// that. RefreshClientRefused and RefreshRateLimited prove the token unspent, and RefreshTryLater is
// KyIdentity's word that a retry with it is right. A proxy or the provider may have spent it and
// then answered another 429 or 503, a 4xx OAuth error or a 5xx, so every other failure after the
// request may have been sent leaves the outcome unknown, and the caller must not present the token
// again.
func RefreshNotPresented(err error) bool {
	return errors.Is(err, errRefreshNotSent) && !RefreshRevoked(err)
}

func contextClient(ctx context.Context) *http.Client {
	if client, ok := ctx.Value(oauth2.HTTPClient).(*http.Client); ok {
		return client
	}
	return http.DefaultClient
}

// requireStrongOIDCHTTPS keeps the strong-key profile from falling back to
// plaintext: every OIDC endpoint must be HTTPS without URL credentials.
func requireStrongOIDCHTTPS(endpoints ...string) error {
	if !fips140.Enabled() {
		return nil
	}
	for _, raw := range endpoints {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
			return errors.New("strong-crypto mode requires HTTPS OIDC issuer and endpoints without URL credentials")
		}
	}
	return nil
}

// strongOIDCContext keeps the caller's client (roots, timeouts) but refuses
// discovery and token redirects in the strong-key profile.
func strongOIDCContext(ctx context.Context) context.Context {
	if !fips140.Enabled() {
		return ctx
	}
	client := *contextClient(ctx)
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("OIDC redirects are refused in strong-crypto mode")
	}
	if client.Timeout == 0 {
		client.Timeout = 20 * time.Second
	}
	return oidc.ClientContext(ctx, &client)
}

// names reads a list of strings; anything else in it, or another shape, is no list.
func names(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		name, ok := e.(string)
		if !ok {
			return nil
		}
		out = append(out, name)
	}
	return out
}

func claimsFromIDToken(idToken *oidc.IDToken) (*IdentityClaims, error) {
	var raw struct {
		Sub               string        `json:"sub"`
		SID               string        `json:"sid"`
		Email             string        `json:"email"`
		Name              string        `json:"name"`
		PreferredUsername string        `json:"preferred_username"`
		Role              string        `json:"role"`
		Roles             any           `json:"roles"`
		OrgID             string        `json:"org_id"`
		ExportOnly        bool          `json:"export_only"`
		AuthTime          int64         `json:"auth_time"`
		ACR               string        `json:"acr"`
		AMR               []string      `json:"amr"`
		Keyring           *KeyringClaim `json:"keyring_handoff"`
	}
	if err := idToken.Claims(&raw); err != nil || raw.Sub == "" {
		return nil, ErrInvalidIDToken
	}
	var authTime time.Time
	if raw.AuthTime > 0 {
		authTime = time.Unix(raw.AuthTime, 0).UTC()
	}
	username := raw.PreferredUsername
	if username == "" {
		username = raw.Email
	}
	if username == "" {
		username = raw.Sub
	}
	return &IdentityClaims{Subject: raw.Sub, Email: raw.Email, Name: raw.Name, PreferredUsername: username, Role: raw.Role, Roles: names(raw.Roles), OrgID: raw.OrgID, ExportOnly: raw.ExportOnly, SessionID: raw.SID, IssuedAt: idToken.IssuedAt, AuthTime: authTime, ACR: raw.ACR, AMR: raw.AMR, Issuer: idToken.Issuer, Keyring: raw.Keyring}, nil
}
