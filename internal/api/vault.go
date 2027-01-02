package api

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

func (s *Server) vaultRoutes() {
	s.mux.HandleFunc("GET /api/vault/config", s.requireAuthenticated(s.vaultWebConfig))
	s.staffReleaseRoutes()
	if s.config.Vault.Publisher == nil || s.config.Vault.Witness == nil {
		return
	}
	s.mux.HandleFunc("GET /api/vault/account", readOnly(s.vaultDevice(s.vaultAccount)))
	s.mux.HandleFunc("PUT /api/vault-keys", s.vaultDevice(s.enrollVaultKey))
	s.mux.HandleFunc("GET /api/vault-keys/{user}", readOnly(s.vaultRead(s.vaultUserKey)))
	s.mux.HandleFunc("POST /api/vaults/{id}/records", s.vaultDevice(s.commitVaultRecord))
	s.mux.HandleFunc("GET /api/vaults/{id}/records", readOnly(s.vaultRead(s.vaultRecords)))
	s.mux.HandleFunc("POST /api/vaults/{id}/replay", s.vaultDevice(s.replayVault))
	s.mux.HandleFunc("POST /api/vaults/{id}/keys", s.vaultDevice(s.giveVaultKeys))
	s.mux.HandleFunc("POST /api/vaults/{id}/check", s.vaultDevice(s.checkVaultAccess))
	s.mux.HandleFunc("PUT /api/vaults/{id}/files/{file}/versions/{revision}", s.vaultDevice(s.writeVaultVersion))
	s.mux.HandleFunc("GET /api/vaults/{id}/files/{file}/versions/{revision}", readOnly(s.vaultRead(s.readVaultVersion)))
	s.mux.HandleFunc("POST /api/vaults/{id}/files/{file}/uploads", phonePersonalWrite(s.vaultDevice(s.startVaultUpload)))
	s.mux.HandleFunc("GET /api/vault-uploads/{sid}", phonePersonalWrite(s.vaultDevice(s.vaultUploadStatus)))
	s.mux.HandleFunc("PUT /api/vault-uploads/{sid}", phonePersonalWrite(s.vaultDevice(s.appendVaultUpload)))
	s.mux.HandleFunc("POST /api/vault-uploads/{sid}/complete", s.tracked(phonePersonalWrite(s.vaultDevice(s.completeVaultUpload))))
	s.mux.HandleFunc("DELETE /api/vault-uploads/{sid}", phonePersonalWrite(s.vaultDevice(s.cancelVaultUpload)))
	s.mux.HandleFunc("POST /api/vaults/{id}/files/{file}/deletions", s.vaultDevice(s.deleteVaultFile))
	s.mux.HandleFunc("GET /api/vaults/{id}/deletions", readOnly(s.vaultDevice(s.vaultDeletions)))
	s.mux.HandleFunc("GET /api/vaults/{id}/purged", readOnly(s.vaultRead(s.vaultPurged)))
	s.mux.HandleFunc("POST /api/vaults/{id}/items/{item}", phonePersonalWrite(s.vaultDevice(s.postVaultOp)))
	s.mux.HandleFunc("GET /api/vaults/{id}/feed", readOnly(s.vaultRead(s.vaultFeed)))
	s.mux.HandleFunc("GET /api/vaults/{id}/feed/receipts", readOnly(s.vaultRead(s.vaultFeedReceipts)))
	s.mux.HandleFunc("POST /api/vaults/{id}/feed/restart", s.vaultDevice(s.restartVaultFeed))
	s.mux.HandleFunc("POST /api/vaults/{id}/feed/confirm", s.vaultDevice(s.confirmVaultFeed))
	s.mux.HandleFunc("POST /api/vaults/{id}/intents/{intent}/cancel", phonePersonalWrite(s.vaultDevice(s.cancelVaultIntent)))
	s.mux.HandleFunc("PUT /api/vaults/{id}/turns/{turn}", phonePersonalWrite(s.vaultDevice(s.takeVaultTurn)))
	s.mux.HandleFunc("DELETE /api/vaults/{id}/turns/{turn}", phonePersonalWrite(s.vaultDevice(s.endVaultTurn)))
	s.mux.HandleFunc("GET /api/vaults/{id}/notices", readOnly(s.vaultRead(s.vaultNotices)))
	s.mux.HandleFunc("GET /api/vaults/{id}/tree", readOnly(s.vaultDevice(s.vaultTree)))
	s.mux.HandleFunc("PUT /api/vaults/{id}/files/{file}/editor", s.vaultDevice(s.bindVaultEditor))
	s.mux.HandleFunc("GET /api/vaults/{id}/files/{file}/editor", s.vaultDevice(s.readVaultEditor))
	s.mux.HandleFunc("POST /api/vaults/{id}/files/{file}/editor/session", s.vaultDevice(s.vaultEditorSession))
	s.mux.HandleFunc("PUT /api/vaults/{id}/workspace", s.vaultDevice(s.bindVaultWorkspace))
	s.mux.HandleFunc("GET /api/vaults/{id}/workspace-members", readOnly(s.vaultDevice(s.vaultWorkspaceMembers)))
	s.peopleFolderRoutes()
	s.vaultReleaseRoutes()
	s.mux.HandleFunc("POST /api/vault-recovery", s.vaultDevice(s.commitVaultRecovery))
	s.mux.HandleFunc("PUT /api/vault-keyring-envelope", s.requireAuthenticated(s.vaultDevice(s.resealVaultRecovery)))
	s.mux.HandleFunc("GET /api/vault-recovery", readOnly(s.vaultRead(s.vaultRecoveryCopy)))
	s.mux.HandleFunc("GET /api/vault-recovery/{user}/records", readOnly(s.vaultRead(s.vaultRecoveryHistory)))
	if s.config.Vault.WitnessURL != "" {
		s.mux.HandleFunc("GET /api/vault-witness/{log}", readOnly(s.vaultRead(s.vaultWitness)))
		s.mux.HandleFunc("POST /api/vault-witness/{log}", readOnly(s.vaultRead(s.vaultWitness)))
		if s.config.Vault.SeenWitnessURL != "" {
			s.mux.HandleFunc("GET /api/vault-seen-witness/{log}", readOnly(s.vaultRead(s.vaultSeenWitness)))
			s.mux.HandleFunc("POST /api/vault-seen-witness/{log}", readOnly(s.vaultRead(s.vaultSeenWitness)))
		}
	}
	s.seenRoutes()
	s.mux.HandleFunc("POST /api/vault-relay/check", s.vaultRelayCheck)
	s.mux.HandleFunc("POST /api/vault-relay/gateway", s.vaultGatewaySync)
	s.mux.HandleFunc("PUT /api/vault-relay/checkpoint", s.vaultRelayCheckpoint)
	s.mux.HandleFunc("GET /api/vault-relay/checkpoint", s.vaultRelayCheckpoint)
	if s.vaultOrigin() != "" {
		s.mux.HandleFunc("POST /api/vault-browser/token", s.handleVaultBrowserToken)
	}
}

// Every vault request names the format its page writes, so that one opened before an update neither
// writes what the others refuse nor reads what it doesn't know. Format 2: changes name their place in
// the feed (vault.FeedEntry.After).
const (
	vaultFormatHeader = "KyDrive-Vault-Format"
	vaultFormat       = "2"
	vaultPageTooOld   = "The server was updated after this page was opened. Reload the page to open encrypted files."
)

type vaultDeviceContextKey struct{}
type vaultOrgContextKey struct{}

// VaultBudget is the vault routes' requests per minute: per client address on each replica
// before signature verification (allowLocal), then fleet-wide per signed device and per org
// across replicas via leased shared_windows chunks (allowLeased, strictly <= Device/Org total).
// A device's budget covers a browser that uploads three small files in two seconds, each about 45
// requests (web/src/vault). An address's covers five such browsers in one office, an org's six
// at that speed; past that they wait. The org's protects the database, which all orgs share: an open
// page that nobody touches asks at most once a minute, and opening a workspace takes under 20
// requests. A request over a device's or org's budget still costs its device's lookup and signature
// check, about 0.4 ms, because a wipe is told before anything else: at most a sixth of one core for
// an address at its ceiling. One over the address's is refused before both, so a
// device there hears of its wipe, or that hosted doesn't admit it, with its next request within that
// budget. Hosted plaintext routes count a device token against the address's budget too (deviceRefused).
type VaultBudget struct{ IP, Device, Org int }

var defaultVaultBudget = VaultBudget{IP: 24000, Device: 4800, Org: 30000}

const vaultBrowserTokenPath = "/api/vault-browser/token"

// vaultOrigin is the one browser origin vault devices may sign from, with both vault keys:
// the test-build staging origin when configured, else the app's own (workspace vaults).
func (s *Server) vaultOrigin() string {
	if s.config.Vault.Publisher == nil || s.config.Vault.Witness == nil {
		return ""
	}
	return cmp.Or(s.config.Vault.BrowserOrigin, s.appOrigin())
}

// appOrigin is KY_APP_URL's origin, or "" without a host.
func (s *Server) appOrigin() string {
	if u, err := url.Parse(s.config.Server.AppURL); err != nil || u.Host == "" {
		return ""
	}
	return canonicalOrigin(s.config.Server.AppURL)
}

func (s *Server) vaultBrowserOrigin(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	origin := s.vaultOrigin()
	return origin != "" && len(origins) == 1 && origins[0] == origin
}

// vaultBrowser reports a request from the vault browser. A browser sends no Origin on a
// same-origin GET, so for the app's own origin Sec-Fetch-Site: same-origin stands in for it.
func (s *Server) vaultBrowser(r *http.Request) bool {
	return s.vaultBrowserOrigin(r) || s.config.Vault.BrowserOrigin == "" && s.vaultOrigin() != "" &&
		len(r.Header.Values("Origin")) == 0 && r.Header.Get("Sec-Fetch-Site") == "same-origin"
}

func (s *Server) handleVaultBrowserToken(w http.ResponseWriter, r *http.Request) {
	if !s.vaultBrowserOrigin(r) {
		s.writeError(w, http.StatusForbidden, "Vault browser origin required")
		return
	}
	if s.deviceClockOff(r) { // no request of the new device would count
		s.writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "device_clock"})
		return
	}
	s.handleDeviceToken(w, r.WithContext(drive.WithVaultBrowserDevice(r.Context())))
}

func (s *Server) vaultDevice(handle func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return s.vaultRequest(handle, false)
}

// vaultRead is vaultDevice for a route that changes nothing of a person's: a browser linked from
// an export-only sign-in may use it too. A witness's POST is one: it takes only receipts this
// server signed, and only moves its log forward.
func (s *Server) vaultRead(handle func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return s.vaultRequest(handle, true)
}

func (s *Server) vaultRequest(handle func(http.ResponseWriter, *http.Request, string), export bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		browser := s.vaultBrowser(r)
		if !strings.HasPrefix(token, drive.DevicePrefix) || len(r.Header.Values("Origin")) != 0 && !browser {
			s.writeError(w, http.StatusUnauthorized, "Signed device credential required")
			return
		}
		// A cheap per-replica ceiling stops a flood before signature checks; behind it the
		// shared budgets are per device and per org (DB-M1), so callers sharing an address
		// (a NAT, a relay) do not spend each other's.
		if !s.allowLocal("vault-ip:"+s.limiterAddr(r), s.vaultBudget.IP, time.Minute) {
			s.vaultBusy(w)
			return
		}
		if browser {
			r = r.WithContext(drive.WithVaultBrowserDevice(r.Context()))
		}
		if export {
			r = r.WithContext(drive.WithExportReads(r.Context()))
		}
		p, ok := s.deviceAuth(w, r, token)
		if !ok {
			return
		}
		if !s.allowLeased("vault-device:"+p.OrgID+":"+p.UserID+":"+p.DeviceID, s.vaultBudget.Device, time.Minute) ||
			!s.allowLeased("vault-org:"+p.OrgID, s.vaultBudget.Org, time.Minute) {
			s.vaultBusy(w)
			return
		}
		if r.Header.Get(vaultFormatHeader) != vaultFormat { // after the sign-in, whose own answers an old page has to hear
			s.writeError(w, http.StatusBadRequest, vaultPageTooOld)
			return
		}
		ctx := context.WithValue(r.Context(), vaultDeviceContextKey{}, p.DeviceID)
		ctx = drive.WithVaultDevice(context.WithValue(ctx, vaultOrgContextKey{}, p.OrgID), p.DeviceID)
		if p.ReadOnly {
			ctx = drive.WithReadOnlyLink(ctx)
			if drive.IsPersonalWrite(r.Context()) {
				var allowed bool
				var err error
				if sid := r.PathValue("sid"); sid != "" {
					allowed, err = s.store.Drive().PersonalVaultUploadAllowed(ctx, p.OrgID, p.UserID, p.DeviceID, sid)
				} else {
					allowed, err = s.store.Drive().IsPersonalVault(ctx, p.OrgID, p.UserID, r.PathValue("id"))
				}
				if err != nil {
					s.vaultError(w, err)
					return
				}
				if !allowed {
					s.writeError(w, http.StatusForbidden, "Vault access denied")
					return
				}
			}
		}
		if p.ExportOnly {
			ctx = drive.WithExport(ctx)
		}
		handle(w, r.WithContext(ctx), p.UserID)
	}
}

// vaultBusy refuses a request over a budget before anything is done: it may be sent again. The
// budget's minute may be nearly over, so Retry-After is a part of it.
func (s *Server) vaultBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "15")
	s.writeError(w, http.StatusTooManyRequests, "The server is busy. Wait a minute and try again.")
}

func (s *Server) vaultError(w http.ResponseWriter, err error) {
	if errors.Is(err, drive.ErrHeld) || errors.Is(err, drive.ErrOrgNotActive) {
		s.writeUnavailable(w, err) // the cell's state or the org's, never an answer about the caller
		return
	}
	switch {
	case errors.Is(err, vault.ErrInvalid), errors.Is(err, drive.ErrInvalid):
		s.writeError(w, http.StatusBadRequest, "Invalid vault request")
	case errors.Is(err, vault.ErrDenied), errors.Is(err, drive.ErrDenied):
		s.writeError(w, http.StatusForbidden, "Vault access denied")
	case errors.Is(err, vault.ErrMissing):
		s.writeError(w, http.StatusNotFound, "Not found")
	case errors.Is(err, drive.ErrQuota):
		s.writeError(w, http.StatusRequestEntityTooLarge, "Vault size or quota exceeded")
	case errors.Is(err, vault.ErrRestored):
		s.writeError(w, http.StatusConflict, "Vault restored from a backup; replay its log")
	case errors.Is(err, vault.ErrFeedRestored):
		s.writeError(w, http.StatusConflict, "Vault files restored from a backup; open the workspace to check them")
	case errors.Is(err, vault.ErrKeyChange):
		s.writeJSON(w, http.StatusConflict, map[string]string{"code": "key_change", "error": "Someone is gone from this folder. Changes wait until a manager opens it"})
	case errors.Is(err, drive.ErrLastManager):
		s.writeJSON(w, http.StatusConflict, map[string]string{"code": "last_manager", "error": "Choose another person who can manage this folder first"})
	case errors.Is(err, drive.ErrIntentCancelled):
		s.writeError(w, http.StatusConflict, "Vault write cancelled")
	case errors.Is(err, vault.ErrConflict), errors.Is(err, drive.ErrConflict):
		s.writeError(w, http.StatusConflict, "Vault state changed")
	case errors.Is(err, drive.ErrBusy):
		s.writeError(w, http.StatusServiceUnavailable, completionsBusy(w))
	case errors.Is(err, drive.ErrPoolRefreshing):
		s.writeError(w, http.StatusServiceUnavailable, storageGrantPending(w, err))
	case errors.Is(err, drive.ErrUnclear): // it may have been kept: never the answer below
		s.writeError(w, http.StatusServiceUnavailable, "Vault unavailable")
	case qmark.Interrupted(err) != "", qmark.TimedOut(err), qmark.ClosedIdle(err): // nothing of this step was kept
		s.writeUnavailable(w, err)
	default:
		s.writeError(w, http.StatusServiceUnavailable, "Vault unavailable")
	}
}

// vaultOrg is the org of the signed device's user. A store error is no refusal: 503.
func (s *Server) vaultOrg(r *http.Request, user string) (string, error) {
	if org, _ := r.Context().Value(vaultOrgContextKey{}).(string); org != "" {
		return org, nil
	}
	org, err := s.store.Drive().UserOrg(r.Context(), user)
	if err == nil && org == "" {
		err = vault.ErrDenied
	}
	return org, err
}

// vaultAccount lets native clients learn the vault scope of their signed device,
// including single-tenant servers whose ordinary sync account omits the org, and this
// server's trust values (vaultTrust).
func (s *Server) vaultAccount(w http.ResponseWriter, r *http.Request, user string) {
	org, err := s.vaultOrg(r, user)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	out := s.vaultTrust()
	out["user_id"], out["org_id"] = user, org
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) enrollVaultKey(w http.ResponseWriter, r *http.Request, user string) {
	var key drive.VaultKey
	if vault.Decode(r.Body, &key) != nil {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	if err := s.store.Drive().EnrollVaultKey(r.Context(), user, key); err != nil {
		s.vaultError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) vaultUserKey(w http.ResponseWriter, r *http.Request, user string) {
	target := r.PathValue("user")
	if !vault.ValidUserID(target) {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	key, err := s.store.Drive().VaultUserKey(r.Context(), user, target)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, key)
}

func (s *Server) commitVaultRecord(w http.ResponseWriter, r *http.Request, user string) {
	var record vault.Record
	if vault.Decode(r.Body, &record) != nil || record.Vault != r.PathValue("id") {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	head, err := s.store.Drive().CommitVaultRecord(r.Context(), user, record)
	s.vaultReceipt(w, head, record, err)
}

// vaultReceipt answers a committed record with the publisher's receipt, or with err.
func (s *Server) vaultReceipt(w http.ResponseWriter, head vault.Head, record vault.Record, err error) {
	if err != nil {
		s.vaultError(w, err)
		return
	}
	receipt, err := vault.SignReceipt(s.config.Vault.Publisher, head.Log, record.Link())
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, receipt)
}

func (s *Server) vaultRecords(w http.ResponseWriter, r *http.Request, user string) {
	id := r.PathValue("id")
	var after int64
	var err error
	if n := r.URL.Query().Get("after"); n != "" {
		after, err = strconv.ParseInt(n, 10, 64)
	}
	if !vault.ID(id) || err != nil || after < 0 {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	history, err := s.store.Drive().VaultRecords(r.Context(), user, id, after)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	receipts := make([]vault.Receipt, 0, len(history.Records))
	for _, record := range history.Records {
		receipt, err := vault.SignReceipt(s.config.Vault.Publisher, history.Head.Log, record.Link())
		if err != nil {
			s.vaultError(w, err)
			return
		}
		receipts = append(receipts, receipt)
	}
	s.writeJSON(w, http.StatusOK, struct {
		drive.VaultHistory
		Receipts []vault.Receipt `json:"receipts"`
	}{history, receipts})
}

func (s *Server) checkVaultAccess(w http.ResponseWriter, r *http.Request, user string) {
	var in struct {
		Checkpoint vault.Checkpoint `json:"checkpoint"`
		Edit       bool             `json:"edit"`
	}
	id := r.PathValue("id")
	if !vault.ID(id) || vault.Decode(r.Body, &in) != nil {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	err := s.store.Drive().CheckVaultAccess(r.Context(), user, id, in.Checkpoint, s.config.Vault.Witness, in.Edit, s.now)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
