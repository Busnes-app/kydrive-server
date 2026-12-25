package api

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

const (
	vaultManifestHeader   = "Kydrive-Vault-Revision"
	vaultCheckpointHeader = "Kydrive-Vault-Checkpoint"
	vaultHeaderLimit      = 16 << 10
)

func decodeVaultHeader(r *http.Request, name string, out any) error {
	values := r.Header.Values(name)
	if len(values) != 1 || len(values[0]) > vaultHeaderLimit {
		return vault.ErrInvalid
	}
	body, err := base64.RawURLEncoding.DecodeString(values[0])
	if err != nil {
		return vault.ErrInvalid
	}
	return vault.Decode(strings.NewReader(string(body)), out)
}

func (s *Server) writeVaultVersion(w http.ResponseWriter, r *http.Request, user string) {
	s.answerAfterBody(w)
	var rev vault.Revision
	var cp vault.Checkpoint
	number, err := strconv.ParseInt(r.PathValue("revision"), 10, 64)
	in, ierr := vaultIntentOf(r)
	if err != nil || ierr != nil || decodeVaultHeader(r, vaultManifestHeader, &rev) != nil ||
		decodeVaultHeader(r, vaultCheckpointHeader, &cp) != nil || rev.Vault != r.PathValue("id") ||
		rev.File != r.PathValue("file") || rev.Number != number || rev.Size != r.ContentLength ||
		rev.Digest != r.Header.Get("KyDrive-Content-SHA256") {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	err = s.store.Drive().WriteVaultVersion(r.Context(), s.blobRoot(), user, rev, in, cp, s.config.Vault.Witness, r.Body, s.now)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) readVaultVersion(w http.ResponseWriter, r *http.Request, user string) {
	id, file := r.PathValue("id"), r.PathValue("file")
	var number int64
	var err error
	if value := r.PathValue("revision"); value != "latest" {
		number, err = strconv.ParseInt(value, 10, 64)
		if number < 1 {
			err = vault.ErrInvalid
		}
	}
	if err != nil || !vault.ID(id) || !vault.ID(file) {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	src, manifest, err := s.store.Drive().ReadVaultVersion(r.Context(), s.blobRoot(), user, id, file, number)
	if errors.Is(err, fs.ErrNotExist) {
		// Waiting brings no lost content back, unlike storage that is away (web/src/vault/export.ts).
		log.Printf("vault version: content missing: %s", qmark.LogText(err))
		s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Vault unavailable", "code": "content_missing"})
		return
	}
	if err != nil {
		s.vaultError(w, err)
		return
	}
	defer src.Close()
	data, _ := json.Marshal(manifest)
	w.Header().Set(vaultManifestHeader, base64.RawURLEncoding.EncodeToString(data))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	http.ServeContent(s.steady(w), r, "", time.Time{}, src)
}

func (s *Server) bindVaultEditor(w http.ResponseWriter, r *http.Request, user string) {
	var in struct {
		Binding    vault.Binding    `json:"binding"`
		Checkpoint vault.Checkpoint `json:"checkpoint"`
	}
	if vault.Decode(r.Body, &in) != nil || in.Binding.Vault != r.PathValue("id") || in.Binding.File != r.PathValue("file") {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	if err := s.store.Drive().BindVaultEditor(r.Context(), user, in.Binding, in.Checkpoint, s.config.Vault.Witness, s.now); err != nil {
		s.vaultError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) readVaultEditor(w http.ResponseWriter, r *http.Request, user string) {
	binding, err := s.store.Drive().VaultEditorBinding(r.Context(), user, r.PathValue("id"), r.PathValue("file"))
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, binding)
}

func (s *Server) vaultSessionMAC(data []byte) []byte {
	mac := hmac.New(sha256.New, []byte(s.config.Security.SessionSecret))
	mac.Write([]byte("kydrive-vault-relay-session-v1\x00"))
	mac.Write(data)
	return mac.Sum(nil)
}

func (s *Server) vaultEditorSession(w http.ResponseWriter, r *http.Request, user string) {
	var in struct {
		Checkpoint vault.Checkpoint `json:"checkpoint"`
		Edit       bool             `json:"edit"`
	}
	id, file := r.PathValue("id"), r.PathValue("file")
	if !vault.ID(id) || !vault.ID(file) || vault.Decode(r.Body, &in) != nil {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	d := s.store.Drive()
	if err := d.CheckVaultAccess(r.Context(), user, id, in.Checkpoint, s.config.Vault.Witness, in.Edit, s.now); err != nil {
		s.vaultError(w, err)
		return
	}
	b, err := d.VaultEditorBinding(r.Context(), user, id, file)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	if b.Head != in.Checkpoint.Head {
		s.vaultError(w, vault.ErrConflict)
		return
	}
	device, _ := r.Context().Value(vaultDeviceContextKey{}).(string)
	expires := min(time.UnixMilli(in.Checkpoint.IssuedMS).Add(vault.MaxCheckpointAge).UnixMilli(), s.now().Add(time.Minute).UnixMilli())
	data, _ := json.Marshal(drive.VaultRelayGrant{
		Org: b.Org, Vault: id, File: file, User: user, Device: device, Binding: b.ID(), Expires: expires, Edit: in.Edit,
	})
	enc := base64.RawURLEncoding
	token := enc.EncodeToString(data) + "." + enc.EncodeToString(s.vaultSessionMAC(data))
	s.writeJSON(w, http.StatusOK, map[string]any{"token": token, "expires_ms": expires})
}

func (s *Server) vaultRelayGrant(r *http.Request) (drive.VaultRelayGrant, error) {
	bearer, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if len(r.Header.Values("Origin")) != 0 || len(bearer) > 2048 || !s.allowAttempt("vault-relay:"+s.limiterAddr(r), 6000, time.Minute) {
		return drive.VaultRelayGrant{}, vault.ErrDenied
	}
	payload, mac, _ := strings.Cut(bearer, ".")
	data, err := base64.RawURLEncoding.DecodeString(payload)
	got, macErr := base64.RawURLEncoding.DecodeString(mac)
	var session drive.VaultRelayGrant
	if err != nil || macErr != nil || !hmac.Equal(got, s.vaultSessionMAC(data)) ||
		vault.Decode(strings.NewReader(string(data)), &session) != nil || s.now().UnixMilli() >= session.Expires {
		return drive.VaultRelayGrant{}, vault.ErrDenied
	}
	return session, nil
}

func (s *Server) vaultRelayCheck(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Room string `json:"room"`
		Blob string `json:"blob"`
		Edit bool   `json:"edit"`
		// Bytes is the size of the frame the gateway forwards to the room on an edit. A caller
		// can only lower its own admission, never a charge.
		Bytes int64 `json:"bytes"`
	}
	session, err := s.vaultRelayGrant(r)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 256)
	if vault.Decode(r.Body, &in) != nil || ((in.Room == "") == (in.Blob == "")) ||
		(in.Room != "" && !vault.ValidRoom(in.Room)) ||
		(in.Blob != "" && !vault.ValidEditorBlob(in.Blob)) {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	if in.Edit && !session.Edit {
		s.vaultError(w, vault.ErrDenied)
		return
	}
	switch {
	case !in.Edit || in.Room == "":
		err = s.store.Drive().CheckVaultRelay(r.Context(), session.Org, session.Vault, session.File,
			session.User, session.Device, session.Binding, in.Room, in.Blob, in.Edit)
	case s.config.Vault.Gateway == nil:
		err = vault.ErrDenied
	default:
		// A room write adds CryptPad history: reserved here, with the same checks, and measured by the
		// gateway's signed reports.
		err = s.store.Drive().ReserveVaultHistory(r.Context(), session, in.Room, in.Bytes, s.now)
	}
	if err != nil {
		s.vaultError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// vaultGatewaySync takes the gateway's measured room history and the retired rooms it deleted
// on the relay, and answers with the retired rooms still to delete and the rooms whose
// reserved history still waits for a measurement. Only the gateway's key signs a sync:
// "kydrive-vault-gateway-v1\x00" and the body, begun (at) before measuring and within a minute.
func (s *Server) vaultGatewaySync(w http.ResponseWriter, r *http.Request) {
	var in struct {
		At      int64                    `json:"at"`
		History []drive.VaultRoomHistory `json:"history"`
		Removed []string                 `json:"removed"`
	}
	sig, err := base64.RawURLEncoding.DecodeString(r.Header.Get("KyDrive-Gateway-Signature"))
	if s.config.Vault.Gateway == nil || err != nil || len(r.Header.Values("Origin")) != 0 ||
		!s.allowAttempt("vault-gateway:"+s.limiterAddr(r), 600, time.Minute) {
		s.vaultError(w, vault.ErrDenied)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil || !ed25519.Verify(s.config.Vault.Gateway, append([]byte("kydrive-vault-gateway-v1\x00"), body...), sig) {
		s.vaultError(w, vault.ErrDenied)
		return
	}
	if vault.Decode(bytes.NewReader(body), &in) != nil || len(in.History) > 256 || len(in.Removed) > 100 ||
		in.At < s.now().Add(-time.Minute).UnixMilli() || in.At > s.now().Add(time.Minute).UnixMilli() {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	d := s.store.Drive()
	if err := d.RecordVaultHistory(r.Context(), in.At, in.History); err != nil {
		s.vaultError(w, err)
		return
	}
	if err := d.VaultRoomsRemoved(r.Context(), in.Removed); err != nil {
		s.vaultError(w, err)
		return
	}
	retire, err := d.RetiredVaultRooms(r.Context())
	if err != nil {
		s.vaultError(w, err)
		return
	}
	measure, err := d.UnmeasuredVaultRooms(r.Context())
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"retire": append([]string{}, retire...), "measure": append([]string{}, measure...)})
}

func (s *Server) vaultRelayCheckpoint(w http.ResponseWriter, r *http.Request) {
	grant, err := s.vaultRelayGrant(r)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	blobs := r.Header.Values("KyDrive-Checkpoint-Blob")
	if len(blobs) != 1 || !vault.ValidEditorBlob(blobs[0]) {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	blob := blobs[0]
	d := s.store.Drive()
	if r.Method == http.MethodPut {
		if r.Header.Get("Content-Type") != "application/octet-stream" || len(r.TransferEncoding) != 0 {
			s.vaultError(w, vault.ErrInvalid)
			return
		}
		// Bound the wire upload well inside the lifetime of its quota reservation.
		if err := http.NewResponseController(w).SetReadDeadline(time.Now().Add(15 * time.Second)); err != nil {
			s.vaultError(w, err)
			return
		}
		if err := d.WriteVaultCheckpoint(r.Context(), s.blobRoot(), grant, blob, r.ContentLength, r.Body, s.now); err != nil {
			s.vaultError(w, err)
			return
		}
		w.WriteHeader(http.StatusCreated)
		return
	}
	src, err := d.ReadVaultCheckpoint(r.Context(), s.blobRoot(), grant, blob, s.now)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	defer src.Close()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	http.ServeContent(s.steady(w), r, "", time.Time{}, src)
}
