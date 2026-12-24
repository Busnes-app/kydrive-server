package api

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// ReadyDrain is how long /readyz answers 503 before the server stops accepting connections, so
// a load balancer probing every second takes the replica out before any request is refused.
const ReadyDrain = 5 * time.Second

// readiness is /readyz's state: a database ping cached for one second, behind a lock so any
// number of probes cost at most one ping a second, and the drain flag, which never clears.
type readiness struct {
	draining atomic.Bool
	mu       sync.Mutex
	at       time.Time
	ok       bool
	unsynced bool // the orgs were not read from KyIdentity within syncFailing
}

// syncFailing is how long no replica may have read KyIdentity's orgs before /readyz says so. A day
// without a reading (drive.OrgsMaxAge) refuses everybody, so an operator hears of it long before.
const syncFailing = 5 * time.Minute

// handleLivez answers whether the process is alive, without touching the database: for
// restarts only.
func (s *Server) handleLivez(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleReadyz answers whether this replica should receive traffic: not draining, and the
// database answered a ping within one second. On a multi-tenant server it adds
// "tenancy_sync":"failing" past syncFailing, and stays 200: no other replica would do better.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if ok, unsynced := s.databaseReady(r.Context()); ok && !s.ready.draining.Load() {
		answer := map[string]string{"status": "ready"}
		if unsynced {
			answer["tenancy_sync"] = "failing"
		}
		s.writeJSON(w, http.StatusOK, answer)
		return
	}
	s.writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unready"})
}

func (s *Server) databaseReady(ctx context.Context) (ok, unsynced bool) {
	rd := &s.ready
	rd.mu.Lock()
	defer rd.mu.Unlock()
	if now := s.now(); now.Sub(rd.at) >= time.Second || now.Before(rd.at) {
		ping, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		rd.ok, rd.unsynced = s.store.Ping(ping) == nil, false
		if rd.ok && s.multi() {
			synced, err := s.store.Drive().OrgsRead(ping, syncFailing)
			rd.unsynced = err != nil || !synced
		}
		cancel()
		rd.at = s.now()
	}
	return rd.ok, rd.unsynced
}

// Drain turns /readyz to 503 for good: the server is stopping. Every other route keeps
// serving until the HTTP server shuts down.
func (s *Server) Drain() { s.ready.draining.Store(true) }
