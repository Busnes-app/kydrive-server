package api

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// Linked devices. Approval and management need a cookie session (/api/devices is never a
// Bearer path); the token exchange is public, proven by a computer's PKCE verifier or by
// holding a phone's one-time QR code.
func (s *Server) deviceRoutes() {
	s.mux.HandleFunc("POST /api/devices/approve", s.requireAuthenticated(s.requireStepUpOrKeyring(s.handleApproveDevice)))
	s.mux.HandleFunc("POST /api/devices/phone-code", s.requireAuthenticated(s.requireStepUp(s.handlePhoneCode)))
	s.mux.HandleFunc("POST /api/devices/token", s.handleDeviceToken)
	s.mux.HandleFunc("GET /api/devices/tls-pin", s.handleTLSPin)
	s.mux.HandleFunc("GET /api/devices/pending-wipes", s.requireAuthenticated(s.handlePendingWipes))
	s.mux.HandleFunc("GET /api/devices", s.requireAuthenticated(s.handleDevices))
	s.mux.HandleFunc("DELETE /api/devices/{id}", s.requireAuthenticated(s.handleRevokeDevice))
	s.mux.HandleFunc("POST /api/devices/{id}/wipe", s.requireAuthenticated(s.handleWipeDevice))
	s.mux.HandleFunc("DELETE /api/devices/self", readOnlySignedOut(s.handleUnlinkDevice))
	s.mux.HandleFunc("GET /api/drive/device", readOnlySignedOut(s.handleDeviceAccount))
	s.mux.HandleFunc("GET /api/drive/device-policy", s.requireAuthenticated(s.driveDevicePolicy))
	s.mux.HandleFunc("PUT /api/drive/device-policy", s.platformAdmin(s.driveSetDevicePolicy))
}

func (s *Server) handleApproveDevice(w http.ResponseWriter, r *http.Request) {
	user, ok := s.credentialActor(w, r)
	if !ok {
		return
	}
	var in struct {
		Redirect  string `json:"redirect"`
		Challenge string `json:"challenge"`
		State     string `json:"state"`
		Name      string `json:"name"`
		Platform  string `json:"platform"`
	}
	if decodeDrive(r, &in) != nil || in.State == "" || len(in.State) > 256 {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	if sess, _ := r.Context().Value(sessionKey{}).(*store.Session); sess != nil && sess.ExportOnly && in.Platform != drive.VaultBrowserPlatform {
		s.writeAuthFailure(w, auth.ErrExportOnly)
		return
	}
	redirect := in.Redirect
	if in.Platform == drive.VaultBrowserPlatform {
		origin := s.vaultOrigin()
		if origin == "" || in.Redirect != origin+"/" {
			s.driveError(w, drive.ErrInvalid)
			return
		}
		redirect = ""
	}
	if in.Platform != drive.VaultBrowserPlatform && !s.allowNewLink(w, user) {
		return
	}
	code, err := s.store.Drive().ApproveLink(r.Context(), user, in.Name, in.Platform, in.Challenge, redirect)
	if err != nil {
		s.driveError(w, err)
		return
	}
	// ApproveLink accepts only a redirect without a query.
	s.writeJSON(w, 200, map[string]string{"redirect": in.Redirect + "?" + url.Values{"code": {code}, "state": {in.State}}.Encode()})
}

// linksPerDay bounds the approvals of computers and phones by one account, since a link that ended is
// kept for up to a year. A vault browser's link isn't counted: it comes with every sign-in, and its row goes
// after 30 days.
const linksPerDay = 60

// allowNewLink counts one approval, and answers when there were too many.
func (s *Server) allowNewLink(w http.ResponseWriter, user string) bool {
	if s.allowAttempt("device-link:"+user, linksPerDay, 24*time.Hour) {
		return true
	}
	s.writeError(w, http.StatusTooManyRequests, "You can link at most "+strconv.Itoa(linksPerDay)+" computers and phones in 24 hours. Try again later.")
	return false
}

// handlePhoneCode answers the link a phone scans as a QR code: this server's address and a
// one-time code, valid 120 seconds.
func (s *Server) handlePhoneCode(w http.ResponseWriter, r *http.Request) {
	user, ok := s.credentialActor(w, r)
	if !ok {
		return
	}
	if !s.allowNewLink(w, user) {
		return
	}
	code, err := s.store.Drive().ApprovePhone(r.Context(), user)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]any{"link": "kydrive://link?" + url.Values{"srv": {s.config.Server.AppURL}, "code": {code}}.Encode(), "expires_in": 120})
}

func (s *Server) handleDeviceToken(w http.ResponseWriter, r *http.Request) {
	if !s.allowAttempt("device-token:"+s.limiterAddr(r), 20, time.Minute) {
		s.writeError(w, http.StatusTooManyRequests, "Too many attempts")
		return
	}
	var token, id string
	// publicKey is the device's ML-DSA-65+Ed25519 hybrid or P-256 SPKI DER signing key (std
	// base64), required: every request the token makes must be signed with it (devicesig.go).
	key, err := base64.StdEncoding.DecodeString(r.PostFormValue("publicKey"))
	if err != nil {
		s.writeError(w, 400, "Invalid device key")
		return
	}
	if r.PostFormValue("grant") == "qr" {
		if r.URL.Path == vaultBrowserTokenPath {
			s.writeError(w, 400, "Invalid vault browser grant")
			return
		}
		token, id, err = s.store.Drive().RedeemPhone(r.Context(), r.PostFormValue("code"), r.PostFormValue("name"), r.PostFormValue("platform"), key)
	} else {
		token, id, err = s.store.Drive().RedeemLink(r.Context(), r.PostFormValue("code"), r.PostFormValue("verifier"), key)
	}
	if errors.Is(err, drive.ErrDenied) {
		s.writeError(w, 400, "Invalid or expired code")
		return
	}
	if errors.Is(err, drive.ErrInvalid) || errors.Is(err, drive.ErrProgramNotSupported) {
		s.driveError(w, err)
		return
	}
	if err != nil {
		// A store error is not a refusal: the device is told to try again, never that it is unlinked.
		s.writeUnavailable(w, err)
		return
	}
	user, err := s.store.Users().GetUserByID(r.Context(), id)
	if err != nil {
		s.driveError(w, err)
		return
	}
	// user_id is the account's immutable ID: the client keys its pairing on it, since a username can change.
	// identity_key reaches the device over its pinned channel; it verifies GET /api/devices/tls-pin.
	out, err := s.deviceIdentity(r.Context(), user)
	if err != nil {
		s.driveError(w, err)
		return
	}
	if r.URL.Path == vaultBrowserTokenPath {
		org, err := s.store.Drive().UserOrg(r.Context(), id)
		if err != nil {
			// The store failing is not a refusal: the browser links again with a new code. The
			// device row it leaves has no token anyone holds.
			s.writeUnavailable(w, err)
			return
		}
		if org == "" {
			s.driveError(w, drive.ErrDenied)
			return
		}
		out["org_id"] = org
	}
	out["token"], out["devices_url"] = token, s.config.Server.AppURL+"/"
	s.writeJSON(w, 200, s.withIdentityKey(out))
}

// handleDeviceAccount tells a linked computer which account its own device token belongs to.
// Only a device token answers; a session or any other credential gets 401.
func (s *Server) handleDeviceAccount(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(token, drive.DevicePrefix) {
		s.writeError(w, 401, "Device credential required")
		return
	}
	user, ok := s.deviceUser(w, r, token)
	if !ok {
		return
	}
	out, err := s.deviceIdentity(r.Context(), user)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, s.withIdentityKey(out))
}

func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	user, ok := s.credentialActor(w, r)
	if !ok {
		return
	}
	out, err := s.store.Drive().Devices(r.Context(), user)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, out)
}

// handleRevokeDevice takes ?wipe=true|false; a locked policy forces its default. A revoke always
// goes through: a user whose only second factor is on the lost phone must still be able to cut
// it off. A wipe needs a step-up for this device; without one the device is revoked unwiped and
// the answer says wipe_pending, for handleWipeDevice to finish once the user has stepped up.
func (s *Server) handleRevokeDevice(w http.ResponseWriter, r *http.Request) {
	user, ok := s.credentialActor(w, r)
	if !ok {
		return
	}
	wipe, locked, err := s.devicePolicy(r.Context())
	if err != nil {
		s.driveError(w, err)
		return
	}
	if v := r.URL.Query().Get("wipe"); v != "" && !locked {
		if wipe, err = strconv.ParseBool(v); err != nil {
			s.driveError(w, drive.ErrInvalid)
			return
		}
	}
	id := r.PathValue("id")
	pending := wipe && !s.takeStepUp(r, stepUpWipe(id))
	if err = s.store.Drive().RevokeDevice(r.Context(), user, id, wipe && !pending, pending); err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]bool{"wipe": wipe && !pending, "wipe_pending": pending})
}

// handlePendingWipes lists revoked devices whose wipe waits for a step-up.
func (s *Server) handlePendingWipes(w http.ResponseWriter, r *http.Request) {
	user, ok := s.credentialActor(w, r)
	if !ok {
		return
	}
	out, err := s.store.Drive().PendingWipes(r.Context(), user)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, out)
}

// handleWipeDevice confirms a queued wipe (drive.PendingWipes): the device wipes the
// next time it reaches the server. A wipe erases the device's files, so it needs a step-up for this device, spent here.
func (s *Server) handleWipeDevice(w http.ResponseWriter, r *http.Request) {
	user, ok := s.credentialActor(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !s.stepUpOK(w, r, stepUpWipe(id)) {
		return
	}
	if err := s.store.Drive().WipeRevokedDevice(r.Context(), user, id); err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]bool{"wipe": true})
}

// handleUnlinkDevice lets a desktop client revoke itself with its own device token, never a
// session or any other credential. The user unlinked on that computer, so it is never told to
// wipe, whatever the request says; a second call gets deviceUser's device_revoked answer.
func (s *Server) handleUnlinkDevice(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(token, drive.DevicePrefix) {
		s.writeError(w, 401, "Device credential required")
		return
	}
	user, ok := s.deviceUser(w, r, token)
	if !ok {
		return
	}
	if err := s.store.Drive().UnlinkDevice(r.Context(), user.ID, token); err != nil {
		s.driveError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// devicePolicy is the drive-wide wipe default (unset: true) and whether it is locked (unset: false).
func (s *Server) devicePolicy(ctx context.Context) (wipeDefault, locked bool, err error) {
	read := func(key string, unset bool) (bool, error) {
		v, err := s.store.Settings().GetSetting(ctx, key)
		if errors.Is(err, store.ErrNotFound) {
			return unset, nil
		}
		if err != nil {
			return false, err
		}
		return strconv.ParseBool(v)
	}
	if wipeDefault, err = read(drive.DeviceWipeDefaultSetting, true); err != nil {
		return
	}
	locked, err = read(drive.DeviceWipeLockedSetting, false)
	return
}

func (s *Server) driveDevicePolicy(w http.ResponseWriter, r *http.Request) {
	wipe, locked, err := s.devicePolicy(r.Context())
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]bool{"wipe_default": wipe, "wipe_locked": locked})
}

func (s *Server) driveSetDevicePolicy(w http.ResponseWriter, r *http.Request) {
	var in struct {
		WipeDefault *bool `json:"wipe_default"`
		WipeLocked  *bool `json:"wipe_locked"`
	}
	if decodeDrive(r, &in) != nil || in.WipeDefault == nil || in.WipeLocked == nil {
		s.writeError(w, 400, "wipe_default and wipe_locked are required")
		return
	}
	for k, v := range map[string]bool{drive.DeviceWipeDefaultSetting: *in.WipeDefault, drive.DeviceWipeLockedSetting: *in.WipeLocked} {
		if err := s.store.Settings().SetSetting(r.Context(), k, strconv.FormatBool(v)); err != nil {
			s.driveError(w, err)
			return
		}
	}
	if err := s.store.Audit().LogAudit(r.Context(), &store.AuditRecord{UserID: s.driveUser(r).ID, Action: "admin.device_policy", Resource: "drive", Details: fmt.Sprintf("wipe_default=%v wipe_locked=%v", *in.WipeDefault, *in.WipeLocked)}); err != nil {
		log.Printf("device policy audit not recorded: %s", qmark.LogText(err))
	}
	s.writeJSON(w, 200, map[string]bool{"wipe_default": *in.WipeDefault, "wipe_locked": *in.WipeLocked})
}

// deviceUser authenticates a device token. A revoked one is told whether to wipe (or
// device_wipe_pending while a queued wipe awaits step-up confirmation); every other failure
// is a plain 401. Dedicated installer administrators never hold one. A request dated out of range
// is device_clock whatever its token is, so a device that is to wipe learns it only once its clock
// is within deviceSkew.
func (s *Server) deviceUser(w http.ResponseWriter, r *http.Request, token string) (*store.User, bool) {
	user, _, ok := s.devicePrincipal(w, r, token)
	return user, ok
}

func (s *Server) deviceAuth(w http.ResponseWriter, r *http.Request, token string) (drive.DevicePrincipal, bool) {
	if s.deviceClockOff(r) {
		s.writeJSON(w, 401, map[string]string{"error": "device_clock"})
		return drive.DevicePrincipal{}, false
	}
	p, err := s.store.Drive().DeviceAuth(r.Context(), token, func(device string, key *drive.DeviceKey) error {
		return s.verifyDeviceRequest(r, device, key)
	})
	if err != nil {
		s.writeDeviceRefusal(w, err)
		return drive.DevicePrincipal{}, false
	}
	if dedicated, err := s.store.InstallerAdministrator(r.Context(), p.UserID); err != nil && !errors.Is(err, store.ErrInstallerRecord) {
		s.writeUnavailable(w, err)
		return drive.DevicePrincipal{}, false
	} else if err != nil || dedicated {
		if err != nil {
			s.reportInstallerRecord(err)
		}
		s.writeError(w, 403, "Installer administrators cannot use linked computers")
		return drive.DevicePrincipal{}, false
	}
	return p, true
}

// programNotSupported is the code a hosted server gives a program it doesn't admit (drive.ErrProgramNotSupported).
const programNotSupported = "program_not_supported"

// writeDeviceRefusal answers why drive.DeviceAuth refused a device.
func (s *Server) writeDeviceRefusal(w http.ResponseWriter, err error) {
	var revoked drive.ErrDeviceRevoked
	var tooLarge *http.MaxBytesError
	switch {
	case errors.Is(err, errDeviceSignature), errors.Is(err, errDeviceBody):
		s.writeError(w, 401, "Invalid device credential")
	case errors.Is(err, errDeviceKeyRequired):
		s.writeJSON(w, 401, map[string]string{"error": "device_key_required"})
	case errors.As(err, &tooLarge):
		s.writeError(w, http.StatusRequestEntityTooLarge, "Request body too large")
	case errors.As(err, &revoked) && revoked.WipePending:
		s.writeJSON(w, 401, map[string]string{"error": "device_wipe_pending"})
	case errors.As(err, &revoked):
		s.writeJSON(w, 401, map[string]any{"error": "device_revoked", "wipe": revoked.Wipe})
	case errors.Is(err, drive.ErrSignInAgain): // the link goes on: nothing on the phone is to be erased
		s.writeJSON(w, 401, map[string]string{"error": "sign_in_again"})
	case errors.Is(err, drive.ErrProgramNotSupported):
		// A 401 on every route, and never a 403: a linked computer reads a 403 on a workspace's changes as
		// lost access to it. On this 401 it pauses, and keeps its files and its link.
		s.writeJSON(w, 401, map[string]string{"error": programNotSupported})
	case errors.Is(err, drive.ErrDenied):
		s.writeError(w, 401, "Invalid device credential")
	case errors.Is(err, drive.ErrReadOnly):
		s.writeError(w, http.StatusForbidden, "This phone only reads")
	case errors.Is(err, drive.ErrExportOnly):
		s.writeError(w, http.StatusForbidden, "Only personal data export is available")
	default:
		s.writeUnavailable(w, err)
	}
}

func (s *Server) devicePrincipal(w http.ResponseWriter, r *http.Request, token string) (*store.User, string, bool) {
	p, ok := s.deviceAuth(w, r, token)
	if !ok {
		return nil, "", false
	}
	user, err := s.store.Users().GetUserByID(r.Context(), p.UserID)
	if errors.Is(err, store.ErrNotFound) {
		s.writeError(w, 401, "Invalid device credential")
		return nil, "", false
	} else if err != nil {
		s.writeUnavailable(w, err)
		return nil, "", false
	}
	return user, p.DeviceID, true
}

// deviceIdentity reports the authoritative directory tuple, never a username or local ID
// substituted for sub. Single-tenant local accounts keep their original response shape.
func (s *Server) deviceIdentity(ctx context.Context, u *store.User) (map[string]string, error) {
	out := map[string]string{"user_id": u.ID, "user": u.Username}
	if (u.SSOProvider == "kysignon" || u.SSOProvider == "scim") && u.SSOSubject != "" && s.config.SSO.KySignOnIssuer != "" {
		// oauthFlow verifies against this issuer with trailing slashes removed.
		out["issuer"], out["sub"] = strings.TrimRight(s.config.SSO.KySignOnIssuer, "/"), u.SSOSubject
		if s.multi() {
			org, err := s.store.Drive().UserOrg(ctx, u.ID)
			if err != nil {
				return nil, err
			}
			if org == "" {
				return nil, drive.ErrDenied
			}
			out["org_id"] = org
		}
	}
	return out, nil
}

// credentialActor refuses dedicated installer administrators, who never reach drive content,
// on the routes managing a user's own linked computers.
func (s *Server) credentialActor(w http.ResponseWriter, r *http.Request) (string, bool) {
	user := s.driveUser(r)
	dedicated, err := s.store.InstallerAdministrator(r.Context(), user.ID)
	if err != nil {
		s.writeError(w, 500, "Administrator separation unavailable")
		return "", false
	}
	if dedicated {
		s.writeError(w, 403, "Installer administrators cannot hold drive credentials")
		return "", false
	}
	return user.ID, true
}
