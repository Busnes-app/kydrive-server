package main

import (
	"fmt"
	"slices"
	"strings"
	"syscall/js"
)

// browserStorage is vaulttest.Storage over the page's localStorage: the pins, the record pin,
// the cancelled list and its count, acknowledgements and write intents, under the key names
// the rollback spec gives (§4.4). A failed write (storage full) puts back every key it touched.
type browserStorage struct{ ls js.Value }

func newBrowserStorage() (browserStorage, error) {
	ls := js.Global().Get("localStorage")
	if ls.IsUndefined() || ls.IsNull() {
		return browserStorage{}, fmt.Errorf("This browser has no local storage, so encrypted files can't be checked here")
	}
	return browserStorage{ls}, nil
}

// caught turns a JavaScript exception (syscall/js panics with js.Error) into err.
func caught(err *error) {
	if r := recover(); r != nil {
		*err = fmt.Errorf("browser storage: %v", r)
	}
}

func (s browserStorage) Get(key string) (value []byte, ok bool, err error) {
	defer caught(&err)
	v := s.ls.Call("getItem", key)
	if v.IsNull() {
		return nil, false, nil
	}
	return []byte(v.String()), true, nil
}

func (s browserStorage) Keys(prefix string) (keys []string, err error) {
	defer caught(&err)
	for i := s.ls.Get("length").Int() - 1; i >= 0; i-- {
		if k := s.ls.Call("key", i); k.Type() == js.TypeString && strings.HasPrefix(k.String(), prefix) {
			keys = append(keys, k.String())
		}
	}
	slices.Sort(keys)
	return keys, nil
}

func (s browserStorage) Update(set map[string][]byte, remove []string) (err error) {
	old := map[string]js.Value{}
	for k := range set {
		old[k] = s.ls.Call("getItem", k)
	}
	for _, k := range remove {
		old[k] = s.ls.Call("getItem", k)
	}
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("browser storage: %v", r)
			for k, v := range old {
				func() {
					defer func() { recover() }()
					if v.IsNull() {
						s.ls.Call("removeItem", k)
					} else {
						s.ls.Call("setItem", k, v)
					}
				}()
			}
		}
	}()
	// Everything set is saved before anything is removed: a page that dies in between keeps an
	// intent and its cancellation both, never neither (the next check settles it again).
	for k, v := range set {
		s.ls.Call("setItem", k, string(v))
	}
	for _, k := range remove {
		if _, kept := set[k]; !kept { // a key both set and removed is set, as in MemoryStorage
			s.ls.Call("removeItem", k)
		}
	}
	return nil
}
