//go:build !js

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestSafetyVectorsMatchPinnedModule keeps testdata/safety-number.json (read by the js/wasm
// tests, which cannot locate the module) byte-identical to the pinned ky-primitives copy.
func TestSafetyVectorsMatchPinnedModule(t *testing.T) {
	dir, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/Busnes-app/ky-primitives").Output()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join(strings.TrimSpace(string(dir)), "kt", "testdata", "safety-number.json"))
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("testdata/safety-number.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("testdata/safety-number.json differs from the pinned ky-primitives kt/testdata copy; copy it again")
	}
}
