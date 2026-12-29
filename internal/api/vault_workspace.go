package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

// Workspace vaults in the web app (spec 2026-12-04-workspace-vaults.md, "Server interface").

// vaultTrust is the trust values of this server: the witness and seen-heads witness keys, the restore
// notice trust, and KyIdentity's origin when the seen-heads relay is deployed. A value it lacks is empty.
// A web client takes them from its page's own server (spec §7: the hosted page is trusted as KyDrive
// serves it). A phone app is built with its own and only compares.
func (s *Server) vaultTrust() map[string]any {
	key := func(k *hybridsig.PublicKey) string {
		if k == nil {
			return ""
		}
		return base64.StdEncoding.EncodeToString(k.Bytes())
	}
	v, notices := s.config.Vault, []string{}
	for _, k := range v.RestoreKeys {
		notices = append(notices, key(k))
	}
	return map[string]any{"witness_key": key(v.Witness), "seen_witness_key": key(v.SeenWitness), "deployment": v.Deployment,
		"notice_keys": notices, "identity_origin": s.seenHeadsOrigin()}
}

// vaultWebConfig tells the signed-in web app whether its workspaces open as vaults. The web
// vault needs both vault keys, the witness relay and the app's own origin as the vault origin.
func (s *Server) vaultWebConfig(w http.ResponseWriter, r *http.Request) {
	origin := s.appOrigin()
	out := s.vaultTrust()
	out["enabled"] = s.config.Vault.WitnessURL != "" && origin != "" && s.vaultOrigin() == origin
	out["origin"], out["steward"] = origin, false
	out["people_folders"] = s.config.Database.PeopleFolders && s.store.Drive().Multi()
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) bindVaultWorkspace(w http.ResponseWriter, r *http.Request, user string) {
	var in struct {
		Workspace string `json:"workspace"`
	}
	if vault.Decode(r.Body, &in) != nil || !vault.ID(in.Workspace) || !vault.ID(r.PathValue("id")) {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	if err := s.store.Drive().BindVaultWorkspace(r.Context(), s.stagingRoot(), user, r.PathValue("id"), in.Workspace); err != nil {
		s.vaultError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) vaultWorkspaceMembers(w http.ResponseWriter, r *http.Request, user string) {
	workspace, members, gone, replayed, err := s.store.Drive().VaultWorkspaceMembers(r.Context(), user, r.PathValue("id"))
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"workspace": workspace, "members": members, "gone": gone, "replayed": replayed})
}

const witnessLimit = 1 << 20

var errWitnessRedirect = errors.New("witness redirected")

// witnessClient follows no redirect: the relay reaches only the configured witness.
var witnessClient = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return errWitnessRedirect },
}

// validLog admits a witness log ID: a lowercase hex SHA-256 (the vault's genesis link).
func validLog(log string) bool {
	if len(log) != 64 {
		return false
	}
	for _, c := range log {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// vaultForHeader names the vault whose log a witness request is about: the log's ID doesn't say.
const vaultForHeader = "KyDrive-Vault"

// vaultWitness relays a signed vault device's checkpoint read or advance to the witness, for the logs
// of a vault its user belongs to (drive.VaultWitnessLog): one witness serves every org. The client
// verifies the answer against the witness key, so the relay adds nothing to it.
func (s *Server) vaultWitness(w http.ResponseWriter, r *http.Request, user string) {
	log, id := r.PathValue("log"), r.Header.Get(vaultForHeader)
	switch {
	case !validLog(log):
		s.vaultError(w, vault.ErrInvalid)
		return
	case id == "": // a page from before this header
		s.writeError(w, http.StatusBadRequest, "KyDrive was updated. Reload the page to go on.")
		return
	}
	if err := s.store.Drive().VaultWitnessLog(r.Context(), user, id, log); err != nil {
		s.vaultError(w, err)
		return
	}
	s.relayWitness(w, r, s.config.Vault.WitnessURL)
}

// seenLogs is how many logs of an account's record vaultSeenWitness knows, as the page reads no more
// (seen.ts MAX_LOGS).
const seenLogs = 4096

// vaultSeenWitness relays the same way to the seen-heads witness, for the logs of the user's own
// record only: each is named by the org, the account, a key of it (the record begins anew with a new
// key, and the page still checks what came before) and an index.
func (s *Server) vaultSeenWitness(w http.ResponseWriter, r *http.Request, user string) {
	log := r.PathValue("log")
	if !validLog(log) {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	org, err := s.vaultOrg(r, user)
	var prints []string
	if err == nil {
		prints, err = s.store.Drive().VaultKeyPrints(r.Context(), user)
	}
	if err != nil {
		s.vaultError(w, err)
		return
	}
	for _, print := range prints {
		for i := int64(0); i < seenLogs; i++ {
			if vaultclient.SeenLog(org, user, print, i) == log {
				s.relayWitness(w, r, s.config.Vault.SeenWitnessURL)
				return
			}
		}
	}
	s.vaultError(w, vault.ErrMissing)
}

func (s *Server) relayWitness(w http.ResponseWriter, r *http.Request, base string) {
	log := r.PathValue("log")
	var body io.Reader
	if r.Method == http.MethodPost {
		data, err := io.ReadAll(io.LimitReader(r.Body, witnessLimit+1))
		if err != nil || len(data) > witnessLimit {
			s.writeError(w, http.StatusRequestEntityTooLarge, "Witness request too large")
			return
		}
		body = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(r.Context(), witnessClient.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, base+"/v1/logs/"+log, body)
	if err != nil {
		s.writeError(w, http.StatusBadGateway, "Witness unavailable")
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" && body != nil {
		req.Header.Set("Content-Type", ct)
	}
	resp, err := witnessClient.Do(req)
	if err != nil {
		s.writeError(w, http.StatusBadGateway, "Witness unavailable")
		return
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, witnessLimit+1))
	if err != nil || len(data) > witnessLimit || resp.StatusCode < 200 || resp.StatusCode > 599 {
		s.writeError(w, http.StatusBadGateway, "Witness unavailable")
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}
