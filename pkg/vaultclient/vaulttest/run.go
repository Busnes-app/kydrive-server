package vaulttest

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
)

// Run plays every scenario against new devices from newDevice (one per device the scenario
// has, each over its own storage), one subtest each.
func Run(t *testing.T, scenarios []Scenario, newDevice func(t *testing.T, cfg Config) Device) {
	t.Helper()
	for _, sc := range scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			t.Parallel()
			devices := []Device{newDevice(t, sc.Config)}
			if sc.Second != nil {
				devices = append(devices, newDevice(t, sc.Second.Config))
			}
			if err := Play(sc, devices...); err != nil {
				t.Errorf("%s (%s): %v", sc.Name, sc.Spec, err)
			}
		})
	}
}

// Play seeds each device with its stored state (devices[1] is Second's) and plays each step on
// the device it names, returning the first difference from the wanted outcome.
func Play(sc Scenario, devices ...Device) error {
	want := 1
	if sc.Second != nil {
		want = 2
	}
	if len(devices) != want {
		return fmt.Errorf("%d devices for a scenario of %d", len(devices), want)
	}
	if err := devices[0].Seed(sc.Stored); err != nil {
		return fmt.Errorf("seed: %w", err)
	}
	if sc.Second != nil {
		if err := devices[1].Seed(sc.Second.Stored); err != nil {
			return fmt.Errorf("seed the second device: %w", err)
		}
	}
	var last *ServedTransport // the last step that served a record
	for i, step := range sc.Steps {
		if step.Device < 0 || step.Device >= len(devices) {
			return fmt.Errorf("step %d: no device %d", i+1, step.Device)
		}
		d := devices[step.Device]
		before, err := d.Snapshot()
		if err != nil {
			return fmt.Errorf("step %d: snapshot: %w", i+1, err)
		}
		tr, err := NewServedTransport(step.Served)
		if err != nil {
			return fmt.Errorf("step %d: %w", i+1, err)
		}
		if seen := step.Served.Seen; seen != nil && seen.FromPrevious {
			if err := tr.continueFrom(last); err != nil {
				return fmt.Errorf("step %d: %w", i+1, err)
			}
		}
		if step.Served.Seen != nil {
			last = tr
		}
		got, err := Do(d, step, tr)
		if err != nil {
			return fmt.Errorf("step %d: %w", i+1, err)
		}
		after, err := d.Snapshot()
		if err != nil {
			return fmt.Errorf("step %d: snapshot: %w", i+1, err)
		}
		if err := Check(sc, step, got, tr, before, after); err != nil {
			return fmt.Errorf("step %d (%s): %w", i+1, step.Action, err)
		}
	}
	return nil
}

// Do runs one step on d over tr.
func Do(d Device, step Step, tr Transport) (Result, error) {
	switch step.Action {
	case ActionOpen:
		return d.Open(tr, step.Acknowledge)
	case ActionRestore:
		return d.Restore(tr)
	case ActionIntentID:
		id, err := d.NewIntentID(time.UnixMilli(step.NowMS))
		return Result{Code: OK, IntentID: id}, err
	case ActionRecheck:
		return Result{Code: OK}, d.Recheck()
	}
	return Result{}, fmt.Errorf("unknown action %q", step.Action)
}

func sameHead(a, b *vault.Head) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

// Check compares everything a step produced with its Want: the result, KyIdentity's record and
// the whole stored state, which a refusal must leave unchanged.
func Check(sc Scenario, step Step, got Result, tr *ServedTransport, before, after State) error {
	want := step.Want
	switch {
	case got.Code != want.Code:
		return fmt.Errorf("code %q, want %q", got.Code, want.Code)
	case !sameHead(got.Shown, want.Shown):
		return fmt.Errorf("shows %+v, want %+v", got.Shown, want.Shown)
	case got.Reduced != want.Reduced:
		return fmt.Errorf("reduced assurance %v, want %v", got.Reduced, want.Reduced)
	case got.NotRecorded != want.NotRecorded:
		return fmt.Errorf("not-yet-recorded marker %v, want %v", got.NotRecorded, want.NotRecorded)
	case got.Held != want.Held:
		return fmt.Errorf("writes held %v, want %v", got.Held, want.Held)
	case len(got.Intents)+len(want.Intents) > 0 && !maps.Equal(got.Intents, want.Intents):
		return fmt.Errorf("intents %v, want %v", got.Intents, want.Intents)
	case got.Late != want.Late:
		return fmt.Errorf("saved after all %q, want %q", got.Late, want.Late)
	case got.Ack != want.Ack:
		return fmt.Errorf("asks to acknowledge %q, want %q", got.Ack, want.Ack)
	case (got.Restart == nil) != (want.Restart == nil):
		return fmt.Errorf("restart %+v, want %+v", got.Restart, want.Restart)
	}
	if r := want.Restart; r != nil {
		g := got.Restart
		if g.From != r.From || g.Lost != r.Lost || g.Epoch != r.Epoch || g.Notice != r.Notice {
			return fmt.Errorf("restart from %+v lost %+v epoch %d notice %s, want %+v %+v %d %s", g.From, g.Lost, g.Epoch, g.Notice, r.From, r.Lost, r.Epoch, r.Notice)
		}
		if err := verifyRestart(sc.Config, step.Served, *g); err != nil {
			return err
		}
	}
	if step.Action == ActionIntentID {
		if err := checkIntentID(got.IntentID, step.NowMS); err != nil {
			return err
		}
	} else if got.IntentID != "" {
		return errors.New("an intent ID outside an intent_id step")
	}
	if step.Served.Seen != nil {
		recorded, err := tr.Recorded(sc.Config)
		if err != nil {
			return err
		}
		if !sameHead(recorded, want.Recorded) {
			return fmt.Errorf("the record holds %+v, want %+v", recorded, want.Recorded)
		}
	}
	if tr.Appended != want.Appends {
		return fmt.Errorf("appended %d record entries, want %d", tr.Appended, want.Appends)
	}
	// KyIdentity #473 §7.2: every read sends the generation floor the device held. The first sends
	// the stored one; G rises as soon as a read verifies (§7.5 step 4), so a later read in the
	// same step may send more, never less, and never more than what is stored after it.
	for i, f := range tr.Floors {
		if i == 0 && f != before.SeenGeneration || f < before.SeenGeneration || i > 0 && f < tr.Floors[i-1] || f > max(after.SeenGeneration, before.SeenGeneration) {
			return fmt.Errorf("read %d sent generation floor %d, after %d stored before and %d after", i, f, before.SeenGeneration, after.SeenGeneration)
		}
	}
	if claimed := slices.DeleteFunc(slices.Clone(tr.Reserved), func(r string) bool { return r == ReserveNone }); !slices.Equal(claimed, want.Reserved) {
		return fmt.Errorf("appends claimed the reserve %v, want %v", claimed, want.Reserved)
	}
	wantState, headPin := before, false
	if want.Stored != nil {
		wantState, headPin = *want.Stored, want.StoredSeenPinAtHead
	}
	if headPin {
		wantState.SeenPin = tr.HeadPin()
	}
	if err := sameState(wantState, after); err != nil {
		return fmt.Errorf("stored state: %w", err)
	}
	return nil
}

// verifyRestart checks a signed restart as every member's device will: as the next entry of
// the served feed, signed by a manager at the verified membership head, within the caps.
func verifyRestart(cfg Config, served Served, r vault.FeedRestart) error {
	id, err := cfg.Identity.Identity()
	if err != nil {
		return err
	}
	s, err := vaultclient.NewSession(cfg.User, cfg.Org, id)
	if err != nil {
		return err
	}
	if _, err := s.OpenHistory(vaultclient.HistoryInput{Kind: cfg.Kind, Invite: cfg.Invite, Records: served.Membership, Keys: cfg.Keys,
		Checkpoint: served.MembershipCheckpoint, WitnessKey: cfg.WitnessKey, FirstOpen: true}); err != nil {
		return fmt.Errorf("verify restart: %w", err)
	}
	tree := vaultclient.NewTree(cfg.Invite.Vault)
	if err := s.VerifyFeed(tree, served.Feed); err != nil {
		return fmt.Errorf("verify restart: %w", err)
	}
	if err := s.VerifyFeed(tree, []vault.FeedEntry{{Seq: tree.Cursor() + 1, Restart: &r}}); err != nil || tree.Epoch() != r.Epoch {
		return fmt.Errorf("the signed restart does not verify as the feed's next entry: %v", err)
	}
	return nil
}

// sameJSON compares stored text as JSON values when both parse, else as bytes.
func sameJSON(a, b string) bool {
	if a == b {
		return true
	}
	var x, y any
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && reflect.DeepEqual(x, y)
}

func sameState(want, got State) error {
	switch {
	case !sameHead(got.MembershipPin, want.MembershipPin):
		return fmt.Errorf("membership pin %+v, want %+v", got.MembershipPin, want.MembershipPin)
	case !sameHead(got.FeedPin, want.FeedPin):
		return fmt.Errorf("feed pin %+v, want %+v", got.FeedPin, want.FeedPin)
	case (got.SeenPin == nil) != (want.SeenPin == nil) || got.SeenPin != nil && *got.SeenPin != *want.SeenPin:
		return fmt.Errorf("record pin %+v, want %+v", got.SeenPin, want.SeenPin)
	case (got.Cancelled == nil) != (want.Cancelled == nil) || got.Cancelled != nil && !sameJSON(*got.Cancelled, *want.Cancelled):
		return errors.New("cancelled list differs")
	case got.SeenGeneration != want.SeenGeneration:
		return fmt.Errorf("generation floor %d, want %d", got.SeenGeneration, want.SeenGeneration)
	case got.CancelledRecorded != want.CancelledRecorded:
		return fmt.Errorf("cancelled count %d, want %d", got.CancelledRecorded, want.CancelledRecorded)
	case !slices.Equal(slices.Sorted(maps.Keys(got.Intents)), slices.Sorted(maps.Keys(want.Intents))):
		return fmt.Errorf("intents %v, want %v", slices.Sorted(maps.Keys(got.Intents)), slices.Sorted(maps.Keys(want.Intents)))
	case !slices.EqualFunc(got.Refused, want.Refused, sameJSON):
		return fmt.Errorf("refused writes %v, want %v", got.Refused, want.Refused)
	case !slices.Equal(slices.Sorted(slices.Values(got.Acks)), slices.Sorted(slices.Values(want.Acks))):
		return fmt.Errorf("acknowledgements %v, want %v", got.Acks, want.Acks)
	}
	for id, text := range want.Intents {
		if !sameJSON(got.Intents[id], text) {
			return fmt.Errorf("intent %s differs", id)
		}
	}
	return nil
}

// HeadPin is the record pin of KyIdentity's head after the step, or nil.
func (s *ServedTransport) HeadPin() *vaultclient.SeenPin {
	if len(s.logs) == 0 {
		return nil
	}
	last := s.logs[len(s.logs)-1]
	if len(last.Links) == 0 {
		return nil
	}
	l := last.Links[len(last.Links)-1].Link
	return &vaultclient.SeenPin{Log: last.Index, Head: vault.Head{Log: s.ids[len(s.ids)-1], Sequence: l.Sequence, Hash: l.Hash()}}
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
