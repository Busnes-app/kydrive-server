package api_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
)

// An account approves at most 60 computers and phones in 24 hours, both together. The browsers it
// opens encrypted workspaces in don't count, nor do other accounts.
func TestLinkLimitPerDay(t *testing.T) {
	t.Parallel()
	srv, st, _ := vaultWebServer(t, "")
	app := api.DeviceOriginForTest(srv)
	now := time.Now()
	user, other := loginAs(t, srv, st, "linker", "user"), loginAs(t, srv, st, "other", "user")
	phone := func(cookie *http.Cookie) (int, string) {
		t.Helper()
		out := send(t, srv, "POST", "/api/devices/phone-code", `{}`, cookie, "")
		return out.Code, out.Body.String()
	}
	computer := func() (int, string) {
		t.Helper()
		out := sendApprove(t, srv, approveBody("http://127.0.0.1:53682/cb"), user)
		return out.Code, out.Body.String()
	}
	linkBrowser(t, srv, user, app)
	for range 58 {
		if code, body := phone(user); code != http.StatusOK {
			t.Fatalf("phone code: %d %s", code, body)
		}
	}
	for i := range 2 {
		if code, body := computer(); code != http.StatusOK {
			t.Fatalf("approval %d of 60: %d %s", 59+i, code, body)
		}
	}
	refused := func(when string) {
		t.Helper()
		for what, ask := range map[string]func() (int, string){"a computer": computer, "a phone": func() (int, string) { return phone(user) }} {
			if code, body := ask(); code != http.StatusTooManyRequests || !strings.Contains(body, "at most 60 computers and phones in 24 hours") {
				t.Errorf("%s, %s: %d %s", when, what, code, body)
			}
		}
	}
	refused("the 61st")
	linkBrowser(t, srv, user, app)
	if code, body := phone(other); code != http.StatusOK {
		t.Errorf("another account: %d %s", code, body)
	}
	api.SetClockForTest(srv, func() time.Time { return now.Add(24*time.Hour + time.Minute) })
	stepUpFor(t, srv, user, "")
	if code, body := phone(user); code != http.StatusOK {
		t.Errorf("a day later: %d %s", code, body)
	}
}
