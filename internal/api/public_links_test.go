package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
)

// anonymous sends method path with no credential, as a link recipient does.
func anonymous(srv *api.Server, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

// publicUpload creates a link of body through the owner routes and returns its ID.
func publicUpload(t *testing.T, srv *api.Server, owner *http.Cookie, body, extra string) string {
	t.Helper()
	id := stagePublic(t, srv, owner, body, extra)
	if done := send(t, srv, "POST", "/api/public-links/"+id+"/complete", "", owner, ""); done.Code != 201 {
		t.Fatalf("complete %d %s", done.Code, done.Body.String())
	}
	return id
}

// stagePublic is publicUpload without the completion.
func stagePublic(t *testing.T, srv *api.Server, owner *http.Cookie, body, extra string) string {
	t.Helper()
	created := send(t, srv, "POST", "/api/public-links", `{"size":`+strconv.Itoa(len(body))+extra+`}`, owner, "")
	var out struct {
		Link   drive.PublicLink
		Path   string
		Upload string
	}
	if created.Code != 201 || json.Unmarshal(created.Body.Bytes(), &out) != nil || out.Path != "/s/#"+out.Link.ID {
		t.Fatalf("create %d %s", created.Code, created.Body.String())
	}
	req := httptest.NewRequest("PUT", out.Upload, strings.NewReader(body))
	req.Header.Set("Content-Range", "bytes 0-"+strconv.Itoa(len(body)-1)+"/"+strconv.Itoa(len(body)))
	req.AddCookie(owner)
	api.SignCSRFForTest(srv, req)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != 204 || w.Header().Get("Upload-Offset") != strconv.Itoa(len(body)) {
		t.Fatalf("chunk %d %s", w.Code, w.Body.String())
	}
	return out.Link.ID
}

// A public link's completion runs on after its connection drops, as a file's does: shutdown waits
// for it (WaitDetached).
func TestPublicLinkCompletionIsTracked(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	owner := loginAs(t, srv, st, "sharer", "user")
	id := stagePublic(t, srv, owner, strings.Repeat("x", 48<<20), "")
	complete := func() int { return send(t, srv, "POST", "/api/public-links/"+id+"/complete", "", owner, "").Code }
	go complete()
	time.Sleep(20 * time.Millisecond) // let it take the claim
	if got := complete(); got != http.StatusConflict {
		t.Skipf("the completion was not observed in flight: %d", got)
	}
	srv.WaitDetached()
	if _, err := st.Drive().PublicLinkUpload(context.Background(), "usr_sharer", id); err == nil {
		t.Fatal("WaitDetached returned with a completion still running")
	}
}

// Owner limits over HTTP, the anonymous routes' headers, and one 404 for an unknown,
// expired, revoked or spent link.
func TestPublicLinkRoutes(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	owner := loginAs(t, srv, st, "sharer", "user")
	for body, want := range map[string]int{
		`{"size":5,"expires_in_days":31}`: 400, `{"size":5,"max_downloads":101}`: 400,
		`{"size":5,"expires_in_days":0}`: 400, `{"size":0}`: 400, `{"size":5,"name":"x.pdf"}`: 400,
	} {
		if got := send(t, srv, "POST", "/api/public-links", body, owner, ""); got.Code != want {
			t.Errorf("%s: %d %s", body, got.Code, got.Body.String())
		}
	}
	created := send(t, srv, "POST", "/api/public-links", `{"size":5}`, owner, "")
	var out struct{ Link drive.PublicLink }
	if json.Unmarshal(created.Body.Bytes(), &out) != nil || out.Link.MaxDownloads != 100 || out.Link.Expires-out.Link.Created != 7*24*3600 || len(out.Link.ID) != 22 {
		t.Fatalf("defaults %s", created.Body.String())
	}

	id := publicUpload(t, srv, owner, "cipher", `,"max_downloads":1`)
	info := anonymous(srv, "GET", "/api/public/"+id)
	if info.Code != 200 || !strings.Contains(info.Body.String(), `"size":6`) {
		t.Fatalf("info %d %s", info.Code, info.Body.String())
	}
	if head := anonymous(srv, "HEAD", "/api/public/"+id+"/content"); head.Code != 405 {
		t.Fatalf("HEAD content %d: a HEAD must not spend a download", head.Code)
	}
	content := anonymous(srv, "GET", "/api/public/"+id+"/content")
	if content.Code != 200 || content.Body.String() != "cipher" || content.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("content %d %q", content.Code, content.Body.String())
	}
	for _, w := range []*httptest.ResponseRecorder{info, content, anonymous(srv, "GET", "/s/"+id), anonymous(srv, "GET", "/api/public/nope")} {
		if w.Header().Get("X-Robots-Tag") != "noindex, nofollow" || w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" {
			t.Errorf("headers %v", w.Header())
		}
	}

	// Spent (one download), revoked, expired and unknown answer exactly alike.
	revoked, expired := publicUpload(t, srv, owner, "r", ""), publicUpload(t, srv, owner, "e", "")
	if got := send(t, srv, "DELETE", "/api/public-links/"+revoked, "", owner, ""); got.Code != 204 {
		t.Fatalf("revoke %d", got.Code)
	}
	if _, err := testdb.Open(t, cfg.Database).Exec(`UPDATE drive_public_links SET expires=1 WHERE id=?`, expired); err != nil {
		t.Fatal(err)
	}
	want := anonymous(srv, "GET", "/api/public/AAAAAAAAAAAAAAAAAAAAAA")
	if want.Code != 404 {
		t.Fatalf("unknown %d", want.Code)
	}
	for _, l := range []string{id, revoked, expired, "AAAAAAAAAAAAAAAAAAAAAA", "not-an-id"} {
		for _, path := range []string{"/api/public/" + l, "/api/public/" + l + "/content"} {
			if got := anonymous(srv, "GET", path); got.Code != 404 || got.Body.String() != want.Body.String() {
				t.Errorf("%s: %d %s, want %d %s", path, got.Code, got.Body.String(), want.Code, want.Body.String())
			}
		}
	}

	var list []drive.PublicLink
	if got := send(t, srv, "GET", "/api/public-links", "", owner, ""); got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &list) != nil || len(list) != 4 {
		t.Fatalf("list %d %s", got.Code, got.Body.String())
	}
	if got := send(t, srv, "GET", "/api/public-links/status", "", owner, ""); got.Code != 200 || !strings.Contains(got.Body.String(), `"allowed":true`) {
		t.Fatalf("status %d %s", got.Code, got.Body.String())
	}
	// Anonymous callers are limited per client.
	limited := false
	for range 70 {
		if anonymous(srv, "GET", "/api/public/"+id).Code == 429 {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("anonymous requests are not rate limited")
	}
}

// A public link is a session-outliving credential: creating one needs a fresh step-up.
func TestPublicLinkNeedsStepUp(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	owner := loginAs(t, srv, st, "stale", "user")
	api.SetClockForTest(srv, func() time.Time { return time.Now().Add(10 * time.Minute) })
	got := send(t, srv, "POST", "/api/public-links", `{"size":5}`, owner, "")
	if got.Code != 403 || !strings.Contains(got.Body.String(), "step_up_required") {
		t.Fatalf("stale session: %d %s", got.Code, got.Body.String())
	}
}

// The staff hooks are administrator routes; a member is refused, and a strike reaches the
// owner's status and closes sharing.
func TestPublicLinkStaffRoutes(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	admin := loginAs(t, srv, st, "staffer", "admin")
	owner := loginAs(t, srv, st, "uploader", "user")
	other := loginAs(t, srv, st, "member", "user")
	id := publicUpload(t, srv, owner, "abc", "")
	for _, path := range []string{"/api/staff/public-strikes", "/api/staff/public-links/takedown"} {
		if got := send(t, srv, "POST", path, `{"account":"usr_uploader","notice":"N1"}`, other, ""); got.Code != 403 {
			t.Errorf("member %s: %d", path, got.Code)
		}
	}
	if got := send(t, srv, "GET", "/api/staff/public-links?account=usr_uploader", "", other, ""); got.Code != 403 {
		t.Errorf("member list: %d", got.Code)
	}
	if got := send(t, srv, "POST", "/api/staff/public-strikes", `{"link":"`+id+`","notice":"bad notice"}`, admin, ""); got.Code != 400 {
		t.Fatalf("malformed notice: %d", got.Code)
	}
	strike := send(t, srv, "POST", "/api/staff/public-strikes", `{"link":"`+id+`","notice":"DMCA-7"}`, admin, "")
	var k drive.Strike
	if strike.Code != 201 || json.Unmarshal(strike.Body.Bytes(), &k) != nil || k.Step != 1 || k.Account != "usr_uploader" {
		t.Fatalf("strike %d %s", strike.Code, strike.Body.String())
	}
	if got := anonymous(srv, "GET", "/api/public/"+id); got.Code != 404 {
		t.Fatalf("struck link %d", got.Code)
	}
	status := send(t, srv, "GET", "/api/public-links/status", "", owner, "")
	if !strings.Contains(status.Body.String(), `"notice":"DMCA-7"`) || strings.Contains(status.Body.String(), "usr_staffer") {
		t.Fatalf("status %s", status.Body.String())
	}
	if got := send(t, srv, "POST", "/api/public-links/warnings/"+k.ID+"/acknowledge", "", owner, ""); got.Code != 204 {
		t.Fatalf("acknowledge %d", got.Code)
	}
	send(t, srv, "POST", "/api/staff/public-strikes", `{"account":"usr_uploader","notice":"DMCA-8"}`, admin, "")
	off := send(t, srv, "POST", "/api/public-links", `{"size":5}`, owner, "")
	if off.Code != 403 || !strings.Contains(off.Body.String(), `"reason":"suspended"`) {
		t.Fatalf("create after strike 2: %d %s", off.Code, off.Body.String())
	}
	if got := send(t, srv, "POST", "/api/staff/public-strikes/"+k.ID+"/restore", `{"notice":"CN-7"}`, admin, ""); got.Code != 200 {
		t.Fatalf("restore %d %s", got.Code, got.Body.String())
	}
	// Single-tenant: the same look-up in the one org.
	if got := send(t, srv, "GET", "/api/staff/public-links/"+id, "", other, ""); got.Code != 403 {
		t.Errorf("member look-up: %d", got.Code)
	}
	if got := send(t, srv, "GET", "/api/staff/public-links/"+id, "", admin, ""); got.Code != 200 || !strings.Contains(got.Body.String(), `"owner":"usr_uploader"`) || !strings.Contains(got.Body.String(), `"revoke_reason":"strike"`) {
		t.Fatalf("look-up %d %s", got.Code, got.Body.String())
	}
	var strikes []drive.Strike
	if got := send(t, srv, "GET", "/api/staff/public-strikes?account=usr_uploader", "", admin, ""); got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &strikes) != nil || len(strikes) != 2 {
		t.Fatalf("strikes %d %s", got.Code, got.Body.String())
	}
}

// Multi-tenant: staff must name the org; a member and staff acting in another org are refused.
func TestPublicLinkStaffRoutesAreOrgBound(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	body := `{"account":"b1","notice":"N1"}`
	if got := m.callBody("staff", "", "POST", "/api/staff/public-strikes", body); got.Code != 400 {
		t.Fatalf("no org: %d", got.Code)
	}
	if got := m.callBody("staff", "org-a", "POST", "/api/staff/public-strikes", body); got.Code != 404 {
		t.Fatalf("staff in org A: %d %s", got.Code, got.Body.String())
	}
	if got := m.callBody("a1", "org-b", "POST", "/api/staff/public-strikes", body); got.Code != 403 {
		t.Fatalf("a member: %d", got.Code)
	}
	struck := m.callBody("staff", "org-b", "POST", "/api/staff/public-strikes", body)
	var k drive.Strike
	if struck.Code != 201 || json.Unmarshal(struck.Body.Bytes(), &k) != nil {
		t.Fatalf("staff in org B: %d %s", struck.Code, struck.Body.String())
	}
	// Org B's strike is not found from org A, and stays.
	restore := "/api/staff/public-strikes/" + k.ID + "/restore"
	if got := m.callBody("staff", "org-a", "POST", restore, `{"notice":"CN1"}`); got.Code != 404 {
		t.Fatalf("restore from org A: %d %s", got.Code, got.Body.String())
	}
	if got := m.callBody("staff", "org-b", "GET", "/api/staff/public-strikes?account=b1", ""); got.Code != 200 || strings.Contains(got.Body.String(), `"removed_at"`) {
		t.Fatalf("org A removed org B's strike: %s", got.Body.String())
	}
	// No payment published yet: a hosted member may not create one.
	got := m.callBody("a1", "", "POST", "/api/public-links", `{"size":5}`)
	if got.Code != 403 || !strings.Contains(got.Body.String(), `"reason":"payment_required"`) {
		t.Fatalf("hosted create without payment: %d %s", got.Code, got.Body.String())
	}
	if err := m.st.Drive().RecordFirstPayment(context.Background(), "org-a", time.Now().Add(-8*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if got := m.callBody("a1", "", "POST", "/api/public-links", `{"size":5}`); got.Code != 201 {
		t.Fatalf("after the warm-up: %d %s", got.Code, got.Body.String())
	}
}

// A report names a link and nothing else: staff find it by its ID without naming an org, the read is
// audited in the link's org, and a miss tells and records nothing.
func TestStaffFindAPublicLinkByItsID(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	if err := m.st.Drive().RecordFirstPayment(t.Context(), "org-b", time.Now().Add(-8*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	made := m.callBody("b1", "", "POST", "/api/public-links", `{"size":5}`)
	var created struct{ Link drive.PublicLink }
	if made.Code != 201 || json.Unmarshal(made.Body.Bytes(), &created) != nil || created.Link.ID == "" {
		t.Fatalf("create: %d %s", made.Code, made.Body)
	}
	link := created.Link
	path := "/api/staff/public-links/" + link.ID
	reads := func() (out []string) {
		t.Helper()
		rows, err := m.db.Query(`SELECT org_id,user_id,resource FROM drive_events WHERE action='staff.read' ORDER BY created`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var org, user, resource string
			if err := rows.Scan(&org, &user, &resource); err != nil {
				t.Fatal(err)
			}
			out = append(out, org+" "+user+" "+resource)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}

	anon := httptest.NewRecorder()
	m.srv.ServeHTTP(anon, httptest.NewRequest("GET", path, nil))
	if anon.Code != 401 {
		t.Errorf("nobody signed in: %d", anon.Code)
	}
	for _, user := range []string{"a1", "b1"} { // the link's own owner included
		if got := m.call(user, "org-b", "GET", path); got.Code != 403 || strings.Contains(got.Body.String(), "org-b") {
			t.Errorf("member %s: %d %s", user, got.Code, got.Body)
		}
	}
	for _, id := range []string{"AAAAAAAAAAAAAAAAAAAAAA", "takedown", link.ID + "x", "%27"} {
		if got := m.call("staff", "", "GET", "/api/staff/public-links/"+id); got.Code != 404 {
			t.Errorf("unknown link %q: %d %s", id, got.Code, got.Body)
		}
	}
	if got := reads(); len(got) != 0 {
		t.Fatalf("refusals and misses were audited as reads: %q", got)
	}

	want := "org-b staff GET /api/staff/public-links/{id} link=" + link.ID
	for i, org := range []string{"", "org-a"} { // the header decides nothing
		got := m.call("staff", org, "GET", path)
		var found drive.StaffLink
		if got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &found) != nil {
			t.Fatalf("with X-Ky-Org %q: %d %s", org, got.Code, got.Body)
		}
		if found.ID != link.ID || found.Org != "org-b" || found.Owner != "b1" || found.Size != 5 || found.Created != link.Created || found.Expires != link.Expires || found.RevokedAt != 0 {
			t.Fatalf("found %+v, made %+v", found, link)
		}
		if audit := reads(); len(audit) != i+1 || audit[i] != want {
			t.Fatalf("audit %q, want %q", audit, want)
		}
	}

	// A hold keeps the org's people out, never staff, whose way to a reported link must not wait
	// for the directory: the look-up answers then, as the list by account does.
	m.exec(t, `UPDATE server_settings SET value='1' WHERE key='`+drive.OrgsFreshUntil+`'`)
	if _, err := m.st.Drive().OrgStanding(t.Context(), "org-b"); !errors.Is(err, drive.ErrHeld) {
		t.Fatalf("org-b: %v, want ErrHeld", err)
	}
	for _, p := range []string{path, "/api/staff/public-links?account=b1"} {
		if got := m.call("staff", "org-b", "GET", p); got.Code != 200 || !strings.Contains(got.Body.String(), link.ID) {
			t.Fatalf("GET %s during a hold: %d %s", p, got.Code, got.Body)
		}
	}

	// What it answers is enough for the next step, and shows that step's result.
	if got := m.callBody("staff", "org-b", "POST", "/api/staff/public-links/takedown", `{"link":"`+link.ID+`","notice":"N1"}`); got.Code != 200 {
		t.Fatalf("takedown: %d %s", got.Code, got.Body)
	}
	if got := m.call("staff", "", "GET", path); got.Code != 200 || !strings.Contains(got.Body.String(), `"revoke_reason":"takedown"`) || !strings.Contains(got.Body.String(), `"revoked_by":"staff"`) {
		t.Fatalf("after the takedown: %d %s", got.Code, got.Body)
	}

	// Without the audit record there is no answer.
	if _, err := m.db.Exec(`ALTER TABLE drive_events RENAME COLUMN resource TO resource_gone`); err != nil {
		t.Fatal(err)
	}
	if got := m.call("staff", "", "GET", path); got.Code < 500 || strings.Contains(got.Body.String(), "b1") {
		t.Fatalf("unaudited read: %d %s", got.Code, got.Body)
	}
}

// What KyIdentity lists with an org decides who may make public links: the two fields beside its
// status, never its quotas, which org administrators can edit.
func TestFirstPaymentComesWithTheOrg(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	old := time.Now().Add(-8 * 24 * time.Hour).Unix()
	rev := 100
	poll := func(fields, quotas string) {
		t.Helper()
		rev++
		f.orgs = fmt.Sprintf(`{"orgs":[{"id":"org-a","status":"active","revision":%d,"enabled":true%s,"quotas":%s}]}`, rev, fields, quotas)
		if err := api.PollOrgsForTest(m.srv, t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	create := func(when string, code int, says string) {
		t.Helper()
		if w := m.callBody("a1", "", "POST", "/api/public-links", `{"size":5}`); w.Code != code || !strings.Contains(w.Body.String(), says) {
			t.Fatalf("%s: %d %s, want %d %s", when, w.Code, w.Body, code, says)
		}
	}
	const quotas = `{"storage_bytes":1000000}`
	for when, c := range map[string][2]string{
		"no fields":          {"", quotas},
		"not paid":           {`,"external_send":"none"`, quotas},
		"none with a time":   {fmt.Sprintf(`,"external_send":"none","external_send_since":%d`, old), quotas},
		"paid without time":  {`,"external_send":"plan"`, quotas},
		"unknown state":      {fmt.Sprintf(`,"external_send":"later","external_send_since":%d`, old), quotas},
		"a time of text":     {fmt.Sprintf(`,"external_send":"plan","external_send_since":"%d"`, old), quotas},
		"only in the quotas": {"", fmt.Sprintf(`{"storage_bytes":1000000,"external_send":"plan","external_send_since":%d}`, old)},
	} {
		poll(c[0], c[1])
		create(when, 403, `"reason":"payment_required"`)
	}
	poll(fmt.Sprintf(`,"external_send":"ramp","external_send_since":%d`, time.Now().Add(-6*24*time.Hour).Unix()), quotas)
	create("paid six days ago", 403, `"reason":"warm_up"`)
	m.exec(t, `UPDATE drive_orgs SET first_payment_completed_at=NULL WHERE id='org-a'`)
	poll(fmt.Sprintf(`,"external_send":"plan","external_send_since":%d`, old), quotas)
	create("paid eight days ago", 201, "")
}

// A payment from before both servers knew the fields is behind the poll's position. The list is
// read from the start for it, once per install, whichever server is updated first; meanwhile every
// org is served.
func TestFirstPaymentsBehindThePositionAreRead(t *testing.T) { // not parallel: newFakeKySignOn
	m, f := multiSSO(t)
	old := time.Now().Add(-8 * 24 * time.Hour).Unix()
	told := map[string]string{} // what KyIdentity tells of an org's payment
	var fail bool               // from the second page on
	var full, refused int       // readings from the start, and requests refused during one
	f.orgFeed = func(w http.ResponseWriter, r *http.Request) {
		since, _ := strconv.Atoi(r.URL.Query().Get("since"))
		page, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
		if since == 0 && page == 0 {
			full++
		}
		if since == 0 && m.callBody("a1", "", "GET", "/api/drive/workspaces", "").Code != 200 {
			refused++
		}
		if fail && page > 0 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		ids := []string{"org-a", "org-b"} // revisions 101 and 102, a page each
		page = max(page, since-100)
		if page >= len(ids) {
			_, _ = w.Write([]byte(`{"orgs":[]}`))
			return
		}
		next := ""
		if page+1 < len(ids) {
			next = strconv.Itoa(page + 1)
		}
		fmt.Fprintf(w, `{"orgs":[{"id":%q,"status":"active","revision":%d,"enabled":true,"quotas":{"storage_bytes":1000000}%s}],"next":%q}`, ids[page], 101+page, told[ids[page]], next)
	}
	// run is the first pass of a server's worker. It returns the readings from the start.
	run := func(srv *api.Server) int {
		t.Helper()
		full = 0
		api.OrgsPassForTest(srv, t.Context())
		return full
	}
	paid := func() int {
		return m.count(t, `SELECT COUNT(*) FROM drive_orgs WHERE id='org-b' AND first_payment_completed_at=?`, old)
	}
	m.exec(t, `UPDATE server_settings SET value='102' WHERE key='orgs_since'`)

	if n := run(m.srv); n != 1 || paid() != 0 {
		t.Fatalf("KyIdentity doesn't tell: %d readings, %d paid", n, paid())
	}
	told["org-b"] = fmt.Sprintf(`,"external_send":"plan","external_send_since":%d`, old)
	fail = true
	if n := run(m.srv); n != 1 || paid() != 0 {
		t.Fatalf("the second page fails: %d readings, %d paid", n, paid())
	}
	fail = false
	if n := run(m.srv); n != 1 || paid() != 1 {
		t.Fatalf("after the update: %d readings, %d paid", n, paid())
	}
	// org-a may have paid too, so the list is read again, until each org is told.
	told["org-a"] = `,"external_send":"none"`
	if n := run(m.srv); n != 1 {
		t.Fatalf("one org was not told: %d readings", n)
	}
	other := api.NewServer(m.cfg, m.st)
	if n := run(other) + run(m.srv); n != 0 {
		t.Fatalf("it was read before: %d readings", n)
	}
	// An answer without the state, from a KyIdentity that is still being updated.
	m.exec(t, `UPDATE server_settings SET value='101' WHERE key='orgs_since'`)
	kept := told["org-b"]
	told["org-b"] = ""
	if err := api.PollOrgsForTest(m.srv, t.Context()); err != nil {
		t.Fatal(err)
	}
	told["org-b"] = kept
	if n := run(other) + run(m.srv); n != 1 {
		t.Fatalf("an org was listed without its state: %d readings", n)
	}
	if refused != 0 {
		t.Fatalf("%d requests refused during a reading", refused)
	}
}
