package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/sso"
	"golang.org/x/sync/singleflight"
)

// The seen-heads relay (rollback spec §4.2; KyIdentity docs/SEEN-HEADS.md). KyIdentity's
// seen-heads routes need an access token issued to KyDrive, which the page never holds: KyDrive
// keeps the SSO sign-in's tokens sealed in its sessions row and attaches the access token to a
// vault browser's device-signed request. The page signs each KyIdentity request with its device
// key over the hex SHA-256 of that token (GET /api/vault-seen-heads/token), and every change
// with the account's record key, which KyDrive never holds: the relay can withhold or replay a
// request but cannot forge one. Nothing about a request, its body or its account is logged.

const (
	seenTokensLabel = "kydrive:identity-tokens"
	seenHeadsAPI    = "/api/v1/drive/seen-heads"
	// seenRequestLimit is KyIdentity's 2 MiB sealed entry as stored plus the JSON around it
	// (link, record-key signature and public key); seenResponseLimit is its 8 MiB GET page.
	seenRequestLimit  = 2<<20 + 64<<10
	seenResponseLimit = 8<<20 + 64<<10
	// seenRefreshMargin refreshes an access token this close to its expiry.
	seenRefreshMargin = time.Minute
)

var (
	seenHeadsClient = &http.Client{
		Timeout:       30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return errWitnessRedirect },
	}
	seenQuery      = regexp.MustCompile(`^log=(0|[1-9][0-9]{0,9})&after=(0|[1-9][0-9]{0,19})$`)
	seenPinDevice  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	seenHeaders    = []string{"KyIdentity-Device-Key", "KyIdentity-Date", "KyIdentity-Nonce", "KyIdentity-Signature"}
	errSeenNoToken = errors.New("no identity token for this sign-in")
	// errSeenReauth: KyIdentity ended the sign-in's refresh family; the user signs in again.
	errSeenReauth = errors.New("identity sign-in ended")
)

// seenHeadsOrigin is KyIdentity's origin when the web vault and KySignOn are both deployed, else "".
func (s *Server) seenHeadsOrigin() string {
	if s.vaultOrigin() == "" || !s.config.SSO.Enabled || s.config.SSO.KySignOnIssuer == "" || s.kysignon == nil {
		return ""
	}
	return canonicalOrigin(s.config.SSO.KySignOnIssuer)
}

func (s *Server) seenRoutes() {
	if s.seenHeadsOrigin() == "" {
		return
	}
	s.mux.HandleFunc("GET /api/vault-seen-heads/token", s.vaultDevice(s.seenToken))
	s.mux.HandleFunc("GET /api/vault-seen-heads", s.vaultDevice(s.relaySeen))
	s.mux.HandleFunc("PUT /api/vault-seen-heads", s.vaultDevice(s.relaySeen))
	s.mux.HandleFunc("PUT /api/vault-seen-heads/pins/{device}", s.vaultDevice(s.relaySeen))
}

func (s *Server) seenKey() ([]byte, error) {
	return crypto.DeriveKey(s.config.Security.EncryptionKey, seenTokensLabel)
}

// keepSeenTokens seals a new SSO sign-in's KyIdentity tokens into its sessions row, bound to its
// session token hash. A failure only leaves the record unavailable to that sign-in's browsers.
func (s *Server) keepSeenTokens(ctx context.Context, session string, t sso.Tokens) {
	if s.seenHeadsOrigin() == "" || t.Access == "" {
		return
	}
	if err := s.storeSeenTokens(ctx, session, t); err != nil {
		log.Printf("seen-heads tokens not kept: %v", err)
	}
}

func (s *Server) storeSeenTokens(ctx context.Context, session string, t sso.Tokens) error {
	sealed, err := s.sealSeenTokens(session, t)
	if err != nil {
		return err
	}
	return s.store.Drive().SetLoginTokens(ctx, session, sealed)
}

// loadSeenTokens opens the stored tokens of the live sign-in device was linked from. A sign-in
// whose refresh family ended, or whose refreshed tokens could not be stored, is errSeenReauth.
func (s *Server) loadSeenTokens(ctx context.Context, user, device string) (string, sso.Tokens, error) {
	session, sealed, err := s.store.Drive().BrowserLoginTokens(ctx, user, device)
	if err != nil {
		return "", sso.Tokens{}, err
	}
	if _, ok := s.seen.reauth.Load(session); ok {
		return session, sso.Tokens{}, errSeenReauth
	}
	t, err := s.openSeenTokens(session, sealed)
	return session, t, err
}

// openSeenTokens opens a sign-in's sealed tokens: errSeenNoToken when it kept none,
// errSeenReauth when its refresh family ended.
func (s *Server) openSeenTokens(session, sealed string) (sso.Tokens, error) {
	switch sealed {
	case "":
		return sso.Tokens{}, errSeenNoToken
	case drive.LoginTokensReauth:
		return sso.Tokens{}, errSeenReauth
	}
	key, err := s.seenKey()
	if err != nil {
		return sso.Tokens{}, err
	}
	plain, err := crypto.DecryptAESGCMAAD(sealed, key, []byte(session))
	var t sso.Tokens
	if err == nil {
		err = json.Unmarshal(plain, &t)
	}
	if err == nil && t.Access == "" {
		err = errSeenNoToken
	}
	return t, err
}

func (s *Server) sealSeenTokens(session string, t sso.Tokens) (string, error) {
	key, err := s.seenKey()
	if err != nil {
		return "", err
	}
	plain, err := json.Marshal(t)
	if err != nil {
		return "", err
	}
	return crypto.EncryptAESGCMAAD(plain, key, []byte(session))
}

// seenState is this replica's refresh state, by sign-in (session token hash). Tokens live only in
// the sessions row: a refreshed pair the store could not keep is never used from memory, because
// every other replica would still read the spent pair from the row.
type seenState struct {
	// refreshes coalesces this replica's refreshes of one sign-in into one call; the store's
	// refresh lock (drive.Store.RefreshLoginTokens) serializes them across replicas.
	refreshes singleflight.Group
	// reauth holds a sign-in that must sign in again but whose row could not be marked
	// drive.LoginTokensReauth (its refresh family ended, or its refreshed pair was lost). It only
	// refuses: the row's mark is what every replica reads.
	reauth sync.Map
}

// Refresh bounds: seenRefreshWait is how long a request waits for another's refresh of the same
// sign-in, seenRefreshTimeout bounds KyIdentity's answer, and seenStoreTimeout the store's work
// around it. One refresh call, lock wait included, ends within their sum, so a holder never keeps
// the lock longer than that; its network call takes at most seenRefreshTimeout of it. Variables
// for tests (SetSeenRefreshTimingForTest).
var (
	seenRefreshWait    = 15 * time.Second
	seenRefreshTimeout = 10 * time.Second
	seenStoreTimeout   = 5 * time.Second
)

// freshSeenTokens returns the sign-in's tokens, first refreshing an access token near its expiry.
//
// One refresh per sign-in runs at a time across all replicas: this replica's requests share one
// call (seenState.refreshes), which takes the store's per-sign-in lock and rereads the tokens
// under it. A refresh another request or replica finished meanwhile is used rather than repeated,
// because KyIdentity treats a rotated refresh token presented again as theft and revokes the whole
// family. KyIdentity's invalid_grant (that revocation, or a family that expired or was revoked
// otherwise) marks the sign-in for re-authentication: errSeenReauth, and no refresh is tried again.
func (s *Server) freshSeenTokens(ctx context.Context, user, device string) (sso.Tokens, error) {
	session, t, err := s.loadSeenTokens(ctx, user, device)
	if err != nil || !seenStale(t) {
		return t, err
	}
	v, err, _ := s.seen.refreshes.Do(session, func() (any, error) {
		// KyIdentity rotates the refresh token, so a refresh must reach the store even when the
		// request that started it is cancelled (another waiter shares it, too). Shutdown waits.
		s.detached.add()
		defer s.detached.done()
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), seenRefreshWait+seenRefreshTimeout+seenStoreTimeout)
		defer cancel()
		return s.refreshSeenTokens(ctx, session)
	})
	if err != nil {
		return sso.Tokens{}, err
	}
	return v.(sso.Tokens), nil
}

// refreshSeenTokens is one refresh of session's tokens under the store's lock. It returns tokens
// only once they are stored. A pair KyIdentity rotated that the store then could not keep fails
// closed (drive.ErrRefreshNotStored): the sign-in is marked for re-authentication, durably where
// the store allows, and the request gets errSeenReauth.
func (s *Server) refreshSeenTokens(ctx context.Context, session string) (sso.Tokens, error) {
	var out sso.Tokens
	var ended bool // the sign-in must sign in again
	err := s.store.Drive().RefreshLoginTokens(ctx, session, seenRefreshWait, func(ctx context.Context, sealed string) (string, error) {
		t, err := s.openSeenTokens(session, sealed)
		if err != nil {
			return sealed, err
		}
		if !seenStale(t) {
			out = t // another request or replica refreshed first: use its pair
			return sealed, nil
		}
		call, cancel := context.WithTimeout(ctx, seenRefreshTimeout)
		t, err = s.kysignon.Refresh(call, t.Refresh)
		cancel()
		if sso.RefreshRevoked(err) {
			ended = true
			return drive.LoginTokensReauth, nil
		}
		if err != nil {
			return sealed, err
		}
		next, err := s.sealSeenTokens(session, t)
		if err != nil {
			// The refresh token in the row is spent now: mark the sign-in rather than keep it.
			log.Printf("seen-heads tokens not sealed: %v", err)
			ended = true
			return drive.LoginTokensReauth, nil
		}
		out = t
		return next, nil
	})
	switch {
	case errors.Is(err, drive.ErrRefreshNotStored):
		log.Printf("seen-heads tokens not stored; the sign-in must sign in again: %v", err)
		if errors.Is(err, drive.ErrRefreshUnmarked) {
			s.seen.reauth.Store(session, true) // the row still holds the spent pair
		}
		return sso.Tokens{}, errSeenReauth
	case err != nil:
		return sso.Tokens{}, err
	case ended:
		return sso.Tokens{}, errSeenReauth
	}
	return out, nil
}

// seenStale: the access token is near its expiry and a refresh token can renew it.
func seenStale(t sso.Tokens) bool {
	return !t.Expiry.IsZero() && t.Refresh != "" && time.Until(t.Expiry) <= seenRefreshMargin
}

// seenToken gives a vault browser the hex SHA-256 of the access token the relay attaches, which
// its KyIdentity request signature covers, and the account's KyIdentity subject, which its record
// operations name. The token itself never leaves the server.
func (s *Server) seenToken(w http.ResponseWriter, r *http.Request, user string) {
	device, _ := r.Context().Value(vaultDeviceContextKey{}).(string)
	t, err := s.freshSeenTokens(r.Context(), user, device)
	if err != nil {
		s.seenUnavailable(w, err)
		return
	}
	u, err := s.store.Users().GetUserByID(r.Context(), user)
	if err != nil || u.SSOSubject == "" {
		s.seenUnavailable(w, errors.Join(drive.ErrDenied, err))
		return
	}
	sum := sha256.Sum256([]byte(t.Access))
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, map[string]string{"token_sha256": hex.EncodeToString(sum[:]), "sub": u.SSOSubject})
}

// seenSignInAgain is the error code of a sign-in whose KyIdentity refresh family ended: the page
// holds the vault and asks the user to sign in again (web/src/vault/seen.ts).
const seenSignInAgain = "sign_in_again"

func (s *Server) seenUnavailable(w http.ResponseWriter, err error) {
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case errors.Is(err, errSeenReauth):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Your sign-in ended. Sign in again to check this workspace against your other devices", "code": seenSignInAgain})
		return
	case errors.Is(err, drive.ErrRefreshBusy):
		w.Header().Set("Retry-After", "1")
		s.writeError(w, http.StatusServiceUnavailable, "Sign-in is being renewed; try again")
		return
	}
	if errors.Is(err, drive.ErrDenied) || errors.Is(err, errSeenNoToken) {
		s.writeError(w, http.StatusForbidden, "Sign in again to check this workspace against your other devices")
		return
	}
	s.writeError(w, http.StatusBadGateway, "Identity provider unavailable")
}

// relaySeen forwards one allowlisted seen-heads request to KyIdentity with the sign-in's access
// token: the same method, the URI the page signed, its KyIdentity-* headers, If-Match on an
// append, and its body. The answer's status, Content-Type and body come back.
func (s *Server) relaySeen(w http.ResponseWriter, r *http.Request, user string) {
	uri, ok := seenHeadsAPI, true
	switch {
	case r.Method == http.MethodGet:
		ok = seenQuery.MatchString(r.URL.RawQuery)
		uri += "?" + r.URL.RawQuery
	case r.PathValue("device") != "":
		ok = seenPinDevice.MatchString(r.PathValue("device")) && r.URL.RawQuery == ""
		uri += "/pins/" + r.PathValue("device")
	default:
		ok = r.URL.RawQuery == ""
	}
	header := http.Header{}
	for _, name := range seenHeaders {
		v := r.Header.Values(name)
		ok = ok && len(v) == 1
		if len(v) == 1 {
			header.Set(name, v[0])
		}
	}
	if m := r.Header.Values("If-Match"); len(m) > 1 || len(m) == 1 && (r.Method != http.MethodPut || r.PathValue("device") != "") {
		ok = false
	} else if len(m) == 1 {
		header.Set("If-Match", m[0])
	}
	if !ok {
		s.writeError(w, http.StatusBadRequest, "Invalid seen-heads request")
		return
	}
	var body io.Reader
	if r.Method == http.MethodPut {
		// The server caps these bodies at seenRequestLimit (Server.ServeHTTP); a longer declared
		// length is refused before reading, and a body that is not the signed one fails to read.
		if r.ContentLength > seenRequestLimit {
			s.writeError(w, http.StatusRequestEntityTooLarge, "Request body too large")
			return
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			s.writeError(w, http.StatusUnauthorized, "Invalid device credential")
			return
		}
		body = bytes.NewReader(data)
		header.Set("Content-Type", "application/json")
	}
	device, _ := r.Context().Value(vaultDeviceContextKey{}).(string)
	_, t, err := s.loadSeenTokens(r.Context(), user, device)
	if err != nil {
		s.seenUnavailable(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), seenHeadsClient.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, s.seenHeadsOrigin()+uri, body)
	if err != nil {
		s.seenUnavailable(w, err)
		return
	}
	req.Header = header
	req.Header.Set("Authorization", "Bearer "+t.Access)
	resp, err := seenHeadsClient.Do(req)
	if err != nil {
		s.seenUnavailable(w, err)
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, seenResponseLimit+1))
	if err != nil || len(data) > seenResponseLimit {
		s.seenUnavailable(w, errors.New("seen-heads answer unreadable"))
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}
