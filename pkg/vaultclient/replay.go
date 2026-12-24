package vaultclient

import (
	"encoding/json"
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
	if b.active.checkpoint.Head != b.active.head {
		return nil, errors.New("The vault witness checkpoint does not name this device's head")
	}
	return b.replay(b.active, server, len(b.active.records), nil)
}

// ConfirmReplay is Replay for a vault whose witness was restored after losing heads
// (Checkpoint.RestoredMS, spec "Coordinated restore"): the witness may hold an older head than
// this device, so OpenHistory cannot open the device's own records. in holds those records
// and the witness's fresh checkpoint, whose head they must contain. The last batch asks the
// server to install this device's verified head (Replay.ConfirmHead); the server does so for
// a manager. Because the witness never signed records past its checkpoint, every batch must
// authorize the caller as a manager (at the batch end, or at the checkpoint record for an
// earlier batch where the caller is absent); a manager added or promoted only in a later
// batch cannot complete a multi-batch confirmation and is refused here.
func (b *Session) ConfirmReplay(in HistoryInput, server vault.Head) ([]Replay, error) {
	verified, err := b.verifyHistory(in)
	if err != nil {
		return nil, err
	}
	witness, err := vault.ParsePublicKey(in.WitnessKey)
	cp := in.Checkpoint
	if err != nil || cp.RestoredMS == 0 || !verified.holds(cp.Head) {
		return nil, errCheckpoint
	}
	dated := b.verifyCheckpoint(witness, cp, cp.Head)
	if dated != nil && !errors.Is(dated, ErrClock) {
		return nil, dated
	}
	if m, ok := verified.records[len(verified.records)-1].State.Member(b.user); !ok || m.Role != vault.Manager {
		return nil, errors.New("Only a vault manager can confirm a restored head")
	}
	head := verified.head
	out, err := b.replay(&openVault{verifiedHistory: verified, checkpoint: cp}, server, int(cp.Head.Sequence), &head)
	if err != nil {
		return nil, err
	}
	for _, batch := range out {
		if batch.Membership != nil {
			m, ok := batch.Membership.State.Member(b.user)
			if !ok {
				return nil, errors.New("This account is not a member at the restored witness head and cannot stage an earlier batch; a manager who was already a member must confirm this vault")
			}
			if m.Role != vault.Manager {
				return nil, errors.New("This account is not yet a manager at the restored witness head and cannot stage an earlier batch; a manager from earlier in the log must confirm this vault")
			}
		} else if len(batch.Records) > 0 {
			last := batch.Records[len(batch.Records)-1]
			if m, ok := last.State.Member(b.user); !ok || m.Role != vault.Manager {
				return nil, errors.New("This account is not yet a manager at the end of a staging batch; a manager from earlier in the log must confirm this vault")
			}
		}
		if len(batch.Records) > 0 {
			last := batch.Records[len(batch.Records)-1]
			if last.Sequence > cp.Head.Sequence {
				if m, ok := last.State.Member(b.user); !ok || m.Role != vault.Manager {
					return nil, errors.New("This account is not yet a manager at the end of a batch past the restored witness head; a manager from earlier in the log must confirm this vault")
				}
			}
		}
	}
	if dated != nil {
		return nil, dated
	}
	return out, nil
}

// replay batches v's records past server. terminal is the sequence of the record the
// checkpoint names, sent for a caller absent from a batch. When confirmHead is non-nil, the
// final batch carries it before the size check; if a single final record plus confirmHead
// exceeds vault.MaxReplayBytes, it splits into a staging batch followed by an empty confirming
// batch.
func (b *Session) replay(v *openVault, server vault.Head, terminal int, confirmHead *vault.Head) ([]Replay, error) {
	held := v.records
	if !v.holds(server) {
		return nil, errors.New("The server's vault log is not a prefix of this device's")
	}
	var out []Replay
	for after := int(server.Sequence); after < len(held) || out == nil; {
		n := min(len(held)-after, vault.MaxReplay)
		for {
			in := b.replayBatch(v, after, n, terminal)
			isFinal := after+n == len(held)
			if isFinal && confirmHead != nil {
				head := *confirmHead
				in.ConfirmHead = &head
			}
			body, err := json.Marshal(in)
			if err != nil {
				return nil, err
			}
			if len(body) <= vault.MaxReplayBytes {
				out = append(out, in)
				after += n
				break
			}
			if n <= 1 {
				if isFinal && confirmHead != nil && n == 1 {
					in.ConfirmHead = nil
					stageBody, err := json.Marshal(in)
					if err != nil {
						return nil, err
					}
					if len(stageBody) <= vault.MaxReplayBytes {
						confirm := b.replayBatch(v, len(held), 0, terminal)
						head := *confirmHead
						confirm.ConfirmHead = &head
						confirmBody, err := json.Marshal(confirm)
						if err != nil {
							return nil, err
						}
						if len(confirmBody) <= vault.MaxReplayBytes {
							out = append(out, in, confirm)
							after += n
							break
						}
					}
				}
				return nil, errors.New("The replay record and its proofs exceed the request size limit")
			}
			n /= 2
		}
	}
	return out, nil
}

func (b *Session) replayBatch(v *openVault, after, n, terminal int) Replay {
	held := v.records
	in := Replay{Records: append([]vault.Record{}, held[after:after+n]...), Keys: []vault.Key{}, Checkpoint: v.checkpoint}
	_, member := held[after-1].State.Member(b.user)
	seen := map[string]bool{}
	for _, record := range in.Records {
		if _, found := record.State.Member(b.user); found {
			member = true
		}
		pin, found := record.State.Member(record.Signer)
		if !found {
			pin, _ = held[record.Sequence-2].State.Member(record.Signer)
		}
		if key, ok := v.keys[pin.Fingerprint]; ok && !seen[pin.Fingerprint] {
			seen[pin.Fingerprint] = true
			in.Keys = append(in.Keys, vault.Key(key))
		}
		if proof := v.recovery[record.Sequence]; len(proof) > 0 {
			if in.Recovery == nil {
				in.Recovery = make(map[int64][]RecoveryRecord)
			}
			in.Recovery[record.Sequence] = proof
		}
	}
	if !member {
		last := held[terminal-1]
		in.Membership = &last
	}
	return in
}
