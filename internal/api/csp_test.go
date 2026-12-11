package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
)

const wantDefaultBaselineCSP = "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'"

func cspDirective(csp, name string) string {
	for _, part := range strings.Split(csp, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, name+" ") {
			return part
		}
	}
	return ""
}

// TestCryptPadCSP verifies that the CSP stays byte-identical when CryptPad is unconfigured,
// adds only the exact configured main and sandbox origins to frame-src and connect-src when
// configured (keeping guest/public routes and all other directives strict), and fails closed
// when any configured origin is malformed or unsafe.
func TestCryptPadCSP(t *testing.T) {
	t.Parallel()
	_, st, baseCfg := setupTestServer(t)

	getCSP := func(srv *api.Server, path string) string {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Header().Get("Content-Security-Policy")
	}

	// Without CryptPad configured: exact default CSP on API routes and no CryptPad origin on app routes.
	unconfigured := api.NewServer(baseCfg, st)
	if got := getCSP(unconfigured, "/api/settings"); got != wantDefaultBaselineCSP {
		t.Fatalf("unconfigured API CSP:\n got: %s\nwant: %s", got, wantDefaultBaselineCSP)
	}
	if got := getCSP(unconfigured, "/"); strings.Contains(got, "http://") || strings.Contains(got, "https://") {
		t.Fatalf("unconfigured app CSP contains remote origin: %s", got)
	}

	// With CryptPad main and sandbox origins configured: exact origins only in frame-src and connect-src.
	cpCfg := *baseCfg
	cpCfg.Server.Environment = "production"
	cpCfg.Server.AppURL = "https://drive.example.test"
	cpCfg.Vault = config.VaultConfig{
		CryptPadOrigin:        "https://pad.example.test",
		CryptPadSandboxOrigin: "https://sandbox.example.test",
	}
	configured := api.NewServer(&cpCfg, st)

	for _, path := range []string{"/api/settings", "/", "/drive/workspaces"} {
		got := getCSP(configured, path)
		if d := cspDirective(got, "connect-src"); d != "connect-src 'self' https://pad.example.test https://sandbox.example.test" {
			t.Errorf("%s connect-src = %q", path, d)
		}
		if d := cspDirective(got, "frame-src"); d != "frame-src 'self' https://pad.example.test https://sandbox.example.test" {
			t.Errorf("%s frame-src = %q", path, d)
		}
		if strings.Contains(got, "*") {
			t.Errorf("%s CSP contains wildcard: %s", path, got)
		}
		for _, strict := range []string{"default-src", "script-src", "style-src", "img-src", "font-src", "base-uri", "form-action", "frame-ancestors", "object-src", "worker-src"} {
			if d := cspDirective(got, strict); strings.Contains(d, "pad.example.test") || strings.Contains(d, "sandbox.example.test") {
				t.Errorf("%s widened %s: %s", path, strict, d)
			}
		}
	}

	// Guest and public link routes never widen their CSP for CryptPad.
	for _, path := range []string{"/g/", "/s/", "/api/public/abc"} {
		if got := getCSP(configured, path); strings.Contains(got, "pad.example.test") || strings.Contains(got, "sandbox.example.test") {
			t.Errorf("guest/public path %s widened CSP: %s", path, got)
		}
	}

	// Non-canonical valid origins emit their canonical ASCII forms in both API and app CSP.
	canonCfg := *baseCfg
	canonCfg.Server.Environment = "production"
	canonCfg.Server.AppURL = "https://drive.example.test"
	canonCfg.Vault = config.VaultConfig{
		CryptPadOrigin:        "https://[2001:0db8:0000:0000:0000:0000:0000:0001]:443/",
		CryptPadSandboxOrigin: "https://Bücher.Example.Test",
	}
	canonSrv := api.NewServer(&canonCfg, st)
	for _, path := range []string{"/api/settings", "/", "/drive/workspaces"} {
		got := getCSP(canonSrv, path)
		if d := cspDirective(got, "connect-src"); d != "connect-src 'self' https://[2001:db8::1] https://xn--bcher-kva.example.test" {
			t.Errorf("%s canonical connect-src = %q", path, d)
		}
		if d := cspDirective(got, "frame-src"); d != "frame-src 'self' https://[2001:db8::1] https://xn--bcher-kva.example.test" {
			t.Errorf("%s canonical frame-src = %q", path, d)
		}
	}
	for _, path := range []string{"/g/", "/s/", "/api/public/abc"} {
		if got := getCSP(canonSrv, path); strings.Contains(got, "2001:db8::1") || strings.Contains(got, "xn--bcher-kva") {
			t.Errorf("guest/public path %s widened canonical CSP: %s", path, got)
		}
	}

	// Malformed, wildcard, injected, partial, duplicate, equivalent or same-as-appURL origins fail closed.
	for _, tc := range []struct {
		name, appURL, main, sandbox string
	}{
		{"wildcard", "https://drive.example.test", "https://*.example.test", "https://sandbox.example.test"},
		{"directive injection", "https://drive.example.test", "https://pad.example.test; script-src 'unsafe-inline'", "https://sandbox.example.test"},
		{"only one origin", "https://drive.example.test", "https://pad.example.test", ""},
		{"duplicate origins", "https://drive.example.test", "https://pad.example.test", "https://pad.example.test"},
		{"same as app url", "https://drive.example.test", "https://drive.example.test", "https://sandbox.example.test"},
		{"http in prod", "https://drive.example.test", "http://localhost:18951", "https://sandbox.example.test"},
		{"shorthand ipv4 vs dotted quad", "https://drive.example.test", "https://127.1", "https://127.0.0.1"},
		{"octal ipv4 vs dotted quad", "https://drive.example.test", "https://0177.0.0.1", "https://127.0.0.1"},
		{"hex ipv4 vs dotted quad", "https://drive.example.test", "https://0x7f000001", "https://127.0.0.1"},
		{"decimal ipv4 vs dotted quad", "https://drive.example.test", "https://2130706433", "https://127.0.0.1"},
		{"expanded vs compressed ipv6", "https://drive.example.test", "https://[2001:0db8:0000::1]", "https://[2001:db8::1]"},
		{"unicode idn vs punycode", "https://drive.example.test", "https://bücher.example.test", "https://xn--bcher-kva.example.test"},
		{"unicode app url vs punycode", "https://bücher.example.test", "https://xn--bcher-kva.example.test", "https://sandbox.example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			badCfg := *baseCfg
			badCfg.Server.Environment = "production"
			badCfg.Server.AppURL = tc.appURL
			badCfg.Vault = config.VaultConfig{CryptPadOrigin: tc.main, CryptPadSandboxOrigin: tc.sandbox}
			badSrv := api.NewServer(&badCfg, st)
			if got := getCSP(badSrv, "/api/settings"); got != wantDefaultBaselineCSP {
				t.Fatalf("malformed %s widened API CSP: %s", tc.name, got)
			}
			if got := getCSP(badSrv, "/"); strings.Contains(got, "example.test") || strings.Contains(got, "localhost") || strings.Contains(got, "127.") || strings.Contains(got, "2001:") || strings.Contains(got, "unsafe-inline") {
				t.Fatalf("malformed %s widened app CSP: %s", tc.name, got)
			}
		})
	}
}
