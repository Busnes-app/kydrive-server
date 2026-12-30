package api_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// twoReplicas is setupMultiServer's server and a second replica on the same PostgreSQL
// database, each with its own store, as two hosts run them (tenancy design R4).
func twoReplicas(t *testing.T) (*multiAPI, *api.Server) {
	t.Helper()
	if !testdb.Postgres() {
		t.Skip("PostgreSQL only: replicas share this state there; SQLite keeps it in memory")
	}
	m := setupMultiServer(t)
	return m, anotherReplica(t, m)
}

// anotherReplica is one more replica on m's database, with its own store and its own iphash key.
func anotherReplica(t *testing.T, m *multiAPI) *api.Server {
	t.Helper()
	st, err := store.Open(context.Background(), m.cfg.Database, m.cfg.Security.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	drive.AdmitOlderProgramsForTest(st.Drive(), true) // its tests sign as a full link
	srv := api.NewServer(m.cfg, st)
	t.Cleanup(srv.Close)
	return srv
}

// Each replica keys per-address windows under its own iphash
// key, so they bind per replica. ponytail: an address meets at most replicas x limit; the
// upgrade path is a replica-shared ephemeral key. Address-free windows stay shared.
func TestReplicaAddressWindows(t *testing.T) {
	m, b := twoReplicas(t)
	const peer = "198.51.100.20:1"
	for i := 1; i <= 20; i++ {
		if code := tokenStatus(t, m.srv, peer, ""); code != http.StatusBadRequest {
			t.Fatalf("attempt %d answered %d, want 400", i, code)
		}
	}
	if code := tokenStatus(t, m.srv, peer, ""); code != http.StatusTooManyRequests {
		t.Fatalf("attempt 21 answered %d, want 429", code)
	}
	if code := tokenStatus(t, b, peer, ""); code != http.StatusBadRequest {
		t.Fatalf("the other replica answered %d; its own key gives the address its own window", code)
	}
	if !api.AllowAttemptForTest(m.srv, "password-change-user:x", 1, time.Minute) || api.AllowAttemptForTest(b, "password-change-user:x", 1, time.Minute) {
		t.Fatal("an address-free window is not shared between replicas")
	}
}

// After rate-limited requests in shared mode, no table holds the client's address or its /64:
// shared_windows carries iphash tokens only, and the limits still bind per address.
func TestSharedStateHoldsNoClientAddress(t *testing.T) {
	m, _ := twoReplicas(t)
	for i := 0; i < 21; i++ {
		limitedCalls(t, m.srv, "198.51.100.40:4000")
		limitedCalls(t, m.srv, fmt.Sprintf("[2001:db8:40:1::%x]:4000", 7+i))
	}
	if code := tokenStatus(t, m.srv, "198.51.100.40:4000", ""); code != http.StatusTooManyRequests {
		t.Fatalf("the IPv4 window did not bind: %d", code)
	}
	if code := tokenStatus(t, m.srv, "[2001:db8:40:1::ffff]:4000", ""); code != http.StatusTooManyRequests {
		t.Fatalf("the /64 window did not bind: %d", code)
	}
	if code := tokenStatus(t, m.srv, "198.51.100.43:4000", ""); code == http.StatusTooManyRequests {
		t.Fatal("another address shares the window")
	}
	var hashed int
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM shared_windows WHERE key LIKE '%iph_%'`).Scan(&hashed); err != nil || hashed == 0 {
		t.Fatalf("no hashed windows (%d, %v)", hashed, err)
	}
	rows, err := m.db.Query(`SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := rows.Close(); err != nil || len(tables) == 0 {
		t.Fatalf("listing tables: %v (%d)", err, len(tables))
	}
	for _, table := range tables {
		rows, err := m.db.Query(`SELECT CAST(t AS TEXT) FROM "` + table + `" t`)
		if err != nil {
			t.Fatal(table, err)
		}
		for rows.Next() {
			var row string
			if err := rows.Scan(&row); err != nil {
				t.Fatal(table, err)
			}
			for _, trace := range clientTraces {
				if strings.Contains(row, trace) {
					t.Fatalf("%s holds the client address %q: %s", table, trace, row)
				}
			}
		}
		if err := rows.Close(); err != nil {
			t.Fatal(table, err)
		}
	}
}

// A signed device request captured on its way to one replica cannot be replayed to another.
func TestReplicasRefuseAReplayedDeviceSignature(t *testing.T) {
	t.Parallel()
	m, b := twoReplicas(t)
	drive.AdmitOlderProgramsForTest(m.st.Drive(), true) // full links are what this tests
	d := linkSigned(t, m.srv, m.session["a1"], api.DeviceOriginForTest(m.srv))
	r := d.request("GET", "/api/drive/workspaces", nil)
	replay := r.Clone(context.Background())
	if got := serve(m.srv, r); got.Code != http.StatusOK {
		t.Fatalf("first: %d %s", got.Code, got.Body.String())
	}
	if got := serve(b, replay); got.Code != http.StatusUnauthorized || strings.Contains(got.Body.String(), "program_not_supported") {
		t.Fatalf("replay to the other replica: %d %s, want 401 for the replay", got.Code, got.Body.String())
	}
	if got := serve(b, d.request("GET", "/api/drive/workspaces", nil)); got.Code != http.StatusOK {
		t.Fatalf("a new request to the other replica: %d %s", got.Code, got.Body.String())
	}
}

// A KyPost event ID accepted by one replica is a replay on the other, until it is forgotten
// (the 429 and 5xx answers do that), after which the sender's retry is accepted.
func TestReplicasShareKyPostReplays(t *testing.T) {
	t.Parallel()
	m, b := twoReplicas(t)
	ga, gb := api.KyPostReplayForTest(m.srv), api.KyPostReplayForTest(b)
	at := time.Now()
	if err := ga.Check("evt-1", at); err != nil {
		t.Fatal(err)
	}
	if err := gb.Check("evt-1", at); !errors.Is(err, syncauth.ErrReplay) {
		t.Fatalf("the other replica's check: %v, want ErrReplay", err)
	}
	gb.(syncauth.Forgetter).Forget("evt-1")
	if err := ga.Check("evt-1", at); err != nil {
		t.Fatalf("the retry after Forget: %v", err)
	}
}

// When the shared state cannot answer, a limit refuses: it never falls back to a fresh window.
func TestSharedStateFailureRefuses(t *testing.T) {
	m, _ := twoReplicas(t)
	if _, err := m.db.Exec(`DROP TABLE shared_windows`); err != nil {
		t.Fatal(err)
	}
	if code := tokenStatus(t, m.srv, "198.51.100.25:1", ""); code != http.StatusTooManyRequests {
		t.Fatalf("a limited route with the windows table gone answered %d, want 429", code)
	}
}
