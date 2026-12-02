package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestHealthcheck(t *testing.T) {
	var status atomic.Int32 // the handler goroutine reads it
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/readyz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(int(status.Load()))
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	t.Setenv("PORT", "1") // KY_PORT wins, as in config.Load
	t.Setenv("KY_PORT", port)

	if err := healthcheck(); err != nil {
		t.Fatalf("ready server: %v", err)
	}
	status.Store(http.StatusServiceUnavailable)
	if err := healthcheck(); err == nil {
		t.Fatal("draining server (503) passed the health check")
	}
	srv.Close()
	if err := healthcheck(); err == nil {
		t.Fatal("stopped server passed the health check")
	}
}
