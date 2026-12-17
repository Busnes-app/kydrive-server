package vaulttest

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

// Run plays every scenario against a new device from newDevice, one subtest each.
func Run(t *testing.T, scenarios []Scenario, newDevice func(t *testing.T, cfg Config) Device) {
	t.Helper()
	for _, sc := range scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			t.Parallel()
			if err := Play(sc, newDevice(t, sc.Config)); err != nil {
				t.Errorf("%s (%s): %v", sc.Name, sc.Spec, err)
			}
		})
	}
}

// Play seeds d with the scenario's stored state and plays each step, returning the first
// difference from the wanted outcome.
func Play(sc Scenario, d Device) error {
	if err := d.Seed(sc.Stored); err != nil {
		return fmt.Errorf("seed: %w", err)
	}
	for i, step := range sc.Steps {
		got, err := Do(d, step)
		if err != nil {
			return fmt.Errorf("step %d: %w", i+1, err)
		}
		stored, err := d.Snapshot()
		if err != nil {
			return fmt.Errorf("step %d: snapshot: %w", i+1, err)
		}
		if err := Check(step, got, stored); err != nil {
			return fmt.Errorf("step %d (%s): %w", i+1, step.Action, err)
		}
	}
	return nil
}

// Do runs one step on d.
func Do(d Device, step Step) (Result, error) {
	switch step.Action {
	case ActionOpen:
		return d.Open(&ServedTransport{Served: step.Served})
	case ActionRestore:
		return d.Restore(&ServedTransport{Served: step.Served})
	case ActionIntentID:
		id, err := d.NewIntentID(time.UnixMilli(step.NowMS))
		return Result{Code: OK, IntentID: id}, err
	}
	return Result{}, fmt.Errorf("unknown action %q", step.Action)
}

// Check compares a step's result and the state stored after it with the step's Want.
func Check(step Step, got Result, stored State) error {
	want := step.Want
	if got.Code != want.Code {
		return fmt.Errorf("code %q, want %q", got.Code, want.Code)
	}
	if want.Code == OK && step.Action == ActionOpen {
		if want.Head != nil && (got.Head == nil || *got.Head != *want.Head) {
			return fmt.Errorf("head %+v, want %+v", got.Head, want.Head)
		}
		if got.Reduced != want.Reduced {
			return fmt.Errorf("reduced assurance %v, want %v", got.Reduced, want.Reduced)
		}
	}
	if want.Intents != nil && !maps.Equal(got.Intents, want.Intents) {
		return fmt.Errorf("intents %v, want %v", got.Intents, want.Intents)
	}
	if r := want.Restart; r != nil {
		g := got.Restart
		if g == nil || g.From != r.From || g.Lost != r.Lost || g.Epoch != r.Epoch || g.Notice != r.Notice {
			return fmt.Errorf("restart %+v, want from %+v lost %+v epoch %d notice %s", g, r.From, r.Lost, r.Epoch, r.Notice)
		}
	}
	if step.Action == ActionIntentID {
		if err := checkIntentID(got.IntentID, step.NowMS); err != nil {
			return err
		}
	}
	if s := want.Stored; s != nil {
		if (s.FeedPin == nil) != (stored.FeedPin == nil) || s.FeedPin != nil && *s.FeedPin != *stored.FeedPin {
			return fmt.Errorf("stored feed pin %+v, want %+v", stored.FeedPin, s.FeedPin)
		}
		if s.SeenPin != nil && (stored.SeenPin == nil || *stored.SeenPin != *s.SeenPin) {
			return fmt.Errorf("stored record pin %+v, want %+v", stored.SeenPin, s.SeenPin)
		}
		if stored.CancelledRecorded != s.CancelledRecorded {
			return fmt.Errorf("stored cancelled count %d, want %d", stored.CancelledRecorded, s.CancelledRecorded)
		}
		got, want := slices.Sorted(maps.Keys(stored.Intents)), slices.Sorted(maps.Keys(s.Intents))
		if !slices.Equal(got, want) {
			return fmt.Errorf("stored intents %v, want %v", got, want)
		}
	}
	return nil
}

// checkIntentID requires the wire format (§4.4): 32 lowercase hex digits, the first 12 the
// creation time in Unix milliseconds.
func checkIntentID(id string, nowMS int64) error {
	if !vaultclient.ValidIntentID(id) {
		return fmt.Errorf("intent ID %q is not 32 lowercase hex digits", id)
	}
	if want := fmt.Sprintf("%012x", nowMS); id[:12] != want {
		return fmt.Errorf("intent ID %q does not start with its creation time %s", id, want)
	}
	if id[12:] == "00000000000000000000" {
		return errors.New("intent ID has no random part")
	}
	return nil
}
