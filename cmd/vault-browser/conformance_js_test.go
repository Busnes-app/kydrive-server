package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"syscall/js"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient"
	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
)

// webDevice is the web client as the conformance suite's Device: every open and restore goes
// through the kyDriveVaultAsync global with a JavaScript transport, and everything it stores
// goes to the page's real localStorage under the browser key names. Each device is its own
// browser: its storage is put in the page's localStorage for each call and taken out after.
type webDevice struct {
	b     *browser
	cfg   vaulttest.Config
	saved map[string]string
}

// current is the device whose browser the page's globals serve.
var current *webDevice

// use runs f with this device's browser behind the page's globals and its storage in the page's
// localStorage.
func (d *webDevice) use(f func() error) error {
	if current != d {
		register(d.b)
		current = d
	}
	ls := js.Global().Get("localStorage")
	ls.Call("clear")
	for k, v := range d.saved {
		ls.Call("setItem", k, v)
	}
	err := f()
	d.saved = map[string]string{}
	for i := range ls.Get("length").Int() {
		k := ls.Call("key", i).String()
		d.saved[k] = ls.Call("getItem", k).String()
	}
	ls.Call("clear")
	return err
}

func newWebDevice(t *testing.T, cfg vaulttest.Config) *webDevice {
	t.Helper()
	id, err := cfg.Identity.Identity()
	if err != nil {
		t.Fatal(err)
	}
	session, err := vaultclient.NewSession(cfg.User, cfg.Org, id)
	if err != nil {
		t.Fatal(err)
	}
	b := &browser{account: account{Token: "kyd_conformance", User: cfg.User, Org: cfg.Org}, identity: id, vault: session}
	return &webDevice{b: b, cfg: cfg, saved: map[string]string{}}
}

func (d *webDevice) storage() vaulttest.Device {
	s, err := newBrowserStorage()
	if err != nil {
		panic(err)
	}
	return vaulttest.NewReference(d.cfg, s)
}

func (d *webDevice) Seed(s vaulttest.State) error {
	return d.use(func() error { return d.storage().Seed(s) })
}
func (d *webDevice) Snapshot() (state vaulttest.State, err error) {
	err = d.use(func() (err error) { state, err = d.storage().(*vaulttest.Reference).Snapshot(); return err })
	return state, err
}
func (d *webDevice) NewIntentID(now time.Time) (string, error) { return vaultclient.NewIntentID(now) }

// Recheck is the page's re-check (web/src/vault/client.ts VaultSession.recheck): it removes the
// record pin from this browser's storage, as the reference does.
func (d *webDevice) Recheck() error {
	return d.use(func() error { return d.storage().Recheck() })
}

// served is t as the page's transport object: each method takes a JSON string and returns a
// promise of one.
func served(t vaulttest.Transport) (js.Value, func()) {
	obj := js.Global().Get("Object").New()
	var funcs []js.Func
	var rest []vault.FeedEntry // what moreFeed gives, an entry at a time
	method := func(name string, f func(arg json.RawMessage) (any, error)) {
		fn := js.FuncOf(func(_ js.Value, args []js.Value) any {
			out, err := f(json.RawMessage(args[0].String()))
			if err != nil {
				return js.Global().Get("Promise").Call("reject", js.Global().Get("Error").New(err.Error()))
			}
			data, _ := json.Marshal(out)
			return js.Global().Get("Promise").Call("resolve", string(data))
		})
		funcs = append(funcs, fn)
		obj.Set(name, fn)
	}
	method("membership", func(json.RawMessage) (any, error) {
		records, cp, err := t.Membership()
		return map[string]any{"records": records, "checkpoint": cp}, err
	})
	method("feed", func(arg json.RawMessage) (any, error) {
		var from *feedFrom
		if err := json.Unmarshal(arg, &from); err != nil {
			return nil, err
		}
		if c, ok := t.(vaulttest.FeedContinuer); ok && from != nil {
			continued++
			entries, whole, err := c.FeedAfter(from.After, from.Lengths)
			return map[string]any{"entries": entries, "whole": whole}, err
		}
		entries, err := t.Feed()
		first := min(1, len(entries))
		rest = entries[first:]
		return map[string]any{"entries": entries[:first]}, err
	})
	method("moreFeed", func(json.RawMessage) (any, error) {
		next := min(1, len(rest))
		defer func() { rest = rest[next:] }()
		return map[string]any{"entries": rest[:next]}, nil
	})
	method("checkpoint", func(arg json.RawMessage) (any, error) {
		var log string
		_ = json.Unmarshal(arg, &log)
		cp, ok, err := t.Checkpoint(log)
		if !ok {
			return map[string]any{}, err
		}
		return map[string]any{"checkpoint": cp}, err
	})
	method("cancel", func(arg json.RawMessage) (any, error) {
		var id string
		_ = json.Unmarshal(arg, &id)
		answer, ok, err := t.Cancel(id)
		if !ok {
			return map[string]any{}, err
		}
		return map[string]any{"state": answer}, err
	})
	method("seenHeads", func(arg json.RawMessage) (any, error) {
		var in struct {
			Pin   *vaultclient.SeenPin `json:"pin"`
			Floor int64                `json:"floor"`
		}
		if err := json.Unmarshal(arg, &in); err != nil {
			return nil, err
		}
		return t.SeenHeads(in.Pin, in.Floor)
	})
	method("seenCheckpoint", func(arg json.RawMessage) (any, error) {
		var log string
		_ = json.Unmarshal(arg, &log)
		cp, known, available, err := t.SeenCheckpoint(log)
		if !known {
			return map[string]any{"available": available}, err
		}
		return map[string]any{"available": available, "checkpoint": cp}, err
	})
	method("putSeen", func(arg json.RawMessage) (any, error) {
		var w struct {
			vaultclient.SeenWrite
			Generation int64  `json:"generation"`
			Reserve    string `json:"reserve"`
		}
		if err := json.Unmarshal(arg, &w); err != nil {
			return nil, err
		}
		answer, err := t.PutSeen(w.SeenWrite, w.Generation, w.Reserve)
		return map[string]any{"answer": answer}, err
	})
	method("notice", func(json.RawMessage) (any, error) {
		n, err := t.Notice()
		return map[string]any{"notice": n}, err
	})
	return obj, func() {
		for _, f := range funcs {
			f.Release()
		}
	}
}

// async calls kyDriveVaultAsync as the page does and waits for its answer.
func (d *webDevice) async(action string, t vaulttest.Transport, ack []string) (vaulttest.Result, error) {
	obj, release := served(t)
	defer release()
	input, _ := json.Marshal(rollbackConfig{Config: d.cfg, Acknowledge: ack})
	v, err := await(js.Global().Call("kyDriveVaultAsync", action, string(input), obj))
	if err != nil {
		return vaulttest.Result{}, err
	}
	var out struct {
		Value vaulttest.Result `json:"value"`
		Error string           `json:"error"`
	}
	if err := json.Unmarshal([]byte(v.String()), &out); err != nil {
		return vaulttest.Result{}, err
	}
	if out.Error != "" {
		return vaulttest.Result{}, errors.New(out.Error)
	}
	return out.Value, nil
}

// Open is the page's flow: an open that asks for an acknowledgement stores nothing, and a user
// who chooses to open the restored copy opens again acknowledging the restart it named.
func (d *webDevice) Open(t vaulttest.Transport, ack bool) (res vaulttest.Result, err error) {
	// The newest date accepted stays with the page, whichever Session an open leaves it.
	newest := d.b.vault.Witnessed()
	defer func() {
		now := d.b.vault.Witnessed()
		accepted := res.Shown != nil || slices.Contains([]string{vaulttest.RolledBack, vaulttest.Behind, vaulttest.AckRequired}, res.Code)
		if err == nil && (now < newest || accepted && now == 0) {
			err = fmt.Errorf("%s: the newest date accepted is %d, was %d", res.Code, now, newest)
		}
	}()
	err = d.use(func() error {
		var acks []string
		res, err = d.async("rollbackOpen", t, nil)
		for err == nil && ack && res.Code == vaulttest.AckRequired && !slices.Contains(acks, res.Ack) {
			acks = append(acks, res.Ack)
			res, err = d.async("rollbackOpen", t, acks)
		}
		if err != nil {
			return err
		}
		// The page lists and reads files exactly when the open showed a head (a held vault too,
		// read-only): every list and read goes through what this open verified.
		if err := readPath(t, res); err != nil {
			return err
		}
		return d.reload(res)
	})
	return res, err
}

// reload is the page after a reload: of the feed this open verified it has only what it stored.
func (d *webDevice) reload(res vaulttest.Result) error {
	vault := d.cfg.Invite.Vault
	feed := func(vault string, sealed any) (js.Value, string) {
		out := js.Global().Call("kyDriveVaultFeed", vault, d.cfg.Device, sealed)
		if e := out.Get("error"); e.Type() == js.TypeString {
			return js.Value{}, e.String()
		}
		return out.Get("bytes"), ""
	}
	sealed, refusal := feed(vault, nil)
	if (refusal == "") != (res.Shown != nil) {
		return fmt.Errorf("%s: the feed to store: %q", res.Code, refusal)
	}
	if refusal != "" {
		return nil
	}
	if _, refusal := feed("00000000-0000-4000-8000-000000000001", nil); refusal == "" {
		return errors.New("the feed was sealed as another vault's")
	}
	if _, err := vaultCall("treeReset", map[string]any{"Vault": vault, "Whole": true}); err != nil {
		return err
	}
	if _, refusal := feed(vault, nil); refusal == "" {
		return errors.New("a whole reset left the feed")
	}
	if _, refusal := feed(vault, sealed); refusal != "" || d.b.kept == nil || d.b.kept.Confirmed() {
		return fmt.Errorf("the stored feed: %q", refusal)
	}
	return nil
}

// vaultCall is the page's kyDriveVault(action, json): its value, or its error.
func vaultCall(action string, input any) (json.RawMessage, error) {
	in, _ := json.Marshal(input)
	var out struct {
		Value json.RawMessage `json:"value"`
		Error string          `json:"error"`
	}
	if err := json.Unmarshal([]byte(js.Global().Call("kyDriveVault", action, string(in)).String()), &out); err != nil {
		return nil, err
	}
	if out.Error != "" {
		return nil, errors.New(out.Error)
	}
	return out.Value, nil
}

// readPath is the page's read path after an open, through the WebAssembly: list the verified
// tree from its root, then begin reading the newest version of every file it lists, with the
// manifest the server serves for it (openBegin opens only a revision the verified tree records).
// Both work exactly when the open showed a head, a held vault's included; after an open that
// showed nothing, nothing lists or opens.
func readPath(t vaulttest.Transport, res vaulttest.Result) error {
	shown := res.Shown != nil
	entries, err := t.Feed()
	if err != nil {
		return err
	}
	manifest := func(file string, n int64) *vault.Revision {
		for _, e := range entries {
			if e.Revision != nil && e.Revision.File == file && e.Revision.Number == n {
				return e.Revision
			}
		}
		return nil
	}
	type item struct {
		ID     string `json:"id"`
		Kind   string `json:"kind"`
		Latest int64  `json:"latest"`
	}
	read, folders := 0, []string{""}
	for len(folders) > 0 {
		parent := folders[0]
		folders = folders[1:]
		raw, err := vaultCall("treeList", map[string]string{"Parent": parent})
		if (err == nil) != shown {
			return fmt.Errorf("%s open: files listed %v, head shown %v", res.Code, err == nil, shown)
		}
		if err != nil {
			break
		}
		var items []item
		if err := json.Unmarshal(raw, &items); err != nil {
			return err
		}
		for _, it := range items {
			if it.Kind == "folder" {
				folders = append(folders, it.ID)
				continue
			}
			m := manifest(it.ID, it.Latest)
			if m == nil {
				continue
			}
			h, err := vaultCall("openBegin", map[string]any{"File": it.ID, "Number": it.Latest, "Manifest": m})
			if err != nil {
				return fmt.Errorf("%s open: the listed file %s version %d does not open: %v", res.Code, it.ID, it.Latest, err)
			}
			if _, err := vaultCall("streamClose", map[string]json.RawMessage{"Handle": h}); err != nil {
				return err
			}
			read++
		}
	}
	// Nothing opens after an open that showed nothing, the newest version included.
	if !shown {
		for i := len(entries) - 1; i >= 0; i-- {
			if m := entries[i].Revision; m != nil {
				if _, err := vaultCall("openBegin", map[string]any{"File": m.File, "Number": m.Number, "Manifest": m}); err == nil {
					return fmt.Errorf("%s open: a file opens though no head was shown", res.Code)
				}
				break
			}
		}
	}
	if shown {
		readsChecked++
		if res.Held {
			heldReads += read
		}
	}
	return nil
}

// continued counts the reads that continued the feed the page stored in the step before.
var continued int

// readsChecked counts the opens whose read path was checked, and heldReads the files read in a
// held (read-only) vault, so TestWebConformance knows the read path ran.
var readsChecked, heldReads int

func (d *webDevice) Restore(t vaulttest.Transport) (res vaulttest.Result, err error) {
	err = d.use(func() (err error) { res, err = d.async("rollbackRestore", t, nil); return err })
	return res, err
}

// The web client passes the rollback-protection conformance suite through the WebAssembly
// adapter and the browser's own localStorage, one scenario at a time on an empty storage.
// Node has no localStorage without --localstorage-file, so CI runs it in Chromium
// (web/browser/vault-conformance.spec.mjs); KYDRIVE_REQUIRE_BROWSER_STORAGE makes a missing
// storage a failure there.
func TestWebConformance(t *testing.T) {
	ls := js.Global().Get("localStorage")
	if ls.IsUndefined() || ls.IsNull() {
		if os.Getenv("KYDRIVE_REQUIRE_BROWSER_STORAGE") != "" {
			t.Fatal("no localStorage")
		}
		t.Skip("needs browser storage")
	}
	current = nil
	f, err := vaulttest.Generate(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pairs := 0
	for _, sc := range f.Scenarios {
		ls.Call("clear")
		devices := []vaulttest.Device{newWebDevice(t, sc.Config)}
		if sc.Second != nil {
			devices = append(devices, newWebDevice(t, sc.Second.Config))
			pairs++
		}
		if err := vaulttest.Play(sc, devices...); err != nil {
			t.Errorf("%s (%s): %v", sc.Name, sc.Spec, err)
		}
	}
	if len(f.Scenarios) < 40 || pairs < 2 {
		t.Fatalf("only %d scenarios, %d with two devices", len(f.Scenarios), pairs)
	}
	if readsChecked == 0 || heldReads == 0 {
		t.Fatalf("the read path ran after %d opens, and read %d files in held vaults", readsChecked, heldReads)
	}
	if continued < 30 {
		t.Fatalf("only %d opens continued a stored feed", continued)
	}
	ls.Call("clear")
}

// TestWebReadOnly: the page of an export-only sign-in (config read_only) opens and reads what the
// ordinary page does, and its device sends nothing (vaulttest TestReadOnlyDevice has every case).
func TestWebReadOnly(t *testing.T) {
	ls := js.Global().Get("localStorage")
	if ls.IsUndefined() || ls.IsNull() {
		t.Skip("needs browser storage")
	}
	current = nil
	f, err := vaulttest.Generate(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	read, wrote := 0, 0
	for _, sc := range f.Scenarios {
		if step := sc.Steps[0]; sc.Second != nil || step.Action != vaulttest.ActionOpen || step.Want.Code != vaulttest.OK {
			continue
		}
		for _, only := range []bool{false, true} {
			sc.Config.ReadOnly = only
			d := newWebDevice(t, sc.Config)
			if err := d.Seed(sc.Stored); err != nil {
				t.Fatal(err)
			}
			tr, err := vaulttest.NewServedTransport(sc.Steps[0].Served)
			if err != nil {
				t.Fatal(err)
			}
			res, err := d.Open(tr, sc.Steps[0].Acknowledge)
			if err != nil || res.Code != vaulttest.OK || res.Shown == nil {
				t.Fatalf("%s, read-only %v: %+v, %v", sc.Name, only, res, err)
			}
			sent := tr.Appended + len(tr.Reserved) + len(tr.Cancels)
			if only && (sent != 0 || !res.Held) {
				t.Errorf("%s: a read-only page sent %d requests, held %v", sc.Name, sent, res.Held)
			}
			if only {
				read++
			} else {
				wrote += sent
			}
		}
	}
	if read == 0 || wrote == 0 {
		t.Fatalf("%d scenarios read, %d requests sent by the ordinary page", read, wrote)
	}
	ls.Call("clear")
}
