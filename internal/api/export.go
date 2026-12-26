package api

import (
	"archive/zip"
	"encoding/json"
	"io"
	"log"
	"net/http"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
)

// maxExport bounds a personal export's file bytes (413 above it).
const maxExport = 10 << 30

// driveExport exports only the signed-in member's personal workspace. This is deliberately
// separate from ordinary Drive routes, whose org-active checks stay closed during deletion.
func (s *Server) driveExport(w http.ResponseWriter, r *http.Request) {
	out, err := s.store.Drive().PersonalExport(r.Context(), s.driveUser(r).ID, s.maxExport)
	if err != nil {
		s.driveError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="My-files.zip"`)
	z := zip.NewWriter(s.steady(w))
	manifest, err := z.Create("manifest.json")
	if err == nil {
		err = json.NewEncoder(manifest).Encode(out)
	}
	for _, e := range out.Entries {
		if err != nil {
			break
		}
		// Long exports stop on expiry, logout, erasure or an org lifecycle change too.
		if _, _, err = s.sessions.AuthenticateRequest(r); err == nil {
			err = s.zipEntry(z, e)
		}
	}
	if err != nil {
		log.Printf("personal export interrupted: %s", qmark.LogText(err))
		panic(http.ErrAbortHandler) // Never return a short but valid archive.
	}
	if err = z.Close(); err != nil {
		panic(http.ErrAbortHandler)
	}
}

// exportWorkspaces lists an export-only session's workspaces as GET /api/drive/workspaces does for
// an ordinary one, for the page that downloads the encrypted ones. The folders that people share with
// the person follow, each with its vault's ID as its own and without a name: the page reads that.
func (s *Server) exportWorkspaces(w http.ResponseWriter, r *http.Request) {
	sess, _ := r.Context().Value(sessionKey{}).(*store.Session)
	if sess == nil || !sess.ExportOnly {
		s.driveError(w, drive.ErrDenied)
		return
	}
	ctx, user := drive.WithExport(r.Context()), s.driveUser(r).ID
	out, err := s.store.Drive().Workspaces(ctx, user, false)
	if err != nil {
		s.driveError(w, err)
		return
	}
	folders, err := s.store.Drive().PeopleFolders(ctx, user)
	if err != nil {
		s.driveError(w, err)
		return
	}
	for _, f := range folders {
		if f.Deleted == 0 {
			out = append(out, drive.Workspace{Kind: "shared", ID: f.ID, Vault: f.ID, Role: f.Role})
		}
	}
	s.writeJSON(w, http.StatusOK, out)
}

func (s *Server) zipEntry(z *zip.Writer, e drive.ZipEntry) error {
	out, err := z.CreateHeader(&zip.FileHeader{Name: e.Path, Method: zip.Store, Modified: e.Modified})
	if err != nil || e.Blob == "" {
		return err
	}
	in, err := drive.OpenBlob(s.blobRoot(), e.Blob, e.Keys, e.Sealed, e.Size)
	if err != nil {
		return err
	}
	defer in.Close()
	_, err = io.Copy(out, in)
	return err
}
