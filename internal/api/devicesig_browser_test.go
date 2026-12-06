package api

import (
	"os"
	"strings"
	"testing"
)

// The browser adapter signs requests itself; its copy of the signed header list must match.
func TestVaultBrowserSignsTheServerHeaders(t *testing.T) {
	t.Parallel()
	src, err := os.ReadFile("../../cmd/vault-browser/main_js.go")
	if err != nil {
		t.Fatal(err)
	}
	want := `var signedHeaders = []string{"` + strings.Join(signedHeaders, `", "`) + `"}`
	if !strings.Contains(string(src), want) {
		t.Fatalf("cmd/vault-browser must declare %s", want)
	}
}
