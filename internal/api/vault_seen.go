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
	"math"
	"net/http"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/sso"
	"github.com/Busnes-app/kydrive-server/internal/store"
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
	seenQuery     = regexp.MustCompile(`^log=(0|[1-9][0-9]{0,9})&after=(0|[1-9][0-9]{0,19})$`)
	seenPinDevice = regexp.MustCompile(`^[0-9a-f]{32}$`)
	// seenRetryAfter is the only form of Retry-After passed on: seconds.
	seenRetryAfter = regexp.MustCompile(`^[0-9]{1,4}$`)
	seenHeaders    = []string{"KyIdentity-Device-Key", "KyIdentity-Date", "KyIdentity-Nonce", "KyIdentity-Signature"}
	// seenFloorHeader carries the device's generation floor on a read, at most 18 digits.
	seenFloorHeader = "KyDrive-Seen-Generation-Floor"
	seenFloor       = regexp.MustCompile(`^(0|[1-9][0-9]{0,17})$`)
	errSeenNoToken  = errors.New("no identity token for this sign-in")
	// errSeenReauth: KyIdentity ended the sign-in's refresh family; the user signs in again.
	errSeenReauth = errors.New("identity sign-in ended")
)

// seenPaused: KyIdentity refused KyDrive's own client or its rate of requests, or could not
// complete this sign-in's refresh, so the sign-in, which is kept, is not refreshed before until.
type seenPaused struct{ until time.Time }

func (seenPaused) Error() string { return "identity token refreshes are paused" }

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
	s.mux.HandleFunc("GET /api/vault-seen-heads/token", readOnly(s.vaultRead(s.seenToken)))
	s.mux.HandleFunc("GET /api/vault-seen-heads", readOnly(s.vaultRead(s.relaySeen)))
	s.mux.HandleFunc("PUT /api/vault-seen-heads", readOnly(s.vaultDevice(s.relaySeen)))
	s.mux.HandleFunc("PUT /api/vault-seen-heads/pins/{device}", readOnly(s.vaultDevice(s.relaySeen)))
}

func (s *Server) seenKey() ([]byte, error) {
	return crypto.DeriveKey(s.config.Security.EncryptionKey, seenTokensLabel)
}

// keepSeenTokens seals a new SSO sign-in's KyIdentity tokens into its row, bound to session: its
// session token hash, or a phone's drive.PhoneSignInKey. A failure only leaves the record
// unavailable to that sign-in's browsers or phone.
func (s *Server) keepSeenTokens(ctx context.Context, session string, t sso.Tokens) {
	if s.seenHeadsOrigin() == "" || t.Access == "" {
		return
	}
	if err := s.storeSeenTokens(ctx, session, t); err != nil {
		log.Printf("seen-heads tokens not kept: %s", qmark.LogText(err))
	}
}

func (s *Server) storeSeenTokens(ctx context.Context, session string, t sso.Tokens) error {
	sealed, err := s.sealSeenTokens(session, t)
	if err != nil {
		return err
	}
	return s.store.Drive().SetLoginTokens(ctx, session, sealed)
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

// seenState is this replica's refresh state. Tokens, and whether a sign-in must sign in again,
// live only in the sessions row, which every replica reads: here a sign-in has at most a wait.
type seenState struct {
	// refreshes coalesces this replica's refreshes of one sign-in (by session token hash) into one
	// call; the store's refresh lock (drive.Store.RefreshLoginTokens) serializes them across
	// replicas.
	refreshes singleflight.Group
	// pausedUntil is when, in Unix nanoseconds, a refresh may be tried again after KyIdentity
	// refused KyDrive's client or limited its rate. Both hold for every sign-in alike, and asking
	// for each only adds load; behind a proxy it may also draw a 429 that is not KyIdentity's,
	// which leaves a token's fate unknown and ends the sign-in.
	pausedUntil atomic.Int64
	// waits is when one sign-in's refresh (by session token hash) may be tried again after
	// KyIdentity could not complete it. It holds at most seenWaitsMax.
	mu     sync.Mutex
	waits  map[string]time.Time
	logged time.Time // when a wait was last logged
}

// seenWaitsMax bounds seenState.waits. A forgotten sign-in only asks KyIdentity again sooner.
const seenWaitsMax = 1024

// pause refreshes no sign-in for seenRefreshPause.
func (st *seenState) pause() seenPaused {
	until := time.Now().Add(seenRefreshPause)
	st.pausedUntil.Store(until.UnixNano())
	return seenPaused{until}
}

// wait does not refresh session for d. A full map drops the waits that are over, or else the one
// that ends first. It reports whether to log: once per seenRefreshPause for all sign-ins together.
func (st *seenState) wait(session string, d time.Duration) (paused seenPaused, report bool) {
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.waits == nil {
		st.waits = map[string]time.Time{}
	}
	if len(st.waits) >= seenWaitsMax {
		var next string
		for s, until := range st.waits {
			if !now.Before(until) {
				delete(st.waits, s)
			} else if next == "" || until.Before(st.waits[next]) {
				next = s
			}
		}
		if len(st.waits) >= seenWaitsMax {
			delete(st.waits, next)
		}
	}
	paused.until = now.Add(d)
	st.waits[session] = paused.until
	if report = now.Sub(st.logged) >= seenRefreshPause; report {
		st.logged = now
	}
	return paused, report
}

// paused is the error of a refresh of session that must wait, or nil.
func (st *seenState) paused(session string) error {
	until := time.Unix(0, st.pausedUntil.Load())
	st.mu.Lock()
	if w := st.waits[session]; w.After(until) {
		until = w
	}
	st.mu.Unlock()
	if time.Now().Before(until) {
		return seenPaused{until}
	}
	return nil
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

// seenRefreshPause is how long this replica refreshes nothing after KyIdentity refused KyDrive's
// client or limited its rate (seenState.pausedUntil). A variable for tests (SetSeenRefreshPauseForTest).
var seenRefreshPause = 30 * time.Second

// seenTokens returns the tokens of the live sign-in device was linked from, or a phone's own; with refresh, it
// first refreshes an access token near its expiry. A sign-in whose refresh family ended, or whose
// refresh may have spent its refresh token, is errSeenReauth.
//
// One refresh per sign-in runs at a time across all replicas: this replica's requests share one
// call (seenState.refreshes), which takes the store's per-sign-in lock and rereads the tokens
// under it. A refresh another request or replica finished meanwhile is used rather than repeated,
// because KyIdentity treats a rotated refresh token presented again as theft and revokes the whole
// family. KyIdentity's invalid_grant (that revocation, or a family that expired or was revoked
// otherwise) marks the sign-in for re-authentication: errSeenReauth, and no refresh is tried again.
//
// A row read with a refresh claim goes through the lock too, refresh or not: under the lock the
// claim is either completed (its tokens are used) or was never completed (errSeenReauth).
func (s *Server) seenTokens(ctx context.Context, user, device string, refresh bool) (sso.Tokens, error) {
	session, sealed, claimed, err := s.store.Drive().LoginTokens(ctx, user, device)
	if err != nil {
		return sso.Tokens{}, err
	}
	t, err := s.openSeenTokens(session, sealed)
	if err == nil && drive.Exporting(ctx) && t.Refresh == "" && !t.Expiry.IsZero() && !time.Now().Before(t.Expiry) {
		return sso.Tokens{}, errSeenReauth // an export-only sign-in has no refresh token
	}
	if err != nil || !claimed && !(refresh && seenStale(t)) {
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
	// The wait can outlast the sign-in or the link: only a live one gets what came of it.
	if live, _, _, err := s.store.Drive().LoginTokens(ctx, user, device); err != nil {
		return sso.Tokens{}, err
	} else if live != session {
		return sso.Tokens{}, errSeenReauth
	}
	return v.(sso.Tokens), nil
}

// refreshSeenTokens is one pass of session's tokens under the store's lock, refreshing them if
// they are stale. It returns tokens only once they are stored. The store claims the row before
// KyIdentity sees the refresh token, and a claim that is not completed ends the sign-in for every
// replica (drive.ErrSignInEnded): the request gets errSeenReauth. A claim the store refuses to
// write (drive.ErrRefreshUnclaimed) refreshes nothing and gets a 503.
func (s *Server) refreshSeenTokens(ctx context.Context, session string) (sso.Tokens, error) {
	var out sso.Tokens
	var ended bool // the sign-in must sign in again
	check := func(sealed string) (bool, error) {
		t, err := s.openSeenTokens(session, sealed)
		if err != nil || !seenStale(t) {
			out = t // another request or replica refreshed first: use its pair
			return false, err
		}
		if err := s.seen.paused(session); err != nil {
			return false, err
		}
		return true, nil
	}
	err := s.store.Drive().RefreshLoginTokens(ctx, session, seenRefreshWait, check, func(ctx context.Context, sealed string) (string, error) {
		t, err := s.openSeenTokens(session, sealed)
		if err != nil {
			return "", errors.Join(drive.ErrRefreshUnspent, err)
		}
		call, cancel := context.WithTimeout(ctx, seenRefreshTimeout)
		t, err = s.kysignon.Refresh(call, t.Refresh)
		cancel()
		switch {
		case sso.RefreshRevoked(err):
			ended = true
			return drive.LoginTokensReauth, nil
		case sso.RefreshNotPresented(err):
			return "", errors.Join(drive.ErrRefreshUnspent, err)
		case sso.RefreshClientRefused(err):
			// Not err itself: it quotes the answer.
			paused := s.seen.pause()
			log.Printf("ALERT: KyIdentity refused KyDrive's own client at a token refresh (invalid_client): check the client ID and secret. Sign-ins are kept and no token is refreshed for %v", seenRefreshPause)
			return "", errors.Join(drive.ErrRefreshUnspent, paused)
		case sso.RefreshRateLimited(err):
			paused := s.seen.pause()
			log.Printf("KyIdentity limits the rate of KyDrive's token refreshes (429). Sign-ins are kept and no token is refreshed for %v", seenRefreshPause)
			return "", errors.Join(drive.ErrRefreshUnspent, paused)
		}
		if code, after := sso.RefreshTryLater(err); code != "" {
			// The token may be spent; the retry then gets invalid_grant above.
			paused, report := s.seen.wait(session, after)
			if report {
				log.Printf("KyIdentity could not complete a token refresh (503 %s). The sign-in is kept and its next refresh waits %v. Not logged again for %v", code, after, seenRefreshPause)
			}
			return "", errors.Join(drive.ErrRefreshRetry, paused)
		}
		if err != nil {
			return "", err // KyIdentity's side is unknown: the store marks the sign-in
		}
		next, err := s.sealSeenTokens(session, t)
		if err != nil {
			// The refresh token in the row is spent now: mark the sign-in rather than keep it.
			log.Printf("seen-heads tokens not sealed: %s", qmark.LogText(err))
			ended = true
			return drive.LoginTokensReauth, nil
		}
		out = t
		return next, nil
	})
	switch {
	case errors.Is(err, drive.ErrSignInEnded):
		// Only the reason: the cause can quote KyIdentity's answer or a database error.
		reason := drive.ErrSignInEnded
		for _, e := range []error{drive.ErrRefreshClaimed, drive.ErrRefreshNotStored, drive.ErrRefreshUnknown} {
			if errors.Is(err, e) {
				reason = e
				break
			}
		}
		log.Printf("seen-heads refresh not completed: %v", reason)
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

// seenToken gives a vault browser or a phone the hex SHA-256 of the access token the relay attaches, which
// its KyIdentity request signature covers, and the account's KyIdentity subject, which its record
// operations name. The token itself never leaves the server.
func (s *Server) seenToken(w http.ResponseWriter, r *http.Request, user string) {
	device, _ := r.Context().Value(vaultDeviceContextKey{}).(string)
	t, err := s.seenTokens(r.Context(), user, device, true)
	u, uerr := s.store.Users().GetUserByID(r.Context(), user)
	if uerr != nil && !errors.Is(uerr, store.ErrNotFound) {
		// The store failing is not a sign-in that ended: whatever the tokens said, try again.
		s.writeUnavailable(w, uerr)
		return
	}
	if errors.Is(err, errSeenNoToken) && uerr == nil && u.SSOSubject != "" {
		// An SSO sign-in that kept no tokens (one from before they were kept): signing in again
		// keeps them.
		err = errSeenReauth
	}
	if err != nil {
		s.seenUnavailable(w, err)
		return
	}
	if uerr != nil || u.SSOSubject == "" {
		s.seenUnavailable(w, drive.ErrDenied)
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
	var paused seenPaused
	switch {
	case errors.Is(err, errSeenReauth):
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "Your sign-in ended. Sign in again to check this workspace against your other devices", "code": seenSignInAgain})
		return
	case errors.Is(err, drive.ErrRefreshBusy), errors.Is(err, drive.ErrRefreshUnclaimed):
		w.Header().Set("Retry-After", "1")
		s.writeError(w, http.StatusServiceUnavailable, "Sign-in is being renewed; try again")
		return
	case errors.As(err, &paused):
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(time.Until(paused.until).Seconds())))))
		s.writeError(w, http.StatusServiceUnavailable, "Identity provider unavailable")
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
// append, and its body. The answer's status, Content-Type, Retry-After and body come back.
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
	// KyDrive-Seen-Generation-Floor is the device's generation floor on a read (KyIdentity #473
	// §7.2, K3): detection only, so a malformed or misplaced one is refused, not passed on.
	if g := r.Header.Values(seenFloorHeader); len(g) > 1 || len(g) == 1 && (r.Method != http.MethodGet || !seenFloor.MatchString(g[0])) {
		ok = false
	} else if len(g) == 1 {
		header.Set(seenFloorHeader, g[0])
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
	t, err := s.seenTokens(r.Context(), user, device, false)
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
	if after := resp.Header.Get("Retry-After"); (resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable) && seenRetryAfter.MatchString(after) {
		w.Header().Set("Retry-After", after)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}
