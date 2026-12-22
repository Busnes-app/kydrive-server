package testdb

import (
	"io"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
)

// Link forwards TCP to a PostgreSQL server. While Hold is set it accepts new connections and
// never answers them, as a saturated database router does; connections already forwarded go on.
type Link struct {
	Hold  atomic.Bool
	mu    sync.Mutex
	conns []net.Conn
}

// Through returns dsn (a postgres:// URL) rerouted through a new Link, closed on cleanup.
func Through(t testing.TB, dsn string) (*Link, string) {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	target := u.Host
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := &Link{}
	t.Cleanup(func() {
		_ = ln.Close()
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, c := range l.conns {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			l.keep(c)
			if l.Hold.Load() {
				continue // accepted, never answered
			}
			s, err := net.Dial("tcp", target)
			if err != nil {
				_ = c.Close()
				continue
			}
			l.keep(s)
			go pipe(s, c)
			go pipe(c, s)
		}
	}()
	u.Host = ln.Addr().String()
	return l, u.String()
}

func (l *Link) keep(c net.Conn) {
	l.mu.Lock()
	l.conns = append(l.conns, c)
	l.mu.Unlock()
}

func pipe(dst, src net.Conn) {
	defer dst.Close()
	defer src.Close()
	_, _ = io.Copy(dst, src)
}
