package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

const uploadLimit int64 = 128 << 20

func (s *Server) driveRoutes() {
	if s.multi() {
		s.mux.HandleFunc("GET /api/export", s.requireAuthenticated(unhurried(s.driveExport)))
		s.mux.HandleFunc("GET /api/export/workspaces", s.requireAuthenticated(s.exportWorkspaces))
	}
	s.mux.HandleFunc("GET /api/drive/status", s.platformAdmin(s.driveStatus))
	if s.multi() {
		s.mux.HandleFunc("GET /api/drive/erasure-status", s.platformAdmin(s.driveErasureStatus))
	}
	s.mux.HandleFunc("GET /api/drive/workspaces/{id}/directory", s.requireAuthenticated(s.driveWorkspaceDirectory))
	s.mux.HandleFunc("GET /api/drive/workspaces/{id}/tokens", s.requireAuthenticated(s.driveListTokens))
	s.mux.HandleFunc("POST /api/drive/workspaces/{id}/tokens", s.requireAuthenticated(s.requireStepUp(s.driveCreateToken)))
	s.mux.HandleFunc("POST /api/drive/tokens/{id}/renew", s.requireAuthenticated(s.requireStepUp(s.driveRenewToken)))
	s.mux.HandleFunc("DELETE /api/drive/tokens/{id}", s.requireAuthenticated(s.driveRevokeToken))
	s.mux.HandleFunc("POST /api/drive/personal-workspace", s.requireAuthenticated(s.drivePersonalWorkspace))
	s.mux.HandleFunc("GET /api/drive/kypost", s.requireAuthenticated(s.handleKyPostSetting))
	s.mux.HandleFunc("PUT /api/drive/kypost", s.requireAuthenticated(s.handleKyPostSetting))
	s.mux.HandleFunc("POST /api/drive/workspaces/{id}/documents", s.plaintext(s.requireAuthenticated(s.driveNewDocument)))
	s.mux.HandleFunc("GET /api/drive/workspaces", readOnly(s.requireAuthenticated(s.driveWorkspaces)))
	s.mux.HandleFunc("POST /api/drive/workspaces", s.singleTenantAdmin(s.driveCreateWorkspace))
	s.mux.HandleFunc("GET /api/drive/directory", s.orgAdmin(s.driveDirectory))
	s.mux.HandleFunc("GET /api/drive/audit", s.orgAdmin(s.driveAudit))
	s.mux.HandleFunc("GET /api/drive/workspaces/{id}/grants", s.requireAuthenticated(s.driveGrants))
	s.mux.HandleFunc("PUT /api/drive/workspaces/{id}/grants/{group}", s.requireAuthenticated(s.driveGrant))
	s.mux.HandleFunc("PUT /api/drive/workspaces/{id}/quota", s.singleTenantAdmin(s.driveQuota))
	s.mux.HandleFunc("PUT /api/drive/workspaces/{id}/name", s.singleTenantAdmin(s.driveRenameWorkspace))
	s.mux.HandleFunc("DELETE /api/drive/workspaces/{id}", s.singleTenantAdmin(s.driveDeleteWorkspace))
	s.mux.HandleFunc("GET /api/drive/deleted-workspaces", s.orgAdmin(s.driveDeletedWorkspaces))
	s.mux.HandleFunc("POST /api/drive/workspaces/{id}/restore", s.orgAdmin(s.driveRestoreWorkspace))
	s.mux.HandleFunc("GET /api/drive/workspaces/{id}/folders", s.requireAuthenticated(s.driveFolders))
	s.mux.HandleFunc("POST /api/drive/workspaces/{id}/folders", s.plaintext(s.requireAuthenticated(s.driveAddFolder)))
	s.mux.HandleFunc("GET /api/drive/workspaces/{id}/files", s.requireAuthenticated(s.driveFiles))
	s.mux.HandleFunc("POST /api/drive/workspaces/{id}/uploads", s.plaintext(s.requireAuthenticated(s.driveUpload)))
	s.shareRoutes()
	s.changeRoutes()
	s.guestRoutes()
	s.deviceRoutes()
	s.vaultRoutes()
	s.mux.HandleFunc("POST /api/drive/workspaces/{id}/upload-sessions", s.plaintext(s.requireAuthenticated(s.driveStartUpload)))
	s.mux.HandleFunc("GET /api/drive/upload-sessions/{sid}", s.plaintext(s.requireAuthenticated(s.driveUploadStatus)))
	s.mux.HandleFunc("PUT /api/drive/upload-sessions/{sid}", s.plaintext(s.requireAuthenticated(s.driveAppendUpload)))
	// Completion ignores a dropped connection, so shutdown waits for it (WaitDetached) before closing the store.
	s.mux.HandleFunc("POST /api/drive/upload-sessions/{sid}/complete", s.plaintext(s.tracked(s.requireAuthenticated(s.driveCompleteUpload))))
	s.mux.HandleFunc("DELETE /api/drive/upload-sessions/{sid}", s.requireAuthenticated(s.driveCancelUpload))
	s.mux.HandleFunc("GET /api/drive/files/{id}", s.requireAuthenticated(s.driveFileInfo))
	s.mux.HandleFunc("GET /api/drive/files/{id}/download", s.plaintext(s.requireAuthenticated(s.driveDownload)))
	s.mux.HandleFunc("GET /api/drive/files/{id}/versions", s.requireAuthenticated(s.driveVersions))
	s.mux.HandleFunc("PUT /api/drive/files/{id}/trash", s.requireAuthenticated(s.driveTrash))
	s.mux.HandleFunc("POST /api/drive/files/{id}/restore", s.requireAuthenticated(s.driveRestore))
	s.mux.HandleFunc("PUT /api/drive/files/{id}/location", s.plaintext(s.requireAuthenticated(s.driveMoveFile)))
	s.mux.HandleFunc("POST /api/drive/files/{id}/copy", s.plaintext(s.requireAuthenticated(s.driveCopyFile)))
	s.mux.HandleFunc("DELETE /api/drive/files/{id}", s.requireAuthenticated(s.drivePurgeFile))
	s.mux.HandleFunc("DELETE /api/drive/files/{id}/versions/{revision}", s.requireAuthenticated(s.drivePurgeVersion))
	s.mux.HandleFunc("PUT /api/drive/folders/{id}/location", s.plaintext(s.requireAuthenticated(s.driveMoveFolder)))
	s.mux.HandleFunc("PUT /api/drive/folders/{id}/trash", s.requireAuthenticated(s.driveFolderTrash))
	s.mux.HandleFunc("DELETE /api/drive/folders/{id}", s.requireAuthenticated(s.drivePurgeFolder))
	s.mux.HandleFunc("PUT /api/drive/workspaces/{id}/retention", s.singleTenantAdmin(s.driveRetention))
	s.mux.HandleFunc("GET /api/drive/trash-retention", s.platformAdmin(s.driveTrashRetention))
	s.mux.HandleFunc("PUT /api/drive/trash-retention", s.platformAdmin(s.driveTrashRetention))
	s.mux.HandleFunc("GET /livez", s.handleLivez)
	s.mux.HandleFunc("GET /readyz", s.handleReadyz)
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.store.Ping(r.Context()); err != nil {
			s.writeError(w, 503, "Database unavailable")
			return
		}
		clientIP, trusted, scheme := auth.RequestNetwork(r, s.config.Security.TrustedProxies)
		s.writeJSON(w, 200, map[string]any{"service": "kydrive", "status": "ok", "clientIp": clientIP, "proxyHeadersTrusted": trusted, "scheme": scheme})
	})
}

type driveUserKey struct{}

func (s *Server) driveUser(r *http.Request) *store.User {
	return r.Context().Value(driveUserKey{}).(*store.User)
}
func (s *Server) driveError(w http.ResponseWriter, err error) {
	if errors.Is(err, drive.ErrHeld) || errors.Is(err, drive.ErrOrgNotActive) {
		s.writeUnavailable(w, err) // the cell's state or the org's, never an answer about the caller
		return
	}
	status := 500
	message := "Drive operation failed"
	switch {
	case errors.Is(err, drive.ErrProgramNotSupported): // approving or redeeming a link
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "This app can't be linked with this service. Open your files in the browser", "code": programNotSupported})
		return
	case errors.Is(err, drive.ErrDenied):
		status = 403
		message = "Document access denied"
	case errors.Is(err, drive.ErrNotFound):
		status = 404
		message = "Not found"
	case errors.Is(err, drive.ErrPassword):
		status = 401
		message = "Password required"
	case errors.Is(err, drive.ErrGone):
		status = 410
		message = "Change cursor expired; take a new snapshot"
	case errors.Is(err, drive.ErrInvalid):
		status = 400
		message = "Invalid drive input"
	case errors.Is(err, drive.ErrEncrypted):
		s.writeJSON(w, http.StatusConflict, map[string]string{"error": "This workspace is end-to-end encrypted", "code": "workspace_encrypted"})
		return
	case errors.Is(err, drive.ErrWriteTooLate):
		status, message = 408, "The upload took too long; send it again"
	case errors.Is(err, drive.ErrConflict):
		status = 409
		message = err.Error()
	case errors.Is(err, drive.ErrQuota), errors.Is(err, errChunkLimit), errors.As(err, new(*http.MaxBytesError)):
		status = 413
		message = "Upload or workspace quota exceeded"
		if s.multi() {
			s.writeJSON(w, status, map[string]string{"error": message, "reason": uploadRefusalReason(err)})
			return
		}
	case errors.Is(err, drive.ErrBusy):
		status, message = 503, completionsBusy(w)
	case errors.Is(err, drive.ErrPoolRefreshing):
		status, message = 503, storageGrantPending(w, err)
	case errors.Is(err, drive.ErrUnclear):
		status, message = 503, "The server can't tell yet whether this was saved. Check before you try again"
	case qmark.Interrupted(err) != "", qmark.TimedOut(err), qmark.ClosedIdle(err): // nothing of this step was kept
		s.writeUnavailable(w, err)
		return
	}
	s.writeError(w, status, message)
}

func uploadRefusalReason(err error) string {
	switch {
	case errors.Is(err, drive.ErrGrantMissing):
		return "storage_grant_missing"
	case errors.Is(err, drive.ErrGrantExpired):
		return "storage_grant_expired"
	case errors.Is(err, drive.ErrGrantExhausted):
		return "storage_grant_exhausted"
	case errors.Is(err, drive.ErrUploadSessions):
		return "upload_session_limit"
	case errors.Is(err, errChunkLimit):
		return "chunk_size_limit"
	case errors.Is(err, drive.ErrTooLarge):
		return "file_size_limit"
	case errors.As(err, new(*http.MaxBytesError)):
		return "request_body_limit"
	default:
		return "workspace_quota"
	}
}

// completionsBusy asks the client to retry a completion that waited for a slot in vain; its
// session and queue place are kept.
func completionsBusy(w http.ResponseWriter) string {
	w.Header().Set("Retry-After", "5")
	return "Server busy completing uploads; retry"
}

// completionErr maps a completion deadline expiry to drive.ErrBusy only when no recognized
// domain refusal is present, so joined cleanup deadlines never hide a real refusal behind 503.
func completionErr(err error) error {
	if err == nil || errors.Is(err, drive.ErrUnclear) || drive.HasDomainRefusal(err) || errors.Is(err, errChunkLimit) || errors.As(err, new(*http.MaxBytesError)) {
		return err
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return drive.ErrBusy
	}
	return err
}

func decodeDrive(r *http.Request, out any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return drive.ErrInvalid
	}
	return nil
}
func (s *Server) drivePersonalWorkspace(w http.ResponseWriter, r *http.Request) {
	id, err := s.store.Drive().EnsurePersonalWorkspace(r.Context(), s.driveUser(r).ID)
	if err != nil {
		s.driveError(w, err)
		return
	}
	out := map[string]string{"id": id}
	if out["vault"], err = s.store.Drive().WorkspaceVault(r.Context(), id); err != nil {
		s.driveError(w, err)
		return
	}
	if out["vault"] == "" {
		delete(out, "vault")
	}
	s.writeJSON(w, 200, out)
}
func (s *Server) driveWorkspaces(w http.ResponseWriter, r *http.Request) {
	u := s.driveUser(r)
	out, err := s.store.Drive().Workspaces(r.Context(), u.ID, r.URL.Query().Get("admin") == "true")
	if err != nil {
		s.driveError(w, err)
		return
	}
	if s.multi() {
		// The only shared workspaces of a hosted drive are group folders. Nobody can be their
		// manager, so nobody could make them encrypted and they would never open (docs/SUITE.md).
		out = slices.DeleteFunc(out, func(w drive.Workspace) bool { return w.Kind == "shared" })
	}
	s.writeJSON(w, 200, out)
}
func (s *Server) driveCreateWorkspace(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name  string `json:"name"`
		Quota int64  `json:"quota"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	out, err := s.store.Drive().CreateWorkspace(r.Context(), s.driveUser(r).ID, in.Name, in.Quota)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 201, out)
}
func (s *Server) driveDirectory(w http.ResponseWriter, r *http.Request) {
	// Every group, page by page: a picker missing some cannot grant to them.
	groups := []*store.Group{}
	for {
		page, total, err := s.store.Groups().ListGroups(r.Context(), len(groups), 200)
		if err != nil {
			s.driveError(w, err)
			return
		}
		groups = append(groups, page...)
		if len(page) == 0 || len(groups) >= total {
			break
		}
	}
	if d := s.store.Drive(); d != nil && d.Multi() {
		in, err := d.OrgGroups(r.Context()) // the org orgAdmin bound
		if err != nil {
			s.driveError(w, err)
			return
		}
		groups = slices.DeleteFunc(groups, func(g *store.Group) bool { return !in[g.ID] })
	}
	s.writeJSON(w, 200, map[string]any{"groups": groups, "identity_url": identityURL(), "authority": "KyIdentity"})
}
func (s *Server) driveAudit(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.Drive().Events(r.Context(), s.driveUser(r).ID)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, out)
}
func (s *Server) driveGrants(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.Drive().Grants(r.Context(), s.driveUser(r).ID, r.PathValue("id"))
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, out)
}
func (s *Server) driveGrant(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Role string `json:"role"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	// The workspace's managers need no confirmation, an administrator who isn't one does. Only the
	// store can tell which right it is.
	ctx := r.Context()
	if s.takeStepUp(r, "") {
		ctx = drive.WithConfirmation(ctx)
	}
	err := s.store.Drive().Grant(ctx, s.driveUser(r).ID, r.PathValue("id"), r.PathValue("group"), in.Role)
	if errors.Is(err, drive.ErrUnconfirmed) {
		s.askStepUp(w, r, "")
		return
	}
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]bool{"applied": true})
}
func (s *Server) driveQuota(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Quota int64 `json:"quota"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	if err := s.store.Drive().Quota(r.Context(), s.driveUser(r).ID, r.PathValue("id"), in.Quota); err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]bool{"applied": true})
}
func (s *Server) driveRenameWorkspace(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	if err := s.store.Drive().RenameWorkspace(r.Context(), s.driveUser(r).ID, r.PathValue("id"), in.Name); err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]bool{"applied": true})
}

// driveDeleteWorkspace takes an optional {confirm}: a workspace holding items is deleted
// (recoverably) only when it equals the workspace's name.
func (s *Server) driveDeleteWorkspace(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Confirm string `json:"confirm"`
	}
	if r.ContentLength != 0 && decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	recoverable, err := s.store.Drive().DeleteWorkspace(r.Context(), s.driveUser(r).ID, r.PathValue("id"), in.Confirm)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]bool{"deleted": true, "recoverable": recoverable})
}
func (s *Server) driveDeletedWorkspaces(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.Drive().DeletedWorkspaces(r.Context(), s.driveUser(r).ID)
	if err != nil {
		s.driveError(w, err)
		return
	}
	days, err := s.trashDays(r.Context())
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]any{"purge_days": days, "workspaces": out})
}
func (s *Server) driveRestoreWorkspace(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Drive().RestoreWorkspace(r.Context(), s.driveUser(r).ID, r.PathValue("id")); err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]bool{"restored": true})
}
func (s *Server) driveFolders(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.Drive().Folders(r.Context(), s.driveUser(r).ID, r.PathValue("id"), r.URL.Query().Get("trash") == "true")
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, out)
}
func (s *Server) driveAddFolder(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Parent string `json:"parent"`
		Name   string `json:"name"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	out, err := s.store.Drive().AddFolder(r.Context(), s.driveUser(r).ID, r.PathValue("id"), in.Parent, in.Name)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 201, out)
}
func (s *Server) driveFiles(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.Drive().Files(r.Context(), s.driveUser(r).ID, r.PathValue("id"), r.URL.Query().Get("trash") == "true")
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, out)
}

// blobRoot is the store of file contents. Every other store is named the same way, so the
// hosted backend is chosen here.
func (s *Server) blobRoot() objects.Store {
	if s.bucket != nil {
		return s.hostedStore("blobs")
	}
	return objects.Dir(filepath.Join(s.config.Database.DataDir, "blobs"))
}

// viewRoot is where KyPost viewing copies were kept before their removal (D10); the
// retention pass empties it.
func (s *Server) viewRoot() objects.Store {
	if s.bucket != nil {
		return s.hostedStore("view")
	}
	return objects.Dir(filepath.Join(s.config.Database.DataDir, "view"))
}

func (s *Server) driveUpload(w http.ResponseWriter, r *http.Request) {
	s.answerAfterBody(w)
	started := time.Now()
	var preflight, blob, publish, cleanup time.Duration
	stage := "preflight"
	if s.bucket != nil {
		defer func() {
			if elapsed := time.Since(started); elapsed >= time.Second {
				log.Printf("drive upload: stage=%s total=%s preflight=%s blob=%s publish=%s cleanup=%s", stage, elapsed, preflight, blob, publish, cleanup)
			}
		}()
	}
	user := s.driveUser(r).ID
	f := drive.File{Workspace: r.PathValue("id"), Parent: r.URL.Query().Get("parent"), Name: r.URL.Query().Get("name"), ID: r.URL.Query().Get("file")}
	expected, err := strconv.ParseInt(r.URL.Query().Get("revision"), 10, 64)
	if err != nil || expected < 0 || !drive.ValidName(f.Name) {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	// Refuse a bad mtime before writing the blob; Publish checks again.
	mtime, err := drive.Mtime(r.URL.Query().Get("mtime"))
	if err != nil {
		s.driveError(w, err)
		return
	}
	// Check before writing the blob; Publish checks again. A new version is checked on its file.
	if f.ID == "" {
		err = s.store.Drive().AuthorizeItem(r.Context(), user, f.Workspace, f.Parent, "", 2)
		if err == nil {
			var id string
			if id, err = s.store.Drive().WorkspaceVault(r.Context(), f.Workspace); id != "" {
				err = drive.ErrEncrypted
			}
		}
	}
	if err != nil {
		s.driveError(w, err)
		return
	}
	requestedWorkspace := f.Workspace
	if f.ID != "" {
		f, err = s.store.Drive().File(r.Context(), user, f.ID, 2)
		if err != nil {
			s.driveError(w, err)
			return
		}
	}
	if f.Workspace != requestedWorkspace {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	preflight = time.Since(started)
	stage = "blob"
	v, st, err := s.writeBlob(r.Context(), f.Workspace, r.Body, uploadLimit)
	blob = time.Since(started) - preflight
	if err != nil {
		s.driveError(w, err)
		return
	}
	stage = "publish"
	v.Mtime = mtime
	var out drive.File
	err = drive.RetryPool(r.Context(), func() error {
		var perr error
		out, perr = s.store.Drive().Publish(r.Context(), user, f, v, expected)
		return perr
	})
	publish = time.Since(started) - preflight - blob
	if err != nil {
		drive.DiscardUnsaved(r.Context(), st, v.Blob, err)
		cleanup = time.Since(started) - preflight - blob - publish
		s.driveError(w, err)
		return
	}
	stage = "published"
	s.writeJSON(w, 201, out)
}

// openBlob opens f's current bytes.
func (s *Server) openBlob(ctx context.Context, f drive.File) (io.ReadSeekCloser, error) {
	k, err := s.store.Drive().KeysFor(ctx, f.Workspace)
	if err != nil {
		return nil, err
	}
	return drive.OpenBlob(s.blobRoot(), f.Blob, k, f.Sealed, f.Size)
}

// writeBlob returns the exact store used for the write, for cleanup if metadata rejects it.
func (s *Server) writeBlob(ctx context.Context, workspace string, r io.Reader, limit int64) (drive.Version, objects.Store, error) {
	k, err := s.store.Drive().KeysFor(ctx, workspace)
	if err != nil {
		return drive.Version{}, nil, err
	}
	return s.writeBlobWithKeys(ctx, k, r, limit)
}

func (s *Server) writeBlobWithKeys(ctx context.Context, k drive.Keys, r io.Reader, limit int64) (drive.Version, objects.Store, error) {
	if s.bucket == nil {
		st := s.blobRoot()
		v, err := drive.WriteBlobContext(ctx, st, k, r, limit)
		return v, st, err
	}
	st, err := s.orgStore(ctx, k.OrgID(), "blobs")
	if err != nil {
		return drive.Version{}, nil, err
	}
	v, err := drive.WriteBlobContext(ctx, st, k, r, limit)
	return v, st, err
}

// openFile opens f's current bytes, answering the request itself when it cannot.
func (s *Server) openFile(ctx context.Context, w http.ResponseWriter, f drive.File) (io.ReadSeekCloser, bool) {
	file, err := s.openBlob(ctx, f)
	if err != nil {
		log.Printf("serve blob %s: %s", f.Blob, qmark.LogText(err))
		s.writeError(w, 503, "Document bytes unavailable")
		return nil, false
	}
	return file, true
}

func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, f drive.File) {
	file, ok := s.openFile(r.Context(), w, f)
	if !ok {
		return
	}
	defer file.Close()
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": f.Name}))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("ETag", `"`+f.Digest+`"`)
	http.ServeContent(s.steady(w), r, f.Name, time.Time{}, file)
}

// steadyWriter moves the write deadline on before every write, so a download that keeps
// moving is never cut off at KY_WRITE_TIMEOUT, while a client that stops reading still times out.
type steadyWriter struct {
	http.ResponseWriter
	rc      *http.ResponseController
	timeout time.Duration
}

func (s *Server) steady(w http.ResponseWriter) steadyWriter {
	return steadyWriter{w, http.NewResponseController(w), s.config.Server.WriteTimeout}
}

func (w steadyWriter) Write(b []byte) (int, error) {
	if w.timeout > 0 {
		_ = w.rc.SetWriteDeadline(time.Now().Add(w.timeout))
	}
	return w.ResponseWriter.Write(b)
}

func (w steadyWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// answerAfterBody lets an upload whose body may stream for up to KY_READ_TIMEOUT still send
// its reply: net/http fixes the write deadline at headers + KY_WRITE_TIMEOUT, which the body
// alone can use up, and the file would be published with its 201 lost.
func (s *Server) answerAfterBody(w http.ResponseWriter) {
	deadline := time.Time{} // an unbounded read gets an unbounded reply
	if t := s.config.Server.ReadTimeout; t > 0 {
		deadline = time.Now().Add(t + s.config.Server.WriteTimeout)
	}
	_ = http.NewResponseController(w).SetWriteDeadline(deadline)
}

// lostFile is a File error that means the caller may not have the file: denied and missing
// answer alike (403), so neither reveals the other. Anything else is the store failing, and a
// linked computer drops its copy on a 403 or 404, so it must never read as either.
func lostFile(err error) bool {
	return errors.Is(err, drive.ErrDenied) || errors.Is(err, drive.ErrNotFound)
}

func (s *Server) driveFileInfo(w http.ResponseWriter, r *http.Request) {
	user := s.driveUser(r).ID
	f, err := s.store.Drive().File(r.Context(), user, r.PathValue("id"), 1)
	if lostFile(err) || err == nil && f.Trashed {
		s.driveError(w, drive.ErrDenied)
		return
	}
	if err != nil {
		s.driveError(w, err) // a store error is 500, never lost access
		return
	}
	canEdit := s.store.Drive().AuthorizeItem(r.Context(), user, f.Workspace, f.Parent, f.ID, 2) == nil
	s.writeJSON(w, 200, map[string]any{
		"id":        f.ID,
		"workspace": f.Workspace,
		"parent":    f.Parent,
		"name":      f.Name,
		"size":      f.Size,
		"revision":  f.Revision,
		"digest":    f.Digest,
		"modified":  f.Modified,
		"mtime":     f.Mtime,
		"editable":  canEdit,
	})
}
func (s *Server) driveDownload(w http.ResponseWriter, r *http.Request) {
	f, err := s.store.Drive().File(r.Context(), s.driveUser(r).ID, r.PathValue("id"), 1)
	if lostFile(err) || err == nil && f.Trashed {
		s.driveError(w, drive.ErrDenied)
		return
	}
	if err != nil {
		s.driveError(w, err) // a store error is 500, never lost access
		return
	}
	s.serveFile(w, r, f)
}
func (s *Server) driveVersions(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.Drive().Versions(r.Context(), s.driveUser(r).ID, r.PathValue("id"))
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, out)
}
func (s *Server) driveTrash(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Revision int64 `json:"revision"`
		Trashed  bool  `json:"trashed"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	err := s.store.Drive().SetTrash(r.Context(), s.driveUser(r).ID, r.PathValue("id"), in.Revision, in.Trashed)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]bool{"applied": true})
}
func (s *Server) driveRestore(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Revision int64 `json:"revision"`
		Expected int64 `json:"expected"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	var out drive.File
	err := drive.RetryPool(r.Context(), func() error {
		var rerr error
		out, rerr = s.store.Drive().RestoreVersion(r.Context(), s.driveUser(r).ID, r.PathValue("id"), in.Revision, in.Expected)
		return rerr
	})
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 201, out)
}

func (s *Server) driveListTokens(w http.ResponseWriter, r *http.Request) {
	tokens, err := s.store.Drive().ServiceTokens(r.Context(), s.driveUser(r).ID, r.PathValue("id"))
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, tokens)
}

func (s *Server) driveCreateToken(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
		Role string `json:"role"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	token := crypto.RandomHex(32)
	id, err := s.store.Drive().CreateServiceToken(r.Context(), s.driveUser(r).ID, r.PathValue("id"), in.Name, in.Role, token)
	if err != nil {
		s.driveError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, 201, map[string]any{"id": id, "token": token, "expires": drive.ServiceTokenExpiry(r.Context(), s.now())})
}

func (s *Server) driveRenewToken(w http.ResponseWriter, r *http.Request) {
	token := crypto.RandomHex(32)
	info, err := s.store.Drive().RenewServiceToken(r.Context(), s.driveUser(r).ID, r.PathValue("id"), token)
	if err != nil {
		s.driveError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, 201, map[string]any{
		"id":      info.ID,
		"token":   token,
		"name":    info.Name,
		"role":    info.Role,
		"expires": info.Expires,
	})
}

func (s *Server) driveRevokeToken(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Drive().RevokeServiceToken(r.Context(), s.driveUser(r).ID, r.PathValue("id")); err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]bool{"revoked": true})
}

func identityURL() string {
	if value := os.Getenv("KYDRIVE_IDENTITY_URL"); strings.HasPrefix(value, "https://") {
		return value
	}
	return ""
}

func (s *Server) driveWorkspaceDirectory(w http.ResponseWriter, r *http.Request) {
	if err := s.store.Drive().AuthorizeSharedManager(r.Context(), s.driveUser(r).ID, r.PathValue("id")); err != nil {
		s.driveError(w, err)
		return
	}
	s.driveDirectory(w, r)
}
func (s *Server) driveStatus(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, 200, map[string]any{"scim_enabled": s.config.SCIM.Enabled, "identity_authority": "KyIdentity", "bulk_repository_configured": os.Getenv("KYDRIVE_BULK_BACKUP_REPOSITORY") != ""})
}

// driveErasureStatus reports one org purge (?org=) or member erasure (?subject=, the
// KyIdentity subject) to platform staff. storage_erasure_due_at is a conditional lifecycle
// estimate of when the hidden objects leave storage, never a deletion receipt or a latest
// deletion time: it holds only if the bucket's noncurrent-version rule is in force and the
// provider did not commit a write after KyDrive gave up on it. storage_erasure_due_basis says
// so in every reply that carries a date, and a date can be withdrawn (drive.ReconcileWrites). While a
// restore holds the clean-up of files, the reply says which one and what ends that.
func (s *Server) driveErasureStatus(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	org, subject := q.Get("org"), q.Get("subject")
	var st drive.ErasureStatus
	var err error
	switch {
	case org != "" && subject == "":
		st, err = s.store.Drive().OrgPurgeStatus(r.Context(), org)
	case subject != "" && org == "":
		st, err = s.store.Drive().MemberErasureStatus(r.Context(), subject)
	default:
		s.writeError(w, http.StatusBadRequest, "Name one org or one subject")
		return
	}
	if errors.Is(err, drive.ErrNotFound) {
		s.writeError(w, http.StatusNotFound, "No such purge or erasure")
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Internal server error")
		return
	}
	out := map[string]any{"done": st.Done}
	if st.StorageDue != nil {
		out["storage_erasure_due_at"] = st.StorageDue.Format(time.RFC3339)
		out["storage_erasure_due_basis"] = "conditional_lifecycle_estimate"
	} else if st.Held != "" {
		out["storage_erasure_waits_for"] = "release-file-clean-up"
		out["held_since_restore"] = st.Held
	}
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) driveMoveFile(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Revision  int64  `json:"revision"`
		Workspace string `json:"workspace"`
		Parent    string `json:"parent"`
		Name      string `json:"name"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	out, err := s.store.Drive().MoveFile(r.Context(), s.driveUser(r).ID, r.PathValue("id"), in.Revision, drive.Location{Workspace: in.Workspace, Parent: in.Parent, Name: in.Name})
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, out)
}
func (s *Server) driveCopyFile(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Workspace string `json:"workspace"`
		Parent    string `json:"parent"`
		Name      string `json:"name"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	var out drive.File
	err := drive.RetryPool(r.Context(), func() error {
		var cerr error
		out, cerr = s.store.Drive().CopyFile(r.Context(), s.driveUser(r).ID, r.PathValue("id"), drive.Location{Workspace: in.Workspace, Parent: in.Parent, Name: in.Name})
		return cerr
	})
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 201, out)
}
func (s *Server) driveMoveFolder(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Parent string `json:"parent"`
		Name   string `json:"name"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	out, err := s.store.Drive().MoveFolder(r.Context(), s.driveUser(r).ID, r.PathValue("id"), in.Parent, in.Name)
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, out)
}
func (s *Server) driveFolderTrash(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Trashed bool   `json:"trashed"`
		Head    *int64 `json:"head"` // optional: 409 when the folder's subtree changed after this change-feed position
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	user, id := s.driveUser(r).ID, r.PathValue("id")
	var err error
	if in.Head != nil {
		err = s.store.Drive().SetFolderTrashSince(r.Context(), user, id, in.Trashed, *in.Head)
	} else {
		err = s.store.Drive().SetFolderTrash(r.Context(), user, id, in.Trashed)
	}
	if err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]bool{"applied": true})
}
func (s *Server) drivePurgeFile(w http.ResponseWriter, r *http.Request) {
	blobs, err := s.store.Drive().PurgeFile(r.Context(), s.driveUser(r).ID, r.PathValue("id"))
	s.purged(w, r, blobs, err)
}
func (s *Server) drivePurgeFolder(w http.ResponseWriter, r *http.Request) {
	blobs, err := s.store.Drive().PurgeFolder(r.Context(), s.driveUser(r).ID, r.PathValue("id"))
	s.purged(w, r, blobs, err)
}
func (s *Server) drivePurgeVersion(w http.ResponseWriter, r *http.Request) {
	revision, err := strconv.ParseInt(r.PathValue("revision"), 10, 64)
	if err != nil || revision < 1 {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	blobs, err := s.store.Drive().PurgeVersion(r.Context(), s.driveUser(r).ID, r.PathValue("id"), revision)
	s.purged(w, r, blobs, err)
}

// purged removes blobs only after their metadata is gone; a failed removal costs disk space,
// never a version without bytes.
func (s *Server) purged(w http.ResponseWriter, r *http.Request, blobs []string, err error) {
	if err != nil {
		s.driveError(w, err)
		return
	}
	// The purger's org holds the blobs (F12); an unreadable org leaves them to the orphan sweep.
	org, err := s.store.Drive().UserOrg(r.Context(), s.driveUser(r).ID)
	if err == nil {
		err = drive.RemoveBlobs(objects.Scope(s.blobRoot(), org), blobs)
	}
	if err != nil {
		log.Printf("purged blob cleanup: %s", qmark.LogText(err))
	}
	s.writeJSON(w, 200, map[string]bool{"purged": true})
}
func (s *Server) driveRetention(w http.ResponseWriter, r *http.Request) {
	var in struct {
		TrashDays    int `json:"trash_days"`
		KeepVersions int `json:"keep_versions"`
	}
	if decodeDrive(r, &in) != nil {
		s.driveError(w, drive.ErrInvalid)
		return
	}
	if err := s.store.Drive().SetRetention(r.Context(), s.driveUser(r).ID, r.PathValue("id"), in.TrashDays, in.KeepVersions); err != nil {
		s.driveError(w, err)
		return
	}
	s.writeJSON(w, 200, map[string]bool{"applied": true})
}
