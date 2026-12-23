package api

import (
	"cmp"
	"log"
	"net/http"
	"strconv"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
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
	in, err := vaultIntentOf(r)
	if err != nil || op.Vault != r.PathValue("id") || op.File != item {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	blobs, err := s.store.Drive().ApplyVaultOp(r.Context(), user, op, in, cp, s.config.Vault.Witness, s.now)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	// Metadata committed first; the orphan sweep retries a failed removal.
	if err := drive.RemoveBlobs(objects.Scope(s.blobRoot(), op.Org), blobs); err != nil {
		log.Printf("vault purge blob cleanup: %s", qmark.LogText(err))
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
	entries, head, more, state, err := s.store.Drive().VaultFeed(r.Context(), user, r.PathValue("id"), after, limit)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	next := after
	if len(entries) > 0 {
		next = entries[len(entries)-1].Seq
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "tree": head, "next": next, "more": more, "restored": state.Feed, "membership_restored": state.Membership, "closed": state.Closed})
}

// vaultFeedReceipts signs receipts for one epoch's feed log after a sequence, at most
// vault.MaxReceipts, for a device to forward to the witness (rollback spec, the feed log).
func (s *Server) vaultFeedReceipts(w http.ResponseWriter, r *http.Request, user string) {
	epoch, err := strconv.ParseInt(cmp.Or(r.URL.Query().Get("epoch"), "0"), 10, 64)
	after, err2 := strconv.ParseInt(cmp.Or(r.URL.Query().Get("after"), "0"), 10, 64)
	if err != nil || err2 != nil || !vault.ID(r.PathValue("id")) {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	feedLog, links, err := s.store.Drive().VaultFeedLinks(r.Context(), user, r.PathValue("id"), epoch, after)
	if err != nil {
		s.vaultError(w, err)
		return
	}
	receipts := make([]vault.Receipt, 0, len(links))
	for _, link := range links {
		receipt, err := vault.SignReceipt(s.config.Vault.Publisher, feedLog, link)
		if err != nil {
			s.vaultError(w, err)
			return
		}
		receipts = append(receipts, receipt)
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"log": feedLog, "receipts": receipts})
}

// restartVaultFeed takes a manager's acknowledgement of the feed entries a restore lost.
func (s *Server) restartVaultFeed(w http.ResponseWriter, r *http.Request, user string) {
	var in struct {
		Restart        vault.FeedRestart `json:"restart"`
		Checkpoint     vault.Checkpoint  `json:"checkpoint"`
		FeedCheckpoint vault.Checkpoint  `json:"feed_checkpoint"`
	}
	if vault.Decode(r.Body, &in) != nil || in.Restart.Vault != r.PathValue("id") {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	if err := s.store.Drive().RestartVaultFeed(r.Context(), user, in.Restart, in.Checkpoint, in.FeedCheckpoint, s.config.Vault.Witness, s.config.Vault.NoticeTrust(), s.now); err != nil {
		s.vaultError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// vaultNotices serves a vault's operator restore notices to its members. A device verifies each
// against its own configuration; KyDrive can withhold one, not forge it.
func (s *Server) vaultNotices(w http.ResponseWriter, r *http.Request, user string) {
	if !vault.ID(r.PathValue("id")) {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	notices, err := s.store.Drive().VaultNotices(r.Context(), user, r.PathValue("id"))
	if err != nil {
		s.vaultError(w, err)
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"notices": notices})
}

// confirmVaultFeed lifts a restored vault's feed fence with a witness checkpoint of its feed head.
func (s *Server) confirmVaultFeed(w http.ResponseWriter, r *http.Request, user string) {
	var in struct {
		Checkpoint vault.Checkpoint `json:"checkpoint"`
	}
	if !vault.ID(r.PathValue("id")) || vault.Decode(r.Body, &in) != nil {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	if err := s.store.Drive().ConfirmVaultFeed(r.Context(), user, r.PathValue("id"), in.Checkpoint, s.config.Vault.Witness, s.now); err != nil {
		s.vaultError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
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
