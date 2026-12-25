package api

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Resumable ciphertext versions (decision 11A) use the ordinary staging, chunk size and
// KYDRIVE_MAX_FILE_SIZE. Each request is a signed linked-device request; a session answers
// only the account and device that opened it. Opening one names the version by number, size and
// digest; its signed manifest comes with the completion.

func vaultDeviceOf(r *http.Request) string {
	device, _ := r.Context().Value(vaultDeviceContextKey{}).(string)
	return device
}

func (s *Server) startVaultUpload(w http.ResponseWriter, r *http.Request, user string) {
	var in struct {
		Number int64  `json:"number"`
		Size   int64  `json:"size"`
		Digest string `json:"digest"`
	}
	if vault.Decode(r.Body, &in) != nil {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	draft := vault.Revision{Document: vault.Document{Vault: r.PathValue("id"), File: r.PathValue("file")}, Number: in.Number, Size: in.Size, Digest: in.Digest}
	var u drive.VaultUpload
	err := drive.RetryPool(r.Context(), func() (err error) { // a new org's first report may still be on its way
		u, err = s.store.Drive().StartVaultUpload(r.Context(), user, vaultDeviceOf(r), draft, s.config.Drive.MaxFileSize)
		return err
	})
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusCreated, u)
}

func (s *Server) vaultUploadStatus(w http.ResponseWriter, r *http.Request, user string) {
	u, err := s.store.Drive().VaultUploadStatus(r.Context(), user, vaultDeviceOf(r), r.PathValue("sid"))
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, u)
}

// appendVaultUpload takes one chunk as "Content-Range: bytes start-end/total". A conflict
// reports the offset to resume from in Upload-Offset.
func (s *Server) appendVaultUpload(w http.ResponseWriter, r *http.Request, user string) {
	d, device, id := s.store.Drive(), vaultDeviceOf(r), r.PathValue("sid")
	start, end, total, ok := contentRange(r.Header.Get("Content-Range"))
	if !ok || end-start+1 > chunkLimit {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	u, err := d.VaultUploadStatus(r.Context(), user, device, id)
	if err == nil && total != u.Size {
		err = vault.ErrInvalid
	}
	if err == nil {
		u, err = d.AppendVaultUpload(r.Context(), s.stagingRoot(), user, device, id, start, end-start+1, r.Body)
	}
	if errors.Is(err, vault.ErrConflict) || errors.Is(err, drive.ErrConflict) {
		if u, serr := d.VaultUploadStatus(r.Context(), user, device, id); serr == nil {
			w.Header().Set("Upload-Offset", strconv.FormatInt(u.Received, 10))
		}
	}
	if err != nil {
		s.vaultError(w, err)
		return
	}
	w.Header().Set("Upload-Offset", strconv.FormatInt(u.Received, 10))
	w.WriteHeader(http.StatusNoContent)
}

// completeVaultUpload needs the version signed for the feed's current head and a fresh witness
// checkpoint for the members' head it names: both are checked when the version commits.
func (s *Server) completeVaultUpload(w http.ResponseWriter, r *http.Request, user string) {
	var rev vault.Revision
	var cp vault.Checkpoint
	in, err := vaultIntentOf(r)
	if err != nil || decodeVaultHeader(r, vaultManifestHeader, &rev) != nil || decodeVaultHeader(r, vaultCheckpointHeader, &cp) != nil {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	// Re-sealing can outlast KY_WRITE_TIMEOUT; the completion budget bounds the work.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	if err := s.store.Drive().CompleteVaultUpload(r.Context(), s.stagingRoot(), s.blobRoot(), user, vaultDeviceOf(r), r.PathValue("sid"), rev, in, cp, s.config.Vault.Witness, s.now); err != nil {
		s.vaultError(w, completionErr(err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) cancelVaultUpload(w http.ResponseWriter, r *http.Request, user string) {
	if err := s.store.Drive().CancelVaultUpload(r.Context(), s.stagingRoot(), user, vaultDeviceOf(r), r.PathValue("sid")); err != nil {
		s.vaultError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// deleteVaultFile applies a member-signed trash, restore or purge tree statement.
func (s *Server) deleteVaultFile(w http.ResponseWriter, r *http.Request, user string) {
	var in struct {
		Deletion   vault.Deletion   `json:"deletion"`
		Checkpoint vault.Checkpoint `json:"checkpoint"`
	}
	if vault.Decode(r.Body, &in) != nil || in.Deletion.Action == vault.Create || in.Deletion.Action == vault.Move {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	s.applyVaultOp(w, r, user, r.PathValue("file"), in.Deletion, in.Checkpoint)
}

func (s *Server) vaultPurged(w http.ResponseWriter, r *http.Request, user string) {
	items, more, err := s.store.Drive().VaultPurged(r.Context(), user, r.PathValue("id"), r.URL.Query().Get("after"))
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"items": items, "more": more})
}

func (s *Server) vaultDeletions(w http.ResponseWriter, r *http.Request, user string) {
	out, err := s.store.Drive().VaultDeletions(r.Context(), user, r.PathValue("id"))
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}
