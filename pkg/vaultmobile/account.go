// Package vaultmobile is the vault client for phones, built with gomobile. Go does every check and
// all decryption; the app stores what it is given, sends requests and shows the answers. Exported
// functions keep to the types gomobile can bind, with JSON for the rest.
package vaultmobile

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"weak"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
)

var errClosed = errors.New("The account is closed")

// caught turns a panic into err: a server's answer must not end the app.
func caught(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("The vault check failed: %v", r)
	}
}

// identity is what the app seals with its own key: the account's vault identity.
type identity struct {
	Org       string `json:"org"`
	User      string `json:"user"`
	Recipient string `json:"recipient"`
	ML        []byte `json:"ml"`
	Ed        []byte `json:"ed"`
}

// restoreIdentity opens the account's recovery copy (GET /api/vault-recovery) with the recovery key and
// returns the identity for the app to seal. It refuses a copy of another account, and an
// identity that is not the enrolled one (fingerprint, from GET /api/vault-keys).
func restoreIdentity(org, user, recovery string, upload []byte, fingerprint string) (_ []byte, err error) {
	defer caught(&err)
	var up vaultclient.RecoveryUpload
	if json.Unmarshal(upload, &up) != nil {
		return nil, errors.New("Invalid recovery copy")
	}
	if up.Record.Org != org || up.Record.User != user {
		return nil, errors.New("This recovery copy belongs to another account")
	}
	key, err := vaultclient.ParseRecoveryKey(recovery)
	if err != nil {
		return nil, err
	}
	id, err := vaultclient.OpenRecovery(up, key)
	if err != nil {
		return nil, err
	}
	if fingerprint == "" || id.PublicKey().Fingerprint() != fingerprint {
		return nil, errors.New("The recovery copy does not hold this account's enrolled key")
	}
	recipient, ml, ed := id.Secrets()
	defer clear(ml)
	defer clear(ed)
	return json.Marshal(identity{org, user, recipient, ml, ed})
}

// Account is one signed-in account with its vault identity in memory.
type Account struct {
	id     identity
	floors *floors
	closed atomic.Bool

	use     sync.Mutex            // guards the fields below, and id's secrets against Close
	running int                   // operations that may still read them
	vaults  []weak.Pointer[Vault] // those the app may still hold
	files   map[*File]struct{}    // open ones

	ops       sync.Mutex // one Client.Check or change of the floors at a time, whatever the Client
	reporting sync.Mutex // one Client.Report at a time
	mu        sync.Mutex // one check at a time
	witnessed int64      // the newest checkpoint date accepted (vaultclient.Session.Witnessed)
}

// OpenAccount opens the identity SignIn.Identity returned, over the account's floors.
func OpenAccount(sealed []byte, store Floors) (_ *Account, err error) {
	defer caught(&err)
	a := &Account{}
	if json.Unmarshal(sealed, &a.id) != nil || a.id.Org == "" || a.id.User == "" || store == nil {
		return nil, errors.New("Invalid vault identity")
	}
	if _, err := a.secrets().Identity(); err != nil {
		return nil, err
	}
	if a.floors, err = openFloors(store, a.id.Org, a.id.User); err != nil {
		return nil, err
	}
	return a, nil
}

// Close ends the account with every Vault and File of it, whoever still holds them. Its identity is cleared
// and each Vault lets go of its keys at once, or when what is running ends. Each File is closed: Close waits for a
// Read that is running, also when another Close came first, and for nothing else. The keys of a Vault or File can't be overwritten, only released.
func (a *Account) Close() {
	a.use.Lock()
	a.closed.Store(true)
	a.forget()
	for _, p := range a.vaults {
		if v := p.Value(); v != nil {
			v.opened.Store(nil)
		}
	}
	a.vaults = nil
	files := slices.Collect(maps.Keys(a.files))
	a.use.Unlock()
	for _, f := range files {
		f.Close()
	}
}

// issue is the Vault of what a check opened, unless the account closed meanwhile.
func (a *Account) issue(o *opened) (*Vault, error) {
	v := &Vault{account: a}
	a.use.Lock()
	defer a.use.Unlock()
	if a.closed.Load() {
		return nil, errClosed
	}
	v.opened.Store(o)
	a.vaults = append(slices.DeleteFunc(a.vaults, func(p weak.Pointer[Vault]) bool { return p.Value() == nil }), weak.Make(v))
	return v, nil
}

// keep notes an open file for Close, unless the account closed meanwhile.
func (a *Account) keep(f *File) error {
	a.use.Lock()
	defer a.use.Unlock()
	if a.closed.Load() {
		return errClosed
	}
	if a.files == nil {
		a.files = map[*File]struct{}{}
	}
	a.files[f] = struct{}{}
	return nil
}

func (a *Account) drop(f *File) {
	a.use.Lock()
	defer a.use.Unlock()
	delete(a.files, f)
}

// begin holds the identity for one operation, which calls end.
func (a *Account) begin() error {
	a.use.Lock()
	defer a.use.Unlock()
	if a.closed.Load() {
		return errClosed
	}
	a.running++
	return nil
}

func (a *Account) end() {
	a.use.Lock()
	defer a.use.Unlock()
	a.running--
	a.forget()
}

func (a *Account) forget() {
	if a.closed.Load() && a.running == 0 {
		clear(a.id.ML)
		clear(a.id.Ed)
		a.id.Recipient, a.id.ML, a.id.Ed = "", nil, nil
	}
}

func (a *Account) secrets() vaulttest.Secrets {
	return vaulttest.Secrets{Recipient: a.id.Recipient, ML: a.id.ML, Ed: a.id.Ed}
}

// Outcome is what one check of a workspace found. Its Session and Tree are always nil.
type Outcome struct {
	vaulttest.Result
	// Acknowledge is the restart the person is asked about when Code is AckRequired.
	Acknowledge *vault.FeedRestart `json:"acknowledge,omitempty"`
	// Change is the member the person is asked about when Code is key_changed.
	Change *KeyChange `json:"change,omitempty"`
	// Full says whose record space is used up: account, org or instance.
	Full string `json:"full,omitempty"`
	// Wipe is set when Code is device_revoked and the person asked for this phone's files to go too.
	// Without it the app keeps the files the person saved.
	Wipe bool `json:"wipe,omitempty"`
}

// check runs every check of one workspace. The Vault is nil unless the check showed a head: nothing
// is listed or opened from anything else.
func (a *Account) check(c vaulttest.Config, t vaulttest.Transport, acks []string) (_ Outcome, _ *Vault, err error) {
	defer caught(&err)
	if err := a.begin(); err != nil {
		return Outcome{}, nil, err
	}
	defer a.end()
	a.mu.Lock()
	defer a.mu.Unlock()
	if !vault.ID(c.Device) || !vault.ID(c.Invite.Vault) {
		return Outcome{}, nil, errors.New("Invalid vault device configuration")
	}
	c.Org, c.User, c.Identity = a.id.Org, a.id.User, a.secrets()
	r := vaulttest.NewReference(c, a.floors)
	r.Witnessed = a.witnessed
	defer func() { a.witnessed = max(a.witnessed, r.Witnessed) }()
	res, err := r.OpenAcknowledging(t, acks)
	if err != nil {
		return Outcome{}, nil, err
	}
	if a.closed.Load() {
		return Outcome{}, nil, errClosed
	}
	// The app may hold the outcome for longer than the account: the keys go into the Vault only.
	o := &opened{session: res.Session, tree: res.Tree}
	if tr, ok := t.(*transport); ok && tr.members != nil {
		o.members = *tr.members
	}
	res.Session, res.Tree = nil, nil
	out := Outcome{Result: res}
	if res.Code == vaulttest.AckRequired && o.tree != nil {
		if restart, ok := vaulttest.RestartByLink(o.session, o.tree, res.Ack); ok {
			out.Acknowledge = &restart
		}
	}
	if res.Shown == nil || o.tree == nil || !o.tree.Confirmed() {
		return out, nil, nil
	}
	v, err := a.issue(o)
	if err != nil {
		return Outcome{}, nil, err
	}
	return out, v, nil
}
