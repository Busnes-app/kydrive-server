package main

import (
	"bytes"
	"encoding/base64"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// The command refuses a marker the state directory's backups would carry, refuses to serve a
// database restored behind its marker, and serves again only after -restore.
func TestWitnessCommandRestore(t *testing.T) {
	dir := t.TempDir()
	state, markers := filepath.Join(dir, "state"), filepath.Join(dir, "marker")
	for _, d := range []string{state, markers} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	keyFile, publisherFile := filepath.Join(dir, "witness.key"), filepath.Join(dir, "publisher.key")
	for _, f := range []string{keyFile, publisherFile} {
		if err := run([]string{"-generate-key", "-key-file", f}); err != nil {
			t.Fatal(err)
		}
	}
	key, err := vault.ReadSigningKey(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := vault.ReadSigningKey(publisherFile)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(markers, "witness.marker")
	flags := func(extra ...string) []string {
		return append([]string{"-state-dir", state, "-key-file", keyFile, "-marker-file", marker,
			"-publisher-key", base64.StdEncoding.EncodeToString(publisher.Public().Bytes())}, extra...)
	}
	serve := flags("-listen", "127.0.0.1:0", "-tls-cert", filepath.Join(dir, "absent.crt"), "-tls-key", filepath.Join(dir, "absent.key"))

	inside := flags("-initialize")
	for i, a := range inside {
		if a == marker {
			inside[i] = filepath.Join(state, "witness.marker")
		}
	}
	if err := run(inside); err == nil || !strings.Contains(err.Error(), "outside -state-dir") {
		t.Fatalf("marker inside the state directory: %v", err)
	}
	// One filesystem for both: a volume snapshot takes them back together, so it warns.
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	if err := run(flags("-initialize")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "same filesystem") {
		t.Fatalf("no warning for a marker on the state's filesystem: %q", logged.String())
	}

	db := filepath.Join(state, "witness.db")
	w, err := vault.OpenWitness(t.Context(), db, marker, key, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	link := vault.Link{Sequence: 1, Record: vault.Digest([]byte("create"))}
	receipt, err := vault.SignReceipt(publisher, link.Hash(), link)
	if err != nil {
		t.Fatal(err)
	}
	backup, err := os.ReadFile(db) // a copy taken before any head
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Advance(t.Context(), link.Hash(), []vault.Receipt{receipt}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if err := os.WriteFile(db, backup, 0600); err != nil {
		t.Fatal(err)
	}
	if err := run(serve); err == nil || !strings.Contains(err.Error(), "older than its rollback marker") {
		t.Fatalf("served a rolled-back database: %v", err)
	}
	if err := run(flags("-restore")); err != nil {
		t.Fatal(err)
	}
	// Past the marker check, serving fails only on the absent TLS files.
	if err := run(serve); err == nil || strings.Contains(err.Error(), "marker") {
		t.Fatalf("after -restore: %v", err)
	}
}

// -initialize -restored marks a fresh replacement witness as restored (lossy), while -restored
// without -initialize is refused (review r2 #2).
func TestWitnessCommandInitializeRestored(t *testing.T) {
	dir := t.TempDir()
	state, markers := filepath.Join(dir, "state"), filepath.Join(dir, "marker")
	for _, d := range []string{state, markers} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	keyFile, publisherFile := filepath.Join(dir, "witness.key"), filepath.Join(dir, "publisher.key")
	for _, f := range []string{keyFile, publisherFile} {
		if err := run([]string{"-generate-key", "-key-file", f}); err != nil {
			t.Fatal(err)
		}
	}
	key, err := vault.ReadSigningKey(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := vault.ReadSigningKey(publisherFile)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(markers, "witness.marker")
	flags := func(extra ...string) []string {
		return append([]string{"-state-dir", state, "-key-file", keyFile, "-marker-file", marker,
			"-publisher-key", base64.StdEncoding.EncodeToString(publisher.Public().Bytes())}, extra...)
	}

	if err := run(flags("-restored")); err == nil || !strings.Contains(err.Error(), "-restored") {
		t.Fatalf("-restored without -initialize: %v", err)
	}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	if err := run(flags("-initialize", "-restored")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logged.String(), "marked as restored") {
		t.Fatalf("no restored initialize notice: %q", logged.String())
	}
	w, err := vault.OpenWitness(t.Context(), filepath.Join(state, "witness.db"), marker, key, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	link := vault.Link{Sequence: 1, Record: vault.Digest([]byte("create"))}
	receipt, err := vault.SignReceipt(publisher, link.Hash(), link)
	if err != nil {
		t.Fatal(err)
	}
	cp, err := w.Advance(t.Context(), link.Hash(), []vault.Receipt{receipt})
	if err != nil {
		t.Fatal(err)
	}
	if cp.RestoredMS <= 0 {
		t.Fatalf("checkpoint from -initialize -restored has restored_ms = %d", cp.RestoredMS)
	}
}

// Low #3 (review r3): -restore prints distinct, accurate log messages for a missing marker
// (r.Replaced < 0) vs. a database whose restore stamp is behind an existing marker, as well as
// head-change loss and lossless restores.
func TestWitnessCommandRestoreLogMessages(t *testing.T) {
	dir := t.TempDir()
	state, markers := filepath.Join(dir, "state"), filepath.Join(dir, "marker")
	for _, d := range []string{state, markers} {
		if err := os.Mkdir(d, 0700); err != nil {
			t.Fatal(err)
		}
	}
	keyFile, publisherFile := filepath.Join(dir, "witness.key"), filepath.Join(dir, "publisher.key")
	for _, f := range []string{keyFile, publisherFile} {
		if err := run([]string{"-generate-key", "-key-file", f}); err != nil {
			t.Fatal(err)
		}
	}
	key, err := vault.ReadSigningKey(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := vault.ReadSigningKey(publisherFile)
	if err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(markers, "witness.marker")
	flags := func(extra ...string) []string {
		return append([]string{"-state-dir", state, "-key-file", keyFile, "-marker-file", marker,
			"-publisher-key", base64.StdEncoding.EncodeToString(publisher.Public().Bytes())}, extra...)
	}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)

	if err := run(flags("-initialize")); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(state, "witness.db")
	w, err := vault.OpenWitness(t.Context(), db, marker, key, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	link := vault.Link{Sequence: 1, Record: vault.Digest([]byte("create"))}
	receipt, err := vault.SignReceipt(publisher, link.Hash(), link)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Advance(t.Context(), link.Hash(), []vault.Receipt{receipt}); err != nil {
		t.Fatal(err)
	}
	w.Close()
	// Save a copy with counter=1, restored_ms=0.
	unstampedDB, err := os.ReadFile(db)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Missing marker with an existing counter (r.Replaced < 0, r.Lossy == true).
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	logged.Reset()
	if err := run(flags("-restore")); err != nil {
		t.Fatal(err)
	}
	if got := logged.String(); !strings.Contains(got, "no previous marker") ||
		!strings.Contains(got, "Checkpoints now carry the restore time") ||
		strings.Contains(got, "restore stamp is behind the marker") {
		t.Fatalf("missing-marker restore log = %q", got)
	}

	// 2. Restore stamp behind the marker with counter not behind (r.Replaced == r.Counter, dbRestoredMS < stored.restoredMS).
	if err := os.WriteFile(db, unstampedDB, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("1 1700000000000\n"), 0600); err != nil {
		t.Fatal(err)
	}
	logged.Reset()
	if err := run(flags("-restore")); err != nil {
		t.Fatal(err)
	}
	if got := logged.String(); !strings.Contains(got, "restore stamp is behind the marker") ||
		!strings.Contains(got, "Checkpoints now carry the restore time") ||
		strings.Contains(got, "no previous marker") {
		t.Fatalf("stamp-behind-marker restore log = %q", got)
	}

	// 3. Lossless restore (current database and marker agree on counter and restore stamp).
	logged.Reset()
	if err := run(flags("-restore")); err != nil {
		t.Fatal(err)
	}
	if got := logged.String(); !strings.Contains(got, "nothing lost") ||
		strings.Contains(got, "Checkpoints now carry the restore time") {
		t.Fatalf("lossless restore log = %q", got)
	}
}
