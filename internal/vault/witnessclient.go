package vault

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// ErrWitnessPin is a witness TLS connection whose leaf key matches none of the configured pins.
var ErrWitnessPin = errors.New("witness TLS key is not pinned")

// WitnessGetter reads a log's current checkpoint from the witness at origin (GET /v1/logs/{log}):
// ErrMissing for a log the witness does not know. It follows no redirect, requires TLS 1.3, and
// with pins (SHA-256 of a leaf's SubjectPublicKeyInfo) accepts only a leaf whose key is one of
// them, on top of the system's certificate checks. Each request ends after timeout. The
// checkpoint is returned unverified: callers check it with the witness key. ErrMissing is the
// witness's unsigned word: the API signs heads, never absence.
func WitnessGetter(origin string, pins [][]byte, timeout time.Duration) func(ctx context.Context, log string) (Checkpoint, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS13, VerifyConnection: func(cs tls.ConnectionState) error {
		return checkWitnessPin(cs, pins)
	}}
	client := &http.Client{Timeout: timeout, Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	return func(ctx context.Context, log string) (Checkpoint, error) {
		if origin == "" {
			return Checkpoint{}, errors.New("KYDRIVE_VAULT_WITNESS_URL is not configured")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/v1/logs/"+log, nil)
		if err != nil {
			return Checkpoint{}, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return Checkpoint{}, err
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound {
			return Checkpoint{}, ErrMissing
		}
		if resp.StatusCode != http.StatusOK {
			return Checkpoint{}, fmt.Errorf("witness answered %d", resp.StatusCode)
		}
		var cp Checkpoint
		err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&cp)
		return cp, err
	}
}

func checkWitnessPin(cs tls.ConnectionState, pins [][]byte) error {
	if len(pins) == 0 {
		return nil
	}
	if len(cs.PeerCertificates) == 0 {
		return ErrWitnessPin
	}
	sum := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
	for _, pin := range pins {
		if subtle.ConstantTimeCompare(pin, sum[:]) == 1 {
			return nil
		}
	}
	return ErrWitnessPin
}
