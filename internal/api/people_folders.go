package api

import (
	"encoding/json"
	"net/http"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// People folders (drive/people_folders.go). They are in no list of workspaces: a program that does
// not ask here never learns of them. Everything in a folder goes through the vault's own routes.
func (s *Server) peopleFolderRoutes() {
	s.mux.HandleFunc("GET /api/drive/people-folders", readOnly(s.vaultRead(s.peopleFolders)))
	s.mux.HandleFunc("POST /api/drive/people-folders", s.vaultDevice(s.makePeopleFolder))
	s.mux.HandleFunc("GET /api/drive/people-folders/{id}/members", s.vaultDevice(s.peopleFolderMembers))
	s.mux.HandleFunc("PUT /api/drive/people-folders/{id}/name", s.vaultDevice(s.renamePeopleFolder))
	s.mux.HandleFunc("POST /api/drive/people-folders/{id}/leave", s.vaultDevice(s.leavePeopleFolder))
	s.mux.HandleFunc("DELETE /api/drive/people-folders/{id}", s.vaultDevice(s.setPeopleFolderDeleted(true)))
	s.mux.HandleFunc("POST /api/drive/people-folders/{id}/restore", s.vaultDevice(s.setPeopleFolderDeleted(false)))
}

const peopleFoldersPath = "/api/drive/people-folders"

func (s *Server) peopleFolders(w http.ResponseWriter, r *http.Request, user string) {
	folders, err := s.store.Drive().PeopleFolders(r.Context(), user)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	type folder struct {
		drive.PeopleFolder
		Name json.RawMessage `json:"name"`
	}
	out := make([]folder, 0, len(folders))
	for _, f := range folders {
		out = append(out, folder{f, json.RawMessage(f.Name)})
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"folders": out})
}

func (s *Server) makePeopleFolder(w http.ResponseWriter, r *http.Request, user string) {
	var in struct {
		Record vault.Record     `json:"record"`
		Name   vault.FolderName `json:"name"`
	}
	if vault.Decode(r.Body, &in) != nil {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	head, err := s.store.Drive().MakePeopleFolder(r.Context(), user, in.Record, in.Name)
	s.vaultReceipt(w, head, in.Record, err)
}

func (s *Server) peopleFolderMembers(w http.ResponseWriter, r *http.Request, user string) {
	members, err := s.store.Drive().PeopleFolderMembers(r.Context(), user, r.PathValue("id"))
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"members": members})
}

func (s *Server) renamePeopleFolder(w http.ResponseWriter, r *http.Request, user string) {
	var name vault.FolderName
	if vault.Decode(r.Body, &name) != nil || name.Vault != r.PathValue("id") {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	if err := s.store.Drive().RenamePeopleFolder(r.Context(), user, name); err != nil {
		s.vaultError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) leavePeopleFolder(w http.ResponseWriter, r *http.Request, user string) {
	deleted, err := s.store.Drive().LeavePeopleFolder(r.Context(), user, r.PathValue("id"))
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"deleted": deleted})
}

func (s *Server) setPeopleFolderDeleted(deleted bool) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, user string) {
		if err := s.store.Drive().SetPeopleFolderDeleted(r.Context(), user, r.PathValue("id"), deleted); err != nil {
			s.vaultError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
