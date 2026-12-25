package api_test

import (
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
)

// Browser-origin hardening, after Joplin's Web Clipper flaw (GHSA-9728-v7ww-mxjv): a pairing
// endpoint with wildcard CORS and no Origin check let any web page mint a full-access token.

const evilOrigin = "https://evil.example"

// No response ever grants "*" or a foreign origin; routes reflect only the app's own origin.
// Excalidraw routes included.
func TestCORSNeverGrantsAnotherOrigin(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	routes := []struct{ method, path string }{
		{"GET", "/excalidraw/fonts/Xiaolai/x.woff2"}, {"GET", "/whiteboard.html"},
		{"GET", "/api/drive/workspaces"}, {"OPTIONS", "/api/devices"}, {"POST", "/api/devices/approve"},
		{"GET", "/"}, {"GET", "/healthz"},
	}
	// With both vault keys the app's own origin is also the vault browser origin: vault routes
	// reflect it without credentials, and still never another origin.
	vaultCfg := *cfg
	vaultCfg.Vault = config.VaultConfig{Publisher: vaultSigningKey(t), Witness: vaultSigningKey(t).Public(), WitnessURL: "https://witness.example.test"}
	vaultSrv := api.NewServer(&vaultCfg, st)
	vaultRoutes := append(slices.Clone(routes), []struct{ method, path string }{
		{"OPTIONS", "/api/vaults/x/records"}, {"POST", "/api/vaults/x/records"}, {"GET", "/api/vault-keys/x"},
		{"POST", "/api/vault-recovery"}, {"GET", "/api/vault-witness/" + strings.Repeat("a", 64)}, {"GET", "/api/vault-seen-witness/" + strings.Repeat("a", 64)},
		{"POST", "/api/vault-browser/token"}, {"GET", "/api/vault/config"},
		{"OPTIONS", "/api/vault-uploads/x"}, {"PUT", "/api/vault-uploads/x"},
	}...)
	for _, server := range []struct {
		srv    *api.Server
		routes []struct{ method, path string }
	}{{srv, routes}, {vaultSrv, vaultRoutes}} {
		srv := server.srv
		for _, rt := range server.routes {
			checkOrigins(t, srv, cfg.Server.AppURL, rt.method, rt.path)
		}
	}
	preflight := httptest.NewRequest("OPTIONS", "/api/vault-witness/x", nil)
	preflight.Header.Set("Origin", cfg.Server.AppURL)
	if allowed := serve(vaultSrv, preflight).Header().Get("Access-Control-Allow-Headers"); !slices.Contains(strings.Split(allowed, ", "), "KyDrive-Vault") {
		t.Errorf("the vault page may not name the vault to a witness route: %q", allowed)
	}
	// Only ServeHTTP may set CORS headers: a new source must be reviewed against this test.
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() && (d.Name() == "node_modules" || d.Name() == ".git" || d.Name() == "dist") {
			return skipDir(d, err)
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "Access-Control-Allow") && filepath.ToSlash(p) != "../../internal/api/server.go" {
			t.Errorf("%s sets CORS headers; only ServeHTTP may", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func skipDir(d fs.DirEntry, err error) error {
	if err != nil {
		return err
	}
	return fs.SkipDir
}

// checkOrigins sends method path with no Origin, a foreign one, "null" and the app's own.
func checkOrigins(t *testing.T, srv *api.Server, app, method, path string) {
	t.Helper()
	for _, origin := range []string{"", evilOrigin, "null", app} {
		req := httptest.NewRequest(method, path, strings.NewReader("{}"))
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		acao := rec.Header().Get("Access-Control-Allow-Origin")
		switch {
		case acao == "*" || (acao != "" && acao != app):
			t.Errorf("%s %s Origin %q: Access-Control-Allow-Origin %q", method, path, origin, acao)
		case origin == app && acao != origin:
			t.Errorf("%s %s: the app's own origin not reflected (%q)", method, path, acao)
		case rec.Header().Get("Access-Control-Allow-Credentials") != "" && acao == "":
			t.Errorf("%s %s Origin %q: credentials allowed without an origin grant", method, path, origin)
		}
		if !strings.Contains(rec.Header().Get("Vary"), "Origin") {
			t.Errorf("%s %s: no Vary: Origin, so a cache could mix origins", method, path)
		}
	}
}
