package main

import (
	"errors"
	"syscall/js"

	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

// storedFeed is the verified feed for this browser to store (vaultclient.SealFeed). With sealed
// nil it seals the feed the last check left; else it opens one an earlier page sealed, for the
// next check to continue. The vault must be open. device is this browser's ID, as in the checks.
// It is empty when the feed is too large to store, as it then stays.
func (b *browser) storedFeed(vaultID, device string, sealed []byte) ([]byte, error) {
	if b.busy || b.vault == nil {
		return nil, vaultclient.ErrStoredFeed
	}
	if sealed == nil {
		if b.kept == nil {
			return nil, vaultclient.ErrStoredFeed
		}
		out, err := b.vault.SealFeed(vaultID, device, b.kept)
		if errors.Is(err, vaultclient.ErrStoredFeedSize) {
			return nil, nil
		}
		return out, err
	}
	kept, err := b.vault.OpenFeed(vaultID, device, sealed)
	if err != nil {
		return nil, err
	}
	b.kept = kept
	return nil, nil
}

// registerStored installs kyDriveVaultFeed(vault, device, Uint8Array or null), which returns
// {bytes} or {error}: null for the sealed feed (empty when it is too large), or a sealed feed to open.
func registerStored(b *browser) {
	uint8Array := js.Global().Get("Uint8Array")
	js.Global().Set("kyDriveVaultFeed", js.FuncOf(func(_ js.Value, args []js.Value) (answer any) {
		defer func() {
			if recover() != nil {
				answer = map[string]any{"error": vaultclient.ErrStoredFeed.Error()}
			}
		}()
		if len(args) != 3 || args[0].Type() != js.TypeString || args[1].Type() != js.TypeString || !args[2].IsNull() && !args[2].InstanceOf(uint8Array) {
			return map[string]any{"error": "Invalid vault transfer call"}
		}
		var in []byte
		if !args[2].IsNull() {
			if args[2].Length() > vaultclient.MaxStoredFeed {
				return map[string]any{"error": vaultclient.ErrStoredFeed.Error()}
			}
			in = make([]byte, args[2].Length())
			js.CopyBytesToGo(in, args[2])
		}
		out, err := b.storedFeed(args[0].String(), args[1].String(), in)
		if err != nil {
			return map[string]any{"error": err.Error()}
		}
		array := uint8Array.New(len(out))
		js.CopyBytesToJS(array, out)
		return map[string]any{"bytes": array}
	}))
}
