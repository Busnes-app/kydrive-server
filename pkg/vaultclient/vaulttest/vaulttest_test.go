package vaulttest

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	fixturesOnce sync.Once
	fixtures     Fixtures
	fixturesErr  error
)

// exported generates the fixtures once and reads them back from JSON, so every run checks
// that an export is self-contained.
func exported(t *testing.T) []Scenario {
	t.Helper()
	fixturesOnce.Do(func() {
		var f Fixtures
		if f, fixturesErr = Generate(time.Now()); fixturesErr != nil {
			return
		}
		var buf bytes.Buffer
		if fixturesErr = json.NewEncoder(&buf).Encode(f); fixturesErr != nil {
			return
		}
		dec := json.NewDecoder(&buf)
		dec.DisallowUnknownFields()
		fixturesErr = dec.Decode(&fixtures)
	})
	if fixturesErr != nil {
		t.Fatal(fixturesErr)
	}
	return fixtures.Scenarios
}

func reference(t *testing.T, cfg Config) Device { return NewReference(cfg, NewMemoryStorage()) }

// The reference client passes every scenario through the in-memory adapter.
func TestReferenceConformance(t *testing.T) {
	Run(t, exported(t), reference)
}

// The suite covers the threat-model cases rows 6 and 7 of the build plan name.
func TestScenarioCoverage(t *testing.T) {
	names := map[string]bool{}
	for _, sc := range exported(t) {
		if names[sc.Name] {
			t.Errorf("duplicate scenario %s", sc.Name)
		}
		names[sc.Name] = true
		if sc.Spec == "" || len(sc.Steps) == 0 {
			t.Errorf("%s: no spec reference or steps", sc.Name)
		}
	}
	for _, want := range []string{
		"feed/tree-rollback", "feed/file-rollback", "feed/fork-at-pin", "feed/witness-ahead", "feed/missing-restart",
		"record/slot-past-the-feed", "record/unavailable-newer-head", "record/replayed-older-entry", "record/forked-slot", "record/forked-record-pin", "record/gap-in-compacted-log",
		"restore/valid-notice", "restore/notice-reused-after-its-restart", "restore/notice-with-another-lost", "restore/notice-expired",
		"caps/64-epochs-ahead", "caps/65-epochs-ahead", "caps/lifetime-epoch-255", "caps/lifetime-epoch-256",
		"intent/delayed-commit", "intent/committed-before-cancel", "intent/expired-not-held", "intent/crash-before-save",
		"intent/crash-after-commit", "intent/crash-after-publish", "intent/id-format",
		"cancelled/kept-for-the-vault-lifetime", "cancelled/record-at-another-position", "cancelled/257th-keeps-the-vault-held",
		"cancelled/damaged-zero-bytes",
	} {
		if !names[want] {
			t.Errorf("missing scenario %s", want)
		}
	}
}

// Each check the suite exists for fails a scenario when a client drops it.
func TestSuiteCatchesMissingChecks(t *testing.T) {
	scenarios := exported(t)
	for name, mutate := range map[string]func(*Reference){
		"cancelled list": func(r *Reference) { r.skipCancelled = true },
		"seen record":    func(r *Reference) { r.skipRecord = true },
		"local pin":      func(r *Reference) { r.skipPin = true },
	} {
		failed := 0
		for _, sc := range scenarios {
			r := NewReference(sc.Config, NewMemoryStorage())
			mutate(r)
			if Play(sc, r) != nil {
				failed++
			}
		}
		if failed == 0 {
			t.Errorf("a client without the %s check passes the suite", name)
		}
	}
}

// A device holding a record pin refuses a newer head while the record is unavailable.
func TestPinnedSeenRecordUnavailable(t *testing.T) {
	var picked []Scenario
	for _, sc := range exported(t) {
		if strings.HasPrefix(sc.Name, "record/unavailable-") {
			picked = append(picked, sc)
		}
	}
	if len(picked) != 3 {
		t.Fatalf("%d unavailable-record scenarios", len(picked))
	}
	Run(t, picked, reference)
	for _, sc := range picked[:1] {
		r := NewReference(sc.Config, NewMemoryStorage())
		r.skipRecord = true
		if Play(sc, r) == nil {
			t.Errorf("%s passes without the record check", sc.Name)
		}
	}
}

// A device that stores nothing between starts fails: the suite reads state back through the
// adapter's storage.
func TestSuiteCatchesLostStorage(t *testing.T) {
	failed := 0
	for _, sc := range exported(t) {
		if Play(sc, forgetful{NewReference(sc.Config, NewMemoryStorage())}) != nil {
			failed++
		}
	}
	if failed == 0 {
		t.Error("a device that forgets its storage passes the suite")
	}
}

type forgetful struct{ *Reference }

func (f forgetful) Seed(State) error { return nil }

// Intent IDs older than the time format, or without one, are refused by the format check.
func TestIntentIDFormat(t *testing.T) {
	now := time.UnixMilli(0x0123456789ab)
	id, err := NewReference(Config{}, NewMemoryStorage()).NewIntentID(now)
	if err != nil || checkIntentID(id, now.UnixMilli()) != nil || !strings.HasPrefix(id, "0123456789ab") {
		t.Fatalf("id %q: %v", id, err)
	}
	for _, bad := range []string{strings.Repeat("0", 32), "0123456789AB" + id[12:], id[:31], "0123456789ab00000000000000000000"} {
		if checkIntentID(bad, now.UnixMilli()) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
