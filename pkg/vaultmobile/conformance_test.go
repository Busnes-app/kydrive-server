package vaultmobile

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
)

// memory is the app's floors file.
type memory struct {
	data  []byte
	saves int
	fail  error
}

func (m *memory) Load() ([]byte, error) { return slices.Clone(m.data), m.fail }
func (m *memory) Save(data []byte) error {
	if m.fail != nil {
		return m.fail
	}
	m.data, m.saves = slices.Clone(data), m.saves+1
	return nil
}

// phone is the phone client as the conformance suite's Device: every open goes through Account.check,
// and what the suite seeds and compares is what the app's floors file holds.
type phone struct {
	cfg     vaulttest.Config
	store   *memory
	account *Account
}

func sealedIdentity(cfg vaulttest.Config) []byte {
	s := cfg.Identity
	data, _ := json.Marshal(identity{cfg.Org, cfg.User, s.Recipient, s.ML, s.Ed})
	return data
}

func newPhone(t *testing.T, cfg vaulttest.Config) *phone {
	t.Helper()
	p := &phone{cfg: cfg, store: &memory{}}
	if err := p.restart(); err != nil {
		t.Fatal(err)
	}
	return p
}

// restart is a new start of the app; the newest witness date it accepted is all that does not outlive one.
func (p *phone) restart() error {
	var witnessed int64
	if p.account != nil {
		witnessed = p.account.witnessed
	}
	a, err := OpenAccount(sealedIdentity(p.cfg), p.store)
	if err == nil {
		a.witnessed, p.account = witnessed, a
	}
	return err
}

func (p *phone) reference() *vaulttest.Reference {
	return vaulttest.NewReference(p.cfg, p.account.floors)
}

func (p *phone) Seed(s vaulttest.State) error {
	if err := p.reference().Seed(s); err != nil {
		return err
	}
	return p.restart()
}

func (p *phone) Snapshot() (vaulttest.State, error) {
	if err := p.restart(); err != nil {
		return vaulttest.State{}, err
	}
	return p.reference().Snapshot()
}

func (p *phone) NewIntentID(now time.Time) (string, error) { return vaultclient.NewIntentID(now) }
func (p *phone) Recheck() error                            { return p.reference().Recheck() }
func (p *phone) Restore(t vaulttest.Transport) (vaulttest.Result, error) {
	return p.reference().Restore(t)
}

func (p *phone) Open(t vaulttest.Transport, ack bool) (vaulttest.Result, error) {
	cfg := p.cfg
	cfg.Org, cfg.User, cfg.Identity = "", "", vaulttest.Secrets{} // the account's own
	saves := p.store.saves
	var acks []string
	out, v, err := p.account.check(cfg, t, nil)
	for err == nil && out.Code == vaulttest.AckRequired {
		if out.Acknowledge == nil {
			return out.Result, errors.New("a question without its restart")
		}
		if !ack || slices.Contains(acks, out.Ack) {
			break
		}
		if p.store.saves != saves {
			return out.Result, errors.New("a question stored something")
		}
		acks = append(acks, out.Ack)
		out, v, err = p.account.check(cfg, t, acks)
	}
	if err != nil {
		return out.Result, err
	}
	if out.Session != nil || out.Tree != nil {
		return out.Result, fmt.Errorf("%s: the outcome holds the keys", out.Code)
	}
	if (v != nil) != (out.Shown != nil) {
		return out.Result, fmt.Errorf("%s: a workspace %v, a head shown %v", out.Code, v != nil, out.Shown != nil)
	}
	if v != nil {
		err = p.lists(v, t)
	}
	return out.Result, err
}

// lists walks the whole workspace: every file's latest version is in its list of versions.
func (p *phone) lists(v *Vault, t vaulttest.Transport) error {
	for folders := []string{""}; len(folders) > 0; folders = folders[1:] {
		raw, err := v.List(folders[0])
		if err != nil {
			return err
		}
		var items []Item
		if err := json.Unmarshal(raw, &items); err != nil {
			return err
		}
		for _, it := range items {
			if it.NameError {
				return fmt.Errorf("the name of %s did not open", it.ID)
			}
			if it.Kind == vaultclient.FolderItem {
				folders = append(folders, it.ID)
				continue
			}
			raw, err := v.Versions(it.ID)
			if err != nil {
				return err
			}
			var versions []Version
			if err := json.Unmarshal(raw, &versions); err != nil {
				return err
			}
			if it.Latest > 0 && (len(versions) == 0 || versions[0].Number != it.Latest || it.Size == nil || *it.Size != versions[0].Size) {
				return fmt.Errorf("versions of %s: %s, latest %d", it.ID, raw, it.Latest)
			}
		}
	}
	return nil
}

func TestPhoneConformance(t *testing.T) {
	fixtures, err := vaulttest.Generate(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	vaulttest.Run(t, fixtures.Scenarios, func(t *testing.T, cfg vaulttest.Config) vaulttest.Device { return newPhone(t, cfg) })
}
