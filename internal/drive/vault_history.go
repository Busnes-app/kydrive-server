package drive

import (
	"context"
	"database/sql"
	"strings"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// CryptPad history (decision 9A). The relay stores each room's history as append-only
// channel files; only the vault gateway, signing with its own key, reports their measured
// size. A room's bytes count while any binding names it and are released when its file is
// purged, which retires the room (vault_trash.go) for the gateway to delete on the relay.

// VaultRoomHistory is one measured room.
type VaultRoomHistory struct {
	Room  string `json:"room"`
	Bytes int64  `json:"bytes"`
}

// RecordVaultHistory stores measured history sizes. A size only grows: the relay never shrinks
// a bound room's history, so a lower or out-of-order report is ignored. Unknown and retired
// rooms are ignored too.
func (s *Store) RecordVaultHistory(ctx context.Context, rooms []VaultRoomHistory) error {
	for _, r := range rooms {
		if !vault.ValidRoom(r.Room) || r.Bytes < 0 || r.Bytes > maxReportBytes {
			return vault.ErrInvalid
		}
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		for _, r := range rooms {
			if _, err := tx.ExecContext(ctx, `UPDATE drive_vault_rooms SET history_bytes=? WHERE room=? AND history_bytes<?`, r.Bytes, r.Room, r.Bytes); err != nil {
				return err
			}
		}
		return nil
	})
}

// VaultHistoryFits admits pending more history bytes (forwarded but not yet measured, plus the
// frame being checked) to the vault's quota. A room already over quota refuses every write.
func (s *Store) VaultHistoryFits(ctx context.Context, org, id string, pending int64) error {
	if pending < 0 || pending > maxReportBytes {
		return vault.ErrInvalid
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		return vaultFits(ctx, tx, org, id, pending)
	})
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
