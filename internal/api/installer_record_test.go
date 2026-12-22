package api_test

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"testing"

	"github.com/Busnes-app/kydrive-server/internal/store"
)

// An unreadable installer record keeps failing drive requests closed, and the log names the
// server_settings key to repair, never the record's value, once a minute however many requests
// it refuses. Not parallel: it reads the process log.
func TestUnreadableInstallerRecordNamesItsKey(t *testing.T) {
	logs := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(logs)
	t.Cleanup(func() { log.SetOutput(prev) })
	srv, st, _ := setupTestServer(t)
	ctx := context.Background()
	session := loginAs(t, srv, st, "daily", "user")
	const key, value = "installer.user.broken", `{"userId":"usr_private_detail`
	if err := st.Settings().SetSetting(ctx, key, value); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if w := do(t, srv, http.MethodGet, "/api/drive/workspaces/none/files", session); w.Code != http.StatusInternalServerError {
			t.Fatal("an unreadable installer record did not fail closed:", w.Code, w.Body.String())
		}
	}
	got := logs.String()
	if n := strings.Count(got, `server_settings key "`+key+`"`); n != 1 {
		t.Fatalf("the key was logged %d times, want once:\n%s", n, got)
	}
	if strings.Contains(got, "usr_private_detail") {
		t.Fatal("the record's value reached the log")
	}
	_, err := st.InstallerAdministrator(ctx, "usr_daily")
	var bad *store.InstallerRecordError
	if !errors.Is(err, store.ErrInstallerRecord) || !errors.As(err, &bad) || bad.Key != key || strings.Contains(err.Error(), "usr_private_detail") {
		t.Fatalf("InstallerAdministrator: %v", err)
	}
}
