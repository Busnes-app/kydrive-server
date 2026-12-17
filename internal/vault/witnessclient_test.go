package vault

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A pinned witness read accepts only a TLS leaf whose SubjectPublicKeyInfo digest is pinned; no
// pins leave the system's certificate checks alone.
func TestWitnessPin(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	defer srv.Close()
	leaf := srv.Certificate()
	cs := tls.ConnectionState{PeerCertificates: []*x509.Certificate{leaf}}
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	other := sha256.Sum256([]byte("another key"))
	for name, tc := range map[string]struct {
		cs   tls.ConnectionState
		pins [][]byte
		ok   bool
	}{
		"no pins":         {cs, nil, true},
		"pinned":          {cs, [][]byte{other[:], sum[:]}, true},
		"not pinned":      {cs, [][]byte{other[:]}, false},
		"no certificates": {tls.ConnectionState{}, [][]byte{sum[:]}, false},
	} {
		if err := checkWitnessPin(tc.cs, tc.pins); (err == nil) != tc.ok || err != nil && !errors.Is(err, ErrWitnessPin) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The reader refuses a witness that offers only TLS 1.2.
func TestWitnessGetterRequiresTLS13(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.TLS = &tls.Config{MaxVersion: tls.VersionTLS12}
	srv.StartTLS()
	defer srv.Close()
	get := WitnessGetter(srv.URL, nil, 0)
	// The version fails before the (untrusted) test certificate is ever checked.
	if _, err := get(t.Context(), "log"); err == nil || !strings.Contains(err.Error(), "protocol version") {
		t.Fatalf("a TLS 1.2 witness answered: %v", err)
	}
}
