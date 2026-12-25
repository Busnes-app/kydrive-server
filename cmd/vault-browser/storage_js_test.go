package main

import (
	"slices"
	"syscall/js"
	"testing"
)

// fakeStorage is a localStorage that logs every change, and throws on setting one key.
func fakeStorage(throwOn string) (ls js.Value, log func() []string) {
	ls = js.Global().Call("eval", `(throwOn => {
		const items = new Map(), log = [];
		return { log,
			get length() { return items.size; },
			key: i => [...items.keys()][i] ?? null,
			getItem: k => items.has(k) ? items.get(k) : null,
			setItem: (k, v) => { if (k === throwOn) throw new Error('quota'); log.push('set ' + k); items.set(k, String(v)); },
			removeItem: k => { log.push('remove ' + k); items.delete(k); } };
	})`).Invoke(throwOn)
	return ls, func() (out []string) {
		l := ls.Get("log")
		for i := 0; i < l.Length(); i++ {
			out = append(out, l.Index(i).String())
		}
		return out
	}
}

// A cancellation is saved before its intent is removed (rollback spec §4.4): a page that dies
// between the two keeps both, never neither.
func TestStorageSavesBeforeItRemoves(t *testing.T) {
	ls, log := fakeStorage("")
	s := browserStorage{ls}
	if err := s.Update(map[string][]byte{"cancelled": []byte("1"), "cancelled-recorded": []byte("1")}, []string{"intent"}); err != nil {
		t.Fatal(err)
	}
	if got := log(); slices.Index(got, "remove intent") != 2 || len(got) != 3 {
		t.Fatalf("changes in this order: %q", got)
	}
	// A key both set and removed is set.
	if err := s.Update(map[string][]byte{"pin": []byte("2")}, []string{"pin"}); err != nil {
		t.Fatal(err)
	}
	if v, ok, _ := s.Get("pin"); !ok || string(v) != "2" {
		t.Fatalf("a key set and removed reads %q, %v", v, ok)
	}
}

// A failed save puts every key back as it was, the intent included.
func TestStorageRollsBackAFailedUpdate(t *testing.T) {
	ls, _ := fakeStorage("cancelled")
	s := browserStorage{ls}
	if err := s.Update(map[string][]byte{"intent": []byte("x")}, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Update(map[string][]byte{"cancelled": []byte("1")}, []string{"intent"}); err == nil {
		t.Fatal("a failed save was reported as saved")
	}
	if v, ok, err := s.Get("intent"); err != nil || !ok || string(v) != "x" {
		t.Fatalf("the intent was lost: %q %v %v", v, ok, err)
	}
}
