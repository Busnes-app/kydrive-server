package vaultclient

import (
	"errors"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Replay is the body of POST /api/vaults/{id}/replay.
type Replay = vault.Replay

// Replay builds the call that gives a restored server back the records this device verified
// past the server's head (vault spec, "After a capsule restore"). The open vault's checkpoint
// must name the device's own head: forward the records to the witness first. It refuses a
// server log that is not a prefix of the device's: a shorter, forked log is a rollback.
func (b *Session) Replay(server vault.Head) (Replay, error) {
	if b.active == nil {
		return Replay{}, errors.New("Open the vault first")
	}
	held := b.active.records
	if server.Log != b.active.head.Log || server.Sequence < 1 || server.Sequence > int64(len(held)) ||
		held[server.Sequence-1].Link().Hash() != server.Hash {
		return Replay{}, errors.New("The server's vault log is not a prefix of this device's")
	}
	if b.active.checkpoint.Head != b.active.head {
		return Replay{}, errors.New("The vault witness checkpoint does not name this device's head")
	}
	later := held[server.Sequence:]
	if len(later) > vault.MaxReplay {
		return Replay{}, errors.New("Too many vault records to replay at once")
	}
	in := Replay{Records: append([]vault.Record{}, later...), Keys: []vault.Key{}, Checkpoint: b.active.checkpoint}
	seen := map[string]bool{}
	for i, record := range later {
		pin, found := record.State.Member(record.Signer)
		if !found {
			pin, _ = held[int(server.Sequence)+i-1].State.Member(record.Signer)
		}
		if key, ok := b.active.keys[pin.Fingerprint]; ok && !seen[pin.Fingerprint] {
			seen[pin.Fingerprint] = true
			in.Keys = append(in.Keys, vault.Key(key))
		}
	}
	return in, nil
}
