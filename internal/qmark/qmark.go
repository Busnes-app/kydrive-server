// Package qmark opens PostgreSQL through pgx with SQLite's ? placeholders, so one query text
// serves both backends.
package qmark

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/stdlib"
)

// ConnectTimeout bounds each connection attempt unless the DSN (or PGCONNECT_TIMEOUT) sets a
// positive connect_timeout. database/sql opens connections for waiting callers in one
// background goroutine with no deadline of its own: without this, one dial a router accepts
// and never answers holds every slot queued behind it until TCP gives up, minutes later.
const ConnectTimeout = 5 * time.Second

type limitKey struct{}

// WithStatementLimit has PostgreSQL end each statement run under ctx after limit (TimedOut): a request
// nobody waits for any more must not keep a connection. Setting another limit than the connection's last
// costs a round trip, so what shares the connections of requests takes theirs. 0 lifts it again. Without one there is no limit
// of KyDrive's. It never ends a COMMIT, nor the time between two statements.
func WithStatementLimit(ctx context.Context, limit time.Duration) context.Context {
	return context.WithValue(ctx, limitKey{}, limit)
}

// TimedOut reports a statement that WithStatementLimit, or the server's own limit, ended: nothing of it was kept.
// PostgreSQL names a statement whose caller went away the same way (ended): that is no fault.
func TimedOut(err error) bool {
	return !errors.Is(err, context.Canceled) && strings.Contains(fmt.Sprint(err), "(SQLSTATE 57014)")
}

// ClosedIdle reports a statement sent on a connection the server had closed for being idle
// (idle_session_timeout). That limit never ends an open transaction, so the statement never ran.
func ClosedIdle(err error) bool {
	return strings.Contains(fmt.Sprint(err), "(SQLSTATE 57P05)")
}

// ended adds to a cancelled statement's error that its caller had gone.
func ended(ctx context.Context, err error) error {
	if err != nil && errors.Is(ctx.Err(), context.Canceled) && TimedOut(err) {
		return fmt.Errorf("%w: %w", ctx.Err(), err)
	}
	return err
}

// Open opens dsn, rewriting each query's ? placeholders to $1, $2, ... before pgx sees it.
func Open(dsn string) (*sql.DB, error) {
	return open(dsn, `SET default_transaction_isolation='serializable'`)
}

// OpenReadOnly is Open with every transaction read-only, on each connection the handle ever makes.
func OpenReadOnly(dsn string) (*sql.DB, error) {
	return open(dsn, `SET default_transaction_isolation='serializable'; SET default_transaction_read_only=on`)
}

func open(dsn, settings string) (*sql.DB, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = ConnectTimeout
	}
	// Every transaction and statement is serializable, so concurrent writers keep the
	// guarantee SQLite's one writer gives: a revocation and a grant cannot both act on what the
	// other has not committed. It is set on the session, as PgBouncer doesn't pass it on as a startup
	// parameter.
	return sql.OpenDB(connector{stdlib.GetConnector(*cfg, stdlib.OptionAfterConnect(func(ctx context.Context, c *pgx.Conn) error {
		ctx, cancel := context.WithTimeout(ctx, cfg.ConnectTimeout)
		defer cancel()
		if _, err := c.PgConn().Exec(ctx, settings).ReadAll(); err != nil {
			return err // pgx closes it
		}
		c.TypeMap().RegisterType(&pgtype.Type{Name: "int8", OID: pgtype.Int8OID, Codec: intCodec{pgtype.Int8Codec{}}})
		c.TypeMap().RegisterType(&pgtype.Type{Name: "int4", OID: pgtype.Int4OID, Codec: intCodec{pgtype.Int4Codec{}}})
		return nil
	})), new(atomic.Int64)}), nil
}

// Checkouts is how many units of work db has started: each transaction and each statement
// outside one, which is each time a caller takes a connection from the pool (a pinned
// db.Conn counts each of its statements). 0 for a handle Open did not return.
func Checkouts(db *sql.DB) int64 {
	if d, ok := db.Driver().(drv); ok {
		return d.n.Load()
	}
	return 0
}

// intCodec binds a Go bool to an integer parameter as 1 or 0, as SQLite does: the shared
// schema keeps SQLite's INTEGER flag columns.
type intCodec struct{ pgtype.Codec }

func (c intCodec) PlanEncode(m *pgtype.Map, oid uint32, format int16, value any) pgtype.EncodePlan {
	if _, ok := value.(bool); ok {
		return boolPlan{c.Codec.PlanEncode(m, oid, format, pgtype.Int8{})}
	}
	return c.Codec.PlanEncode(m, oid, format, value)
}

type boolPlan struct{ int pgtype.EncodePlan }

func (p boolPlan) Encode(value any, buf []byte) ([]byte, error) {
	n := pgtype.Int8{Valid: true}
	if value.(bool) {
		n.Int64 = 1
	}
	return p.int.Encode(n, buf)
}

// Retry runs f, one whole transaction, again after a random pause while it fails with a
// serialization failure or deadlock, up to MaxAttempts runs; f must only touch the database.
// On SQLite neither error occurs, so f runs once.
func Retry(ctx context.Context, f func() error) error { return RetryN(ctx, MaxAttempts, f) }

// RetryN is Retry with at most attempts runs, for a transaction too long to run MaxAttempts times.
func RetryN(ctx context.Context, attempts int, f func() error) error {
	return retry(ctx, f, func(attempt int) (time.Duration, bool) {
		return time.Duration(min(attempt, 20)) * time.Millisecond, attempt < attempts
	})
}

// RetryUntil is Retry for work nobody waits for. A long serializable transaction elsewhere on the
// server can refuse every run until it ends, and Retry is through its runs in seconds. This one
// pauses longer each time, up to a second, and goes on until the given time; a run then in its
// first minAttempts is still repeated, so a list of such work gets through what is free.
func RetryUntil(ctx context.Context, until time.Time, f func() error) error {
	return retry(ctx, f, func(attempt int) (time.Duration, bool) {
		return min(time.Duration(attempt*attempt)*time.Millisecond, time.Second), attempt < minAttempts || time.Now().Before(until)
	})
}

const minAttempts = 20

// retry runs f until next, asked after each interrupted run, says to stop; it also gives the
// longest pause before the following run.
func retry(ctx context.Context, f func() error, next func(attempt int) (time.Duration, bool)) error {
	for attempt := 1; ; attempt++ {
		err := f()
		code := Interrupted(err)
		if code == "" || ctx.Err() != nil {
			return err
		}
		pause, more := next(attempt)
		if !more {
			// Fixed text for an alert to match: nothing from the error, which can name data.
			log.Printf("[DATABASE] category=transaction_retries_exhausted sqlstate=%s attempts=%d", code, attempt)
			return err
		}
		timer := time.NewTimer(time.Duration(rand.Int64N(int64(pause))))
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return err
		}
	}
}

// MaxAttempts bounds one transaction while leaving room for dozens of contending writers.
// The 20-writer pool regression exhausts 50 attempts on a loaded PostgreSQL host.
const MaxAttempts = 250

// SQLState is err's PostgreSQL error code, or "" when err is not a server error. It carries
// no message text, so it is safe to put in an error users see.
func SQLState(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// Interrupted is the SQLSTATE of a serialization failure or deadlock in err, or "": PostgreSQL
// kept nothing of the transaction, and the same one can succeed later. Retry returns such an
// error once its attempts are used up.
func Interrupted(err error) string {
	msg := fmt.Sprint(err)
	for _, code := range []string{"40001", "40P01"} {
		if strings.Contains(msg, "(SQLSTATE "+code+")") {
			return code
		}
	}
	return ""
}

// sqlState finds the code in the text of a PostgreSQL error, also one flattened into another
// error's text.
var sqlState = regexp.MustCompile(`\(SQLSTATE ([0-9A-Z]{5})\)`)

// LogText is err for a log line; every log line names its errors with it (TestLogLinesNameErrors).
// PostgreSQL's text can quote a value, so its errors are named by their code alone, whatever
// wraps them. Any other error is its own text.
func LogText(err error) string {
	text := fmt.Sprint(err)
	if m := sqlState.FindStringSubmatch(text); m != nil {
		return "PostgreSQL error (SQLSTATE " + m[1] + ")"
	}
	return text
}

// Is reports whether db was opened by Open.
func Is(db *sql.DB) bool { _, ok := db.Driver().(drv); return ok }

type drv struct {
	driver.Driver
	n *atomic.Int64
}

type connector struct {
	driver.Connector
	n *atomic.Int64 // Checkouts
}

func (c connector) Driver() driver.Driver { return drv{c.Connector.Driver(), c.n} }

func (c connector) Connect(ctx context.Context) (driver.Conn, error) {
	cn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &conn{Conn: cn.(*stdlib.Conn), n: c.n}, nil
}

// conn is a pgx connection whose query entry points rebind; every other method is pgx's.
type conn struct {
	*stdlib.Conn
	inTx  bool
	n     *atomic.Int64
	limit time.Duration // the session's statement limit; 0 is the one it was opened with
}

// limited gives the session ctx's statement limit before a unit of work, only when it has another.
func (c *conn) limited(ctx context.Context) error {
	limit, _ := ctx.Value(limitKey{}).(time.Duration)
	if c.inTx || limit == c.limit {
		return nil
	}
	set := `RESET statement_timeout`
	if limit > 0 {
		set = fmt.Sprintf(`SET statement_timeout=%d`, max(limit.Milliseconds(), 1))
	}
	if _, err := c.Conn.ExecContext(ctx, set, nil); err != nil {
		return err
	}
	c.limit = limit
	return nil
}

// started counts a unit of work begun outside a transaction (Checkouts).
func (c *conn) started() {
	if !c.inTx {
		c.n.Add(1)
	}
}

func (c *conn) Prepare(q string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), q)
}
func (c *conn) PrepareContext(ctx context.Context, q string) (driver.Stmt, error) {
	c.started()
	if err := c.limited(ctx); err != nil {
		return nil, err
	}
	st, err := c.Conn.PrepareContext(ctx, Rebind(q))
	if err != nil {
		return nil, ended(ctx, err)
	}
	return &stmt{st.(*stdlib.Stmt), c}, nil
}

// stmt is a prepared statement. It outlives the context it was prepared under, so each run sets its own limit.
type stmt struct {
	*stdlib.Stmt
	c *conn
}

func (s *stmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if err := s.c.limited(ctx); err != nil {
		return nil, err
	}
	res, err := s.Stmt.ExecContext(ctx, args)
	return res, ended(ctx, err)
}

func (s *stmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if err := s.c.limited(ctx); err != nil {
		return nil, err
	}
	rows, err := s.Stmt.QueryContext(ctx, args)
	return rows, ended(ctx, err)
}

// ExecContext reruns a statement outside a transaction while it fails with a serialization
// failure or deadlock: PostgreSQL rolled it back whole, so a rerun is the same statement once.
// Inside a transaction the error stands, and Retry reruns the transaction.
func (c *conn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	q = Rebind(q)
	c.started()
	if c.inTx {
		res, err := c.Conn.ExecContext(ctx, q, args)
		return res, ended(ctx, err)
	}
	if err := c.limited(ctx); err != nil {
		return nil, err
	}
	var res driver.Result
	err := Retry(ctx, func() (err error) {
		res, err = c.Conn.ExecContext(ctx, q, args)
		return err
	})
	return res, ended(ctx, err)
}
func (c *conn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.started()
	if err := c.limited(ctx); err != nil {
		return nil, err
	}
	rows, err := c.Conn.QueryContext(ctx, Rebind(q), args)
	return rows, ended(ctx, err)
}

func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.started()
	if err := c.limited(ctx); err != nil {
		return nil, err
	}
	t, err := c.Conn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.inTx = true
	return tx{t, c}, nil
}

// tx marks its connection as outside a transaction again once it ends.
type tx struct {
	driver.Tx
	c *conn
}

func (t tx) Commit() error   { t.c.inTx = false; return t.Tx.Commit() }
func (t tx) Rollback() error { t.c.inTx = false; return t.Tx.Rollback() }

// Rebind numbers q's ? and ?NNN placeholders, skipping string literals, quoted identifiers, comments
// and dollar-quoted bodies.
func Rebind(q string) string {
	if !strings.Contains(q, "?") {
		return q
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(q); i++ {
		end := i + 1
		switch c := q[i]; {
		case c == '?':
			// ?NNN is parameter NNN; a bare ? is one past the largest so far, as in SQLite.
			j := i + 1
			for j < len(q) && q[j] >= '0' && q[j] <= '9' {
				j++
			}
			if k, err := strconv.Atoi(q[i+1 : j]); err == nil {
				n = max(n, k)
				b.WriteString("$" + q[i+1:j])
			} else {
				n++
				b.WriteString("$" + strconv.Itoa(n))
			}
			i = j - 1
			continue
		case c == '\'' || c == '"':
			end = closing(q, i+1, string(c))
		case strings.HasPrefix(q[i:], "--"):
			end = closing(q, i+2, "\n")
		case strings.HasPrefix(q[i:], "/*"):
			end = closing(q, i+2, "*/")
		case c == '$':
			if tag := dollarTag(q[i:]); tag != "" {
				end = closing(q, i+len(tag), tag)
			}
		}
		b.WriteString(q[i:end])
		i = end - 1
	}
	return b.String()
}

// closing is the index just past the first stop at or after from, else len(q). A doubled quote
// inside a literal is two literals back to back, which this reads the same way.
func closing(q string, from int, stop string) int {
	if j := strings.Index(q[from:], stop); j >= 0 {
		return from + j + len(stop)
	}
	return len(q)
}

// dollarTag is the $tag$ (or $$) opening s, else "". $1 is a parameter, not a tag.
func dollarTag(s string) string {
	for j := 1; j < len(s); j++ {
		c := s[j]
		if c == '$' {
			return s[:j+1]
		}
		if !(c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || j > 1 && c >= '0' && c <= '9') {
			return ""
		}
	}
	return ""
}
