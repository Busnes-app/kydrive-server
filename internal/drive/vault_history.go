package drive

import (
	"cmp"
	"context"
	"database/sql"
	"slices"
	"strings"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// CryptPad history (decision 9A). The relay stores each room's history as append-only
// channel files; only the vault gateway, signing with its own key, reports their measured
// size. A room's bytes count while any binding names it and are released when its file is
// purged, which retires the room (vault_trash.go) for the gateway to delete on the relay.
//
// Between measurements each admitted write is reserved on its room (history_pending), in the
// transaction that checks the quota, so every other quota check sees it. A measurement's
// growth absorbs the reservation. A measurement begun pendingTTL after a room's last
// reservation drops what is left: those frames landed and were measured, or were lost. CryptPad's framing makes stored growth exceed the
// frames, so a measurement can release a little early: the documented overshoot.

const pendingTTL = 120 // seconds

// VaultRoomHistory is one measured room.
type VaultRoomHistory struct {
	Room  string `json:"room"`
	Bytes int64  `json:"bytes"`
}

// RecordVaultHistory stores history sizes measured from at (Unix milliseconds) on. A size only
// grows: the relay never shrinks a bound room's history, so a lower or out-of-order report is
// ignored. Growth releases as many reserved bytes. Unknown and retired rooms are ignored too.
func (s *Store) RecordVaultHistory(ctx context.Context, at int64, rooms []VaultRoomHistory) error {
	for _, r := range rooms {
		if !vault.ValidRoom(r.Room) || r.Bytes < 0 || r.Bytes > maxReportBytes {
			return vault.ErrInvalid
		}
	}
	ordered := slices.Clone(rooms)
	slices.SortFunc(ordered, func(a, b VaultRoomHistory) int { return cmp.Compare(a.Room, b.Room) })
	return s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
		for _, r := range ordered {
			// SET reads the row's old values on both engines.
			if _, err := tx.ExecContext(ctx, `UPDATE drive_vault_rooms SET history_bytes=?,
history_pending=CASE WHEN history_pending>?-history_bytes THEN history_pending-(?-history_bytes) ELSE 0 END
WHERE room=? AND history_bytes<?`, r.Bytes, r.Bytes, r.Bytes, r.Room, r.Bytes); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE drive_vault_rooms SET history_pending=0 WHERE room=? AND history_pending>0 AND history_pending_at<?`, r.Room, at/1000-pendingTTL); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReserveVaultHistory admits a write of bytes to room of the grant's binding when it fits the
// vault's quota, and reserves the bytes until a measurement covers them. A room already over
// quota refuses every write. An ephemeral (34-character) room stores nothing. Each attempt checks the
// grant anew: the one before may have waited for a storage report.
func (s *Store) ReserveVaultHistory(ctx context.Context, grant VaultRelayGrant, room string, bytes int64, clock func() time.Time) error {
	if bytes < 0 || bytes > 1<<20 || !vault.ValidRoom(room) {
		return vault.ErrInvalid
	}
	return retryPool(ctx, historyPoolWait, func() error {
		return s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
			if err := s.lockVaultQuota(ctx, tx, grant.Org, grant.Vault); err != nil {
				return err
			}
			if err := grant.check(ctx, tx, room, "", true, clock); err != nil {
				return err
			}
			if err := s.vaultFits(ctx, tx, grant.Org, grant.Vault, bytes, s.pg, true); err != nil {
				return err
			}
			// It may have waited for the organization's row.
			if err := grant.check(ctx, tx, room, "", true, clock); err != nil || len(room) != 32 {
				return err
			}
			n, err := rowsAffected(tx.ExecContext(ctx, `UPDATE drive_vault_rooms SET history_pending=history_pending+?,history_pending_at=unixepoch()
WHERE room=? AND binding_id=?`, bytes, room, grant.Binding))
			if err == nil && n != 1 {
				err = vault.ErrDenied // retired meanwhile
			}
			return err
		})
	})
}

// UnmeasuredVaultRooms lists up to 256 rooms with reserved bytes, oldest first, to measure.
func (s *Store) UnmeasuredVaultRooms(ctx context.Context) ([]string, error) {
	return column(ctx, s.db, `SELECT room FROM drive_vault_rooms WHERE history_pending>0 ORDER BY history_pending_at,room LIMIT 256`)
}

// RetiredVaultRooms lists up to 100 retired rooms the relay has not yet deleted.
func (s *Store) RetiredVaultRooms(ctx context.Context) ([]string, error) {
	return column(ctx, s.db, `SELECT room FROM drive_vault_retired_rooms WHERE removed=0 ORDER BY room LIMIT 100`)
}

// VaultRoomsRemoved records the retired rooms the gateway deleted on the relay. A room still
// bound is never marked: only retired rows change.
func (s *Store) VaultRoomsRemoved(ctx context.Context, rooms []string) error {
	if len(rooms) == 0 {
		return nil
	}
	args := make([]any, len(rooms))
	for i, room := range rooms {
		if !vault.ValidRoom(room) {
			return vault.ErrInvalid
		}
		args[i] = room
	}
	_, err := s.db.ExecContext(ctx, `UPDATE drive_vault_retired_rooms SET removed=1 WHERE room IN (?`+strings.Repeat(",?", len(rooms)-1)+`)`, args...)
	return err
}
