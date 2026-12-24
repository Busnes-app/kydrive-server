package api_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/syncauth"
)

// KyIdentity's directory updates against the real route, as its docs/PROVISIONING.md says under
// "Sent again without an answer": repeated with the same event ID, late, after a removal or an
// erasure, and an old one, its repeat and a newer one at the same time. Each is acknowledged, and
// only the newest counts.
func TestRepeatedAndLateDirectoryUpdates(t *testing.T) {
	m, _ := multiSSO(t)
	send := func(event, id, sub string, active bool, rev int) {
		t.Helper()
		body := scimBody(sub, active, rev, "org-a")
		h, err := syncauth.Sign([]byte(webhookSecret), time.Now(), event, id, []byte(body))
		if err != nil {
			t.Error(err)
			return
		}
		req := httptest.NewRequest(http.MethodPost, "/api/sso/kysignon/sync", strings.NewReader(body))
		h.Apply(req)
		w := httptest.NewRecorder()
		m.srv.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Errorf("%s of %s: %d %s", id, sub, w.Code, w.Body)
		}
	}
	is := func(after, sub, want string) {
		t.Helper()
		if got := m.state(t, sub); got != want {
			t.Fatalf("%s: %s is %q, want %q", after, sub, got, want)
		}
	}
	send("user.created", "e10", "dave", true, 10)
	send("user.created", "e10", "dave", true, 10)
	is("a repeat", "dave", "active/org-a")
	send("user.updated", "e12", "dave", false, 12)
	send("user.updated", "e11", "dave", true, 11)
	send("user.updated", "e12b", "dave", true, 12)
	is("a late update", "dave", "inactive/org-a")

	send("user.updated", "e20", "dave", true, 20)
	is("a newer update", "dave", "active/org-a")
	send("user.mfa_reset", "r21", "dave", true, 21)
	is("a two-factor reset", "dave", "active/org-a")
	send("user.updated", "e22", "dave", false, 22)
	send("user.mfa_reset", "r21-moved", "dave", false, 23)
	is("a reset that was moved to a new number", "dave", "inactive/org-a")

	send("user.erased", "x30", "dave", false, 30)
	send("user.updated", "x29", "dave", true, 29)
	send("user.updated", "x40", "dave", true, 40)
	is("an update after the erasure", "dave", "inactive/org-a")

	// Nobody here knew these when they were removed.
	send("user.erased", "y30", "zed", false, 30)
	send("user.created", "y29", "zed", true, 29)
	is("a create after the erasure", "zed", "")
	send("user.updated", "n31", "newbie", false, 31)
	send("user.created", "n30", "newbie", true, 30)
	is("a create after the disabling", "newbie", "")
	send("user.updated", "n32", "newbie", true, 32)
	is("active again", "newbie", "active/org-a")

	// The first attempt still runs while its repeat and something newer arrive.
	for round := range 40 {
		rev, id := 1000+10*round, func(kind string) string { return fmt.Sprintf("%s-%d", kind, round) }
		send("user.updated", id("on"), "carol", true, rev)
		is(id("on"), "carol", "active/org-a")
		var all sync.WaitGroup
		begin := make(chan struct{})
		for i := range 3 {
			all.Go(func() {
				<-begin
				if i < 2 {
					send("user.updated", id("old"), "carol", true, rev+1)
				} else {
					send("user.updated", id("new"), "carol", false, rev+2)
				}
			})
		}
		close(begin)
		all.Wait()
		is(id("all at once"), "carol", "inactive/org-a")
		send("user.updated", id("new"), "carol", false, rev+2)
		is(id("new again"), "carol", "inactive/org-a")
	}
}
