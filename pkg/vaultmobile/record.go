package vaultmobile

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
)

const (
	recordAPI   = "/api/v1/drive/seen-heads" // KyIdentity's path, which the device key signs
	recordRelay = "/api/vault-seen-heads"    // KyDrive's relay of it
	floorHeader = "KyDrive-Seen-Generation-Floor"
	emptyRecord = "0000000000000000000000000000000000000000000000000000000000000000"
	maxSeenLogs = 4096
)

// seenToken names the KyIdentity sign-in KyDrive relays with: the token's hash and its subject. The
// token itself stays at KyDrive.
type seenToken struct{ hash, sub string }

// record reads and appends the account's record at KyIdentity, through KyDrive, for one run of the device.
type record struct {
	c       *client
	origin  string // KyIdentity's
	id      *vaultclient.Identity
	witness *witness // nil: no seen-heads witness
	token   *seenToken

	generation int64
	pinned     bool // KyIdentity has the account's record key
	at         *vaulttest.SeenHead
	floor      int64
	receipts   []vault.Receipt
	named      bool // every page read names both reserve tiers
	pages      int
	compared   *compared

	signInAgain bool   // the sign-in is over: nothing more is asked
	full        string // whose space is used up: account, org or instance
}

// compared is the witness's answer the device was given; a nil checkpoint says it knows no such log.
type compared struct {
	log string
	cp  *vault.Checkpoint
}

type seenEntry struct {
	Link      vault.Link `json:"link"`
	Sealed    []byte     `json:"sealed"`
	Signature []byte     `json:"receipt_signature"`
}

type seenPage struct {
	LogIndex *int64              `json:"log_index"`
	Log      string              `json:"log"`
	Entries  []seenEntry         `json:"entries"`
	More     bool                `json:"more"`
	Head     *vaulttest.SeenHead `json:"head"`
	Key      *vaulttest.SeenKey  `json:"record_key"`
	Reserve  []string            `json:"reserve"`

	gone bool
}

func (r *record) identify() bool {
	*r.token = seenToken{}
	p := patience{sleep: r.c.sleep}
	for !r.signInAgain {
		a, err := r.c.send("GET", recordRelay+"/token", nil, nil)
		if err != nil {
			return false
		}
		if r.over(a) {
			return false
		}
		if p.paused(a) {
			continue
		}
		var v struct {
			Hash string `json:"token_sha256"`
			Sub  string `json:"sub"`
		}
		if a.Status != http.StatusOK || json.Unmarshal(a.Body, &v) != nil || !vault.ValidDigest(v.Hash) || v.Sub == "" {
			return false
		}
		*r.token = seenToken{v.Hash, v.Sub}
		return true
	}
	return false
}

// over notes that the sign-in is over: KyIdentity says so with 403, KyDrive with 401. What was read with it no
// longer counts.
func (r *record) over(a *Answer) bool {
	if (a.Status == http.StatusForbidden || a.Status == http.StatusUnauthorized) && failed(a).Code == codeSignInAgain {
		r.signInAgain = true
		r.receipts, r.at, r.generation, r.pinned, *r.token = nil, nil, 0, false, seenToken{}
	}
	return r.signInAgain
}

// send signs one request for KyIdentity and sends it through KyDrive; nil when no usable answer came.
func (r *record) send(method, path string, body []byte, ifMatch string, headers map[string]string) (*Answer, error) {
	p := patience{sleep: r.c.sleep}
	for renewed := false; !r.signInAgain; {
		if r.token.hash == "" && !r.identify() {
			return nil, nil
		}
		all, err := r.sign(method, path, ifMatch, body)
		if err != nil {
			return nil, err
		}
		for k, v := range headers {
			all[k] = v
		}
		if ifMatch != "" {
			all["If-Match"] = ifMatch
		}
		a, err := r.c.send(method, recordRelay+strings.TrimPrefix(path, recordAPI), all, body)
		if err != nil || r.over(a) {
			return nil, nil
		}
		if p.paused(a) {
			continue
		}
		if a.Status == http.StatusBadRequest {
			r.identify() // the sign-in may be another one by now
		}
		if a.Status != http.StatusUnauthorized {
			return a, nil
		}
		if renewed {
			return nil, nil
		}
		renewed = true
		*r.token = seenToken{} // KyDrive has renewed it since
	}
	return nil, nil
}

// sign is KyIdentity's request authentication (docs/SEEN-HEADS.md there).
func (r *record) sign(method, path, ifMatch string, body []byte) (map[string]string, error) {
	if ifMatch == "" {
		ifMatch = "-"
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return nil, err
	}
	nonce, date := base64.RawURLEncoding.EncodeToString(random), strconv.FormatInt(time.Now().UnixMilli(), 10)
	sum := sha256.Sum256(body)
	fields := []string{"kyidentity-seen-heads-request-v1", r.origin, method, path, date, nonce, ifMatch, hex.EncodeToString(sum[:]), r.token.hash}
	for _, f := range fields {
		if f == "" || strings.ContainsAny(f, "|\r\n") {
			return nil, errors.New("Invalid record request")
		}
	}
	digest := sha256.Sum256([]byte(strings.Join(fields, "|")))
	signature, err := r.c.host.Sign(digest[:])
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"KyIdentity-Device-Key": base64.StdEncoding.EncodeToString(r.c.host.PublicKey()),
		"KyIdentity-Date":       date,
		"KyIdentity-Nonce":      nonce,
		"KyIdentity-Signature":  base64.StdEncoding.EncodeToString(signature),
	}, nil
}

// signOp signs a record operation with the account's record key, its vault signing key.
func (r *record) signOp(op string, generation int64, fields ...string) (signature, key []byte, err error) {
	message, err := vaultclient.SeenOpMessage(op, r.origin, r.token.sub, generation, fields...)
	if err != nil {
		return nil, nil, err
	}
	_, ml, ed := r.id.Secrets()
	defer clear(ml)
	defer clear(ed)
	k, err := hybridsig.FromSeeds(ml, ed)
	if err != nil {
		return nil, nil, err
	}
	signature, err = k.Sign(vaultclient.SeenOpDomain, message)
	return signature, k.Public().Bytes(), err
}

func validSeenHead(h *vaulttest.SeenHead) bool {
	return h == nil || h.LogIndex >= 0 && h.Sequence >= 1 && vault.ValidDigest(h.Log) && vault.ValidDigest(h.Hash)
}

// page reads the entries of a log after a sequence; nil when there was no usable answer.
func (r *record) page(log, after int64) (*seenPage, error) {
	path := recordAPI + "?log=" + strconv.FormatInt(log, 10) + "&after=" + strconv.FormatInt(after, 10)
	a, err := r.send("GET", path, nil, "", map[string]string{floorHeader: strconv.FormatInt(r.floor, 10)})
	if a == nil || err != nil {
		return nil, err
	}
	var p seenPage
	readable := json.Unmarshal(a.Body, &p) == nil && validSeenHead(p.Head)
	if a.Status == http.StatusNotFound || a.Status == http.StatusGone {
		if !readable || p.Head == nil || p.Key == nil {
			return &seenPage{gone: true}, nil
		}
		r.learn(&p)
		return &seenPage{gone: true, Head: p.Head, Key: p.Key}, nil
	}
	if a.Status != http.StatusOK || !readable || p.Key == nil || p.LogIndex == nil || *p.LogIndex != log {
		return nil, nil
	}
	r.learn(&p)
	r.named = r.named && slices.Contains(p.Reserve, vaulttest.ReserveEvidence) && slices.Contains(p.Reserve, vaulttest.ReserveHold)
	r.pages++
	return &p, nil
}

func (r *record) learn(p *seenPage) {
	r.pinned, r.generation, r.at = p.Key.Fingerprint != "", p.Key.Generation, p.Head
}

func (r *record) SeenHeads(pin *vaultclient.SeenPin, floor int64) (vaulttest.SeenAnswer, error) {
	none := vaulttest.SeenAnswer{}
	r.floor, r.named, r.pages, r.receipts = floor, true, 0, nil
	var index, after int64
	if pin != nil {
		index = pin.Log
		if pin.Head.Sequence > 2 {
			after = pin.Head.Sequence - 1
		}
	}
	p, err := r.page(index, after)
	if p != nil && pin == nil && p.Head != nil && p.Head.LogIndex != index {
		index = p.Head.LogIndex
		p, err = r.page(index, 0)
	}
	if p == nil || err != nil {
		return none, err
	}
	out := vaulttest.SeenAnswer{Available: true, Head: p.Head}
	if p.Key != nil {
		out.Key = *p.Key
	}
	if p.gone || p.Head == nil {
		out.Gone = p.gone && p.Head != nil
		out.Reserve = r.pages > 0 && r.named
		return out, nil
	}
	for {
		if n := len(out.Logs); n == 0 || out.Logs[n-1].Index != index {
			out.Logs = append(out.Logs, vaultclient.SeenLogLinks{Index: index})
		}
		log, from := &out.Logs[len(out.Logs)-1], after
		for _, e := range p.Entries {
			if e.Signature != nil {
				r.receipts = append(r.receipts, vault.Receipt{Log: p.Log, Link: e.Link, Signature: e.Signature})
			}
			after = e.Link.Sequence
			if after > 1 { // sequence 1 is the log's anchor
				log.Links = append(log.Links, vaultclient.SeenLink{Link: e.Link, Sealed: e.Sealed})
			}
		}
		switch {
		case p.More && after <= from:
			return none, nil // it would never end
		case p.More:
		case p.Head != nil && p.Head.LogIndex > index && len(out.Logs) < maxSeenLogs:
			index, after = index+1, 0
		default:
			out.Reserve = r.named
			return out, nil
		}
		if p, err = r.page(index, after); p == nil || err != nil {
			return none, err
		}
		if p.Head != nil {
			out.Head = p.Head
		}
		if p.gone {
			if p.Key != nil {
				out.Key = *p.Key
			}
			out.Logs, out.Gone, out.Reserve = nil, true, r.named
			return out, nil
		}
	}
}

func (r *record) SeenCheckpoint(log string) (vault.Checkpoint, bool, bool, error) {
	r.compared = nil
	if r.witness == nil || r.signInAgain {
		return vault.Checkpoint{}, false, false, nil
	}
	receipts := slices.DeleteFunc(slices.Clone(r.receipts), func(x vault.Receipt) bool { return x.Log != log })
	cp, err := r.witness.forward(log, receipts)
	if err != nil {
		return vault.Checkpoint{}, false, false, nil
	}
	r.compared = &compared{log, cp}
	if cp == nil {
		return vault.Checkpoint{}, false, true, nil
	}
	return *cp, true, true, nil
}

// unmoved reports whether the witness still answers what the device compared.
func (r *record) unmoved() bool {
	if r.signInAgain || r.compared == nil {
		return true
	}
	cp, err := r.witness.known(r.compared.log)
	return err == nil && sameCheckpoint(cp, r.compared.cp)
}

func (r *record) PutSeen(w vaultclient.SeenWrite, generation int64, reserve string) (string, error) {
	if r.signInAgain || r.token.sub == "" && !r.identify() {
		return vaulttest.PutNoAnswer, nil
	}
	id := w.Link.Link.Previous
	anchored := func() bool {
		return r.at != nil && *r.at == vaulttest.SeenHead{LogIndex: w.Log, Log: id, Sequence: 1, Hash: id}
	}
	if w.Anchor != nil && !anchored() {
		answer, err := r.append(w.Log, *w.Anchor, generation, reserve)
		if answer == vaulttest.PutPreconditionFailed && err == nil {
			// An earlier try may have stored it.
			p, err := r.page(w.Log, 0)
			if p == nil || err != nil {
				return vaulttest.PutNoAnswer, err
			}
			if anchored() {
				answer = vaulttest.PutAccepted
			}
		}
		if answer != vaulttest.PutAccepted || err != nil {
			return answer, err
		}
	}
	return r.append(w.Log, w.Link, generation, reserve)
}

func (r *record) append(log int64, l vaultclient.SeenLink, generation int64, reserve string) (string, error) {
	previous := l.Link.Previous
	if previous == "" {
		previous = "-"
	}
	fields := []string{strconv.FormatInt(log, 10), strconv.FormatInt(l.Link.Sequence, 10), previous, l.Link.Record}
	if reserve != vaulttest.ReserveNone {
		fields = append(fields, reserve)
	}
	signature, key, err := r.signOp("append", generation, fields...)
	if err != nil {
		return "", err
	}
	if r.pinned {
		key = nil
	}
	body, err := json.Marshal(struct {
		LogIndex  int64      `json:"log_index"`
		Link      vault.Link `json:"link"`
		Sealed    []byte     `json:"sealed"`
		Signature []byte     `json:"signature"`
		Key       []byte     `json:"record_key,omitempty"`
		Reserve   string     `json:"reserve,omitempty"`
	}{log, l.Link, l.Sealed, signature, key, reserve})
	if err != nil {
		return "", err
	}
	ifMatch := emptyRecord
	if r.at != nil {
		ifMatch = r.at.Hash
	}
	a, err := r.send("PUT", recordAPI, body, ifMatch, nil)
	if a == nil || err != nil {
		return vaulttest.PutNoAnswer, err
	}
	var v struct {
		Error   string              `json:"error"`
		Scope   string              `json:"scope"`
		Receipt *vault.Receipt      `json:"receipt"`
		Head    *vaulttest.SeenHead `json:"head"`
	}
	readable := json.Unmarshal(a.Body, &v) == nil
	switch {
	case a.Status == http.StatusPreconditionFailed:
		return vaulttest.PutPreconditionFailed, nil
	case a.Status == http.StatusForbidden && v.Error == "record_key_refused":
		return vaulttest.PutRefused, nil
	case a.Status == http.StatusConflict && v.Error == "seen_heads_full":
		if r.full = v.Scope; v.Scope != "org" && v.Scope != "instance" {
			r.full = "account"
		}
		return vaulttest.PutFull, nil
	case a.Status/100 != 2 || !readable || v.Receipt == nil || v.Head == nil || !validSeenHead(v.Head):
		return vaulttest.PutNoAnswer, nil
	}
	r.at, r.pinned = v.Head, true
	if r.witness != nil {
		_, _ = r.witness.post(v.Receipt.Log, []vault.Receipt{*v.Receipt}) // KyIdentity gives it too
	}
	return vaulttest.PutAccepted, nil
}

var errNotReported = errors.New("KyIdentity did not take this phone's place in the record")

// report tells KyIdentity which entry this device last verified, so it keeps the ones after it.
func (r *record) report(device string, counter int64, pin vaultclient.SeenPin) error {
	if r.token.sub == "" && !r.identify() {
		return errNotReported
	}
	id := strings.ReplaceAll(device, "-", "")
	signature, _, err := r.signOp("pin", r.generation, id, strconv.FormatInt(counter, 10), strconv.FormatInt(pin.Log, 10), strconv.FormatInt(pin.Head.Sequence, 10))
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"counter": counter, "log_index": pin.Log, "sequence": pin.Head.Sequence, "signature": signature})
	if err != nil {
		return err
	}
	a, err := r.send("PUT", recordAPI+"/pins/"+id, body, "", nil)
	if err == nil && (a == nil || a.Status/100 != 2) {
		return errNotReported
	}
	return err
}
