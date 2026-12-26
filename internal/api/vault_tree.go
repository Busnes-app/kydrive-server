package api

import (
	"cmp"
	"compress/gzip"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/web"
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
	rest, err := json.Marshal(map[string]any{"tree": head, "next": next, "more": more, "restored": state.Feed, "membership_restored": state.Membership})
	if err != nil {
		s.vaultError(w, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Add("Vary", "Accept-Encoding")
	var out io.Writer = w
	// Packing 10,000 files' history takes a third of a second of processor time. Past an account's budget
	// for a minute, counted on each server as it protects that one's processor, pages go out as they are. A page holds no secret that packing could give away: its
	// entries are signed statements and encrypted names, all of them readable to every member.
	if len(entries) >= feedPackEntries && web.AcceptsGzip(r) && s.allowLocal("vault-feed-gzip:"+user, feedPacksPerMinute, time.Minute) {
		h.Set("Content-Encoding", "gzip")
		z := feedPackers.Get().(*gzip.Writer)
		z.Reset(w)
		defer func() {
			if err := z.Close(); err != nil {
				log.Printf("vault feed not written: %s", qmark.LogText(err))
			}
			z.Reset(io.Discard)
			feedPackers.Put(z)
		}()
		out = z
	}
	if err := writeFeed(out, entries, rest); err != nil {
		log.Printf("vault feed not written: %s", qmark.LogText(err))
	}
}

const (
	feedPackEntries    = 16  // about 80 KB: a smaller page is not worth packing
	feedPacksPerMinute = 200 // pages of at most 1,000 entries, about 15 ms each
)

var feedPackers = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}

// writeFeed writes a feed page an entry at a time, so a page is not in memory a second time as
// JSON. rest is the page's other fields, a JSON object.
func writeFeed(w io.Writer, entries []vault.FeedEntry, rest []byte) error {
	if _, err := io.WriteString(w, `{"entries":[`); err != nil {
		return err
	}
	for i, e := range entries {
		data, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if i > 0 {
			data = append([]byte{','}, data...)
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
	}
	_, err := w.Write(append([]byte("],"), rest[1:]...))
	return err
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
		Members    string           `json:"members"` // in a people folder, the list a manager looked at
	}
	if !vault.ID(r.PathValue("id")) || vault.Decode(r.Body, &in) != nil {
		s.vaultError(w, vault.ErrInvalid)
		return
	}
	if err := s.store.Drive().ConfirmVaultFeed(r.Context(), user, r.PathValue("id"), in.Members, in.Checkpoint, s.config.Vault.Witness, s.now); err != nil {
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
