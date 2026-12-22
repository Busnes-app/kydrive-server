package qmark_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/jackc/pgx/v5/pgconn"
)

// SQLState gives the code of a server error, wrapped or not, and nothing else.
func TestSQLState(t *testing.T) {
	pe := &pgconn.PgError{Code: "40001", Message: "could not serialize access", Detail: "secret detail"}
	for err, want := range map[error]string{
		pe:                               "40001",
		fmt.Errorf("read: %w", pe):       "40001",
		errors.New("connection refused"): "",
		nil:                              "",
	} {
		if got := qmark.SQLState(err); got != want {
			t.Errorf("SQLState(%v) = %q, want %q", err, got, want)
		}
	}
}
