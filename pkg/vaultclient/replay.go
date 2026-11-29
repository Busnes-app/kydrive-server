package vaultclient

import (
	"errors"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Replay is the body of POST /api/vaults/{id}/replay.
type Replay = vault.Replay

// Replay builds the calls that give a restored server back the records this device verified
// past the server's head (vault spec, "After a capsule restore"), in batches of at most
// vault.MaxReplay; send them in order. The open vault's checkpoint must name the device's
// own head: forward the records to the witness first. server is the last head this device
// shares with the server, which also replaces records the server staged on another branch.
// It refuses a server log that is not a prefix of the device's: a shorter, forked log is a
// rollback.
func (b *Session) Replay(server vault.Head) ([]Replay, error) {
	if b.active == nil {
		return nil, errors.New("Open the vault first")
	}
	held := b.active.records
	if server.Log != b.active.head.Log || server.Sequence < 1 || server.Sequence > int64(len(held)) ||
		held[server.Sequence-1].Link().Hash() != server.Hash {
		return nil, errors.New("The server's vault log is not a prefix of this device's")
	}
	if b.active.checkpoint.Head != b.active.head {
		return nil, errors.New("The vault witness checkpoint does not name this device's head")
	}
	later := held[server.Sequence:]
	var out []Replay
	for len(later) > 0 || out == nil {
		n := min(len(later), vault.MaxReplay)
		in := Replay{Records: append([]vault.Record{}, later[:n]...), Keys: []vault.Key{}, Checkpoint: b.active.checkpoint}
		seen := map[string]bool{}
		for _, record := range in.Records {
			pin, found := record.State.Member(record.Signer)
			if !found {
				pin, _ = held[record.Sequence-2].State.Member(record.Signer)
			}
			if key, ok := b.active.keys[pin.Fingerprint]; ok && !seen[pin.Fingerprint] {
				seen[pin.Fingerprint] = true
				in.Keys = append(in.Keys, vault.Key(key))
			}
		}
		out = append(out, in)
		later = later[n:]
	}
	return out, nil
}
