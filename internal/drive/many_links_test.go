package drive_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// counted opens SQLite connections that count their statements.
type counted struct {
	driver.Driver
	dsn string
	n   *atomic.Int64
}

func (c counted) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.Driver.Open(c.dsn)
	return countedConn{conn, c.n}, err
}

type connector struct{ counted }

func (c connector) Driver() driver.Driver { return c.counted.Driver }

type countedConn struct {
	driver.Conn
	n *atomic.Int64
}

func (c countedConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.n.Add(1)
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c countedConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.n.Add(1)
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func (c countedConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, o)
}

// ended links are kept for a year, so an account can have hundreds. A sign-out everywhere ends them, and the
// service tokens, in as many statements as a few, and records each.
func TestSignOutEverywhereDoesNotAskPerDevice(t *testing.T) {
	t.Parallel()
	signOut := func(n int, end drive.LinksEnd, db func(*orgs) (*sql.DB, *drive.Store)) *orgs {
		t.Helper()
		o := poolOrgs(t)
		o.exec(t, `UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`)
		o.exec(t, `WITH RECURSIVE k(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM k WHERE i<?) INSERT INTO drive_devices(id,user_id,org_id,name,platform,hash,created,last_used,revoked_at,wipe)
SELECT 'd-'||i,'a1','org-a','n','linux','h-'||i,?,CAST(? AS BIGINT),CASE WHEN i<=2 THEN 0 ELSE CAST(? AS BIGINT) END,CASE WHEN i<=2 THEN 0 ELSE 7 END FROM k`,
			n, time.Now().UTC().Format(time.RFC3339Nano), time.Now().Unix(), time.Now().AddDate(0, 0, -300).Unix())
		for i := range min(n, 20) {
			o.exec(t, `INSERT INTO drive_service_tokens(id,user_id,workspace,name,role,token_hash,expires,org_id) VALUES(?,'a1',?,'Robot','reader',?,?,'org-a')`,
				fmt.Sprint("t-", i), o.teamA.ID, fmt.Sprint("t-", i), time.Now().Add(time.Hour).Unix())
		}
		conn, d := db(o)
		tx, err := conn.BeginTx(o.ctx, nil)
		noErr(t, "begin", err)
		defer tx.Rollback()
		_, err = d.RevokeLinkedDevices(o.ctx, tx, "kysignon", "sub-a1", "org-a", time.Now().Add(time.Second), end)
		noErr(t, "sign out", err)
		noErr(t, "commit", tx.Commit())
		return o
	}
	plain := func(o *orgs) (*sql.DB, *drive.Store) { return o.db, o.d }
	for end, want := range map[drive.LinksEnd]struct {
		event, detail string
		ended, state  int // how many of 1,100 links, and drive_devices.wipe
	}{
		drive.LinksWiped:   {"device.revoked", " wipe=true", 1100, 1},
		drive.LinksRevoked: {"device.revoked", " wipe=false", 1100, 0},
		drive.LinksExpired: {"device.expired", "", 2, 7},
	} {
		o := signOut(1100, end, plain) // more than two batches of events
		if n := o.count(t, `SELECT COUNT(*) FROM drive_devices WHERE wipe=? AND revoked_at>?`, want.state, time.Now().Add(-time.Hour).Unix()); n != want.ended {
			t.Errorf("%v: %d links ended, want %d", end, n, want.ended)
		}
		if n := o.count(t, `SELECT COUNT(DISTINCT resource) FROM drive_events e JOIN drive_devices d ON e.resource=d.id||? WHERE e.action=? AND e.user_id='a1' AND e.org_id='org-a'`, want.detail, want.event); n != want.ended {
			t.Errorf("%v: %d events, want %d", end, n, want.ended)
		}
		if n := o.count(t, `SELECT COUNT(*) FROM drive_events e JOIN drive_service_tokens s ON e.resource=s.id WHERE e.action='service.token_revoked' AND e.org_id='org-a' AND s.revoked`); n != 20 {
			t.Errorf("%v: %d service tokens ended and recorded, want 20", end, n)
		}
	}

	if testdb.Postgres() {
		return // the statements are the same, and only SQLite's driver can be wrapped
	}
	statements := func(n int) (got int64) {
		var c counted
		signOut(n, drive.LinksWiped, func(o *orgs) (*sql.DB, *drive.Store) {
			c = counted{o.db.Driver(), o.cfg.DSN + "?_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)", new(atomic.Int64)}
			db := sql.OpenDB(connector{c})
			t.Cleanup(func() { _ = db.Close() })
			db.SetMaxOpenConns(1)
			d, err := drive.OpenMulti(o.ctx, db, testdb.Key)
			noErr(t, "open", err)
			c.n.Store(0)
			return db, d
		})
		return c.n.Load()
	}
	if few, many := statements(3), statements(500); few == 0 || many != few {
		t.Errorf("%d statements for 3 links, %d for 500", few, many)
	}
}

// Nothing names an erased person's devices any more, even while the purge that removes the rows has to
// wait. A phone still hears that it is to erase its files.
func TestErasureForgetsDeviceNames(t *testing.T) {
	t.Parallel()
	o, _, _, _, _ := eraseFixture(t)
	st, err := store.Open(o.ctx, o.cfg, testdb.Key)
	noErr(t, "open", err)
	t.Cleanup(func() { _ = st.Close() })
	o.exec(t, `DELETE FROM drive_erasures`)
	phone := o.device(t, "a1", "Ann's phone", "ios", 0, 0)
	o.device(t, "a1", "Ann's old laptop", "linux", time.Now().AddDate(0, 0, -20).Unix(), 7)
	o.device(t, "a2", "Bob's phone", "ios", 0, 0)
	o.fenced(t, time.Now(), int64(o.count(t, `SELECT COUNT(*) FROM users WHERE org_id='org-a'`))) // so that the purge waits for them
	noErr(t, "erase", st.Users().EraseDirectoryUser(o.ctx, "sub-a1", "org-a", 2))
	_, err = o.d.EraseMembers(o.ctx)
	noErr(t, "purge", err)
	if n := o.count(t, `SELECT COUNT(*) FROM drive_devices WHERE user_id='a1'`); n != 2 {
		t.Fatalf("%d devices left, want 2: the purge did not wait", n)
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_devices WHERE user_id='a1' AND name<>''`); n != 0 {
		t.Errorf("%d devices of an erased person still have a name", n)
	}
	if n := o.count(t, `SELECT COUNT(*) FROM drive_devices WHERE user_id='a2' AND name='Bob''s phone'`); n != 1 {
		t.Error("somebody else's device lost its name")
	}
	(&ended{t: t, d: o.d}).told("erased, not purged", phone, true)
}
