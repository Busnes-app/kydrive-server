package vaultmobile

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"sync"
)

// Floors is the app's store of one account's safety record: the newest heads this phone has seen, which
// a server may never go below. The app keeps it when it signs out or erases, and only one process uses it.
type Floors interface {
	// Load returns what Save last stored, by whichever Floors of the account, byte for byte, and nothing only
	// when Save was never called for the account. Anything it cannot read is an error: nothing would start
	// the record afresh.
	Load() ([]byte, error)
	// Save replaces the stored record, whole or not at all, and returns once it is durable.
	Save(data []byte) error
}

type floorsFile struct {
	Version int               `json:"version"`
	Org     string            `json:"org"`
	User    string            `json:"user"`
	Values  map[string][]byte `json:"values"`
}

// errFloorsMoved refuses a write over a record this account did not read: another Account over the same
// store wrote since, and its floors would be lost.
var errFloorsMoved = errors.New("This phone's safety record changed during the check")

// floorsStore makes the comparison and the write of one Update a single step for every Account of the
// process, whatever stores they were given.
var floorsStore sync.Mutex

// floors is vaulttest.Storage over Floors: one record, so each Update is one write. Reads come from the
// record as last read or written here, so a check compares with one state; Update refuses when the store
// holds another one by then.
type floors struct {
	store     Floors
	org, user string
	mu        sync.Mutex
	stored    []byte // what the store holds as far as this account knows
	file      floorsFile
}

func openFloors(store Floors, org, user string) (*floors, error) {
	f := &floors{store: store, org: org, user: user}
	return f, f.refresh()
}

// refresh reads the stored record anew. Only Client's operations call it, before they read anything: in the
// middle of a check it would hide that the check compared with older floors.
func (f *floors) refresh() error {
	floorsStore.Lock()
	defer floorsStore.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	data, err := f.store.Load()
	if err != nil {
		return err
	}
	file := floorsFile{Version: 1, Org: f.org, User: f.user, Values: map[string][]byte{}}
	if len(data) == 0 {
		if len(f.stored) > 0 {
			return errors.New("This phone's safety record is gone")
		}
	} else {
		file = floorsFile{}
		if json.Unmarshal(data, &file) != nil || file.Version != 1 || file.Org != f.org || file.User != f.user || file.Values == nil {
			return errors.New("This phone's safety record can't be read")
		}
	}
	f.file, f.stored = file, slices.Clone(data)
	return nil
}

// current reports whether the store still holds what this account read or wrote last.
func (f *floors) current() (bool, error) {
	floorsStore.Lock()
	defer floorsStore.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.unmoved()
}

func (f *floors) unmoved() (bool, error) {
	data, err := f.store.Load()
	return err == nil && bytes.Equal(data, f.stored), err
}

func (f *floors) Get(key string) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.file.Values[key]
	return slices.Clone(v), ok, nil
}

func (f *floors) Keys(prefix string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k := range f.file.Values {
		if strings.HasPrefix(k, prefix) {
			out = append(out, k)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (f *floors) Update(set map[string][]byte, remove []string) error {
	return f.change(func(map[string][]byte) (map[string][]byte, []string, error) { return set, remove, nil })
}

// change writes what decide makes of the values, if the store still holds them. The record in memory
// changes only after the store took it.
func (f *floors) change(decide func(map[string][]byte) (set map[string][]byte, remove []string, err error)) error {
	floorsStore.Lock()
	defer floorsStore.Unlock()
	f.mu.Lock()
	defer f.mu.Unlock()
	set, remove, err := decide(f.file.Values)
	if err != nil {
		return err
	}
	if same, err := f.unmoved(); err != nil {
		return err
	} else if !same {
		return errFloorsMoved
	}
	if len(set) == 0 && len(remove) == 0 {
		return nil
	}
	next := f.file
	next.Values = maps.Clone(f.file.Values)
	for _, k := range remove {
		delete(next.Values, k)
	}
	for k, v := range set {
		next.Values[k] = append([]byte{}, v...) // a zero-byte value stays present
	}
	data, err := json.Marshal(next)
	if err != nil {
		return err
	}
	if err := f.store.Save(data); err != nil {
		return err
	}
	f.file, f.stored = next, data
	return nil
}
