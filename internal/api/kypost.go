package api

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// KyPost pairing and its signed routes (docs/KYPOST.md, contract section C). KyDrive only
// receives: KyPost asks for upload tickets and status, and uploads with a ticket. The links and
// fetch routes are removed (whole-drive E2E 6, OQ4 a): both needed plaintext on the server.

// Event types, one per route.
const (
	kypostEventTicket = "kypost.drive.ticket"
	kypostEventStatus = "kypost.drive.status"
	kypostMaxBody     = 64 << 10
	ticketPath        = "/api/suite/upload/"
)

// Timing of the KyIdentity lookup. Variables so tests can shorten them.
var (
	kypostFirstWait = 5 * time.Second
	kypostRefresh   = time.Hour   // a working link is fetched again this often
	kypostRetry     = time.Minute // first retry after a failure, doubling up to kypostRefresh
	kypostMinGap    = time.Minute // a kick (a refused signature) waits this long after the last lookup
)

// Why there is no KyPost link (kypostView.Reason).
const (
	kypostPending      = "pending"
	kypostNoKyIdentity = "no_kyidentity" // KyIdentity sign-in is not configured
	kypostNoPeer       = "no_peer"       // KyIdentity has not paired KyPost with KyDrive
	kypostUnauthorized = "unauthorized"  // KyIdentity refused KyDrive's client credentials
	kypostUnreachable  = "unreachable"
	kypostInvalidPeer  = "invalid_peer" // KyIdentity's KyPost address breaks the URL rule
)

// Where a link came from.
const (
	kypostSourceEnvironment = "environment"
	kypostSourceKyIdentity  = "kyidentity"
)

// kypostPeer is the paired KyPost. The secret lives only here, in memory.
type kypostPeer struct {
	URL     string
	Secret  []byte
	Source  string
	Regions map[string]string
	Region  string
}

type kypostLink struct {
	peer    atomic.Pointer[kypostPeer]
	kick    chan struct{}
	replay  syncauth.Replay
	mu      sync.Mutex
	reason  string
	checked time.Time
}

func (k *kypostLink) set(p *kypostPeer, reason string) {
	k.peer.Store(p)
	k.mu.Lock()
	k.reason, k.checked = reason, time.Now()
	k.mu.Unlock()
}

func (k *kypostLink) state() (string, time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.reason, k.checked
}

// kickKyPost asks for a lookup soon: KyPost's signature failed and the pair secret may have rotated.
func (s *Server) kickKyPost() {
	select {
	case s.kypost.kick <- struct{}{}:
	default:
	}
}

func (s *Server) newKyPost() {
	s.kypost.kick = make(chan struct{}, 1)
	s.kypost.replay = syncauth.NewMemoryReplay(syncauth.DefaultWindow, 10000)
	if s.shared != nil {
		s.kypost.replay = sharedReplay{s, "kypost", syncauth.DefaultWindow}
	}
	s.kypost.reason = kypostPending
	if d := s.config.Drive; d.KyPostURL != "" {
		s.kypost.peer.Store(&kypostPeer{URL: d.KyPostURL, Secret: d.KyPostSecret, Source: kypostSourceEnvironment})
		s.kypost.reason = ""
	}
}

// StartKyPost pairs KyPost through KyIdentity when the environment names none, then keeps the
// link fresh until ctx ends. cmd/server calls it before serving.
func (s *Server) StartKyPost(ctx context.Context) {
	if s.config.Drive.KyPostURL != "" {
		return
	}
	first, cancel := context.WithTimeout(ctx, kypostFirstWait)
	ok := s.resolveKyPost(first)
	cancel()
	go s.kypostLoop(ctx, ok)
}

func (s *Server) kypostLoop(ctx context.Context, ok bool) {
	last, failures := time.Now(), 0
	if !ok {
		failures = 1
	}
	for {
		wait := kypostRefresh
		if failures > 0 {
			wait = min(kypostRetry<<min(failures-1, 16), kypostRefresh)
		}
		next := last.Add(wait)
	sleep:
		for {
			t := time.NewTimer(time.Until(next))
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
				break sleep
			case <-s.kypost.kick:
				t.Stop()
				// Refused signatures cannot hammer KyIdentity: no sooner than minGap after the last lookup.
				if soon := last.Add(kypostMinGap); soon.Before(next) {
					next = soon
				}
			}
		}
		last = time.Now()
		if s.resolveKyPost(ctx) {
			failures = 0
		} else {
			failures++
		}
	}
}

// resolveKyPost asks KyIdentity for KyPost and links it, reporting whether the lookup worked.
// A refusal unlinks; an unreachable KyIdentity keeps the current link. The secret is never logged.
func (s *Server) resolveKyPost(ctx context.Context) bool {
	sso := s.config.SSO
	if !sso.Enabled || sso.KySignOnIssuer == "" || sso.KySignOnClientID == "" || sso.KySignOnSecret == "" {
		return s.unlinkKyPost(kypostNoKyIdentity, nil)
	}
	dir := suitedir.Client{Issuer: sso.KySignOnIssuer, ClientID: sso.KySignOnClientID, ClientSecret: sso.KySignOnSecret}
	peer, err := dir.Peer(ctx, "kypost")
	switch {
	case errors.Is(err, suitedir.ErrNoPeer):
		return s.unlinkKyPost(kypostNoPeer, nil)
	case errors.Is(err, suitedir.ErrUnauthorized):
		return s.unlinkKyPost(kypostUnauthorized, err)
	case err != nil:
		if s.kypost.peer.Load() != nil {
			log.Printf("[KYPOST] KyIdentity lookup failed, keeping the current link: %s", qmark.LogText(err))
			return false
		}
		return s.unlinkKyPost(kypostUnreachable, err)
	}
	u := peer.URL
	if peer.Regions == nil {
		u, err = config.KyPostURL(peer.URL)
	} else {
		for cell := range peer.Regions {
			raw, _ := peer.URLFor(cell)
			if _, e := config.KyPostURL(raw); e != nil {
				err = e
				break
			}
		}
		u = ""
	}
	if err != nil {
		return s.unlinkKyPost(kypostInvalidPeer, err)
	}
	if cur := s.kypost.peer.Load(); cur == nil || cur.URL != u || string(cur.Secret) != string(peer.Secret) {
		log.Printf("[KYPOST] linked through KyIdentity: %s", u)
	}
	s.kypost.set(&kypostPeer{URL: u, Secret: peer.Secret, Source: kypostSourceKyIdentity, Regions: peer.Regions}, "")
	return true
}

func (s *Server) unlinkKyPost(reason string, err error) bool {
	if prev, _ := s.kypost.state(); prev != reason {
		if err != nil {
			log.Printf("[KYPOST] not linked through KyIdentity (%s): %s", reason, qmark.LogText(err))
		} else {
			log.Printf("[KYPOST] not linked through KyIdentity (%s)", reason)
		}
	}
	s.kypost.set(nil, reason)
	return false
}

// kypostEnabled is the user's switch: their stored choice, else on when KyIdentity paired the
// apps and off when the environment did.
func (s *Server) kypostEnabled(ctx context.Context, user string, p *kypostPeer) (bool, error) {
	on, set, err := s.store.Drive().PeerSetting(ctx, user)
	if err != nil || set {
		return on, err
	}
	return p.Source == kypostSourceKyIdentity, nil
}

// peerContext is ctx acting for KyPost under p: writes are refused once p is no longer the
// pairing (unpaired, or re-paired to another address or secret).
func (s *Server) peerContext(ctx context.Context, p *kypostPeer) context.Context {
	mac := hmac.New(sha256.New, p.Secret)
	mac.Write([]byte("kydrive:kypost-pairing\x00" + p.Source + "\x00" + p.URL))
	return drive.WithPeer(ctx, drive.Peer{SwitchDefault: p.Source == kypostSourceKyIdentity, Pairing: hex.EncodeToString(mac.Sum(nil)), Live: func() bool {
		cur := s.kypost.peer.Load()
		if cur == nil {
			return false
		}
		u, ok := (suitedir.Peer{URL: cur.URL, Regions: cur.Regions}).URLFor(p.Region)
		return ok && u == p.URL && cur.Source == p.Source && string(cur.Secret) == string(p.Secret)
	}})
}

// kypostReply is a signed route's answer; code set means a refusal.
type kypostReply struct {
	status int
	code   string
	body   any
	// serve, when set, writes the answer instead of body (fetch's bytes).
	serve func(http.ResponseWriter)
}

func refuse(status int, code string) kypostReply { return kypostReply{status: status, code: code} }

// kypostUser names who a signed request speaks for. A multi-tenant KyPost adds the account's
// org (docs/KYPOST.md).
type kypostUser struct {
	Sub    string `json:"sub"`
	Issuer string `json:"issuer"`
	OrgID  string `json:"org_id"`
}

// kypostSigned verifies a KyPost request under event and resolves its user before h runs:
// unpaired 404 kypost_off, a bad signature or another event type 401, a verified replay 200
// duplicate, a malformed body (multi-tenant: or no org_id) 400, no active everyday account in
// that org 404 no_user, then the user's
// rate limit and, except for status, their switch. Success and refusal are audited by IDs only.
func (s *Server) kypostSigned(event string, limit int, h func(r *http.Request, user *store.User, p *kypostPeer, body []byte) kypostReply) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, id, out := s.kypostVerify(r, event, limit, h)
		if out.status == http.StatusTooManyRequests || out.status >= 500 {
			// Verified, not acted on: KyPost's retry under the same ID must be applied.
			if f, ok := s.kypost.replay.(syncauth.Forgetter); ok && id != "" {
				f.Forget(id)
			}
			if out.status == http.StatusTooManyRequests {
				w.Header().Set("Retry-After", "60")
			}
			if out.code == "storage_grant_pending" {
				storageGrantPending(w, nil) // for its Retry-After
			}
		}
		rec := &store.AuditRecord{UserID: cmp.Or(user, "kypost"), Action: "kypost." + strings.TrimPrefix(event, "kypost.drive."), Resource: "event:" + id, Details: "outcome=ok"}
		if out.code != "" && out.code != "duplicate" {
			rec.Details = "refused=" + out.code
			rec.IPAddress = s.hashIP(r)
			out.body = map[string]string{"error": http.StatusText(out.status), "code": out.code}
		}
		// Only verified events are audited: an unsigned caller must not fill the log.
		if id != "" && out.code != "duplicate" {
			s.audit(r.Context(), rec)
		}
		if out.serve != nil {
			out.serve(w)
			return
		}
		s.writeJSON(w, out.status, out.body)
	}
}

func (s *Server) kypostVerify(r *http.Request, event string, limit int, h func(*http.Request, *store.User, *kypostPeer, []byte) kypostReply) (string, string, kypostReply) {
	if !s.allowPerIP(r, "kypost-signed", 600, time.Minute) {
		return "", "", refuse(429, "rate_limited")
	}
	p := s.kypost.peer.Load()
	if p == nil {
		return "", "", refuse(404, "kypost_off")
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, kypostMaxBody+1))
	hd := syncauth.FromRequest(r)
	if err != nil || len(body) > kypostMaxBody || hd.EventType != event {
		return "", "", refuse(401, "bad_signature")
	}
	if _, err = syncauth.Verify(p.Secret, hd, body, syncauth.Options{Replay: s.kypost.replay}); err != nil {
		if errors.Is(err, syncauth.ErrReplay) {
			return "", hd.EventID, kypostReply{status: 200, code: "duplicate", body: map[string]string{"outcome": "duplicate"}}
		}
		if p.Source == kypostSourceKyIdentity && errors.Is(err, syncauth.ErrBadSignature) {
			s.kickKyPost()
		}
		return "", "", refuse(401, "bad_signature")
	}
	var who kypostUser
	if json.Unmarshal(body, &who) != nil || who.Sub == "" || who.Issuer == "" || s.multi() && who.OrgID == "" {
		return "", hd.EventID, refuse(400, "bad_body")
	}
	user, err := s.kypostAccount(r.Context(), who)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", hd.EventID, refuse(404, "no_user")
		}
		if errors.Is(err, store.ErrOrgNotActive) {
			return "", hd.EventID, refuse(403, orgNotActive)
		}
		log.Printf("kypost %s: account lookup: %s", event, qmark.LogText(err))
		return "", hd.EventID, refuse(503, "unavailable")
	}
	if ok, err := s.inOrg(r, user, who.OrgID, "kypost"); err != nil {
		log.Printf("kypost %s: org: %s", event, qmark.LogText(err))
		return "", hd.EventID, refuse(503, "unavailable")
	} else if !ok {
		return "", hd.EventID, refuse(404, "no_user") // as an unknown subject, and audited
	}
	p, err = s.kypostFor(r.Context(), user.ID, p)
	if lostPeer(err) {
		return "", hd.EventID, refuse(404, "no_cell_peer")
	}
	if err != nil {
		log.Printf("kypost %s: cell: %s", event, qmark.LogText(err))
		return "", hd.EventID, refuse(503, "unavailable")
	}
	if !s.allowAttempt("kypost:"+event+":"+user.ID, limit, time.Minute) {
		return user.ID, hd.EventID, refuse(429, "rate_limited")
	}
	if event != kypostEventStatus {
		on, err := s.kypostEnabled(r.Context(), user.ID, p)
		if err != nil {
			log.Printf("kypost %s: switch: %s", event, qmark.LogText(err))
			return user.ID, hd.EventID, refuse(503, "unavailable")
		}
		if !on {
			return user.ID, hd.EventID, refuse(409, "sharing_off")
		}
	}
	out := h(r.WithContext(s.peerContext(r.Context(), p)), user, p, body)
	return user.ID, hd.EventID, out
}

// kypostAccount is the active everyday account linked to the subject at this KyDrive's
// KyIdentity issuer. Dedicated installer administrators are not everyday accounts.
func (s *Server) kypostAccount(ctx context.Context, who kypostUser) (*store.User, error) {
	if strings.TrimSuffix(who.Issuer, "/") != strings.TrimSuffix(s.config.SSO.KySignOnIssuer, "/") || s.config.SSO.KySignOnIssuer == "" {
		return nil, store.ErrNotFound
	}
	user, err := store.DirectorySubject(ctx, s.store.Users(), who.Sub)
	if err != nil {
		return nil, err
	}
	if err := store.Standing(ctx, s.store, user, store.Member); errors.Is(err, drive.ErrDenied) {
		return nil, store.ErrNotFound
	} else if err != nil {
		return nil, err // a hold or a stopped org is never no_user
	}
	dedicated, err := s.store.InstallerAdministrator(ctx, user.ID)
	if err != nil {
		return nil, err
	}
	if dedicated {
		return nil, store.ErrNotFound
	}
	return user, nil
}

func (s *Server) kypostTicket(r *http.Request, user *store.User, _ *kypostPeer, body []byte) kypostReply {
	var in struct {
		Name string `json:"name"`
		Size *int64 `json:"size"`
	}
	if json.Unmarshal(body, &in) != nil || in.Size == nil {
		return refuse(400, "bad_body")
	}
	var token string
	var t drive.Ticket
	err := drive.RetryPool(r.Context(), func() error {
		var ierr error
		token, t, ierr = s.store.Drive().IssueTicket(r.Context(), user.ID, in.Name, *in.Size, s.config.Drive.MaxFileSize)
		return ierr
	})
	switch {
	case errors.Is(err, drive.ErrPeerOff):
		return refuse(409, "sharing_off")
	case errors.Is(err, drive.ErrPeerGone):
		return refuse(404, "kypost_off")
	case errors.Is(err, drive.ErrInvalid):
		return refuse(400, "bad_body")
	case errors.Is(err, drive.ErrTooLarge):
		return refuse(413, "too_large")
	case errors.Is(err, drive.ErrPoolRefreshing):
		return refuse(503, "storage_grant_pending")
	case errors.Is(err, drive.ErrQuota):
		return refuse(507, "quota")
	case errors.Is(err, drive.ErrTicketLimit):
		return refuse(429, "too_many_tickets")
	case errors.Is(err, drive.ErrDenied):
		return refuse(404, "no_user")
	case errors.Is(err, drive.ErrOrgNotActive):
		return refuse(403, orgNotActive)
	case err != nil:
		log.Printf("kypost ticket: %s", qmark.LogText(err))
		return refuse(503, "unavailable")
	}
	return kypostReply{status: 201, body: map[string]any{
		"upload_url": s.config.Server.AppURL + ticketPath + token,
		"expires":    time.Unix(t.Expires, 0).UTC().Format(time.RFC3339),
		"max_chunk":  chunkLimit,
	}}
}

func (s *Server) kypostStatusRoute(r *http.Request, user *store.User, p *kypostPeer, _ []byte) kypostReply {
	on, err := s.kypostEnabled(r.Context(), user.ID, p)
	var free int64
	if err == nil && on {
		free, err = s.store.Drive().PeerFree(r.Context(), user.ID)
	}
	if err != nil {
		log.Printf("kypost status: %s", qmark.LogText(err))
		return refuse(503, "unavailable")
	}
	return kypostReply{status: 200, body: map[string]any{"enabled": on, "free_bytes": free, "max_file_bytes": s.config.Drive.MaxFileSize}}
}

// ticketRefuse answers a ticket upload refusal; nothing about the ticket reaches a log.
func (s *Server) ticketRefuse(w http.ResponseWriter, status int, code string) {
	s.writeJSON(w, status, map[string]string{"error": http.StatusText(status), "code": code})
}

// handleTicketUpload takes the bytes of one ticket: the whole file, or Content-Range chunks of
// at most chunkLimit in order. The ticket in the path is the only credential; ServeHTTP has
// already answered CORS for the paired KyPost origin alone.
func (s *Server) handleTicketUpload(w http.ResponseWriter, r *http.Request, p *kypostPeer) {
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", "PUT, OPTIONS")
		s.ticketRefuse(w, http.StatusMethodNotAllowed, "bad_method")
		return
	}
	if !s.allowPerIP(r, "ticket-upload", 240, time.Minute) {
		w.Header().Set("Retry-After", "60")
		s.ticketRefuse(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	if p == nil {
		s.ticketRefuse(w, http.StatusNotFound, "kypost_off")
		return
	}
	token := strings.TrimPrefix(r.URL.Path, ticketPath)
	if len(token) != 43 || strings.Trim(token, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_") != "" {
		s.ticketRefuse(w, http.StatusNotFound, "not_found")
		return
	}
	d := s.store.Drive()
	t, err := d.Ticket(r.Context(), token)
	if errors.Is(err, drive.ErrNotFound) {
		s.ticketRefuse(w, http.StatusNotFound, "not_found")
		return
	}
	if err != nil {
		log.Printf("ticket upload: lookup: %s", qmark.LogText(err))
		s.ticketRefuse(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if !s.allowAttempt("ticket-upload:"+t.Owner, 600, time.Minute) {
		w.Header().Set("Retry-After", "60")
		s.ticketRefuse(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	p, err = s.kypostFor(r.Context(), t.Owner, p)
	if lostPeer(err) {
		s.ticketRefuse(w, 404, "no_cell_peer")
		return
	}
	if err != nil {
		log.Printf("ticket upload: cell: %s", qmark.LogText(err))
		s.ticketRefuse(w, http.StatusServiceUnavailable, "unavailable")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && !sameOrigin(origin, p.URL) {
		s.ticketRefuse(w, 403, "bad_origin")
		return
	}
	if on, err := s.kypostEnabled(r.Context(), t.Owner, p); err != nil {
		log.Printf("ticket upload: switch: %s", qmark.LogText(err))
		s.ticketRefuse(w, http.StatusServiceUnavailable, "unavailable")
		return
	} else if !on {
		s.ticketRefuse(w, http.StatusConflict, "sharing_off")
		return
	}
	start, length := int64(0), t.Size
	if h := r.Header.Get("Content-Range"); h != "" {
		first, last, total, ok := contentRange(h)
		if !ok || total != t.Size {
			s.ticketRefuse(w, http.StatusBadRequest, "bad_range")
			return
		}
		start, length = first, last-first+1
	}
	if length > chunkLimit {
		s.ticketRefuse(w, http.StatusRequestEntityTooLarge, "too_large")
		return
	}
	if r.ContentLength != length {
		s.ticketRefuse(w, http.StatusBadRequest, "size_mismatch")
		return
	}
	if start+length == t.Size {
		// The last bytes re-seal the whole file, which can outlast the write timeout.
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	}
	peerCtx := s.peerContext(r.Context(), p)
	stagedBody := http.MaxBytesReader(w, r.Body, chunkLimit+1)
	received, f, first, err := d.TicketUpload(peerCtx, s.stagingRoot(), s.blobRoot(), t, start, length, stagedBody)
	switch {
	case errors.Is(err, drive.ErrPeerOff):
		s.ticketRefuse(w, http.StatusConflict, "sharing_off")
	case errors.Is(err, drive.ErrPeerGone):
		s.ticketRefuse(w, http.StatusNotFound, "kypost_off")
	case errors.Is(err, drive.ErrConflict):
		w.Header().Set("Upload-Offset", strconv.FormatInt(received, 10))
		s.ticketRefuse(w, http.StatusConflict, "conflict")
	case errors.Is(err, drive.ErrInvalid):
		s.ticketRefuse(w, http.StatusBadRequest, "size_mismatch")
	case errors.Is(err, drive.ErrPoolRefreshing):
		storageGrantPending(w, err)
		s.ticketRefuse(w, http.StatusServiceUnavailable, "storage_grant_pending")
	case errors.Is(err, drive.ErrQuota):
		s.ticketRefuse(w, http.StatusInsufficientStorage, "quota")
	case errors.Is(err, drive.ErrDenied):
		s.ticketRefuse(w, http.StatusNotFound, "not_found")
	case errors.Is(err, drive.ErrOrgNotActive):
		s.ticketRefuse(w, http.StatusForbidden, orgNotActive)
	case err != nil:
		log.Printf("ticket upload %s: %s", t.ID, qmark.LogText(err))
		s.ticketRefuse(w, http.StatusServiceUnavailable, "unavailable")
	case f == nil:
		w.Header().Set("Upload-Offset", strconv.FormatInt(received, 10))
		w.WriteHeader(http.StatusNoContent)
	default:
		if first {
			// The file is saved, whether or not the client is still there.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
			defer cancel()
			s.audit(ctx, &store.AuditRecord{UserID: t.Owner, Action: "kypost.file_saved", Resource: "file:" + f.ID, Details: "ticket=" + t.ID})
		}
		s.writeJSON(w, http.StatusCreated, map[string]any{"file_id": f.ID, "name": f.Name, "size": f.Size})
	}
}

// kypostView is the admin screen's KyPost status. It never carries the secret.
type kypostView struct {
	Connected bool       `json:"connected"`
	Source    string     `json:"source,omitempty"`
	URL       string     `json:"url,omitempty"`
	Reason    string     `json:"reason,omitempty"`
	CheckedAt *time.Time `json:"checked_at,omitempty"`
}

func (s *Server) handleKyPostStatus(w http.ResponseWriter, r *http.Request) {
	var v kypostView
	reason, checked := s.kypost.state()
	if !checked.IsZero() {
		v.CheckedAt = &checked
	}
	if p := s.kypost.peer.Load(); p != nil {
		v.Connected, v.Source, v.URL = true, p.Source, p.URL
	} else {
		v.Reason = reason
	}
	s.writeJSON(w, http.StatusOK, v)
}

// handleKyPostSetting reads or sets the signed-in user's switch; paired false hides it. The
// guest-link switch went with KyPost's guest links (whole-drive E2E 6, OQ4 a).
func (s *Server) handleKyPostSetting(w http.ResponseWriter, r *http.Request) {
	user := s.driveUser(r)
	if r.Method == http.MethodPut {
		var in struct {
			Enabled *bool `json:"enabled"`
		}
		if decodeDrive(r, &in) != nil || in.Enabled == nil {
			s.driveError(w, drive.ErrInvalid)
			return
		}
		if err := s.store.Drive().SetPeerSetting(r.Context(), user.ID, *in.Enabled); err != nil {
			s.driveError(w, err)
			return
		}
		s.audit(r.Context(), &store.AuditRecord{UserID: user.ID, Action: "kypost.switch", Resource: "user:" + user.ID, Details: "enabled=" + strconv.FormatBool(*in.Enabled)})
	}
	p, err := s.kypostFor(r.Context(), user.ID, s.kypost.peer.Load())
	if err != nil && !lostPeer(err) {
		s.writeUnavailable(w, err) // never "not paired" because the store failed
		return
	}
	out := map[string]bool{"paired": p != nil, "enabled": false}
	if p != nil {
		on, err := s.kypostEnabled(r.Context(), user.ID, p)
		out["enabled"] = on
		if err != nil {
			s.driveError(w, err)
			return
		}
	}
	s.writeJSON(w, http.StatusOK, out)
}

// lostPeer is kypostFor finding no peer for the user (none paired, no cell, no route to the
// org's home region), as opposed to the store failing.
func lostPeer(err error) bool {
	return errors.Is(err, drive.ErrNotFound) || errors.Is(err, drive.ErrDenied)
}

// kypostFor resolves the org's peer cell with no fallback to another region's origin.
func (s *Server) kypostFor(ctx context.Context, user string, p *kypostPeer) (*kypostPeer, error) {
	if p == nil {
		return nil, drive.ErrNotFound
	}
	if p.Regions == nil {
		return p, nil
	}
	if !s.multi() {
		return nil, drive.ErrDenied
	}
	org, err := s.store.Drive().UserOrg(ctx, user)
	if err != nil {
		return nil, err
	}
	home, err := s.store.Drive().OrgHomeRegion(ctx, org)
	if err != nil {
		return nil, err
	}
	u, ok := (suitedir.Peer{URL: p.URL, Regions: p.Regions}).URLFor(home)
	if !ok {
		return nil, drive.ErrDenied
	}
	selected := *p
	selected.URL, selected.Region = u, home
	return &selected, nil
}

// Preflight has no account; the ticket handler narrows the origin to its owner's cell.
func (s *Server) kypostOrigin(p *kypostPeer, origin string) bool {
	if p == nil {
		return false
	}
	if p.Regions == nil {
		return sameOrigin(origin, p.URL)
	}
	for _, cell := range s.config.Database.Cells {
		if u, ok := (suitedir.Peer{Regions: p.Regions}).URLFor(cell); ok && sameOrigin(origin, u) {
			return true
		}
	}
	return false
}
