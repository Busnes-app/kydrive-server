package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// The database closed an idle connection and the next statement met it: nothing ran, so the same
// request may be sent again. A commit whose outcome isn't known never gets that answer.
func TestIdleConnectionClosedIsTemporary(t *testing.T) {
	t.Parallel()
	s := &Server{}
	closed := fmt.Errorf("s3 put: not sent: %w", &pgconn.PgError{Severity: "FATAL", Code: "57P05", Message: "terminating connection"})
	unclear := fmt.Errorf("%w: %w", drive.ErrUnclear, closed)
	for name, answer := range map[string]func(http.ResponseWriter, error){"files": s.driveError, "encrypted": s.vaultError} {
		w := httptest.NewRecorder()
		answer(w, closed)
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), `"code":"unavailable"`) {
			t.Errorf("%s: %d %v %s", name, w.Code, w.Header(), w.Body)
		}
		w = httptest.NewRecorder()
		answer(w, unclear)
		if w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "unavailable; try again") || strings.Contains(w.Body.String(), `"code"`) {
			t.Errorf("%s, outcome not known: %d %s", name, w.Code, w.Body)
		}
	}
}
