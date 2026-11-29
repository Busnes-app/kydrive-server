package api

import (
	"errors"
	"log"
	"net/http"
	"strconv"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Resumable ciphertext versions (decision 11A) use the ordinary staging, chunk size and
// KYDRIVE_MAX_FILE_SIZE. Each request is a signed linked-device request; a session answers
// only the account and device that opened it.

func vaultDeviceOf(r *http.Request) string {
	device, _ := r.Context().Value(vaultDeviceContextKey{}).(string)
	return device
}

func (s *Server) startVaultUpload(w http.ResponseWriter, r *http.Request, user string) {
	var rev vault.Revision
	var cp vault.Checkpoint
	if decodeVaultHeader(r, vaultManifestHeader, &rev) != nil || decodeVaultHeader(r, vaultCheckpointHeader, &cp) != nil ||
		rev.Vault != r.PathValue("id") || rev.File != r.PathValue("file") {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	u, err := s.store.Drive().StartVaultUpload(r.Context(), user, vaultDeviceOf(r), rev, cp, s.config.Vault.Witness, s.now, s.config.Drive.MaxFileSize)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	status := http.StatusCreated
	if u.Committed {
		status = http.StatusOK
	}
	s.writeJSON(w, status, u)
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

// completeVaultUpload needs a fresh witness checkpoint for the signed head: freshness is
// checked when the version commits, not when the session opened.
func (s *Server) completeVaultUpload(w http.ResponseWriter, r *http.Request, user string) {
	var cp vault.Checkpoint
	if decodeVaultHeader(r, vaultCheckpointHeader, &cp) != nil {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	// Re-sealing can outlast KY_WRITE_TIMEOUT; the file size limit bounds the work.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	if err := s.store.Drive().CompleteVaultUpload(r.Context(), s.stagingRoot(), s.blobRoot(), user, vaultDeviceOf(r), r.PathValue("sid"), cp, s.config.Vault.Witness, s.now); err != nil {
		s.vaultError(w, err)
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

// deleteVaultFile applies a member-signed trash, restore or purge statement.
func (s *Server) deleteVaultFile(w http.ResponseWriter, r *http.Request, user string) {
	var in struct {
		Deletion   vault.Deletion   `json:"deletion"`
		Checkpoint vault.Checkpoint `json:"checkpoint"`
	}
	if vault.Decode(r.Body, &in) != nil || in.Deletion.Vault != r.PathValue("id") || in.Deletion.File != r.PathValue("file") {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	blobs, err := s.store.Drive().DeleteVaultFile(r.Context(), user, in.Deletion, in.Checkpoint, s.config.Vault.Witness, s.now)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	// Metadata committed first; the orphan sweep retries a failed removal.
	if err := drive.RemoveBlobs(objects.Scope(s.blobRoot(), in.Deletion.Org), blobs); err != nil {
		log.Printf("vault purge blob cleanup: %v", err)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) vaultDeletions(w http.ResponseWriter, r *http.Request, user string) {
	out, err := s.store.Drive().VaultDeletions(r.Context(), user, r.PathValue("id"))
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, out)
}
