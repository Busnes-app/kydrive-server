//go:build !js

package vaultclient

import (
	"bytes"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
)

// A note opens only for the account, device and vault it was made for, and only unchanged.
func TestLocalNote(t *testing.T) {
	t.Parallel()
	v := newTreeVault(t)
	id, note := v.records[0].Vault, `{"name":"Budget 2027.xlsx"}`
	sealed := must(v.ed.SealLocal(id, thisDevice, note))
	if bytes.Contains(sealed, []byte("Budget")) {
		t.Fatal("the note is readable")
	}
	if again := must(v.ed.SealLocal(id, thisDevice, note)); bytes.Equal(again, sealed) {
		t.Fatal("two notes look the same")
	}
	if got, err := v.ed.OpenLocal(id, thisDevice, sealed); err != nil || got != note {
		t.Fatalf("%q, %v", got, err)
	}
	changed := slices.Clone(sealed)
	changed[len(changed)-1] ^= 1
	for what, open := range map[string]func() (string, error){
		"another account": func() (string, error) { return v.mgr.OpenLocal(id, thisDevice, sealed) },
		"another device":  func() (string, error) { return v.ed.OpenLocal(id, uuid.NewString(), sealed) },
		"another vault":   func() (string, error) { return v.ed.OpenLocal(uuid.NewString(), thisDevice, sealed) },
		"changed":         func() (string, error) { return v.ed.OpenLocal(id, thisDevice, changed) },
		"empty":           func() (string, error) { return v.ed.OpenLocal(id, thisDevice, nil) },
		"a stored feed": func() (string, error) {
			aead := must(v.ed.localCipher())
			return v.ed.OpenLocal(id, thisDevice, aead.Seal(nil, nil, []byte(note), v.ed.storedAuth(id, thisDevice)))
		},
	} {
		if got, err := open(); !errors.Is(err, ErrLocalNote) || got != "" {
			t.Errorf("%s: %q, %v", what, got, err)
		}
	}
	if _, err := v.ed.SealLocal(id, "", note); err == nil {
		t.Error("sealed for no device")
	}
}
