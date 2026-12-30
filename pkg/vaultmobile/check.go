package vaultmobile

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
)

// Codes of an Outcome besides vaulttest's and those of an ended link (host.go).
const (
	codeNotListed      = "not_listed"        // the workspace is not shared with the account any more
	codeRestoreClosed  = "restore_closed"    // closed until a manager settles a restore
	codeKeyLost        = "key_lost"          // the server has no key of a member
	codeMembersChanged = "members_changed"   // the members kept changing during the check
	codeFounderChanged = "founder_changed"   // not the workspace this phone first opened
	codeKeyChanged     = "key_changed"       // a member has another key than this phone knows (Outcome.Change)
	codeSignInAgain    = "sign_in_again"     // KyDrive or the record needs a new sign-in
	codeBusy           = "busy"              // the workspace kept moving; try again
	codeNotOwn         = "not_own_workspace" // CheckOwn: somebody else signed the first record
	codeOwnKeyUnproven = "own_key_unproven"  // CheckOwn: an earlier key signed it, and no recovery chain leads from it to this phone's
)

// shownCodes are the codes that come with a workspace to show, all but OK with a warning.
var shownCodes = []string{vaulttest.OK, vaulttest.TooManyCancelled, vaulttest.AccountTooManyCancelled, vaulttest.RecordFull, vaulttest.VaultHeld}

// openCodes say that a check could not finish. Every other code but the shown ones is a refusal, which
// a wrong clock or a sign-in that is over does not hide.
var openCodes = []string{vaulttest.Unrecorded, vaulttest.Behind, vaulttest.SeenBehind, vaulttest.Clock, vaulttest.AckRequired, codeSignInAgain, codeMembersChanged, codeBusy}

var refusals = []struct {
	err  error
	code string
}{
	{errNotListed, codeNotListed}, {errRestoreClosed, codeRestoreClosed}, {errKeyLost, codeKeyLost},
	{errMembersMoved, codeMembersChanged}, {errRestoreMoved, codeBusy},
}

// KeyChange is a member whose key is not the one this phone knows.
type KeyChange struct {
	User  string `json:"user"`
	Known string `json:"known"`
	Now   string `json:"now"`
}

// Trust is what the app is built with for its server. None of it comes from a server.
type Trust struct {
	IdentityOrigin string   `json:"identity_origin"`
	WitnessKey     string   `json:"witness_key"`
	SeenWitnessKey string   `json:"seen_witness_key"`
	Deployment     string   `json:"deployment"`
	NoticeKeys     []string `json:"notice_keys"`
	// NoSeenWitness says that the deployment has no witness of the account records. Without it an
	// empty SeenWitnessKey is an error.
	NoSeenWitness bool `json:"no_seen_witness,omitempty"`
}

// Client checks an account's workspaces at one server.
type Client struct {
	account *Account
	host    Host
	trust   Trust
	device  string
	sleep   func(time.Duration)
	now     func() time.Time

	token seenToken // guarded by account.ops

	last       sync.Mutex // guards generation
	generation *int64     // the record key's, as the last shown check read it
}

// NewClient is the account's client. trust is a Trust as JSON; device is this phone's lasting ID in the
// account's record, a UUID the app keeps when it signs out or erases.
func NewClient(account *Account, host Host, trust []byte, device string) (_ *Client, err error) {
	defer caught(&err)
	c := &Client{account: account, host: host, device: device, sleep: time.Sleep, now: time.Now}
	if account == nil || host == nil || json.Unmarshal(trust, &c.trust) != nil || !vault.ID(device) {
		return nil, errors.New("Invalid vault client configuration")
	}
	keys := append([]string{c.trust.WitnessKey}, c.trust.NoticeKeys...)
	if c.trust.NoSeenWitness != (c.trust.SeenWitnessKey == "") {
		return nil, errors.New("Invalid vault client configuration")
	}
	if !c.trust.NoSeenWitness {
		keys = append(keys, c.trust.SeenWitnessKey)
	}
	for _, k := range keys {
		if _, err := vault.ParsePublicKey(k); err != nil {
			return nil, errors.New("Invalid vault client configuration")
		}
	}
	if !httpsOrigin(c.trust.IdentityOrigin) {
		return nil, errors.New("Invalid vault client configuration")
	}
	return c, nil
}

// Checked is the result of one Check.
type Checked struct {
	outcome Outcome
	vault   *Vault
}

// Outcome is the Outcome as JSON.
func (c *Checked) Outcome() ([]byte, error) { return json.Marshal(c.outcome) }

// Vault is the workspace to show, nil unless the check passed.
func (c *Checked) Vault() *Vault { return c.vault }

func (c *Client) requests() *client {
	return &client{host: c.host, sleep: c.sleep, closed: c.account.closed.Load, now: c.now}
}

// Names in the floors besides the device's own (vaulttest.Reference).
func (c *Client) founderName(id string) string { return "kydrive-mobile-founder:" + id }
func (c *Client) keyName(user string) string   { return "kydrive-mobile-key:" + user }
func (c *Client) reducedName(id string) string { return "kydrive-mobile-reduced:" + id }
func (c *Client) ownName() string              { return "kydrive-mobile-own" }
func (c *Client) askedName(id string) string   { return "kydrive-mobile-asked:" + id }
func (c *Client) counterName() string          { return "kydrive-mobile-pin-counter" }

// Check reads a workspace from the server and verifies all of it. kind is what the list showed it as
// ("workspace" or "people"): one served as the other is refused. acks is a JSON list of the restarts
// (Outcome.Ack) the person agreed to open past. An error means the check could not be made; it proves nothing
// about the workspace or the link. Only device_revoked says that the link is over; device_wipe_pending says
// that KyDrive is still deciding, and the app deletes nothing for it.
func (c *Client) Check(id, kind string, acks []byte) (_ *Checked, err error) {
	defer caught(&err)
	return c.check(id, vaultclient.Kind(kind), false, acks)
}

// CheckOwn is Check for the workspace the server calls the account's own ("My files"). It is refused unless
// this account signed its first record, with the key this phone holds or an earlier one from which a verified
// recovery chain leads to it. The record names the organisation, the vault and its kind, not which workspace
// the vault belongs to: another workspace this person founded would pass. So it is Outcome.Reduced until
// ConfirmReduced, also when the account's record or this phone knows the vault already: the person says whether
// these are their files. Only then are its founder and members' keys held to.
func (c *Client) CheckOwn(id string, acks []byte) (_ *Checked, err error) {
	defer caught(&err)
	return c.check(id, vault.Workspace, true, acks)
}

func (c *Client) check(id string, kind vaultclient.Kind, own bool, acks []byte) (*Checked, error) {
	if err := c.account.begin(); err != nil {
		return nil, err
	}
	defer c.account.end()
	c.account.ops.Lock()
	defer c.account.ops.Unlock()
	var hashes []string
	if len(acks) > 0 && json.Unmarshal(acks, &hashes) != nil || !vault.ID(id) || !kind.Valid() {
		return nil, errors.New("Invalid vault check")
	}
	requests := c.requests()
	out, v, err := c.settled(requests, id, kind, own, hashes)
	if c.account.closed.Load() {
		return nil, errClosed
	}
	if err != nil {
		for _, r := range refusals {
			if errors.Is(err, r.err) {
				out, v, err = Outcome{Result: vaulttest.Result{Code: r.code}}, nil, nil
				break
			}
		}
	}
	if e := requests.ended; e != nil && (err != nil || e.outranks(out.Code)) {
		ended := Outcome{Result: vaulttest.Result{Code: e.Code}}
		if e.Code == codeDeviceRevoked {
			ok, wipe, err := requests.revoked()
			if err != nil {
				return nil, err
			}
			if !ok {
				return nil, errors.New("KyDrive's answers about this phone's link differ")
			}
			ended.Wipe = wipe
		}
		return &Checked{outcome: ended}, nil
	}
	if err != nil {
		return nil, err
	}
	return requests.checked(out, v)
}

// outranks tells whether an answer that ends every request is the outcome instead of what the check found. A
// wrong clock and a sign-in that is over pass, so they don't hide that the workspace is refused.
func (e *answerError) outranks(found string) bool {
	passes := e.Code == codeDeviceClock || e.Code == codeSignInAgain
	return !passes || slices.Contains(shownCodes, found) || slices.Contains(openCodes, found)
}

// checked is the check's result, if it came in time. The account's record takes a missing answer for a server
// that is down, and verifying takes time too. A refusal stands however late it was reached.
func (c *client) checked(out Outcome, v *Vault) (*Checked, error) {
	if slices.Contains(shownCodes, out.Code) || slices.Contains(openCodes, out.Code) {
		if err := c.late(); err != nil {
			return nil, err
		}
	}
	return &Checked{out, v}, nil
}

// settled runs the check over the floors as they are stored now, and again when another Account over the
// same store changed them meanwhile: its floors may be higher than those the check compared with.
func (c *Client) settled(requests *client, id string, kind vaultclient.Kind, own bool, acks []string) (Outcome, *Vault, error) {
	for range 3 {
		if err := c.account.floors.refresh(); err != nil {
			return Outcome{}, nil, err
		}
		out, v, err := c.run(requests, id, kind, own, acks)
		if requests.ended != nil {
			return out, v, err
		}
		same, floorsErr := c.account.floors.current()
		if floorsErr != nil {
			return Outcome{}, nil, floorsErr
		}
		if same {
			return out, v, err
		}
	}
	return Outcome{Result: vaulttest.Result{Code: codeBusy}}, nil, nil
}

// run repeats the check while what it compares moves.
func (c *Client) run(requests *client, id string, kind vaultclient.Kind, own bool, acks []string) (Outcome, *Vault, error) {
	first, err := c.markFirst(id)
	if err != nil {
		return Outcome{}, nil, err
	}
	ask := false
	if own {
		confirmed, _, err := c.account.floors.Get(c.ownName())
		if err != nil {
			return Outcome{}, nil, err
		}
		ask = string(confirmed) != id
	}
	var h *history
	members, behind, moved := 0, 0, 0
	for {
		if h == nil {
			if h, err = requests.history(id); err != nil {
				return Outcome{}, nil, err
			}
		}
		rec, err := c.record(requests)
		if err != nil {
			return Outcome{}, nil, err
		}
		t := newTransport(requests, rec, id, h)
		out, v, pins, err := c.once(t, kind, own, acks)
		switch {
		case errors.Is(err, errMembersMoved) && members < 2:
			members++
			h = nil
			continue
		case errors.Is(err, errRestoreMoved) && moved < 4:
			moved++
			continue
		case err != nil:
			return Outcome{}, nil, err
		case out.Code == vaulttest.Behind && behind < 2:
			behind++ // perhaps another device's write
			continue
		case v == nil:
			if rec.signInAgain && (out.Code == vaulttest.Unrecorded || out.Code == vaulttest.SeenBehind) {
				out.Code = codeSignInAgain
			}
			out.Full = rec.full
			return out, nil, nil
		}
		out.Reduced = out.Reduced || ask
		still, err := t.unmoved(v, *out.Shown)
		if err != nil {
			return Outcome{}, nil, err
		}
		if !still {
			if out.Reduced {
				if err := c.account.floors.Update(map[string][]byte{c.reducedName(id): []byte("reduced")}, nil); err != nil {
					return Outcome{}, nil, err
				}
			}
			if moved++; moved > 4 {
				return Outcome{Result: vaulttest.Result{Code: codeBusy}}, nil, nil
			}
			h = nil // the members may be what moved
			continue
		}
		if ask {
			// The pins wait for the person's word (ConfirmReduced).
			asked, err := json.Marshal(pins)
			if err != nil {
				return Outcome{}, nil, err
			}
			pins = map[string][]byte{c.askedName(id): asked}
		}
		if out.Reduced, err = c.settleMark(id, first, out.Reduced, pins); err != nil {
			return Outcome{}, nil, err
		}
		out.Full, out.Held = rec.full, out.Held || rec.signInAgain
		if !rec.signInAgain {
			c.last.Lock()
			c.generation = &rec.generation
			c.last.Unlock()
		}
		return out, v, nil
	}
}

func (c *Client) record(requests *client) (*record, error) {
	id, err := c.account.secrets().Identity()
	if err != nil {
		return nil, err
	}
	r := &record{c: requests, origin: c.trust.IdentityOrigin, id: id, token: &c.token}
	if !c.trust.NoSeenWitness {
		r.witness = &witness{c: requests, route: "/api/vault-seen-witness/"}
	}
	return r, nil
}

// once is one run of the device. pins are the founder and members to remember once the result is shown.
func (c *Client) once(t *transport, kind vaultclient.Kind, own bool, acks []string) (Outcome, *Vault, map[string][]byte, error) {
	h, stop := t.history, func(code string) (Outcome, *Vault, map[string][]byte, error) {
		return Outcome{Result: vaulttest.Result{Code: code}}, nil, nil, nil
	}
	// Who founded a workspace and which key a member has is trusted as first seen, and held to since.
	founder, err := h.founder()
	if err != nil {
		return stop(vaulttest.Refused)
	}
	data, err := json.Marshal(founder)
	if err != nil {
		return Outcome{}, nil, nil, err
	}
	pins := map[string][]byte{}
	if known, ok, err := c.account.floors.Get(c.founderName(t.vault)); err != nil {
		return Outcome{}, nil, nil, err
	} else if !ok {
		pins[c.founderName(t.vault)] = data
	} else if string(known) != string(data) {
		return stop(codeFounderChanged)
	}
	records, cp, err := t.Membership()
	if err != nil {
		return Outcome{}, nil, nil, err
	}
	config := vaulttest.Config{Device: c.device, Kind: kind, Invite: vaultclient.Invitation{Vault: t.vault, Owner: founder}, Keys: h.keys, Recovery: h.recovery,
		WitnessKey: c.trust.WitnessKey, SeenWitnessKey: c.trust.SeenWitnessKey, Deployment: c.trust.Deployment, NoticeKeys: c.trust.NoticeKeys}
	// The members' keys are compared in a history that verifies, before the device stores anything of it. The
	// device then verifies it again, with this phone's floors.
	session, err := vaultclient.NewSession(c.account.id.User, c.account.id.Org, t.id)
	if err != nil {
		return Outcome{}, nil, nil, err
	}
	if _, err := session.OpenHistory(vaultclient.HistoryInput{Kind: kind, Invite: config.Invite, Records: records, Keys: h.keys, Recovery: h.recovery,
		Checkpoint: cp, WitnessKey: config.WitnessKey, FirstOpen: true}); err != nil {
		return stop(vaulttest.Code(err))
	}
	if head, ok := session.Head(); !ok || head != h.head {
		return stop(vaulttest.Refused)
	}
	if own {
		if code, err := c.ownFounder(h, founder); err != nil || code != "" {
			return Outcome{Result: vaulttest.Result{Code: code}}, nil, nil, err
		}
	}
	for user, now := range h.members() {
		known, ok, err := c.account.floors.Get(c.keyName(user))
		if err != nil {
			return Outcome{}, nil, nil, err
		}
		if !ok {
			pins[c.keyName(user)] = []byte(now)
		} else if string(known) != now {
			return Outcome{Result: vaulttest.Result{Code: codeKeyChanged}, Change: &KeyChange{user, string(known), now}}, nil, nil, nil
		}
	}
	out, v, err := c.account.check(config, t, acks)
	return out, v, pins, err
}

// ownFounder is the code that refuses founder, who signed a history that verified, as this account; "" when it
// is. An earlier key counts only when the chain ends at the key this phone holds: that key signed the chain's
// last record, and each record holds the hash of the one before, so a server can't put a key of its own in front.
func (c *Client) ownFounder(h *history, founder vaultclient.MemberPin) (string, error) {
	if founder.User != c.account.id.User {
		return codeNotOwn, nil
	}
	id, err := c.account.secrets().Identity()
	if err != nil {
		return "", err
	}
	held := id.PublicKey().Fingerprint()
	if founder.Fingerprint == held {
		return "", nil
	}
	if last, err := vaultclient.VerifyRecoveryChain(h.recovery[founder.User], founder); err != nil || last.Fingerprint() != held {
		return codeOwnKeyUnproven, nil
	}
	return "", nil
}

// unmoved asks every witness again what the device compared, so that nothing is shown which was
// overtaken during the check.
func (t *transport) unmoved(v *Vault, shown vault.Head) (bool, error) {
	members, err := t.witness.known(t.history.head.Log)
	if err != nil {
		return false, err
	}
	if !sameCheckpoint(members, t.members) || !t.record.unmoved() {
		return false, nil
	}
	o := v.opened.Load()
	if o == nil {
		return false, errClosed
	}
	logs, err := o.session.FeedLogs(o.tree)
	if err != nil {
		return false, err
	}
	in := vaultclient.FeedCheck{Pin: &shown}
	for i, log := range logs {
		cp, err := t.witness.known(log)
		if err != nil {
			return false, err
		}
		if given, asked := t.given[log]; !asked || !sameCheckpoint(cp, given) {
			return false, nil
		}
		if i == len(logs)-1 {
			in.NextUnknown = cp == nil
		} else if cp != nil {
			in.Checkpoints = append(in.Checkpoints, *cp)
		}
	}
	_, err = o.session.CheckFeed(o.tree, in)
	return err == nil, err
}

// markFirst notes a workspace this phone has no floor of, before the device stores one: a first open that
// is cut short must not count as a full one later. It reports whether this is the first open.
func (c *Client) markFirst(id string) (bool, error) {
	f := c.account.floors
	if _, ok, err := f.Get("kydrive-vault-feed:" + c.account.id.User + ":" + id); err != nil || ok {
		return false, err
	}
	if _, ok, err := f.Get(c.reducedName(id)); err != nil || ok {
		return true, err
	}
	return true, f.Update(map[string][]byte{c.reducedName(id): []byte("first")}, nil)
}

// settleMark stores pins with the mark of a shown workspace, and reports whether the workspace was ever
// opened with less to compare than usual and not confirmed since.
func (c *Client) settleMark(id string, first, reduced bool, pins map[string][]byte) (bool, error) {
	name := c.reducedName(id)
	mark, ok, err := c.account.floors.Get(name)
	if err != nil {
		return false, err
	}
	var remove []string
	// A question of CheckOwn is not answered by the word about what Check showed since.
	if _, own := pins[c.askedName(id)]; !own {
		if _, asked, err := c.account.floors.Get(c.askedName(id)); err != nil {
			return false, err
		} else if asked {
			remove = append(remove, c.askedName(id))
		}
	}
	switch {
	case reduced:
		pins[name], ok = []byte("reduced"), true
	case ok && first && string(mark) == "first":
		remove, ok = append(remove, name), false
	}
	if len(pins) == 0 && len(remove) == 0 {
		return ok, nil
	}
	return ok, c.account.floors.Update(pins, remove)
}

// AcceptKey is the person's word that a member's new key is theirs (Outcome.Change).
func (c *Client) AcceptKey(user, fingerprint string) (err error) {
	defer caught(&err)
	if !vault.ValidUserID(user) || !vault.ValidDigest(fingerprint) {
		return errors.New("Invalid member key")
	}
	return c.change(func(f *floors) error {
		return f.Update(map[string][]byte{c.keyName(user): []byte(fingerprint)}, nil)
	})
}

// change makes one change to the floors as they are stored now, between checks.
func (c *Client) change(write func(*floors) error) error {
	if err := c.account.begin(); err != nil {
		return err
	}
	defer c.account.end()
	c.account.ops.Lock()
	defer c.account.ops.Unlock()
	f, err := c.account.floors, errFloorsMoved
	for try := 0; try < 3 && errors.Is(err, errFloorsMoved); try++ {
		if err = f.refresh(); err == nil {
			err = write(f)
		}
	}
	return err
}

// ConfirmReduced is the person's word that the workspace shows what they expect after Outcome.Reduced. After
// CheckOwn it says that these are the account's own files, and stores what that check held back.
func (c *Client) ConfirmReduced(id string) (err error) {
	defer caught(&err)
	return c.change(func(f *floors) error {
		asked, ok, err := f.Get(c.askedName(id))
		if err != nil {
			return err
		}
		if !ok {
			return f.Update(nil, []string{c.reducedName(id)})
		}
		var held map[string][]byte
		if err := json.Unmarshal(asked, &held); err != nil {
			return err
		}
		set := map[string][]byte{c.ownName(): []byte(id)}
		for name, value := range held {
			// What was stored meanwhile stays: the next check compares with it.
			if _, ok, err := f.Get(name); err != nil {
				return err
			} else if !ok {
				set[name] = value
			}
		}
		return f.Update(set, []string{c.askedName(id), c.reducedName(id)})
	})
}

// Recheck forgets this phone's place in the account's record, and no floor: the next Check reads the record
// from the start of its newest log.
func (c *Client) Recheck() (err error) {
	defer caught(&err)
	return c.change(func(f *floors) error {
		return vaulttest.NewReference(vaulttest.Config{User: c.account.id.User}, f).Recheck()
	})
}

// Report tells KyIdentity this phone's place in the account's record. The app calls it in the background
// after a Check that showed a workspace. An error means KyIdentity may not have it; the next Report says it
// again, and nothing else depends on it.
func (c *Client) Report() (err error) {
	defer caught(&err)
	if err := c.account.begin(); err != nil {
		return err
	}
	defer c.account.end()
	c.account.reporting.Lock()
	defer c.account.reporting.Unlock()
	c.last.Lock()
	generation := c.generation
	c.last.Unlock()
	if generation == nil {
		return nil
	}
	// The place and its counter are of one state, and stored first: KyIdentity takes only a higher counter.
	// When another Account wrote meanwhile this is an error, and the next Check reads the floors again.
	var pin *vaultclient.SeenPin
	var counter int64
	err = c.account.floors.change(func(values map[string][]byte) (map[string][]byte, []string, error) {
		data, ok := values["kydrive-vault-seen:"+c.account.id.User]
		if !ok {
			return nil, nil, nil
		}
		if err := json.Unmarshal(data, &pin); err != nil {
			return nil, nil, err
		}
		if stored, ok := values[c.counterName()]; ok {
			var err error
			if counter, err = strconv.ParseInt(string(stored), 10, 64); err != nil {
				return nil, nil, err
			}
		}
		counter++
		return map[string][]byte{c.counterName(): strconv.AppendInt(nil, counter, 10)}, nil, nil
	})
	if err != nil || pin == nil {
		return err
	}
	r, err := c.record(c.requests())
	if err != nil {
		return err
	}
	r.token, r.generation = &seenToken{}, *generation
	return r.report(c.device, counter, *pin)
}
