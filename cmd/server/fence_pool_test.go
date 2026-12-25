package main

import (
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// A hosted server reaches its database only through PgBouncer in session mode, which keeps a
// connection open, without the name of who used it, for server_idle_timeout after that one has gone:
// those of the stopped servers and this command's own. scripts/test-fence-pgbouncer.sh runs this in a
// container that has PgBouncer.
func TestFenceThroughPgBouncer(t *testing.T) {
	bouncer, err := exec.LookPath("pgbouncer")
	if err != nil || !testdb.Postgres() {
		t.Skip("needs PostgreSQL and pgbouncer")
	}
	r := newRestored(t)
	server, err := url.Parse(r.cfg.Database.DSN)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pool := ln.Addr().(*net.TCPAddr)
	ln.Close()
	const idle = 5 * time.Second
	ini := filepath.Join(t.TempDir(), "pgbouncer.ini")
	if err := os.WriteFile(ini, fmt.Appendf(nil, `[databases]
* = host=%s port=%s user=%s
[pgbouncer]
listen_addr = 127.0.0.1
listen_port = %d
unix_socket_dir =
auth_type = any
pool_mode = session
server_idle_timeout = %d
ignore_startup_parameters = default_transaction_isolation
`, server.Hostname(), server.Port(), server.User.Username(), pool.Port, int(idle.Seconds())), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bouncer, ini)
	var log strings.Builder
	cmd.Stderr = &log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Log(log.String())
		}
	})
	for range 50 {
		if c, err := net.Dial("tcp", pool.String()); err == nil {
			c.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	through := *server
	through.Host = pool.String()
	r.cfg.Database.DSN = through.String()

	servers := testdb.Open(t, r.cfg.Database) // that were just stopped
	var held []*sql.Conn
	for range 3 {
		c, err := servers.Conn(t.Context())
		if err == nil {
			err = c.PingContext(t.Context()) // PgBouncer connects at the first use
		}
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, c)
	}
	for _, c := range held {
		c.Close()
	}
	servers.Close()

	wait, every := aloneWait, aloneEvery
	defer func() { aloneWait, aloneEvery = wait, every }()
	aloneWait, aloneEvery = 10*time.Millisecond, 10*time.Millisecond
	if out, err := r.run(confirmed("one")); !errors.Is(err, store.ErrFenceSessions) {
		t.Fatalf("without waiting: %v, want %v\n%s", err, store.ErrFenceSessions, out)
	}
	r.untouched("without waiting")
	aloneWait, aloneEvery = 6*idle, time.Second
	out, err := r.run(confirmed("one"))
	if err != nil || strings.Count(out, "Waiting up to 30s: the database has other sessions: "+server.User.Username()+" (") != 1 {
		t.Fatalf("waiting: %v\n%s", err, out)
	}
	if n := r.count(`SELECT (SELECT COUNT(*) FROM sessions)+(SELECT COUNT(*) FROM drive_vaults WHERE restored=0)`); n != 0 {
		t.Fatalf("%d sessions and open folders left", n)
	}
}
