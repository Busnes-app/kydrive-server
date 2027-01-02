package drive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Write intents (rollback spec 2026-12-17, §4.4 "Write" and "Reconciliation"). A device
// stores an intent before it sends a feed write: an ID that starts with its creation time and
// the feed head B the write extends. KyDrive commits the write only when the feed's head is B,
// within VaultIntentWriteWindow of the ID's time, and records (vault, intent ID) → committed H
// in the same transaction. CancelVaultIntent answers that outcome, or records the intent
// cancelled, so a delayed write carrying it is refused at commit.
//
// Retention is measured from the ID's own time, the same quantity a cancel and a write read: an
// outcome is kept until VaultIntentRetention plus intentPruneMargin after its ID's time. A
// cancelled row therefore outlives every write that could still carry its intent (the write
// window is far shorter), and pruning it can never let that write commit: by then the ID's age
// refuses it. A committed row is kept for as long as a cancel could find its ID younger than
// the retention, so an unknown intent younger than that was never committed and is answered
// cancelled; an older one answers IntentExpired. A future-dated ID (within intentSkew) moves
// its row's prune time by the same amount, so it cannot open a gap between the two.

// vaultIntentSchema is drive schema 54: one outcome per (vault, intent ID). A committed row
// keeps the feed head the write produced; a cancelled row keeps none. user_id is the account
// that wrote or cancelled it: only that account reads the outcome back. intent_ms is the ID's
// time (IntentTime) in Unix milliseconds, which retention is measured from.
const vaultIntentSchema = `
CREATE TABLE drive_vault_intents (
 org_id TEXT NOT NULL, vault_id TEXT NOT NULL, intent_id TEXT NOT NULL, user_id TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('committed','cancelled')),
 head_log TEXT NOT NULL DEFAULT '', head_sequence BIGINT NOT NULL DEFAULT 0, head_hash TEXT NOT NULL DEFAULT '',
 intent_ms BIGINT NOT NULL,
 PRIMARY KEY(org_id,vault_id,intent_id),
 FOREIGN KEY(org_id,vault_id) REFERENCES drive_vaults(org_id,id) ON DELETE CASCADE
);
CREATE INDEX drive_vault_intents_time ON drive_vault_intents(intent_ms);
`

const (
	// VaultIntentRetention is how long an intent's outcome is kept (spec §4.4: 30 days).
	VaultIntentRetention = 30 * 24 * time.Hour
	// VaultIntentWriteWindow is how long after its ID's time an intent's write may commit.
	// It covers a resumable upload session (24 hours) started when the intent was stored.
	VaultIntentWriteWindow = 24 * time.Hour
	// intentSkew is how far in the future an ID's time may be: the device request signature's
	// clock tolerance.
	intentSkew = 5 * time.Minute
	// intentPruneMargin keeps an outcome past the retention a cancel compares against, for
	// replica clocks that disagree: a cancel finds the row, never a gap, while it says young.
	intentPruneMargin = 10 * time.Minute
)

// ErrIntentCancelled refuses a write whose intent was cancelled, or whose intent is older than
// VaultIntentWriteWindow. It is a conflict: the device's write did not happen and will not.
var ErrIntentCancelled = fmt.Errorf("%w: write intent cancelled", vault.ErrConflict)

// Outcome states of a write intent.
const (
	IntentCommitted = "committed"
	IntentCancelled = "cancelled"
	// IntentExpired answers a cancel of an unknown intent older than VaultIntentRetention: any
	// outcome it had has been pruned. Nothing is recorded, and no write can carry it.
	IntentExpired = "expired"
)

// VaultIntent is a device's write intent as sent with a write: ID is 32 lowercase hex digits,
// the first 12 its creation time in Unix milliseconds and the other 20 random (80 bits), and
// Base the feed head the write must extend. The zero value is a write
// without an intent, which commits as before.
type VaultIntent struct {
	ID   string     `json:"id"`
	Base vault.Head `json:"base"`
}

// IntentOutcome is what CancelVaultIntent answers: committed with the feed head H the write
// produced, cancelled, or expired (Head nil for both).
type IntentOutcome struct {
	State string      `json:"state"`
	Head  *vault.Head `json:"head,omitempty"`
}

var intentID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// ValidIntentID reports whether s is an intent ID: 32 lowercase hex digits.
func ValidIntentID(s string) bool { return intentID.MatchString(s) }

// IntentTime is the creation time an intent ID starts with.
func IntentTime(id string) time.Time {
	ms, _ := strconv.ParseInt(id[:12], 16, 64)
	return time.UnixMilli(ms)
}

// intentAge refuses an ID dated in the future past the skew and reports its age.
func intentAge(id string, now time.Time) (time.Duration, error) {
	age := now.Sub(IntentTime(id))
	if age < -intentSkew {
		return 0, vault.ErrInvalid
	}
	return age, nil
}

// Valid reports a well-formed intent: a valid ID and a complete base head.
func (in VaultIntent) Valid() bool {
	return ValidIntentID(in.ID) && in.Base.Log != "" && in.Base.Hash != "" && in.Base.Sequence >= 0
}

// vaultIntentState reads an intent's outcome; found is false when none is recorded.
func vaultIntentState(ctx context.Context, q queryer, org, id, intent string) (out IntentOutcome, user string, found bool, err error) {
	var head vault.Head
	err = q.QueryRowContext(ctx, `SELECT state,user_id,head_log,head_sequence,head_hash FROM drive_vault_intents WHERE org_id=? AND vault_id=? AND intent_id=?`,
		org, id, intent).Scan(&out.State, &user, &head.Log, &head.Sequence, &head.Hash)
	if errors.Is(err, sql.ErrNoRows) {
		return IntentOutcome{}, "", false, nil
	}
	if err != nil {
		return IntentOutcome{}, "", false, err
	}
	if out.State == IntentCommitted {
		out.Head = &head
	}
	return out, user, true, nil
}

// vaultIntentOpen refuses a write whose intent was cancelled, or, when no outcome is recorded,
// whose ID is past the write window (or dated in the future). Writes call it before their own
// retry check, so a retry carrying a cancelled intent is never answered as committed, and
// before any work. A committed intent passes here, so the retry of its write is answered;
// checkVaultIntent refuses its reuse under the vault lock.
func vaultIntentOpen(ctx context.Context, q queryer, org, id string, in VaultIntent, now time.Time) error {
	if in.ID == "" {
		return nil
	}
	out, _, found, err := vaultIntentState(ctx, q, org, id, in.ID)
	switch {
	case err != nil:
		return err
	case found && out.State == IntentCancelled:
		return ErrIntentCancelled
	case found:
		return nil
	}
	return intentFresh(in.ID, now)
}

// intentFresh refuses an ID dated in the future, or older than the write window: a cancel of
// it may have been pruned, so it can no longer commit.
func intentFresh(id string, now time.Time) error {
	age, err := intentAge(id, now)
	if err == nil && age > VaultIntentWriteWindow {
		err = ErrIntentCancelled
	}
	return err
}

// checkVaultIntent runs in a feed write's transaction after it holds the vault row
// (appendVaultFeed's feed_sequence update), so it and CancelVaultIntent are ordered. The
// intent must be unsettled (an intent commits once), within its write window, and the feed's
// head exactly its base.
func checkVaultIntent(ctx context.Context, tx *sql.Tx, org, id string, in VaultIntent, head vault.Head, now time.Time) error {
	if in.ID == "" {
		return nil
	}
	out, _, found, err := vaultIntentState(ctx, tx, org, id, in.ID)
	switch {
	case err != nil:
		return err
	case found && out.State == IntentCancelled:
		return ErrIntentCancelled
	case found, head != in.Base:
		return vault.ErrConflict
	}
	return intentFresh(in.ID, now)
}

// recordVaultIntent records the intent committed with head, in the write's transaction. The
// primary key is the backstop: a concurrent cancel that won leaves a row, and the write fails.
func recordVaultIntent(ctx context.Context, tx *sql.Tx, org, id, user string, in VaultIntent, head vault.Head, now time.Time) error {
	if in.ID == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_intents(org_id,vault_id,intent_id,user_id,state,head_log,head_sequence,head_hash,intent_ms) VALUES(?,?,?,?,?,?,?,?,?)`,
		org, id, in.ID, user, IntentCommitted, head.Log, head.Sequence, head.Hash, IntentTime(in.ID).UnixMilli())
	if uniqueViolation(err) {
		return ErrIntentCancelled
	}
	return err
}

// CancelVaultIntent settles a member's write intent: committed with the head its write
// produced, or, when no write committed under it, cancelled, recorded so a delayed write
// carrying it is refused at commit. An unknown intent older than VaultIntentRetention is
// expired: its outcome, if any, was pruned, and nothing is recorded. Repeating the call gives
// the same answer while the outcome is kept. It runs under
// the vault row lock a feed write takes, so a write and a cancel of one intent are ordered.
// An intent another account settled is ErrMissing: an intent belongs to its writer. A reader
// may cancel, so a member demoted since the write can still resolve it.
func (s *Store) CancelVaultIntent(ctx context.Context, user, id, intent string) (IntentOutcome, error) {
	if !vault.ID(id) || !ValidIntentID(intent) {
		return IntentOutcome{}, vault.ErrInvalid
	}
	now := s.nowTime()
	age, err := intentAge(intent, now)
	if err != nil {
		return IntentOutcome{}, err
	}
	var out IntentOutcome
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		out = IntentOutcome{}
		if _, err := vaultPrincipal(ctx, tx, user); err != nil {
			return err // the scope below is a reader's, which an export-only caller has too
		}
		record, _, err := vaultDocumentScope(ctx, tx, user, id, false)
		if err != nil {
			return err
		}
		if err := requirePersonalVault(ctx, tx, record.Org, user, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE drive_vaults SET feed_sequence=feed_sequence WHERE org_id=? AND id=?`, record.Org, id); err != nil {
			return err
		}
		settled, owner, found, err := vaultIntentState(ctx, tx, record.Org, id, intent)
		if err != nil {
			return err
		}
		if found {
			if owner != user {
				return vault.ErrMissing
			}
			out = settled
			return nil
		}
		if age > VaultIntentRetention {
			out = IntentOutcome{State: IntentExpired}
			return nil
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO drive_vault_intents(org_id,vault_id,intent_id,user_id,state,intent_ms) VALUES(?,?,?,?,?,?)`,
			record.Org, id, intent, user, IntentCancelled, IntentTime(intent).UnixMilli()); err != nil {
			return err
		}
		out = IntentOutcome{State: IntentCancelled}
		return event(WithOrg(ctx, record.Org), tx, user, "vault.intent_cancelled", id)
	})
	return out, err
}

// PruneVaultIntents deletes, at now, the outcomes whose ID's time is more than
// VaultIntentRetention plus intentPruneMargin ago: by then every cancel of them answers
// IntentExpired, and no write can carry them. The turns nobody gave back go too, after
// turnsLeft (TakeVaultTurn drops them itself where somebody still saves).
func (s *Store) PruneVaultIntents(ctx context.Context, now time.Time) error {
	cutoff := now.Add(-VaultIntentRetention - intentPruneMargin)
	if _, err := s.db.ExecContext(ctx, `DELETE FROM drive_vault_intents WHERE intent_ms<?`, cutoff.UnixMilli()); err != nil {
		return err
	}
	return s.readCommittedTransaction(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `DELETE FROM drive_vault_turns WHERE seen<?`, now.Add(-turnsLeft).UnixMilli())
		return err
	})
}
