package qmark_test

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/jackc/pgx/v5/pgconn"
)

// Not parallel: it reads the process's log.
func TestExhaustedRetriesAreLogged(t *testing.T) {
	var out bytes.Buffer
	defer log.SetOutput(log.Writer())
	log.SetOutput(&out)
	ctx, cancel := context.WithCancel(context.Background())
	conflict := &pgconn.PgError{Code: "40P01", Message: "Payroll.pdf", Detail: "Payroll.pdf"}
	n := 0
	if err := qmark.RetryN(ctx, 3, func() error { n++; return conflict }); !errors.Is(err, conflict) || qmark.Interrupted(err) != "40P01" || n != 3 {
		t.Errorf("%v after %d runs", err, n)
	}
	if got := out.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "[DATABASE] category=transaction_retries_exhausted sqlstate=40P01 attempts=3\n") {
		t.Errorf("logged %q", got)
	}
	out.Reset()
	// A run that succeeds in the end, another error and a caller who gave up are not that.
	n = 0
	_ = qmark.RetryN(ctx, 2, func() error {
		if n++; n == 1 {
			return conflict
		}
		return nil
	})
	if err := qmark.RetryN(ctx, 1, func() error { return errors.New("disk full") }); qmark.Interrupted(err) != "" {
		t.Error("disk full counts as interrupted")
	}
	cancel()
	_ = qmark.RetryN(ctx, 1, func() error { return conflict })
	if out.Len() != 0 {
		t.Errorf("logged %q", out.String())
	}
}
