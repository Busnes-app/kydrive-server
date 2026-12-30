package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/crypto"
	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// polledNow is orgs_fresh_until as a poll that succeeded now leaves it.
func polledNow() string { return strconv.FormatInt(time.Now().Add(drive.OrgsMaxAge).Unix(), 10) }

// lastPoll records that KyIdentity's orgs were last read ago.
func (m *multiAPI) lastPoll(t *testing.T, ago time.Duration) {
	t.Helper()
	if _, err := m.st.Drive().ApplyOrgs(t.Context(), nil, 0); err != nil {
		t.Fatal(err)
	}
	v, err := m.st.Settings().GetSetting(t.Context(), drive.OrgsFreshUntil)
	if err != nil {
		t.Fatal(err)
	}
	until, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.Exec(`UPDATE server_settings SET value=? WHERE key=?`, strconv.FormatInt(until-int64(ago/time.Second), 10), drive.OrgsFreshUntil); err != nil {
		t.Fatal(err)
	}
}

// lastStorageAnswer leaves org-a's grant as a report answered ago and an unanswered one since.
func (m *multiAPI) lastStorageAnswer(t *testing.T, ago time.Duration) {
	t.Helper()
	sec := int64(ago / time.Second)
	if _, err := m.db.Exec(`UPDATE drive_orgs SET grant_expires=unixepoch()-?+?,report_inflight=1,report_sent=unixepoch()-?+60 WHERE id='org-a'`, sec, drive.GrantTTL, sec); err != nil {
		t.Fatal(err)
	}
}

// A large upload that starts within the day after KyIdentity's last storage answer and ends
// after it is asked to wait, with what it sent kept; it completes once KyIdentity answers.
func TestUploadAcrossTheEndOfAStorageOutage(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	api.SetHostedPlaintextForTest(m.srv, true) // reaches the plaintext routes hosted refuses
	ws := "/api/drive/workspaces/" + m.ids["org-a"]["workspace"]
	m.lastStorageAnswer(t, 24*time.Hour-5*time.Minute)
	start := m.callBody("a1", "", "POST", ws+"/upload-sessions", `{"name":"large.bin","size":4}`)
	var u drive.UploadSession
	if err := json.Unmarshal(start.Body.Bytes(), &u); start.Code != http.StatusCreated || err != nil {
		t.Fatalf("start within the day: %d %s", start.Code, start.Body)
	}
	session := "/api/drive/upload-sessions/" + u.ID
	m.lastStorageAnswer(t, 24*time.Hour+5*time.Minute)
	chunk := httptest.NewRequest("PUT", session, strings.NewReader("data"))
	chunk.Header.Set("Content-Range", "bytes 0-3/4")
	chunk.AddCookie(m.session["a1"])
	api.SignCSRFForTest(m.srv, chunk)
	staged := httptest.NewRecorder()
	m.srv.ServeHTTP(staged, chunk)
	if staged.Code != http.StatusNoContent {
		t.Fatalf("chunk of an open upload: %d %s", staged.Code, staged.Body)
	}
	versions := func() int { return m.count(t, `SELECT COUNT(*) FROM drive_versions WHERE size=4`) }
	for _, c := range []struct{ what, path, body string }{
		{"completion", session + "/complete", ""},
		{"a new upload", ws + "/upload-sessions", `{"name":"late.bin","size":1}`},
	} {
		if got := m.callBody("a1", "", "POST", c.path, c.body); got.Code != http.StatusServiceUnavailable || got.Header().Get("Retry-After") == "" {
			t.Fatalf("%s after the day: %d %s, want 503 with Retry-After", c.what, got.Code, got.Body)
		}
	}
	if n := versions(); n != 0 {
		t.Fatalf("%d versions published after the day", n)
	}
	if got := m.call("a1", "", "GET", session); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"received":4`) {
		t.Fatalf("the upload was not kept: %d %s", got.Code, got.Body)
	}
	m.lastStorageAnswer(t, 0)
	if _, err := m.db.Exec(`UPDATE drive_orgs SET report_inflight=0 WHERE id='org-a'`); err != nil {
		t.Fatal(err)
	}
	if got := m.call("a1", "", "POST", session+"/complete"); got.Code != http.StatusCreated || versions() != 1 {
		t.Fatalf("completion after KyIdentity answered: %d %s", got.Code, got.Body)
	}
}

// The first answer after an outage is to the report from before it, and its ceiling can be below
// what is stored by now. A large upload sent completely is asked to wait for the next answer (the
// browser frees a session on 413, not on 503) and then completes, as its bytes were reserved; a
// new upload that answer leaves no room for is refused, not kept waiting.
func TestUploadCompletesAfterAStorageOutage(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	api.SetHostedPlaintextForTest(m.srv, true) // reaches the plaintext routes hosted refuses
	d, ws := m.st.Drive(), "/api/drive/workspaces/"+m.ids["org-a"]["workspace"]
	// answer has KyIdentity answer org-a's report, unanswered or due, with room above its bytes.
	answer := func(room int64) {
		t.Helper()
		reports, _, err := d.BeginReports(t.Context(), false, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range reports {
			if r.OrgID == "org-a" {
				if _, err := d.ApplyReports(t.Context(), []suitedir.StorageResult{{OrgID: r.OrgID, Result: "ok", Seq: r.Seq, CeilingBytes: r.UsedBytes + room, TTLSeconds: drive.GrantTTL}}); err != nil {
					t.Fatal(err)
				}
				return
			}
		}
		t.Fatalf("no report of org-a in %+v", reports)
	}
	m.lastStorageAnswer(t, 23*time.Hour)
	if _, err := m.db.Exec(`UPDATE drive_orgs SET report_used=0,report_want=100 WHERE id='org-a'`); err != nil { // nothing stored as it began
		t.Fatal(err)
	}
	start := m.callBody("a1", "", "POST", ws+"/upload-sessions", `{"name":"large.bin","size":4}`)
	var u drive.UploadSession
	if err := json.Unmarshal(start.Body.Bytes(), &u); start.Code != http.StatusCreated || err != nil {
		t.Fatalf("start in the outage: %d %s", start.Code, start.Body)
	}
	session := "/api/drive/upload-sessions/" + u.ID
	chunk := httptest.NewRequest("PUT", session, strings.NewReader("data"))
	chunk.Header.Set("Content-Range", "bytes 0-3/4")
	chunk.AddCookie(m.session["a1"])
	api.SignCSRFForTest(m.srv, chunk)
	if staged := serve(m.srv, chunk); staged.Code != http.StatusNoContent {
		t.Fatalf("chunk: %d %s", staged.Code, staged.Body)
	}
	answer(1) // to the report from before the outage
	if got := m.call("a1", "", "POST", session+"/complete"); got.Code != http.StatusServiceUnavailable || got.Header().Get("Retry-After") == "" {
		t.Fatalf("completion after the old report's answer: %d %s, want 503 with Retry-After", got.Code, got.Body)
	}
	if got := m.call("a1", "", "GET", session); got.Code != http.StatusOK || !strings.Contains(got.Body.String(), `"received":4`) {
		t.Fatalf("the upload was not kept: %d %s", got.Code, got.Body)
	}
	answer(0) // to today's: really full
	if got := m.callBody("a1", "", "POST", ws+"/upload-sessions", `{"name":"more.bin","size":1}`); got.Code != http.StatusRequestEntityTooLarge || !strings.Contains(got.Body.String(), "storage_grant_exhausted") {
		t.Fatalf("a new upload in a full org: %d %s, want 413", got.Code, got.Body)
	}
	// The session's own bytes were reserved, so they are in today's report and still fit.
	if got := m.call("a1", "", "POST", session+"/complete"); got.Code != http.StatusCreated {
		t.Fatalf("completion after today's answer: %d %s", got.Code, got.Body)
	}
}

// The desktop client removes local copies when it is told its access is gone: a workspace that
// a list leaves out or that answers 403 or 404, a file that does, a 410 feed, a revoked device.
// So while KyIdentity's orgs cannot be read, nothing it asks is ever answered that way: up to
// a day everything works, then every request is 503, the device stays linked, and all of it
// works again after the next successful poll. Guest links go the same way.
func TestStaleMirrorIsNeverLostAccessToADesktop(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	drive.AdmitOlderProgramsForTest(m.st.Drive(), true) // full links are what this tests
	api.SetHostedPlaintextForTest(m.srv, true)          // reaches the plaintext routes hosted refuses
	ctx := context.Background()
	d, ids := m.st.Drive(), m.ids["org-a"]
	if err := m.st.Settings().SetSetting(ctx, "drive_guest_links", "on"); err != nil {
		t.Fatal(err)
	}
	_, guest, err := d.CreateGuestLink(ctx, "a1", "file", ids["file"], time.Now().Add(48*time.Hour).Unix(), "", false, 72*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	stepUpSession(t, m.st, m.session["a1"], "approve")
	desktop := linkSigned(t, m.srv, m.session["a1"], strings.ToLower(strings.TrimRight(m.cfg.Server.AppURL, "/")))
	ask := func(method, path, body string, headers ...string) *httptest.ResponseRecorder {
		return serve(m.srv, desktop.request(method, path, []byte(body), headers...))
	}
	start := func(name string) string {
		t.Helper()
		out := ask("POST", "/api/drive/workspaces/"+ids["workspace"]+"/upload-sessions", `{"name":"`+name+`","size":4}`)
		var s struct{ ID string }
		if out.Code/100 != 2 || json.Unmarshal(out.Body.Bytes(), &s) != nil || s.ID == "" {
			t.Fatalf("start %s: %d %s", name, out.Code, out.Body.String())
		}
		return "/api/drive/upload-sessions/" + s.ID
	}
	m.lastPoll(t, 0)
	session := start("mine.txt")
	ws, file, folder := "/api/drive/workspaces/"+ids["workspace"], "/api/drive/files/"+ids["file"], "/api/drive/folders/"+ids["folder"]
	// Every request the desktop core makes (kydrive-desktop core/api/api.go) but the unlink.
	type call struct{ method, path, body string }
	reads := []call{
		{"GET", "/api/drive/workspaces", ""},
		{"GET", "/api/drive/device", ""},
		{"GET", ws + "/changes?after=0&limit=1000", ""},
		{"GET", ws + "/snapshot?after=&limit=1000", ""},
		{"GET", file + "/download", ""},
		{"GET", session, ""},
	}
	writes := []call{
		{"POST", ws + "/upload-sessions", `{"name":"new.txt","size":4}`},
		{"PUT", session, "data"},
		{"POST", session + "/complete", ""},
		{"POST", ws + "/folders", `{"name":"New","parent":""}`},
		{"PUT", file + "/location", `{"revision":1,"workspace":"` + ids["workspace"] + `","parent":"","name":"moved.txt"}`},
		{"PUT", folder + "/location", `{"parent":"","name":"Renamed"}`},
		{"PUT", file + "/trash", `{"revision":1,"trashed":true}`},
		{"PUT", folder + "/trash", `{"trashed":true}`},
	}
	send1 := func(c call) *httptest.ResponseRecorder {
		if c.method == "PUT" && c.path == session {
			return ask(c.method, c.path, c.body, "Content-Range", "bytes 0-3/4")
		}
		return ask(c.method, c.path, c.body)
	}
	guestLink := func() *httptest.ResponseRecorder {
		return send(t, m.srv, "POST", "/api/public/links/view", `{"token":"`+guest+`"}`, nil, "")
	}
	served := func(when string) {
		t.Helper()
		for _, c := range reads {
			if got := send1(c); got.Code != http.StatusOK {
				t.Fatalf("%s: %s %s: %d %s", when, c.method, c.path, got.Code, got.Body.String())
			}
		}
		if got := guestLink(); got.Code != http.StatusOK {
			t.Fatalf("%s: guest link: %d %s", when, got.Code, got.Body.String())
		}
	}

	served("just polled")
	m.lastPoll(t, 23*time.Hour+59*time.Minute)
	served("a minute before the day is over")
	for _, ago := range []time.Duration{24*time.Hour + time.Minute, 90 * 24 * time.Hour} {
		m.lastPoll(t, ago)
		for _, c := range append(reads, writes...) {
			unavailable(t, "polled "+ago.String()+" ago: "+c.method+" "+c.path, send1(c))
		}
		unavailable(t, "guest link", guestLink())
		// The unlink is refused too, not taken as done.
		unavailable(t, "unlink", ask("DELETE", "/api/devices/self", ""))
	}
	var live int
	if err := m.db.QueryRow(`SELECT COUNT(*) FROM drive_devices WHERE hash=? AND revoked_at=0`, crypto.SHA256Hex([]byte(desktop.token))).Scan(&live); err != nil || live != 1 {
		t.Fatalf("live devices %d %v, want the desktop kept", live, err)
	}
	m.lastPoll(t, 0)
	served("polled again")
	for _, c := range writes {
		if got := send1(c); got.Code/100 != 2 {
			t.Fatalf("polled again: %s %s: %d %s", c.method, c.path, got.Code, got.Body.String())
		}
	}
}

// Within the day a refusal the server already knows still ends access at once.
func TestKnownRefusalsEndAccessWithinTheDay(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		change string
		want   int
		code   string // tells a linked computer that its copies stay
	}{
		"account disabled": {`UPDATE users SET status='disabled' WHERE id='a1'`, http.StatusUnauthorized, ""},
		"org suspended":    {`UPDATE drive_orgs SET status='suspended' WHERE id='org-a'`, http.StatusForbidden, "org_not_active"},
		"org disabled":     {`UPDATE drive_orgs SET enabled=0 WHERE id='org-a'`, http.StatusForbidden, "org_not_active"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := setupMultiServer(t)
			api.SetHostedPlaintextForTest(m.srv, true) // reaches the plaintext routes hosted refuses
			drive.AdmitOlderProgramsForTest(m.st.Drive(), true)
			stepUpSession(t, m.st, m.session["a1"], "approve")
			desktop := linkSigned(t, m.srv, m.session["a1"], strings.ToLower(strings.TrimRight(m.cfg.Server.AppURL, "/")))
			m.lastPoll(t, 23*time.Hour)
			m.lastStorageAnswer(t, 23*time.Hour)
			refused := ""
			answer := func(w *httptest.ResponseRecorder) int {
				var body struct{ Code string }
				if w.Code/100 != 2 && json.Unmarshal(w.Body.Bytes(), &body) != nil {
					t.Fatalf("%d %s", w.Code, w.Body)
				}
				refused = body.Code
				return w.Code
			}
			upload := func() int {
				return answer(serve(m.srv, desktop.request("POST", "/api/drive/workspaces/"+m.ids["org-a"]["workspace"]+"/upload-sessions", []byte(`{"name":"x.txt","size":4}`))))
			}
			ask := func() (device, session int) {
				return answer(serve(m.srv, desktop.request("GET", "/api/drive/workspaces", nil))), m.call("a1", "", "GET", "/api/drive/workspaces").Code
			}
			if d, s := ask(); d != http.StatusOK || s != http.StatusOK {
				t.Fatalf("before: device %d, session %d", d, s)
			}
			if got := upload(); got != http.StatusCreated {
				t.Fatalf("upload before: %d", got)
			}
			if _, err := m.db.Exec(c.change); err != nil {
				t.Fatal(err)
			}
			if d, s := ask(); d != c.want || s != c.want || refused != c.code {
				t.Fatalf("after: device %d %q, session %d, want %d %q", d, refused, s, c.want, c.code)
			}
			if got := upload(); got != c.want || refused != c.code {
				t.Fatalf("upload after: %d %q, want %d %q", got, refused, c.want, c.code)
			}
		})
	}
}
