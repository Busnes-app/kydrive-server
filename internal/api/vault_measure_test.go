package api_test

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/vault"
)

// Counters for scripts/measure-cryptpad.mjs. Measurement only: no assertion.
type driveMeter struct {
	requests, relayChecks, relayRefused, limited  atomic.Int64
	versionPuts, versionBytes, checkpointPuts     atomic.Int64
	checkpointBytes, sessions, otherVaultRequests atomic.Int64
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func (m *driveMeter) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)
		code := rec.code
		if code == 0 {
			code = 200
		}
		m.requests.Add(1)
		if code == http.StatusTooManyRequests {
			m.limited.Add(1)
		}
		path := r.URL.Path
		switch {
		case path == "/api/vault-relay/check":
			m.relayChecks.Add(1)
			if code >= 400 {
				m.relayRefused.Add(1)
			}
		case path == "/api/vault-relay/checkpoint" && r.Method == "PUT" && code == 201:
			m.checkpointPuts.Add(1)
			m.checkpointBytes.Add(r.ContentLength)
		case strings.Contains(path, "/versions/") && r.Method == "PUT" && code < 300:
			m.versionPuts.Add(1)
			m.versionBytes.Add(r.ContentLength)
		case strings.HasSuffix(path, "/editor/session"):
			m.sessions.Add(1)
		case strings.HasPrefix(path, "/api/vault"):
			m.otherVaultRequests.Add(1)
		}
	})
}

func procStatusKiB(field string) int64 {
	raw, _ := os.ReadFile("/proc/self/status")
	for line := range strings.SplitSeq(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, field+":"); ok {
			n, _ := strconv.ParseInt(strings.TrimSuffix(strings.TrimSpace(rest), " kB"), 10, 64)
			return n
		}
	}
	return 0
}

func (m *driveMeter) serveStats(dataDir string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		var usage syscall.Rusage
		_ = syscall.Getrusage(syscall.RUSAGE_SELF, &usage)
		var stored int64
		_ = filepath.WalkDir(dataDir, func(_ string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				if info, err := d.Info(); err == nil {
					stored += info.Size()
				}
			}
			return nil
		})
		cpu := time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
		_ = json.NewEncoder(w).Encode(map[string]any{
			"t": time.Now().UnixMilli(), "rss_kib": procStatusKiB("VmRSS"), "hwm_kib": procStatusKiB("VmHWM"),
			"cpu_s": cpu.Seconds(), "data_bytes": stored,
			"requests": m.requests.Load(), "relay_checks": m.relayChecks.Load(), "relay_refused": m.relayRefused.Load(),
			"limited": m.limited.Load(), "version_puts": m.versionPuts.Load(), "version_bytes": m.versionBytes.Load(),
			"checkpoint_puts": m.checkpointPuts.Load(), "checkpoint_bytes": m.checkpointBytes.Load(),
			"sessions": m.sessions.Load(), "other_vault": m.otherVaultRequests.Load(),
		})
	}
}

// TestVaultCryptPadMeasure stages the same stack as TestVaultBrowserPersonalVault with the
// CryptPad fixture and hands it to the cost harness. See
// docs/superpowers/specs/2026-11-29-cryptpad-cost-measurements.md.
func TestVaultCryptPadMeasure(t *testing.T) {
	t.Parallel()
	out, fixture := os.Getenv("KYDRIVE_CRYPTPAD_MEASURE"), os.Getenv("KYDRIVE_CRYPTPAD_INTEGRATION_FIXTURE")
	if out == "" || fixture == "" {
		t.Skip("set KYDRIVE_CRYPTPAD_MEASURE=/absolute/result.json and KYDRIVE_CRYPTPAD_INTEGRATION_FIXTURE")
	}
	users, err := strconv.Atoi(os.Getenv("KYDRIVE_CRYPTPAD_USERS"))
	if err != nil || users < 1 || users > 30 {
		t.Fatal("set KYDRIVE_CRYPTPAD_USERS to 1-30")
	}
	_, st, cfg := setupTestServer(t)
	assets := t.TempDir()
	front := httptest.NewServer(http.FileServer(http.Dir(assets)))
	defer front.Close()
	publisher, witnessKey := vaultSigningKey(t), vaultSigningKey(t)
	witness, err := vault.InitializeWitness(t.Context(), filepath.Join(t.TempDir(), "witness.db"), filepath.Join(t.TempDir(), "witness.marker"), witnessKey, publisher.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer witness.Close()
	witnessHandler := witness.Handler()
	witnessHTTP := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != front.URL {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", front.URL)
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type")
		if r.Method == http.MethodOptions {
			w.WriteHeader(204)
			return
		}
		witnessHandler.ServeHTTP(w, r)
	}))
	defer witnessHTTP.Close()
	driveHTTP := httptest.NewUnstartedServer(nil)
	cfg.Server.AppURL = "http://" + driveHTTP.Listener.Addr().String()
	cfg.Security.CookieSecure = false
	cfg.Vault = config.VaultConfig{Publisher: publisher, Witness: witnessKey.Public(), BrowserOrigin: front.URL}
	srv := api.NewServer(cfg, st)
	names := make([]string, users)
	for i := range names {
		names[i] = fmt.Sprintf("vaultm%02d", i)
		loginAs(t, srv, st, names[i], "user")
	}
	meter := &driveMeter{}
	// Linking 20 browsers from one address meets the 240/min vault-request limit, and that setup
	// is not what is measured. Spread setup over documentation-range addresses; the harness's
	// POST to the stats server ends setup, so the measured window has the product limits.
	var setup atomic.Bool
	setup.Store(true)
	driveHandler := meter.wrap(srv)
	driveHTTP.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if setup.Load() {
			r.RemoteAddr = fmt.Sprintf("198.19.0.%d:1", time.Now().UnixNano()%64+1)
		}
		driveHandler.ServeHTTP(w, r)
	})
	driveHTTP.Start()
	defer driveHTTP.Close()
	stats := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			setup.Store(false)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		meter.serveStats(os.Getenv("KY_DATA_DIR"))(w, r)
	}))
	defer stats.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	authority := meter.wrap(srv)
	if os.Getenv("KYDRIVE_CRYPTPAD_RELAY_LIMIT") == "spread" {
		// Measure past the 6,000/min per-IP relay-check limit: rotate the gateway's checks over
		// 64 documentation-range addresses. Results record this; the product limit is unchanged.
		var n atomic.Uint64
		inner := authority
		authority = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r.RemoteAddr = fmt.Sprintf("198.18.0.%d:1", n.Add(1)%64+1)
			inner.ServeHTTP(w, r)
		})
	}
	var project string
	// Registered first, so it runs after the fixture's compose down: drop this run's gateway image.
	t.Cleanup(func() {
		if project != "" {
			_ = exec.Command("docker", "rmi", project+"-gateway").Run()
		}
	})
	stage := startVaultGateway(t, ctx, front.URL+",http://localhost:18951", authority)
	containers := map[string]string{}
	for _, service := range []string{"gateway", "relay"} {
		id, err := stage.compose(ctx, nil, "ps", "-q", "--no-trunc", service)
		if err != nil || strings.TrimSpace(string(id)) == "" {
			t.Fatalf("%s container: %v", service, err)
		}
		containers[service] = strings.TrimSpace(string(id))
	}
	label, err := exec.CommandContext(ctx, "docker", "inspect", "-f", `{{index .Config.Labels "com.docker.compose.project"}}`, containers["gateway"]).Output()
	if err != nil {
		t.Fatal(err)
	}
	project = strings.TrimSpace(string(label))
	cmd := exec.CommandContext(t.Context(), "../../scripts/build-vault-browser.sh", assets, driveHTTP.URL, witnessHTTP.URL,
		base64.StdEncoding.EncodeToString(witnessKey.Public().Bytes()), "http://localhost:18951", stage.url)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build browser: %v %s", err, out)
	}
	stack, _ := json.Marshal(map[string]any{
		"drive": driveHTTP.URL, "editor": front.URL, "witness": witnessHTTP.URL, "gateway": stage.url, "pin": stage.pin,
		"fixture": fixture, "stats": stats.URL, "users": names, "containers": containers, "out": out,
		"relayLimit": cmp.Or(os.Getenv("KYDRIVE_CRYPTPAD_RELAY_LIMIT"), "product"), "project": project,
	})
	cmd = exec.CommandContext(t.Context(), "node", "../../scripts/measure-cryptpad.mjs", string(stack))
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("measurement run: %v", err)
	}
}
