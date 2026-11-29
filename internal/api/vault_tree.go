package api

import (
	"cmp"
	"log"
	"net/http"
	"strconv"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// postVaultOp applies one member-signed tree statement about the item in the path.
func (s *Server) postVaultOp(w http.ResponseWriter, r *http.Request, user string) {
	var in struct {
		Op         vault.Deletion   `json:"op"`
		Checkpoint vault.Checkpoint `json:"checkpoint"`
	}
	if vault.Decode(r.Body, &in) != nil {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	s.applyVaultOp(w, r, user, r.PathValue("item"), in.Op, in.Checkpoint)
}

func (s *Server) applyVaultOp(w http.ResponseWriter, r *http.Request, user, item string, op vault.Deletion, cp vault.Checkpoint) {
	if op.Vault != r.PathValue("id") || op.File != item {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	blobs, err := s.store.Drive().ApplyVaultOp(r.Context(), user, op, cp, s.config.Vault.Witness, s.now)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	// Metadata committed first; the orphan sweep retries a failed removal.
	if err := drive.RemoveBlobs(objects.Scope(s.blobRoot(), op.Org), blobs); err != nil {
		log.Printf("vault purge blob cleanup: %v", err)
	}
	w.WriteHeader(http.StatusNoContent)
}

// vaultFeed pages the vault's tree statements and version manifests after the cursor.
func (s *Server) vaultFeed(w http.ResponseWriter, r *http.Request, user string) {
	limit, ok := pageLimit(r)
	after, err := strconv.ParseInt(cmp.Or(r.URL.Query().Get("after"), "0"), 10, 64)
	if !ok || err != nil || !vault.ID(r.PathValue("id")) {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	entries, head, more, err := s.store.Drive().VaultFeed(r.Context(), user, r.PathValue("id"), after, limit)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	next := after
	if len(entries) > 0 {
		next = entries[len(entries)-1].Seq
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "tree": head, "next": next, "more": more})
}

// vaultTree pages the vault's placed items by ID: the snapshot a client checks against the
// tree it verified from the feed.
func (s *Server) vaultTree(w http.ResponseWriter, r *http.Request, user string) {
	limit, ok := pageLimit(r)
	if !ok || !vault.ID(r.PathValue("id")) {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	items, head, feed, next, err := s.store.Drive().VaultTree(r.Context(), user, r.PathValue("id"), r.URL.Query().Get("after"), limit)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"items": items, "tree": head, "feed": feed, "next": next})
}
