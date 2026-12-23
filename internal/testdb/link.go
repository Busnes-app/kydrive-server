package testdb

import (
	"bytes"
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
	Cut   atomic.Pointer[Cut] // cleared once it is made
	mu    sync.Mutex
	conns []net.Conn
}

// Cut ends the connection at the first commit after the text After was sent on it: the server has
// committed and its answer is lost, or, with Unsent, the commit never reaches it. With Down
// nothing gets through any more.
type Cut struct {
	After        string
	Unsent, Down bool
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
		l.closeAll()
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
			cut := make(chan *Cut, 1)
			go l.requests(s, c, cut)
			go l.answers(c, s, cut)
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

// requests forwards what the client sends and looks for the commit to cut at.
func (l *Link) requests(server, client net.Conn, cut chan<- *Cut) {
	defer server.Close()
	defer client.Close()
	seen, b := false, make([]byte, 64<<10)
	for {
		n, err := client.Read(b)
		if at := l.Cut.Load(); n > 0 && at != nil {
			seen = seen || bytes.Contains(b[:n], []byte(at.After))
			if seen && bytes.Contains(b[:n], []byte("commit\x00")) && l.Cut.CompareAndSwap(at, nil) {
				if at.Unsent {
					return
				}
				cut <- at // before the commit is sent, so its answer is never passed on
			}
		}
		if n > 0 {
			if _, werr := server.Write(b[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// answers forwards what the server sends, up to a cut.
func (l *Link) answers(client, server net.Conn, cut <-chan *Cut) {
	defer client.Close()
	defer server.Close()
	b := make([]byte, 64<<10)
	for {
		n, err := server.Read(b)
		select {
		case at := <-cut:
			if at.Down {
				l.Hold.Store(true)
				l.closeAll()
			}
			return
		default:
		}
		if n > 0 {
			if _, werr := client.Write(b[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (l *Link) closeAll() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.conns {
		_ = c.Close()
	}
}
