package api_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/api"
)

// limitedCalls sends one request from peer to each per-address limiter a signed-out client can
// reach in both modes: sign-in (per-address and per-account windows), the device token
// exchange, the TLS pin and an anonymous public link.
func limitedCalls(t *testing.T, srv *api.Server, peer string) {
	t.Helper()
	exemptCall(t, srv, "POST", "/api/auth/login", `{"username":"staff","password":"WrongPass123!"}`, peer, "", nil)
	tokenStatus(t, srv, peer, "")
	exemptCall(t, srv, "GET", "/api/devices/tls-pin", "", peer, "", nil)
	exemptCall(t, srv, "GET", "/api/public/AAAAAAAAAAAAAAAAAAAAAA", "", peer, "", nil)
}

// clientTraces is what must never appear in limiter state for a client at these addresses:
// the IPv4 address, the IPv6 address and its /64.
var clientTraces = []string{"198.51.100.40", "2001:db8:40:1::7", "2001:db8:40:1::", "2001:db8:40:1:"}

// Every limiter key carries the client as an iphash bucket token, never as an address.
func TestLimiterKeysHoldNoAddress(t *testing.T) {
	t.Parallel()
	srv, _, _ := setupTestServer(t)
	limitedCalls(t, srv, "198.51.100.40:4000")
	limitedCalls(t, srv, "[2001:db8:40:1::7]:4000")
	keys := api.AttemptKeysForTest(srv)
	v4, v6 := api.LimiterAddrForTest(srv, "198.51.100.40"), api.LimiterAddrForTest(srv, "2001:db8:40:1::7")
	var sawV4, sawV6 bool
	for _, k := range keys {
		for _, trace := range clientTraces {
			if strings.Contains(k, trace) {
				t.Fatalf("limiter key %q holds the client address %q", k, trace)
			}
		}
		sawV4 = sawV4 || strings.Contains(k, v4)
		sawV6 = sawV6 || strings.Contains(k, v6)
	}
	if !sawV4 || !sawV6 || !strings.HasPrefix(v4, "iph_") {
		t.Fatalf("no hashed window for each client; keys: %v", keys)
	}
}

// Hashing keeps the limit per address: an IPv4 address and an IPv6 /64 each get one window,
// and a neighbour outside it keeps its own.
func TestLimiterBindsPerAddressAndSlash64(t *testing.T) {
	t.Parallel()
	srv, _, _ := setupTestServer(t)
	for i := 1; i <= 20; i++ {
		if code := tokenStatus(t, srv, "198.51.100.41:1", ""); code == http.StatusTooManyRequests {
			t.Fatalf("IPv4 attempt %d throttled", i)
		}
		if code := tokenStatus(t, srv, fmt.Sprintf("[2001:db8:41:1::%x]:1", i), ""); code == http.StatusTooManyRequests {
			t.Fatalf("IPv6 attempt %d throttled", i)
		}
	}
	if code := tokenStatus(t, srv, "198.51.100.41:1", ""); code != http.StatusTooManyRequests {
		t.Fatalf("IPv4 attempt 21 answered %d, want 429", code)
	}
	if code := tokenStatus(t, srv, "[2001:db8:41:1::ffff]:1", ""); code != http.StatusTooManyRequests {
		t.Fatalf("attempt 21 from another address in the /64 answered %d, want 429", code)
	}
	for _, peer := range []string{"198.51.100.42:1", "[2001:db8:41:2::1]:1"} {
		if code := tokenStatus(t, srv, peer, ""); code == http.StatusTooManyRequests {
			t.Fatalf("neighbour %s shares a window", peer)
		}
	}
}
