package vaultmobile

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

const (
	maxHistory        = 4096 // records of one vault
	maxRecoveryPages  = 64
	maxWitnessReceipt = 32 // receipts in one POST to a witness
)

var (
	errNotListed     = errors.New("The workspace is not shared with this account")
	errRestoreClosed = errors.New("The workspace is closed after a restore")
	errRestoreMoved  = errors.New("The workspace's restore state changed during the check")
	errMembersMoved  = errors.New("The members changed during the check")
	errKeyLost       = errors.New("The server does not have the key of a member")
	errNoCheckpoint  = errors.New("The witness has no checkpoint of the members")
)

// history is a vault's membership as the server gave it. Nothing here is verified: the device does that
// (vaultclient.Session.OpenHistory).
type history struct {
	records  []vault.Record
	receipts []vault.Receipt
	head     vault.Head
	keys     map[string]vaultclient.MemberKey
	recovery map[string][]vaultclient.RecoveryRecord
}

// founder is who signed the first record, with the key it names for them.
func (h *history) founder() (vaultclient.MemberPin, error) {
	first := h.records[0]
	for _, m := range first.State.Members {
		if m.User == first.Signer {
			return vaultclient.MemberPin{User: m.User, Fingerprint: m.Fingerprint}, nil
		}
	}
	return vaultclient.MemberPin{}, errors.New("The first record does not name who signed it")
}

// members are the current members' key fingerprints.
func (h *history) members() map[string]string {
	out := map[string]string{}
	for _, m := range h.records[len(h.records)-1].State.Members {
		out[m.User] = m.Fingerprint
	}
	return out
}

func (c *client) history(id string) (*history, error) {
	h := &history{keys: map[string]vaultclient.MemberKey{}, recovery: map[string][]vaultclient.RecoveryRecord{}}
	for {
		var page struct {
			Records  []vault.Record  `json:"records"`
			Receipts []vault.Receipt `json:"receipts"`
			Head     vault.Head      `json:"head"`
		}
		path := "/api/vaults/" + id + "/records"
		if n := len(h.records); n > 0 {
			path += fmt.Sprintf("?after=%d", h.records[n-1].Sequence)
		}
		err := c.get(path, nil, &page)
		switch {
		case isStatus(err, http.StatusNotFound):
			return nil, errNotListed
		case isStatus(err, http.StatusConflict):
			return nil, errRestoreClosed
		case err != nil:
			return nil, err
		}
		if len(page.Records) == 0 || len(page.Receipts) != len(page.Records) || len(h.records)+len(page.Records) > maxHistory {
			return nil, errors.New("The server's member history can't be read")
		}
		h.records, h.receipts, h.head = append(h.records, page.Records...), append(h.receipts, page.Receipts...), page.Head
		if int64(len(h.records)) >= h.head.Sequence {
			break
		}
	}
	pinned := map[string][]string{} // every key the records name for a user, oldest first
	for _, r := range h.records {
		for _, m := range r.State.Members {
			if !slices.Contains(pinned[m.User], m.Fingerprint) {
				pinned[m.User] = append(pinned[m.User], m.Fingerprint)
			}
		}
	}
	for _, user := range slices.Sorted(maps.Keys(pinned)) {
		if !vault.ValidUserID(user) {
			return nil, errors.New("The server's member history can't be read")
		}
		var key vaultclient.MemberKey
		if err := c.get("/api/vault-keys/"+url.PathEscape(user), nil, &key); isStatus(err, http.StatusNotFound) {
			return nil, errKeyLost
		} else if err != nil {
			return nil, err
		}
		h.keys[user] = key
		if current := key.Fingerprint(); slices.ContainsFunc(pinned[user], func(f string) bool { return f != current }) {
			chain, err := c.recoveryChain(user, pinned[user][0])
			if err != nil {
				return nil, err
			}
			h.recovery[user] = chain
		}
	}
	return h, nil
}

// recoveryChain is a member's public key history from the key the records first name.
func (c *client) recoveryChain(user, from string) ([]vaultclient.RecoveryRecord, error) {
	var out []vaultclient.RecoveryRecord
	base := "/api/vault-recovery/" + url.PathEscape(user) + "/records?"
	query := "key=" + url.QueryEscape(from)
	for range maxRecoveryPages {
		var page struct {
			Records []vaultclient.RecoveryRecord `json:"records"`
			More    bool                         `json:"more"`
		}
		if err := c.get(base+query, nil, &page); err != nil {
			return nil, err
		}
		out = append(out, page.Records...)
		if !page.More || len(page.Records) == 0 {
			return out, nil
		}
		query = fmt.Sprintf("after=%d", page.Records[len(page.Records)-1].Sequence)
	}
	return nil, errors.New("The history of a member's key is too long")
}

// witness is one of KyDrive's two routes to a checkpoint witness.
type witness struct {
	c       *client
	route   string
	headers map[string]string
}

func (c *client) feedWitness(vaultID string) witness {
	return witness{c, "/api/vault-witness/", map[string]string{"KyDrive-Vault": vaultID}}
}

func (w witness) path(log string) string { return w.route + url.PathEscape(log) }

// known is the witness's checkpoint of log, nil when it has none.
func (w witness) known(log string) (*vault.Checkpoint, error) {
	var cp vault.Checkpoint
	err := w.c.get(w.path(log), w.headers, &cp)
	if isStatus(err, http.StatusNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &cp, nil
}

// post gives the witness receipts of log and returns its checkpoint, nil when it refuses them: it then
// keeps the head it has, and the check compares with that.
func (w witness) post(log string, receipts []vault.Receipt) (*vault.Checkpoint, error) {
	var cp vault.Checkpoint
	err := w.c.call("POST", w.path(log), w.headers, receipts, &cp)
	if isStatus(err, http.StatusConflict) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &cp, nil
}

// forward gives the witness the receipts of log it lacks and returns its newest checkpoint.
func (w witness) forward(log string, receipts []vault.Receipt) (*vault.Checkpoint, error) {
	cp, err := w.known(log)
	if err != nil {
		return nil, err
	}
	if cp != nil {
		receipts = slices.DeleteFunc(slices.Clone(receipts), func(r vault.Receipt) bool { return r.Link.Sequence <= cp.Head.Sequence })
	}
	for part := range slices.Chunk(receipts, maxWitnessReceipt) {
		next, err := w.post(log, part)
		if err != nil {
			return nil, err
		}
		if next == nil {
			break
		}
		cp = next
	}
	return cp, nil
}
