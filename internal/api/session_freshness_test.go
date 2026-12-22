package api_test

import (
	"net/http"
	"testing"
	"time"
)

// Authentication caches nothing: each change that ends a signed-in user's access refuses the
// very next request, on SQLite and PostgreSQL, though the session, account and principal are
// now read in one statement.
func TestAccessChangesRefuseTheNextRequest(t *testing.T) {
	t.Parallel()
	far := time.Now().Add(time.Hour).UTC()
	for _, c := range []struct {
		name    string
		change  []string
		code    int
		deleted bool // the presented session is deleted too
	}{
		{"session revoked", []string{`DELETE FROM sessions WHERE user_id='a1'`}, http.StatusUnauthorized, true},
		{"account disabled", []string{`UPDATE users SET status='disabled' WHERE id='a1'`}, http.StatusUnauthorized, true},
		{"workspace access removed", []string{`DELETE FROM group_members WHERE user_id='a1'`}, http.StatusForbidden, false},
		{"org disabled", []string{`UPDATE drive_orgs SET enabled=0 WHERE id='org-a'`}, http.StatusUnauthorized, true},
		{"org suspended", []string{`UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`}, http.StatusUnauthorized, true},
		{"org mirror stale", []string{`UPDATE server_settings SET value='1' WHERE key='orgs_fresh_until'`}, http.StatusUnauthorized, true},
		{"password replacement required", []string{`UPDATE users SET must_change_password=true WHERE id='a1'`}, http.StatusForbidden, false},
		{"sign-in ended by sid", []string{`UPDATE sessions SET sso_sid='sid-a1' WHERE user_id='a1'`, `INSERT INTO sso_logouts(sid,org_id,expires_at) VALUES('sid-a1','',?)`}, http.StatusUnauthorized, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := setupMultiServer(t)
			path := "/api/drive/workspaces/" + m.ids["org-a"]["workspace"] + "/files"
			if w := m.call("a1", "", http.MethodGet, path); w.Code != http.StatusOK {
				t.Fatal("before", w.Code, w.Body.String())
			}
			for _, q := range c.change {
				var args []any
				if q[len(q)-2] == '?' {
					args = append(args, far)
				}
				if _, err := m.db.Exec(q, args...); err != nil {
					t.Fatal(q, err)
				}
			}
			if w := m.call("a1", "", http.MethodGet, path); w.Code != c.code {
				t.Fatal("after", w.Code, w.Body.String())
			}
			if left := m.count(t, `SELECT COUNT(*) FROM sessions WHERE user_id='a1'`); c.deleted && left != 0 {
				t.Fatal("the refused session was kept", left)
			}
		})
	}
}
