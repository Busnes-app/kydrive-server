// The trusted browser site uses the existing Go vault wire code and crypto.
package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"syscall/js"
	"time"

	"filippo.io/age"
	"github.com/Busnes-app/ky-primitives/kt"
	"github.com/Busnes-app/ky-primitives/xwing"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

type account struct {
	Token string `json:"token"`
	User  string `json:"user_id"`
	Org   string `json:"org_id"`
}

type browserIdentity struct {
	Account         account
	Device          []byte
	RecipientSecret string
	MLDSASeed       []byte
	EdSeed          []byte
}

type browser struct {
	account  account
	device   *ecdsa.PrivateKey
	identity *vaultclient.Identity
	vault    *vaultclient.Session
	tree     *vaultclient.Tree
	// treeVault is the vault tree is for.
	treeVault string
	streams   map[int]stream
	// busy: an async action (rollback_js.go) is running; generation moves whenever the vault
	// or tree is closed or replaced, so an async open that finishes after it installs nothing.
	busy       bool
	generation int
	// kept is the verified feed the last check left, for the next one to continue (treeKept,
	// rollbackOpen): of this account and one vault, in this page only.
	kept *vaultclient.Tree
	// released is a workspace open in its older state, to read only (released_js.go). It stands
	// apart from vault and tree: no other action reads it.
	released *vaultclient.Released
	// releasedRun moves whenever that is closed, so an open of it that finishes after it installs nothing.
	releasedRun int
}

// stream is a revision or public link sealer or opener behind a small-integer handle.
type stream interface {
	Write([]byte) ([]byte, error)
	Close()
}

const maxStreams = 8

type treeEntry struct {
	ID        string `json:"id"`
	Kind      string `json:"kind"`
	Parent    string `json:"parent"`
	State     string `json:"state"`
	Latest    int64  `json:"latest"`
	Size      *int64 `json:"size,omitempty"` // plaintext bytes of the latest version, when there is one
	Name      string `json:"name"`
	NameError bool   `json:"name_error,omitempty"`
}

type treeVersion struct {
	Number int64 `json:"number"`
	Size   int64 `json:"size"` // plaintext bytes
}

// errUnchecked: no check has passed since the tree was read, as when the connection was lost during
// one. That says nothing about the files, so it is not ErrFeedRolledBack, which only a check finds.
var errUnchecked = errors.New("This workspace is being checked, or its last check did not finish, so its files can't be listed right now. Refresh to try again.")

func (b *browser) invoke(action string, input json.RawMessage) (any, error) {
	switch action {
	case "createVault", "vaultKind", "verifyHistory", "openVault", "changeMembership", "sealRevision", "readRevision", "bindEditor", "openEditor", "refreshCheckpoint", "replay",
		"recoveryCreate", "treeReset", "treeKept", "treeVerify", "treeList", "treeVersions", "treeHolds", "treeHoldsOp", "treeName", "treeChange", "signRevision", "treeFeed", "treeFeedLog", "treeCheckFeed", "treeRestart", "sealBegin", "openBegin", "intentCreate", "localSeal", "localOpen", "createPeopleFolder", "renamePeopleFolder", "folderName", "releasedList", "releasedOpenBegin":
		if b.vault == nil {
			return nil, errors.New("Unlock your vault key first")
		}
	}
	switch action {
	case "device":
		device, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		spki, err := x509.MarshalPKIXPublicKey(&device.PublicKey)
		if err != nil {
			return nil, err
		}
		b.device = device
		return spki, nil
	case "link":
		var a account
		if err := json.Unmarshal(input, &a); err != nil || !validAccount(a) || b.device == nil {
			return nil, errors.New("Invalid browser approval")
		}
		b.account = a
		return a.User, nil
	case "sign":
		var request struct {
			Origin, Method, Path string
			Body                 []byte
			Headers              map[string]string
		}
		if err := json.Unmarshal(input, &request); err != nil {
			return nil, err
		}
		return b.requestHeaders(request.Origin, request.Method, request.Path, request.Body, request.Headers)
	case "createKey":
		var passphrase string
		if err := json.Unmarshal(input, &passphrase); err != nil {
			return nil, err
		}
		return b.createKey(passphrase)
	case "unlock":
		var in struct {
			Passphrase string
			Sealed     []byte
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.unlock(in.Passphrase, in.Sealed)
	case "keepKey":
		var in struct {
			Passphrase string
			Sealed     []byte
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.keepKey(in.Passphrase, in.Sealed)
	case "xwingGenerate":
		// The keyring handoff's ephemeral pair (ky-ui keyring XWingAdapter); the seed stays in the page for one sign-in.
		key, err := xwing.Generate()
		if err != nil {
			return nil, err
		}
		return struct{ Seed, PublicKey []byte }{key.Seed(), key.Public().Bytes()}, nil
	case "xwingOpen":
		var in struct{ Seed, Info, AAD, Packet []byte }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		key, err := xwing.FromSeed(in.Seed)
		if err != nil {
			return nil, err
		}
		return xwing.Open(key, in.Info, in.AAD, in.Packet)
	case "publicKey":
		if b.identity == nil {
			return nil, errors.New("Unlock your vault key first")
		}
		return b.identity.PublicKey(), nil
	case "createVault":
		// The page says which kind it makes; without one nothing is signed.
		var in struct{ Kind vault.Kind }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.vault.CreateVault(in.Kind)
	case "createPeopleFolder", "renamePeopleFolder":
		var in struct{ Name string }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if action == "renamePeopleFolder" {
			return b.vault.RenamePeopleFolder(in.Name)
		}
		record, name, err := b.vault.CreatePeopleFolder(in.Name)
		return map[string]any{"record": record, "name": name}, err
	case "folderName":
		var in struct {
			vaultclient.HistoryInput
			Name vault.FolderName
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.vault.FolderName(in.HistoryInput, in.Name)
	case "vaultKind":
		return b.vault.Kind(), nil
	case "identity":
		if b.identity == nil {
			return nil, errors.New("Unlock your vault key first")
		}
		return vaultclient.MemberPin{User: b.account.User, Fingerprint: b.identity.PublicKey().Fingerprint()}, nil
	case "safetyNumber":
		// ky-primitives' shared v1 safety number over two vault key fingerprints (hex), either order.
		var in struct{ A, B string }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		a, errA := hex.DecodeString(in.A)
		bb, errB := hex.DecodeString(in.B)
		if errA != nil || errB != nil {
			return nil, kt.ErrSafetyInput
		}
		s, err := kt.SafetyNumber("kydrive", a, bb)
		if err != nil {
			return nil, err
		}
		return s.Digits(), nil
	case "verifyHistory", "openVault":
		var in vaultclient.HistoryInput
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if action == "verifyHistory" {
			return b.vault.VerifyHistory(in)
		}
		return b.vault.OpenHistory(in)
	case "changeMembership":
		var in vaultclient.MembershipChange
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.vault.ChangeMembership(in)
	case "sealRevision":
		var in vaultclient.RevisionInput
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.vault.SealRevision(in)
	case "revisionPlaintextLimit":
		return vaultclient.RevisionPlaintextLimit, nil
	case "readRevision":
		var in vaultclient.RevisionRead
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.vault.ReadRevision(in)
	case "bindEditor":
		var in vaultclient.EditorInput
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.vault.BindEditor(in)
	case "openEditor":
		var in vaultclient.EditorOpen
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.vault.OpenEditor(in)
	case "refreshCheckpoint":
		var checkpoint vault.Checkpoint
		if err := json.Unmarshal(input, &checkpoint); err != nil {
			return nil, err
		}
		return nil, b.vault.RefreshCheckpoint(checkpoint)
	case "replay":
		var server vault.Head
		if err := json.Unmarshal(input, &server); err != nil {
			return nil, err
		}
		return b.vault.Replay(server)
	case "closeVault":
		// Keep names a vault that is opened again at once: the feed kept of it is continued, if its
		// members are the same then (Session.Continues), and not read again from the start.
		var in struct{ Keep string }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if b.vault != nil {
			b.vault.Close()
		}
		b.closeReleased()
		b.closeStreams()
		if b.tree = nil; in.Keep == "" || in.Keep != b.treeVault {
			b.treeVault, b.kept = "", nil
		}
		b.generation++
		return nil, nil
	case "lock":
		// Sign-out: forget the account, the device key, the identity and everything opened.
		if b.vault != nil {
			b.vault.Close()
		}
		b.closeReleased()
		b.closeStreams()
		*b = browser{generation: b.generation + 1}
		return nil, nil
	case "recoveryCreate":
		var in struct {
			Sealed []byte
			Rotate bool
		}
		if len(input) != 0 && json.Unmarshal(input, &in) != nil {
			return nil, errors.New("Invalid pending recovery")
		}
		return b.recoveryCreate(in.Sealed, in.Rotate)
	case "recoveryRestore":
		var in struct {
			Recovery, Passphrase string
			Upload               vaultclient.RecoveryUpload
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.restore(in.Recovery, in.Upload, in.Passphrase)
	case "treeReset":
		// Whole drops the feed the last check left too, after a refusal: the next one reads all of it.
		var in struct {
			Vault string
			Whole bool
		}
		if err := json.Unmarshal(input, &in); err != nil || !vaultclient.ValidID(in.Vault) {
			return nil, errors.New("Choose a vault")
		}
		if in.Whole {
			b.kept = nil
		}
		b.tree, b.treeVault = vaultclient.NewTree(in.Vault), in.Vault
		b.generation++
		return nil, nil
	case "treeKept":
		// Where the next check's feed read starts, so the page can ask early: null for the start.
		if !b.vault.Continues(b.kept) {
			return nil, nil
		}
		return feedFrom{b.kept.Resume(), b.kept.Lengths()}, nil
	case "treeVerify", "treeList", "treeVersions", "treeHolds", "treeHoldsOp", "treeName", "treeChange", "signRevision", "treeFeed", "treeFeedLog", "treeCheckFeed", "treeRestart":
		if b.tree == nil {
			return nil, errors.New("Reset the vault tree first")
		}
		// Nothing is shown from, or signed on, a tree whose feed CheckFeed has not accepted.
		if (action == "treeList" || action == "treeVersions" || action == "treeHolds" || action == "treeHoldsOp" || action == "treeName" || action == "treeChange" || action == "signRevision") && !b.tree.Confirmed() {
			return nil, errUnchecked
		}
		return b.treeAction(action, input)
	case "localSeal":
		var in struct{ Vault, Device, Note string }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.vault.SealLocal(in.Vault, in.Device, in.Note)
	case "localOpen":
		var in struct {
			Vault, Device string
			Sealed        []byte
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.vault.OpenLocal(in.Vault, in.Device, in.Sealed)
	case "sealBegin":
		var in vaultclient.RevisionInput
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.begin(func() (stream, error) { return b.vault.BeginSeal(in) })
	case "openBegin":
		var in vaultclient.RevisionRead
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		// Only the revision the verified tree records opens: an older, validly signed one
		// the server sends instead is a rollback.
		if b.tree == nil || !b.tree.Confirmed() {
			return nil, errors.New("Reset the vault tree first")
		}
		if v, ok := b.tree.Version(in.File, in.Number); !ok || !bytes.Equal(v.Unsigned(), in.Manifest.Unsigned()) {
			return nil, errors.New("The file revision does not match the verified tree")
		}
		return b.begin(func() (stream, error) { return b.vault.BeginOpen(in) })
	case "releasedList", "releasedOpenBegin", "releasedClose":
		return b.releasedAction(action, input)
	case "intentCreate":
		return b.intentCreate(input)
	case "seenLimits":
		return vaultclient.Limits(), nil
	case "seenSign":
		return b.seenSign(input)
	case "seenOp":
		return b.seenOp(input)
	case "linkSealBegin":
		// Public links need no account or vault: the share page has neither.
		var in struct{ Name string }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		var key string
		h, err := b.begin(func() (stream, error) {
			s, k, err := vaultclient.BeginLinkSeal(in.Name)
			key = k
			return s, err
		})
		if err != nil {
			return nil, err
		}
		return map[string]any{"handle": h, "key": key}, nil
	case "linkOpenBegin":
		var in struct{ Key string }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.begin(func() (stream, error) { return vaultclient.BeginLinkOpen(in.Key) })
	case "streamClose":
		// A caller abandoning a stream (a failed read or network error) frees its handle.
		var in struct{ Handle int }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if s := b.streams[in.Handle]; s != nil {
			s.Close()
			delete(b.streams, in.Handle)
		}
		return nil, nil
	case "sealEnd", "openEnd", "linkSealEnd", "linkOpenEnd":
		var in struct{ Handle int }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		s := b.streams[in.Handle]
		delete(b.streams, in.Handle)
		if streamAction(s, action) {
			switch s := s.(type) {
			case *vaultclient.RevisionSealer:
				sealed, err := s.End()
				if err != nil {
					return nil, err
				}
				return map[string]any{"manifest": sealed.Manifest, "tail": sealed.Body}, nil
			case *vaultclient.RevisionOpener:
				return s.End()
			case releasedOpener:
				return s.End()
			case *vaultclient.LinkSealer:
				tail, err := s.End()
				if err != nil {
					return nil, err
				}
				return map[string]any{"tail": tail}, nil
			case *vaultclient.LinkOpener:
				name, tail, err := s.End()
				if err != nil {
					return nil, err
				}
				return map[string]any{"name": name, "tail": tail}, nil
			}
		}
		if s != nil {
			s.Close()
		}
		return nil, errors.New("Invalid vault revision handle")
	default:
		return nil, errors.New("Invalid vault browser operation")
	}
}

func (b *browser) treeAction(action string, input json.RawMessage) (any, error) {
	switch action {
	case "treeVerify":
		var in struct{ Entries []vault.FeedEntry }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		if err := b.vault.VerifyFeed(b.tree, in.Entries); err != nil {
			return nil, err
		}
		return map[string]any{"head": b.tree.Head(), "cursor": b.tree.Cursor()}, nil
	case "treeFeed":
		head, err := b.vault.FeedHead(b.tree)
		if err != nil {
			return nil, err
		}
		logs, err := b.vault.FeedLogs(b.tree)
		return map[string]any{"head": head, "logs": logs, "epoch": b.tree.Epoch(), "epochs": b.tree.Epochs()}, err
	case "treeFeedLog":
		var in struct{ Epoch int64 }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.vault.FeedLog(in.Epoch)
	case "treeCheckFeed":
		var in vaultclient.FeedCheck
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.vault.CheckFeed(b.tree, in)
	case "treeRestart":
		var in struct {
			Checkpoint vault.Checkpoint
			Pin        *vault.Head
			Epoch      int64
		}
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		restart := vaultclient.RestartInput{Checkpoint: in.Checkpoint, FirstUnknown: in.Epoch}
		if in.Pin != nil {
			restart.Floors = []vault.Head{*in.Pin}
		}
		return b.vault.SignFeedRestart(b.tree, restart)
	case "treeHolds":
		var in vault.Revision
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		held, ok := b.tree.Version(in.File, in.Number)
		return ok && held.Digest == in.Digest, nil // the same encrypted file, however often it was signed
	case "signRevision":
		var in vault.Revision
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		signed, err := b.vault.SignRevision(b.tree, in)
		if errors.Is(err, vaultclient.ErrRekeyed) {
			return map[string]bool{"rekeyed": true}, nil // the page seals the file again
		}
		if err != nil {
			return nil, err
		}
		return map[string]any{"manifest": signed}, nil
	case "treeName": // an item deleted for good has its last one still; "" when none opens
		var in struct{ Item string }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		it, _ := b.tree.Known(in.Item)
		name, _ := b.vault.OpenName(it)
		return name, nil
	case "treeHoldsOp":
		var in vault.Deletion
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.tree.HoldsOp(in), nil
	case "treeVersions":
		var in struct{ File string }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		versions := []treeVersion{} // newest first
		for _, r := range slices.Backward(b.tree.Versions(in.File)) {
			versions = append(versions, treeVersion{r.Number, vaultclient.PlainSize(r.Size)})
		}
		return versions, nil
	case "treeList":
		var in struct{ Parent string }
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return listed(b.tree.Children(in.Parent), b.vault.OpenName, b.tree.Version), nil
	default:
		var in vaultclient.TreeChange
		if err := json.Unmarshal(input, &in); err != nil {
			return nil, err
		}
		return b.vault.SignTreeChange(b.tree, in)
	}
}

// listed is a folder's items for the page, by name.
func listed(children []vault.TreeItem, name func(vault.TreeItem) (string, error), version func(string, int64) (vault.Revision, bool)) []treeEntry {
	items := []treeEntry{}
	for _, it := range children {
		text, err := name(it)
		e := treeEntry{it.ID, it.Kind, it.Parent, it.State, it.Latest, nil, text, err != nil}
		if v, ok := version(it.ID, it.Latest); ok {
			e.Size = new(vaultclient.PlainSize(v.Size))
		}
		items = append(items, e)
	}
	slices.SortFunc(items, func(a, b treeEntry) int { return strings.Compare(a.Name+"\x00"+a.ID, b.Name+"\x00"+b.ID) })
	return items
}

// begin opens a stream under the lowest free handle.
func (b *browser) begin(open func() (stream, error)) (int, error) {
	if b.streams == nil {
		b.streams = map[int]stream{}
	}
	for h := 1; h <= maxStreams; h++ {
		if b.streams[h] == nil {
			s, err := open()
			if err != nil {
				return 0, err
			}
			b.streams[h] = s
			return h, nil
		}
	}
	return 0, errors.New("Too many vault transfers at once")
}

// write feeds a stream; an error frees its handle.
func (b *browser) write(action string, handle int, p []byte) ([]byte, error) {
	s := b.streams[handle]
	if !streamAction(s, action) {
		return nil, errors.New("Invalid vault revision handle")
	}
	out, err := s.Write(p)
	if err != nil {
		s.Close()
		delete(b.streams, handle)
	}
	return out, err
}

// streamAction reports whether action (a Write or End) belongs to the kind of stream s is.
func streamAction(s stream, action string) bool {
	var prefix string
	switch s.(type) {
	case *vaultclient.RevisionSealer:
		prefix = "seal"
	case *vaultclient.RevisionOpener, releasedOpener:
		prefix = "open"
	case *vaultclient.LinkSealer:
		prefix = "linkSeal"
	case *vaultclient.LinkOpener:
		prefix = "linkOpen"
	default:
		return false
	}
	return action == prefix+"Write" || action == prefix+"End"
}

func (b *browser) closeStreams() {
	for h, s := range b.streams {
		s.Close()
		delete(b.streams, h)
	}
}

func validAccount(a account) bool {
	return strings.HasPrefix(a.Token, "kyd_") && vault.ValidUserID(a.User) && vault.ID(a.Org)
}

// signedHeaders mirrors internal/api devicesig.go: the headers a handler acts on, in signing order.
var signedHeaders = []string{"content-range", "depth", "destination", "if", "if-match", "if-none-match", "kydrive-vault-intent", "lock-token", "overwrite", "timeout", "x-oc-mtime"}

// headerDigest is the hex SHA-256 of "name:value\n" for each signed header sent, in order.
func headerDigest(headers map[string]string) (string, error) {
	lower := make(map[string]string, len(headers))
	for name, value := range headers {
		name = strings.ToLower(name)
		if _, dup := lower[name]; dup || !slices.Contains(signedHeaders, name) {
			return "", errors.New("Invalid signed request header")
		}
		lower[name] = value
	}
	sum := sha256.New()
	for _, name := range signedHeaders {
		if value, ok := lower[name]; ok {
			io.WriteString(sum, name+":"+value+"\n")
		}
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func (b *browser) requestHeaders(origin, method, requestURI string, body []byte, headers map[string]string) (map[string]string, error) {
	if b.device == nil || !validAccount(b.account) {
		return nil, errors.New("Link this browser first")
	}
	date := strconv.FormatInt(time.Now().UnixMilli(), 10)
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	encodedNonce := base64.RawURLEncoding.EncodeToString(nonce)
	digest := vault.Digest(body)
	// The wire format signs the entire request URI, including any query, as sent.
	signedDigest, err := headerDigest(headers)
	if err != nil {
		return nil, err
	}
	message := strings.Join([]string{"kydrive-request-v1", origin, method, requestURI, date, encodedNonce, signedDigest, digest}, "|")
	signed := sha256.Sum256([]byte(message))
	signature, err := ecdsa.SignASN1(rand.Reader, b.device, signed[:])
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"Authorization":          "Bearer " + b.account.Token,
		"KyDrive-Date":           date,
		"KyDrive-Nonce":          encodedNonce,
		"KyDrive-Content-SHA256": digest,
		"KyDrive-Signature":      base64.StdEncoding.EncodeToString(signature),
	}, nil
}

// recoveryCreate makes a recovery key and its registration, sealed to the account's own key
// so a caller can keep it until the server acknowledges it. Given that sealed copy instead, it
// returns the same key and registration again: a lost reply must not orphan a committed key. With
// rotate it makes a new recovery key and the record that puts it in place of that one.
func (b *browser) recoveryCreate(pending []byte, rotate bool) (any, error) {
	type created struct {
		Recovery string                     `json:"recovery"`
		Upload   vaultclient.RecoveryUpload `json:"upload"`
		Sealed   []byte                     `json:"sealed"`
	}
	var out created
	if rotate && len(pending) == 0 {
		return nil, errors.New("Invalid pending recovery")
	}
	var old *vaultclient.RecoveryKey
	if len(pending) != 0 {
		opened, err := b.identity.Open(pending, 64<<10)
		if err != nil || json.Unmarshal(opened, &out) != nil || out.Upload.Record.User != b.account.User || out.Upload.Record.Org != b.account.Org {
			return nil, errors.New("Invalid pending recovery")
		}
		if old, err = vaultclient.ParseRecoveryKey(out.Recovery); err != nil {
			return nil, errors.New("Invalid pending recovery")
		}
		if !rotate {
			out.Sealed = pending
			return out, nil
		}
	}
	key, err := vaultclient.GenerateRecoveryKey()
	if err != nil {
		return nil, err
	}
	if rotate {
		out.Upload, err = vaultclient.RotateRecovery(out.Upload.Record, b.identity, old, key)
	} else {
		out.Upload, err = vaultclient.RegisterRecovery(b.account.Org, b.account.User, b.identity, key)
	}
	if err != nil {
		return nil, err
	}
	out.Recovery = key.String()
	plain, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	if out.Sealed, err = b.identity.Seal(plain); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *browser) createKey(passphrase string) ([]byte, error) {
	if b.device == nil || !validAccount(b.account) || b.identity != nil || len(passphrase) < 12 {
		return nil, errors.New("Link your browser and choose a passphrase of at least 12 characters")
	}
	identity, err := vaultclient.GenerateIdentity()
	if err != nil {
		return nil, err
	}
	return b.seal(identity, passphrase)
}

// restore opens the recovery copy on a newly linked browser and seals the identity like
// createKey.
func (b *browser) restore(text string, upload vaultclient.RecoveryUpload, passphrase string) ([]byte, error) {
	if b.device == nil || !validAccount(b.account) || b.identity != nil || len(passphrase) < 12 {
		return nil, errors.New("Link your browser and choose a passphrase of at least 12 characters")
	}
	if upload.Record.User != b.account.User || upload.Record.Org != b.account.Org {
		return nil, errors.New("This recovery copy belongs to another account")
	}
	key, err := vaultclient.ParseRecoveryKey(text)
	if err != nil {
		return nil, err
	}
	identity, err := vaultclient.OpenRecovery(upload, key)
	if err != nil {
		return nil, err
	}
	return b.seal(identity, passphrase)
}

// seal stores the identity, with the device key, under the passphrase and unlocks it.
func (b *browser) seal(identity *vaultclient.Identity, passphrase string) ([]byte, error) {
	session, err := vaultclient.NewSession(b.account.User, b.account.Org, identity)
	if err != nil {
		return nil, err
	}
	device, err := x509.MarshalPKCS8PrivateKey(b.device)
	if err != nil {
		return nil, err
	}
	secret, ml, ed := identity.Secrets()
	bundle, err := json.Marshal(browserIdentity{b.account, device, secret, ml, ed})
	if err != nil {
		return nil, err
	}
	recipient, err := age.NewScryptRecipient(passphrase)
	if err != nil {
		return nil, err
	}
	recipient.SetWorkFactor(17)
	sealed, err := encrypt(bundle, recipient)
	if err != nil {
		return nil, err
	}
	b.closeReleased()
	b.identity, b.vault, b.kept = identity, session, nil
	b.generation++
	return sealed, nil
}

// keepKey seals the identity of an earlier link's sealed key with the browser's new link: the
// server no longer knows the old one (a restore), and the account's key stays the same.
func (b *browser) keepKey(passphrase string, sealed []byte) ([]byte, error) {
	if b.device == nil || !validAccount(b.account) || b.identity != nil {
		return nil, errors.New("Link your browser first")
	}
	secret, key, err := openSealed(passphrase, sealed)
	if err != nil {
		return nil, err
	}
	if secret.Account.User != b.account.User || secret.Account.Org != b.account.Org {
		return nil, errors.New("This browser key belongs to another account")
	}
	return b.seal(key, passphrase)
}

// openSealed opens what seal stored.
func openSealed(passphrase string, sealed []byte) (browserIdentity, *vaultclient.Identity, error) {
	var secret browserIdentity
	identity, err := age.NewScryptIdentity(passphrase)
	if err != nil {
		return secret, nil, err
	}
	identity.SetMaxWorkFactor(17)
	opened, err := decrypt(sealed, identity, 16<<10)
	if err != nil {
		return secret, nil, errors.New("Could not unlock the browser vault key")
	}
	if err := json.Unmarshal(opened, &secret); err != nil || !validAccount(secret.Account) {
		return secret, nil, errors.New("Invalid browser vault key")
	}
	key, err := vaultclient.RestoreIdentity(secret.RecipientSecret, secret.MLDSASeed, secret.EdSeed)
	return secret, key, err
}

func (b *browser) unlock(passphrase string, sealed []byte) (string, error) {
	secret, key, err := openSealed(passphrase, sealed)
	if err != nil {
		return "", err
	}
	session, err := vaultclient.NewSession(secret.Account.User, secret.Account.Org, key)
	if err != nil {
		return "", err
	}
	parsed, err := x509.ParsePKCS8PrivateKey(secret.Device)
	device, ok := parsed.(*ecdsa.PrivateKey)
	if err != nil || !ok || device.Curve != elliptic.P256() {
		return "", errors.New("Invalid browser device key")
	}
	b.closeReleased()
	b.closeStreams()
	*b = browser{account: secret.Account, device: device, identity: key, vault: session, generation: b.generation + 1}
	return b.account.User, nil
}

func encrypt(data []byte, recipient age.Recipient) ([]byte, error) {
	var buffer bytes.Buffer
	w, err := age.Encrypt(&buffer, recipient)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(data); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}

func decrypt(data []byte, identity age.Identity, limit int64) ([]byte, error) {
	r, err := age.Decrypt(bytes.NewReader(data), identity)
	if err != nil {
		return nil, err
	}
	opened, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || int64(len(opened)) > limit {
		return nil, errors.New("Invalid encrypted vault data")
	}
	return opened, nil
}

// envelope is an action's answer to the page: {"value": ...} or {"error": "..."}, with "clock"
// when the device's clock is the reason (vaultclient.ErrClock).
func envelope(value any, err error) string {
	result := struct {
		Value any    `json:"value"`
		Error string `json:"error,omitempty"`
		Clock bool   `json:"clock,omitempty"`
	}{Value: value}
	if err != nil {
		result.Error, result.Clock = err.Error(), errors.Is(err, vaultclient.ErrClock)
	}
	body, _ := json.Marshal(result)
	return string(body)
}

func main() {
	register(&browser{})
	select {}
}

// register installs the JavaScript entry points.
func register(b *browser) {
	js.Global().Set("kyDriveVault", js.FuncOf(func(_ js.Value, args []js.Value) any {
		return envelope(b.invoke(args[0].String(), json.RawMessage(args[1].String())))
	}))
	registerAsync(b)
	registerStored(b)
	// kyDriveVaultBytes(action, handle, Uint8Array) carries stream bytes without JSON:
	// sealWrite and linkSealWrite return ciphertext, openWrite and linkOpenWrite plaintext,
	// as {bytes} or {error}.
	uint8Array := js.Global().Get("Uint8Array")
	js.Global().Set("kyDriveVaultBytes", js.FuncOf(func(_ js.Value, args []js.Value) any {
		if len(args) != 3 || args[0].Type() != js.TypeString || args[1].Type() != js.TypeNumber || !args[2].InstanceOf(uint8Array) {
			return map[string]any{"error": "Invalid vault transfer call"}
		}
		in := make([]byte, args[2].Length())
		js.CopyBytesToGo(in, args[2])
		out, err := b.write(args[0].String(), args[1].Int(), in)
		if err != nil {
			return map[string]any{"error": err.Error()}
		}
		array := uint8Array.New(len(out))
		js.CopyBytesToJS(array, out)
		return map[string]any{"bytes": array}
	}))
}
