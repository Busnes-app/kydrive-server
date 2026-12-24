package main

import (
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"syscall/js"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
)

// Rollback protection in the browser (docs/superpowers/specs/2026-12-17-vault-rollback-protection-design.md
// §4.4, §4.5, §5). An open is vaulttest.Reference, the conformance suite's client, over this
// page's localStorage (browserStorage) and the page's request layer (jsTransport): every floor,
// the cancelled list, intent reconciliation, publish before display and acknowledgements. Only
// the membership and feed it confirmed are then listed and signed on. The page runs every
// open and write of a vault inside its Web Lock.

// jsTransport is vaulttest.Transport over a JavaScript object whose methods take a JSON string
// and resolve to one; a rejected promise is a failure of the request layer, never a refusal.
type jsTransport struct{ t js.Value }

// await blocks this goroutine, never the page, until p settles.
func await(p js.Value) (js.Value, error) {
	type settled struct {
		v   js.Value
		err error
	}
	ch := make(chan settled, 1)
	ok := js.FuncOf(func(_ js.Value, a []js.Value) any { ch <- settled{v: a[0]}; return nil })
	fail := js.FuncOf(func(_ js.Value, a []js.Value) any {
		msg := "The request failed"
		if len(a) > 0 && a[0].Type() == js.TypeObject && a[0].Get("message").Type() == js.TypeString {
			msg = a[0].Get("message").String()
		}
		ch <- settled{err: errors.New(msg)}
		return nil
	})
	defer ok.Release()
	defer fail.Release()
	js.Global().Get("Promise").Call("resolve", p).Call("then", ok, fail)
	s := <-ch
	return s.v, s.err
}

// call runs t[method](JSON of arg) and decodes the JSON it resolves to into out.
func (j jsTransport) call(method string, arg any, out any) error {
	in, err := json.Marshal(arg)
	if err != nil {
		return err
	}
	fn := j.t.Get(method)
	if fn.Type() != js.TypeFunction {
		return fmt.Errorf("The page has no %s request", method)
	}
	v, err := await(fn.Call("call", j.t, string(in)))
	if err != nil {
		return err
	}
	if v.Type() != js.TypeString || json.Unmarshal([]byte(v.String()), out) != nil {
		return errors.New("Invalid vault response")
	}
	return nil
}

func (j jsTransport) Membership() ([]vault.Record, vault.Checkpoint, error) {
	var out struct {
		Records    []vault.Record   `json:"records"`
		Checkpoint vault.Checkpoint `json:"checkpoint"`
	}
	err := j.call("membership", nil, &out)
	return out.Records, out.Checkpoint, err
}

func (j jsTransport) Feed() ([]vault.FeedEntry, error) {
	var out struct {
		Entries []vault.FeedEntry `json:"entries"`
	}
	err := j.call("feed", nil, &out)
	return out.Entries, err
}

// feedFrom is where a feed read continues: after a position, with the length of every epoch's log
// up to it, which tells the page the receipts a witness may lack.
type feedFrom struct {
	After   int64   `json:"after"`
	Lengths []int64 `json:"lengths"`
}

// FeedAfter asks the page's feed for a continuation. The page answers whole when it read the
// feed from its start instead.
func (j jsTransport) FeedAfter(after int64, lengths []int64) ([]vault.FeedEntry, bool, error) {
	var out struct {
		Entries []vault.FeedEntry `json:"entries"`
		Whole   bool              `json:"whole"`
	}
	err := j.call("feed", feedFrom{after, lengths}, &out)
	return out.Entries, out.Whole, err
}

// MoreFeed asks for the next part of a feed read from its start.
func (j jsTransport) MoreFeed() ([]vault.FeedEntry, error) {
	var out struct {
		Entries []vault.FeedEntry `json:"entries"`
	}
	err := j.call("moreFeed", nil, &out)
	return out.Entries, err
}

func (j jsTransport) Checkpoint(log string) (vault.Checkpoint, bool, error) {
	var out struct {
		Checkpoint *vault.Checkpoint `json:"checkpoint"`
	}
	if err := j.call("checkpoint", log, &out); err != nil || out.Checkpoint == nil {
		return vault.Checkpoint{}, false, err
	}
	return *out.Checkpoint, true, nil
}

func (j jsTransport) Cancel(id string) (string, bool, error) {
	var out struct {
		State string `json:"state"`
	}
	err := j.call("cancel", id, &out)
	return out.State, err == nil && out.State != "", err
}

// SeenHeads sends the pin and the generation floor; the page answers {available, logs, gone,
// head, record_key, reserve} (web/src/vault/seen.ts heads).
func (j jsTransport) SeenHeads(pin *vaultclient.SeenPin, floor int64) (vaulttest.SeenAnswer, error) {
	var out vaulttest.SeenAnswer
	err := j.call("seenHeads", map[string]any{"pin": pin, "floor": floor}, &out)
	return out, err
}

func (j jsTransport) SeenCheckpoint(log string) (vault.Checkpoint, bool, bool, error) {
	var out struct {
		Available  bool              `json:"available"`
		Checkpoint *vault.Checkpoint `json:"checkpoint"`
	}
	if err := j.call("seenCheckpoint", log, &out); err != nil || out.Checkpoint == nil {
		return vault.Checkpoint{}, false, out.Available, err
	}
	return *out.Checkpoint, true, out.Available, nil
}

func (j jsTransport) PutSeen(w vaultclient.SeenWrite, generation int64, reserve string) (string, error) {
	var out struct {
		Answer string `json:"answer"`
	}
	err := j.call("putSeen", struct {
		vaultclient.SeenWrite
		Generation int64  `json:"generation"`
		Reserve    string `json:"reserve,omitempty"`
	}{w, generation, reserve}, &out)
	switch out.Answer {
	case vaulttest.PutAccepted, vaulttest.PutPreconditionFailed, vaulttest.PutFull, vaulttest.PutRefused, vaulttest.PutNoAnswer:
		return out.Answer, err
	}
	return vaulttest.PutNoAnswer, err
}

func (j jsTransport) Notice() (*vault.RestoreNotice, error) {
	var out struct {
		Notice *vault.RestoreNotice `json:"notice"`
	}
	err := j.call("notice", nil, &out)
	return out.Notice, err
}

// rollbackConfig is what the page sends for an open or restore: vaulttest.Config without the
// account and identity, which come from this unlocked account only.
type rollbackConfig struct {
	Config vaulttest.Config
	// Acknowledge lists the hashes of the covering restarts the user chose to open (the Ack of
	// each open that asked); only those are acknowledged.
	Acknowledge []string
	// Whole reads the feed from its start, whatever an earlier check left.
	Whole bool
}

// reference is the Reference client for this account over localStorage.
func (b *browser) reference(input json.RawMessage) (*vaulttest.Reference, rollbackConfig, error) {
	var in rollbackConfig
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, in, err
	}
	c := &in.Config
	if !vault.ID(c.Device) || !vault.ID(c.Invite.Vault) {
		return nil, in, errors.New("Invalid vault device configuration")
	}
	c.User, c.Org = b.account.User, b.account.Org
	recipient, ml, ed := b.identity.Secrets()
	c.Identity = vaulttest.Secrets{Recipient: recipient, ML: ml, Ed: ed}
	storage, err := newBrowserStorage()
	if err != nil {
		return nil, in, err
	}
	d := vaulttest.NewReference(*c, storage)
	d.Store = true // stored_js.go
	d.Witnessed = b.vault.Witnessed()
	return d, in, nil
}

// invokeAsync runs an action that waits on the page's requests.
func (b *browser) invokeAsync(action string, input json.RawMessage, t js.Value) (any, error) {
	if b.vault == nil {
		return nil, errors.New("Unlock your vault key first")
	}
	if b.busy {
		return nil, errors.New("Another vault check is still running")
	}
	b.busy = true
	defer func() { b.busy = false }()
	generation := b.generation
	d, in, err := b.reference(input)
	if err != nil {
		return nil, err
	}
	// Whatever the outcome, and also in the Session an open puts in b.vault, the newest date
	// accepted never goes down.
	defer func() {
		if b.generation == generation && b.vault != nil {
			b.vault.RaiseWitnessed(d.Witnessed)
		}
	}()
	switch action {
	case "rollbackOpen":
		if d.Kept, b.kept = b.kept, nil; in.Whole {
			d.Kept = nil
		}
		res, err := d.OpenAcknowledging(jsTransport{t}, in.Acknowledge)
		if b.generation == generation {
			b.kept = d.Kept
		}
		if err != nil {
			return nil, err
		}
		if b.generation != generation {
			return nil, errors.New("The vault was closed during the check")
		}
		// The acknowledgement names the restart's manager, the range it lost and whether it was
		// announced (§5.2).
		var acknowledge *vault.FeedRestart
		if res.Code == vaulttest.AckRequired && res.Tree != nil {
			if r, ok := vaulttest.RestartByLink(res.Session, res.Tree, res.Ack); ok {
				acknowledge = &r
			}
		}
		// Only what this open showed is listed and signed on (a held vault's too: TooManyCancelled
		// shows its head); anything else lists nothing.
		if res.Shown != nil && res.Tree != nil {
			b.vault, b.tree = res.Session, res.Tree
		} else {
			b.tree = vaultclient.NewTree(in.Config.Invite.Vault)
		}
		b.treeVault = in.Config.Invite.Vault
		return struct {
			vaulttest.Result
			Acknowledge *vault.FeedRestart `json:"acknowledge,omitempty"`
		}{res, acknowledge}, nil
	case "rollbackRestore":
		b.kept = nil
		return d.Restore(jsTransport{t})
	case "rollbackUsage":
		// The record against its caps, read live before the page creates a vault (Config.Invite
		// names the new vault); it stores nothing.
		return d.Usage(jsTransport{t})
	case "rollbackRecheck":
		// The user's re-check after a record refusal (KyIdentity #473 §7.5, K4): only the record
		// pin goes; the floors, the cancelled lists and the generation floor stay.
		return struct{}{}, d.Recheck()
	}
	return nil, errors.New("Invalid vault browser operation")
}

// errResent: a cancelled entry is refused in every feed, for good, so one more try needs a new one.
var errResent = errors.New("This change was cancelled before, so it can't be sent again. Try again with a new one.")

// neverCancelled refuses an entry on this device's cancelled list: sent again and saved, it would
// close the workspace for the account (ErrFeedCancelledSaved).
func neverCancelled(storage browserStorage, user, vaultID, record string) error {
	key := func(kind string) string { return "kydrive-vault-" + kind + ":" + user + ":" + vaultID }
	recorded := 0
	count, ok, err := storage.Get(key("cancelled-recorded"))
	if err == nil && ok {
		recorded, err = strconv.Atoi(string(count))
	}
	list, _, listErr := storage.Get(key("cancelled"))
	if err := errors.Join(err, listErr); err != nil {
		return err
	}
	cancelled, err := vaultclient.DecodeCancelled(vaultID, list, recorded)
	if err != nil {
		return err
	}
	for _, w := range cancelled.Writes {
		if slices.Contains(w.Records, record) {
			return errResent
		}
	}
	return nil
}

// intentCreate makes the write intent for one feed entry on the confirmed tree (§4.4 step 2):
// its ID, the base head B, the entry's record and the head H it produces. The page stores the
// intent under key before it sends the write with header; nothing is made while any intent
// of the vault is still stored (the hold).
func (b *browser) intentCreate(input json.RawMessage) (any, error) {
	var in struct {
		Vault    string
		Op       *vault.Deletion
		Revision *vault.Revision
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	e := vault.FeedEntry{Op: in.Op, Revision: in.Revision}
	if b.tree == nil || !b.tree.Confirmed() || in.Vault != b.treeVault || !e.Valid() {
		return nil, errors.New("Open the encrypted workspace first")
	}
	membership, ok := b.vault.Head()
	if !ok {
		return nil, errors.New("Open the encrypted workspace first")
	}
	storage, err := newBrowserStorage()
	if err != nil {
		return nil, err
	}
	prefix := "kydrive-vault-intent:" + b.account.User + ":" + in.Vault + ":"
	if held, err := storage.Keys(prefix); err != nil || len(held) != 0 {
		return nil, errors.Join(errors.New("An earlier change is still being checked. Try again shortly."), err)
	}
	if err := neverCancelled(storage, b.account.User, in.Vault, e.Record()); err != nil {
		return nil, err
	}
	base, err := b.vault.FeedHead(b.tree)
	if err != nil {
		return nil, err
	}
	link, epoch := vault.FeedLink(membership.Log, b.tree.Epoch(), base, e)
	id, err := vaultclient.NewIntentID(time.Now())
	if err != nil {
		return nil, err
	}
	intent := vaultclient.WriteIntent{ID: id, Vault: in.Vault, Base: base, Records: []string{e.Record()},
		Head: vault.Head{Log: vault.FeedLog(membership.Log, epoch), Sequence: link.Sequence, Hash: link.Hash()}}
	header, _ := json.Marshal(map[string]any{"id": id, "base": base})
	return map[string]any{"id": id, "key": prefix + id, "intent": string(intent.Encode()),
		"header": base64.RawURLEncoding.EncodeToString(header)}, nil
}

// seenSign signs a KyIdentity seen-heads request with this browser's device key
// (KyIdentity docs/SEEN-HEADS.md, request authentication): P-256 over SHA-256 of
// kyidentity-seen-heads-request-v1|origin|method|URI|date|nonce|If-Match or -|SHA-256(body)|SHA-256(token).
// The token stays at KyDrive, which relays the request; the page has only its hex SHA-256.
func (b *browser) seenSign(input json.RawMessage) (any, error) {
	var in struct {
		Origin, Method, Path, IfMatch, TokenSHA256 string
		Body                                       []byte
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	if sum, err := hex.DecodeString(in.TokenSHA256); err != nil || len(sum) != sha256.Size || hex.EncodeToString(sum) != in.TokenSHA256 {
		return nil, errors.New("Invalid record request")
	}
	if b.device == nil {
		return nil, errors.New("Link this browser first")
	}
	if in.IfMatch == "" {
		in.IfMatch = "-"
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	date := strconv.FormatInt(time.Now().UnixMilli(), 10)
	fields := []string{in.Origin, in.Method, in.Path, date, base64.RawURLEncoding.EncodeToString(nonce), in.IfMatch, hexSum([]byte(in.Body)), in.TokenSHA256}
	for _, f := range fields {
		if f == "" || strings.ContainsAny(f, "|\r\n") {
			return nil, errors.New("Invalid record request")
		}
	}
	digest := sha256.Sum256([]byte("kyidentity-seen-heads-request-v1|" + strings.Join(fields, "|")))
	signature, err := ecdsa.SignASN1(rand.Reader, b.device, digest[:])
	if err != nil {
		return nil, err
	}
	spki, err := x509.MarshalPKIXPublicKey(&b.device.PublicKey)
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"KyIdentity-Device-Key": base64.StdEncoding.EncodeToString(spki),
		"KyIdentity-Date":       date,
		"KyIdentity-Nonce":      fields[4],
		"KyIdentity-Signature":  base64.StdEncoding.EncodeToString(signature),
	}, nil
}

// seenOp signs a record operation with the account's record key, its vault signing key, under
// kydrive-seen-heads-op-v1: the domain, the operation, origin, sub, generation and its fields,
// joined by "|". Only append, pin and reset are signed here: four fields each for append and
// pin, or five for an append claiming KyIdentity's cancellation reserve, whose fifth is the tier
// (evidence or hold). A reset takes no fields: its one field is this key's own fingerprint
// (vaultclient.SeenResetOp), so the page can sign only the record reset that keeps this key,
// which KyIdentity's reset page submits under the owner's own session and step-up. It returns
// the key too, which the first append offers as record_key.
func (b *browser) seenOp(input json.RawMessage) (any, error) {
	var in struct {
		Op, Origin, Sub string
		Generation      int64
		Fields          []string
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return nil, err
	}
	if b.identity == nil {
		return nil, errors.New("Unlock your vault key first")
	}
	if in.Op == "reset" {
		if len(in.Fields) != 0 {
			return nil, errors.New("Invalid record operation")
		}
		key, sig, err := vaultclient.SeenResetOp(b.identity, in.Origin, in.Sub, in.Generation)
		if err != nil {
			return nil, err
		}
		return map[string]string{"signature": base64.StdEncoding.EncodeToString(sig), "record_key": base64.StdEncoding.EncodeToString(key)}, nil
	}
	reserve := in.Op == "append" && len(in.Fields) == 5 && (in.Fields[4] == vaulttest.ReserveEvidence || in.Fields[4] == vaulttest.ReserveHold)
	if in.Op != "append" && in.Op != "pin" || len(in.Fields) != 4 && !reserve || in.Generation < 0 {
		return nil, errors.New("Invalid record operation")
	}
	const domain = "kydrive-seen-heads-op-v1"
	parts := append([]string{domain, in.Op, in.Origin, in.Sub, strconv.FormatInt(in.Generation, 10)}, in.Fields...)
	for _, p := range parts {
		if p == "" || strings.ContainsAny(p, "|\r\n") {
			return nil, errors.New("Invalid record operation")
		}
	}
	_, ml, ed := b.identity.Secrets()
	key, err := hybridsig.FromSeeds(ml, ed)
	if err != nil {
		return nil, err
	}
	sig, err := key.Sign(domain, []byte(strings.Join(parts, "|")))
	if err != nil {
		return nil, err
	}
	return map[string]string{"signature": base64.StdEncoding.EncodeToString(sig), "record_key": base64.StdEncoding.EncodeToString(key.Public().Bytes())}, nil
}

func hexSum(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// registerAsync installs kyDriveVaultAsync(action, json, transport): a promise of the same
// {value} or {error} JSON kyDriveVault returns.
func registerAsync(b *browser) {
	js.Global().Set("kyDriveVaultAsync", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) != 3 || args[0].Type() != js.TypeString || args[1].Type() != js.TypeString || args[2].Type() != js.TypeObject {
			return js.Global().Get("Promise").Call("reject", js.Global().Get("Error").New("Invalid vault call"))
		}
		action, input, t := args[0].String(), json.RawMessage(args[1].String()), args[2]
		var executor js.Func
		executor = js.FuncOf(func(_ js.Value, p []js.Value) any {
			resolve := p[0]
			go func() {
				var value any
				var err error
				func() {
					defer func() {
						if r := recover(); r != nil {
							err = fmt.Errorf("The vault check failed: %v", r)
						}
					}()
					value, err = b.invokeAsync(action, input, t)
				}()
				resolve.Invoke(envelope(value, err))
			}()
			return nil
		})
		defer executor.Release()
		return js.Global().Get("Promise").New(executor)
	}))
}
