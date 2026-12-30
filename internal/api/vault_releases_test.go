package api_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/google/uuid"
)

// releaseScene is an exportVault whose workspace is closed after a restore, with a stand-in for
// KyIdentity's answer about each person and a staff session with a fresh step-up.
type releaseScene struct {
	*exportVault
	mu      sync.Mutex
	answers map[string]string // by subject; "" is an outage
	asked   map[string]int
	b       *signer // the manager's browser
}

const standingGood = `{"org_active":true,"org_held":false,"person_active":true,"may_open":true,"org_admin":false}`

var standingAdmin = strings.Replace(standingGood, `"org_admin":false`, `"org_admin":true`, 1)

func newReleaseScene(t *testing.T) *releaseScene {
	t.Helper()
	s := &releaseScene{exportVault: newExportVault(t), asked: map[string]int{},
		answers: map[string]string{"upmgr": standingGood, "upzed": standingGood, "boss": standingAdmin}}
	s.f.standing = func(w http.ResponseWriter, r *http.Request) {
		id, secret, _ := r.BasicAuth()
		s.mu.Lock()
		defer s.mu.Unlock()
		sub := r.URL.Query().Get("sub")
		s.asked[sub]++
		if a := s.answers[sub]; a != "" && id == "client" && secret == "secret" && r.URL.Query().Get("org") == s.org {
			_, _ = io.WriteString(w, a)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	s.b = s.browserOf("upmgr")
	ws := uuid.NewString()
	execSQL(t, s.uploadVault,
		`INSERT INTO drive_workspaces(id,name,quota,org_id) VALUES('`+ws+`','Plans',1048576,'`+s.org+`')`,
		`INSERT INTO groups(id,display_name,external_id,created_at,updated_at,org_id) VALUES('m','m','',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'`+s.org+`'),('e','e','',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'`+s.org+`')`,
		`INSERT INTO group_members VALUES('m','usr_upmgr'),('e','usr_upzed')`,
		`INSERT INTO drive_grants VALUES('`+ws+`','m','manager'),('`+ws+`','e','manager')`,
	)
	s.sql(`INSERT INTO drive_workspace_vaults(workspace,org_id,vault_id) VALUES(?,?,?)`, ws, s.org, s.head.Vault)
	s.sql(`UPDATE drive_vaults SET workspace=? WHERE id=?`, ws, s.head.Vault)
	s.close()
	stepUpSession(t, s.st, s.m.session["staff"], "")
	return s
}

func (s *releaseScene) browserOf(name string) *signer {
	s.t.Helper()
	c := s.session(name)
	stepUpSession(s.t, s.st, c, "approve")
	return s.browser(c)
}

// open runs do in the workspace as it is without a restore, with full links admitted.
func (s *releaseScene) open(do func()) {
	s.t.Helper()
	s.sql(`UPDATE drive_vaults SET restored=0,feed_restored=0`)
	drive.AdmitOlderProgramsForTest(s.st.Drive(), true)
	do()
	drive.AdmitOlderProgramsForTest(s.st.Drive(), false)
	s.close()
}

func (s *releaseScene) close() {
	s.t.Helper()
	s.sql(`UPDATE drive_vaults SET restored=7,feed_restored=7`)
}

func (s *releaseScene) sql(q string, args ...any) {
	s.t.Helper()
	if _, err := s.m.db.Exec(q, args...); err != nil {
		s.t.Fatal(q, err)
	}
}

func (s *releaseScene) say(sub, answer string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers[sub] = answer
}

func (s *releaseScene) questions(sub string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked[sub]
}

// form is a request staff may send, with changes.
func (s *releaseScene) form(change ...any) string {
	in := map[string]any{"vault": s.head.Vault, "user": "usr_upmgr", "confirmed_by": "boss", "reason": "ticket 17: no browser saw the last change",
		"until": time.Now().Add(23 * time.Hour), "administrators": "told"}
	for i := 0; i+1 < len(change); i += 2 {
		in[change[i].(string)] = change[i+1]
	}
	raw, _ := json.Marshal(in)
	return string(raw)
}

func (s *releaseScene) staff(method, path, body string, want int) *httptest.ResponseRecorder {
	s.t.Helper()
	w := s.m.callBody("staff", s.org, method, "/api/staff/vault-releases"+path, body)
	if w.Code != want {
		s.t.Fatalf("staff %s %s %s: %d %s, want %d", method, path, body, w.Code, w.Body, want)
	}
	return w
}

func (s *releaseScene) release() drive.VaultRelease {
	s.t.Helper()
	var rel drive.VaultRelease
	if err := json.Unmarshal(s.staff("POST", "", s.form(), 201).Body.Bytes(), &rel); err != nil || rel.ID == "" {
		s.t.Fatal(rel, err)
	}
	return rel
}

func (s *releaseScene) root() string { return "/api/vaults/" + s.head.Vault + "/release" }

func (s *releaseScene) released() string {
	return s.root() + "/files/" + s.file + "/versions/1"
}

func (s *releaseScene) get(d *signer, path string, want int) *httptest.ResponseRecorder {
	s.t.Helper()
	return s.call(d, "GET", path, nil, want, "Origin", d.origin)
}

// refused is one of the two answers that give nothing out.
func (s *releaseScene) refused(when string, d *signer, code string) {
	s.t.Helper()
	want := map[string]int{"release_ended": 404, "release_paused": 503}[code]
	for _, path := range []string{s.root(), s.released()} {
		if w := s.get(d, path, want); !strings.Contains(w.Body.String(), `"`+code+`"`) {
			s.t.Fatalf("%s: %s: %s, want %s", when, path, w.Body, code)
		}
	}
}

func (s *releaseScene) why(id string) string {
	s.t.Helper()
	var why string
	if err := s.m.db.QueryRow(`SELECT why FROM drive_vault_releases WHERE release_id=? AND ended<>0`, id).Scan(&why); err != nil {
		s.t.Fatal(err)
	}
	return why
}

func TestReleaseOpensOnlyWithEveryCondition(t *testing.T) {
	s := newReleaseScene(t)
	none := func(when string) {
		t.Helper()
		if n := s.m.count(t, `SELECT COUNT(*) FROM drive_vault_releases`); n != 0 {
			t.Fatalf("%s: %d releases", when, n)
		}
	}
	for name, body := range map[string]string{
		"not told":           s.form("administrators", ""),
		"told, by a yes":     s.form("administrators", true),
		"an unknown word":    s.form("administrators", "none"),
		"no reason":          s.form("reason", "  "),
		"a long reason":      s.form("reason", strings.Repeat("a", 501)),
		"a broken reason":    s.form("reason", "a\nb"),
		"nobody confirmed":   s.form("confirmed_by", ""),
		"no such vault ID":   s.form("vault", "x"),
		"one field too much": s.form("until_ms", 1),
	} {
		s.staff("POST", "", body, 400)
		none(name)
	}
	s.staff("POST", "", s.form("vault", uuid.NewString()), 404)
	s.staff("POST", "", s.form("user", "a1"), 404)                         // another organisation's
	s.staff("POST", "", s.form("user", "usr_upzed"), 403)                  // a member, no manager
	s.staff("POST", "", s.form("administrators", "only_the_manager"), 409) // boss is another one
	for name, until := range map[string]any{"no end": time.Time{}, "an end that is over": time.Now().Add(-time.Second), "a longer time": time.Now().Add(24*time.Hour + time.Minute)} {
		s.staff("POST", "", s.form("until", until), 409)
		none(name)
	}
	if s.questions("boss")+s.questions("upmgr")+s.questions("upzed") != 0 {
		t.Fatal("KyIdentity was asked about a request KyDrive's data refuses")
	}

	with := func(answer, field, value string) string {
		return regexp.MustCompile(`"`+field+`":\w+`).ReplaceAllString(answer, `"`+field+`":`+value)
	}
	without := func(answer, field string) string {
		return strings.Replace(regexp.MustCompile(`"`+field+`":\w+,?`).ReplaceAllString(answer, ""), ",}", "}", 1)
	}
	type refusal struct {
		sub, answer, code string
		status            int
	}
	var cases []refusal
	for sub, good := range map[string]string{"boss": standingAdmin, "upmgr": standingGood} {
		no := map[string]string{"boss": "administrator_refused", "upmgr": "person_refused"}[sub]
		cases = append(cases, refusal{sub, with(good, "org_active", "false"), no, 409}, refusal{sub, with(good, "org_held", "true"), no, 409},
			refusal{sub, with(good, "person_active", "false"), no, 409})
		for _, field := range []string{"org_active", "org_held", "person_active", "may_open", "org_admin"} {
			cases = append(cases, refusal{sub, without(good, field), "directory_unavailable", 503}, refusal{sub, with(good, field, "null"), "directory_unavailable", 503})
		}
		for _, bad := range []string{"", `{}`, `[]`, `no`, good + good, strings.Replace(good, "{", `{"extra":true,`, 1), with(good, "may_open", `1`)} {
			cases = append(cases, refusal{sub, bad, "directory_unavailable", 503})
		}
	}
	cases = append(cases, refusal{"boss", standingGood, "administrator_refused", 409}, refusal{"upmgr", with(standingGood, "may_open", "false"), "person_refused", 409})
	for _, c := range cases {
		s.say("boss", standingAdmin)
		s.say("upmgr", standingGood)
		s.say(c.sub, c.answer)
		if w := s.staff("POST", "", s.form(), c.status); !strings.Contains(w.Body.String(), c.code) {
			t.Fatalf("%s answered %q: %s, want %s", c.sub, c.answer, w.Body, c.code)
		}
		none(c.sub + " " + c.answer)
	}
	s.say("boss", standingAdmin)
	s.say("upmgr", standingGood)

	s.sql(`UPDATE drive_vaults SET restored=0,feed_restored=0`)
	s.staff("POST", "", s.form(), 409)
	s.close()

	s.sql(`UPDATE sessions SET step_up_at=NULL`)
	s.staff("POST", "", s.form(), 403)
	none("no step-up")
	stepUpSession(t, s.st, s.m.session["staff"], "")
	if w := s.m.callBody("a1", "", "POST", "/api/staff/vault-releases", s.form()); w.Code != 403 {
		t.Fatalf("a customer's person: %d %s", w.Code, w.Body)
	}
	if w := s.m.callBody("staff", "org-a", "POST", "/api/staff/vault-releases", s.form()); w.Code != 404 {
		t.Fatalf("staff in another organisation: %d %s", w.Code, w.Body)
	}
	none("the wrong organisation")

	// The only administrator is the manager: staff say that nobody else could be told.
	alone := s.form("confirmed_by", "upmgr", "administrators", "only_the_manager")
	s.staff("POST", "", alone, 409) // no administrator at KyIdentity
	none("a manager who is no administrator")
	s.say("upmgr", standingAdmin)
	var own drive.VaultRelease
	if err := json.Unmarshal(s.staff("POST", "", alone, 201).Body.Bytes(), &own); err != nil {
		t.Fatal(err)
	}
	if n := s.m.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='vault.release_opened' AND user_id='staff' AND resource LIKE ?`,
		"%confirmed_by=upmgr administrators=only_the_manager until="+time.UnixMilli(own.Until).UTC().Format(time.RFC3339)); n != 1 {
		t.Fatalf("%d entries that nobody else could be told, with the end", n)
	}
	s.staff("POST", "/"+own.ID+"/revoke", `{}`, 204)
	s.say("upmgr", standingGood)

	until := time.Now().Add(3 * time.Hour)
	var rel drive.VaultRelease
	if err := json.Unmarshal(s.staff("POST", "", s.form("until", until), 201).Body.Bytes(), &rel); err != nil {
		t.Fatal(err)
	}
	if rel.Until != until.UnixMilli() || rel.User != "usr_upmgr" || rel.Staff != "staff" || rel.ConfirmedBy != "boss" {
		t.Fatalf("%+v", rel)
	}
	s.staff("POST", "", s.form(), 409) // one per workspace
}

// The release opens two routes for one person's browser. Every other route of the workspace answers as
// it did before, and other people and other links get nothing.
func TestReleaseOpensTwoRoutesForOneBrowser(t *testing.T) {
	s := newReleaseScene(t)
	drive.AdmitOlderProgramsForTest(s.st.Drive(), true)
	editor := s.browserOf("upzed")
	s.refused("no release", s.b, "release_ended")

	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fill := strings.NewReplacer("{id}", s.head.Vault, "{file}", s.file, "{item}", s.file, "{revision}", "1", "{number}", "1", "{user}", "usr_upmgr", "{log}", s.receipts[0].Log)
	param := regexp.MustCompile(`\{[^}]+\}`)
	walk := func() map[string]string {
		out := map[string]string{}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for _, m := range anyRoute.FindAllStringSubmatch(string(src), -1) {
				method, path, ok := strings.Cut(m[1], " ")
				read := slices.ContainsFunc([]string{"/api/vault", "/api/drive/", "/api/export", "/api/public"}, func(p string) bool { return strings.HasPrefix(path, p) })
				if !ok || !read || strings.Contains(path, "/release") {
					continue
				}
				body := ""
				if method != "GET" {
					body = `{}`
				}
				w := serve(s.srv, s.b.request(method, param.ReplaceAllString(fill.Replace(path), "x"), []byte(body), "Origin", s.b.origin, "KyDrive-Vault", s.head.Vault))
				out[m[1]] = fmt.Sprint(w.Code)
				if w.Code == 409 {
					out[m[1]] += w.Body.String()
				}
			}
		}
		return out
	}
	walk() // the first walk settles what a call changes, such as when a device was last seen
	before := walk()
	if len(before) < 60 {
		t.Fatalf("only %d routes", len(before))
	}
	for _, route := range []string{"GET /api/vaults/{id}/files/{file}/versions/{revision}", "GET /api/vaults/{id}/tree"} {
		if !strings.HasPrefix(before[route], "409") {
			t.Fatalf("%s answered %q in a closed workspace", route, before[route])
		}
	}

	s.release()
	after := walk()
	for route, answer := range before {
		if after[route] != answer {
			t.Errorf("%s: %q under the release, %q before", route, after[route], answer)
		}
	}

	w := s.get(s.b, s.released(), 200)
	if w.Body.String() != string(s.body) || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("%d bytes, %v", w.Body.Len(), w.Header())
	}
	raw, err := base64.RawURLEncoding.DecodeString(w.Header().Get("KyDrive-Vault-Revision"))
	if err != nil || !strings.Contains(string(raw), s.file) {
		t.Fatalf("manifest %q, %v", raw, err)
	}
	if w := s.get(s.b, s.root(), 200); !strings.Contains(w.Body.String(), `"yours":true`) {
		t.Fatal(w.Body)
	}
	s.refused("an editor", editor, "release_ended")
	for name, d := range map[string]*signer{"the manager's phone": s.mgrA, "the editor's phone": s.ed} {
		for _, path := range []string{s.root(), s.released()} {
			if w := serve(s.srv, d.request("GET", path, nil)); w.Code != 403 {
				t.Errorf("%s: %s: %d %s", name, path, w.Code, w.Body)
			}
		}
	}
	for _, path := range []string{s.root(), s.released()} {
		if w := do(t, s.srv, "GET", path, s.session("upmgr")); w.Code/100 != 4 {
			t.Errorf("a session without the browser's key: %d %s", w.Code, w.Body)
		}
	}
	s.get(s.b, s.root()+"/files/"+uuid.NewString()+"/versions/1", 404)

	// A person who may only export has that way out and not this one.
	s.stop("suspended", true)
	c := s.exporter("upmgr", 900)
	stepUpSession(t, s.st, c, "approve")
	exporting := s.browser(c)
	for _, path := range []string{s.root(), s.released()} {
		if w := serve(s.srv, exporting.request("GET", path, nil, "Origin", exporting.origin)); w.Code == 200 {
			t.Errorf("an export session: %s: %d %s", path, w.Code, w.Body)
		}
	}
}

func TestReleaseEnds(t *testing.T) {
	s := newReleaseScene(t)
	for _, c := range []struct {
		why  string
		do   func(rel drive.VaultRelease)
		undo string
	}{
		{"expired", func(rel drive.VaultRelease) {
			s.sql(`UPDATE drive_vault_releases SET until=opened WHERE release_id=?`, rel.ID)
		}, ``},
		{"revoked", func(rel drive.VaultRelease) { s.staff("POST", "/"+rel.ID+"/revoke", `{}`, 204) }, ``},
		{"access", func(drive.VaultRelease) { s.sql(`UPDATE drive_grants SET role='editor' WHERE group_id='m'`) }, `UPDATE drive_grants SET role='manager' WHERE group_id='m'`},
		{"access", func(drive.VaultRelease) { s.sql(`DELETE FROM group_members WHERE group_id='m'`) }, `INSERT INTO group_members VALUES('m','usr_upmgr')`},
		{"changed", func(drive.VaultRelease) { s.sql(`UPDATE drive_vaults SET restored=8`) }, `UPDATE drive_vaults SET restored=7`},
		{"changed", func(drive.VaultRelease) { s.sql(`UPDATE drive_vaults SET feed_restored=8`) }, `UPDATE drive_vaults SET feed_restored=7`},
		{"changed", func(drive.VaultRelease) { s.sql(`UPDATE drive_vaults SET restored=0,feed_restored=0`) }, `UPDATE drive_vaults SET restored=7,feed_restored=7`},
	} {
		rel := s.release()
		s.get(s.b, s.released(), 200)
		c.do(rel)
		s.refused(c.why, s.b, "release_ended")
		if got := s.why(rel.ID); got != c.why {
			t.Fatalf("ended as %q, want %q", got, c.why)
		}
		if c.undo != "" {
			s.sql(c.undo)
			s.refused(c.why+", undone", s.b, "release_ended") // for good
		}
	}
	if n := s.m.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='vault.release_ended'`); n != 7 {
		t.Fatalf("%d ends in the audit log", n)
	}
	if n := s.m.count(t, `SELECT COUNT(*) FROM drive_events WHERE action LIKE 'vault.release%' AND resource LIKE '%ticket%'`); n != 0 {
		t.Fatal("the audit log holds the reason")
	}
	if n := s.m.count(t, `SELECT COUNT(*) FROM drive_events WHERE action='vault.release_opened' AND resource LIKE '%administrators=told%'`); n != 7 {
		t.Fatalf("%d opened in the audit log", n)
	}
	// Staff see each end and its reason, and one nobody asked about as expired.
	rel := s.release()
	s.sql(`UPDATE drive_vault_releases SET until=opened WHERE release_id=?`, rel.ID)
	var list struct {
		Closed   []drive.ClosedVault
		Releases []drive.VaultRelease
	}
	if err := json.Unmarshal(s.staff("GET", "", "", 200).Body.Bytes(), &list); err != nil || len(list.Releases) != 8 || len(list.Closed) != 1 {
		t.Fatalf("%+v, %v", list, err)
	}
	if c := list.Closed[0]; c.Vault != s.head.Vault || !c.Members || len(c.Managers) != 1 || c.Managers[0] != "usr_upmgr" {
		t.Fatalf("%+v", c)
	}
	for _, r := range list.Releases {
		if r.Ended == 0 || r.Why == "" || r.ID == rel.ID && r.Why != "expired" {
			t.Fatalf("%+v", r)
		}
	}

	// The expired one doesn't stand in the way. A later restore brings back a server on which this one was open.
	rel = s.release()
	if err := s.st.(*store.SQLStore).ResetAfterRestore(t.Context()); err != nil {
		t.Fatal(err)
	}
	if why := s.why(rel.ID); why != "restored" {
		t.Fatal(why)
	}
}

// KyIdentity's yes serves five seconds from when it was asked; no answer pauses the release; a
// complete no ends it for good.
func TestReleaseAsksKyIdentity(t *testing.T) {
	s := newReleaseScene(t)
	now := time.Now()
	var clock sync.Mutex
	at := func() time.Time { clock.Lock(); defer clock.Unlock(); return now }
	pass := func(d time.Duration) { clock.Lock(); now = now.Add(d); clock.Unlock() }
	api.SetClockForTest(s.srv, at)
	s.b.now = at
	first := s.release()
	ask := s.questions("upmgr")
	s.get(s.b, s.released(), 200)
	pass(4900 * time.Millisecond)
	s.get(s.b, s.released(), 200)
	if n := s.questions("upmgr") - ask; n != 1 {
		t.Fatalf("asked %d times within five seconds", n)
	}
	pass(100 * time.Millisecond)
	s.get(s.b, s.released(), 200)
	if n := s.questions("upmgr") - ask; n != 2 {
		t.Fatalf("asked %d times after five seconds", n)
	}

	pass(5 * time.Second)
	for _, answer := range []string{"", `{}`, `{"org_active":false}`, strings.Replace(standingGood, "{", `{"x":1,`, 1)} {
		s.say("upmgr", answer)
		s.refused("answer "+answer, s.b, "release_paused")
	}
	s.say("upmgr", standingGood)
	s.get(s.b, s.released(), 200) // it was only paused

	// The answer comes after two seconds of the five are over.
	pass(5 * time.Second)
	good := s.f.standing
	s.f.standing = func(w http.ResponseWriter, r *http.Request) { pass(1500 * time.Millisecond); good(w, r) }
	ask = s.questions("upmgr")
	s.get(s.b, s.released(), 200)
	s.f.standing = good
	pass(3500 * time.Millisecond)
	s.get(s.b, s.released(), 200)
	if n := s.questions("upmgr") - ask; n != 2 {
		t.Fatalf("asked %d times, want a second question five seconds after the first was sent", n)
	}

	pass(5 * time.Second)
	s.say("upmgr", strings.Replace(standingGood, `"may_open":true`, `"may_open":false`, 1))
	s.refused("a no", s.b, "release_ended")
	s.say("upmgr", standingGood)
	s.refused("a yes after the no", s.b, "release_ended")
	if why := s.why(first.ID); why != "directory" {
		t.Fatal(why)
	}
	stepUpSession(t, s.st, s.m.session["staff"], "")
	s.release()
	s.get(s.b, s.released(), 200) // the old no doesn't meet the new release
}

// Requests at the same time share one question.
func TestReleaseSharesOneQuestion(t *testing.T) {
	s := newReleaseScene(t)
	s.release()
	good := s.f.standing
	s.f.standing = func(w http.ResponseWriter, r *http.Request) { time.Sleep(300 * time.Millisecond); good(w, r) }
	ask := s.questions("upmgr")
	codes := make([]int, 8)
	requests := make([]*http.Request, len(codes))
	for i := range requests {
		requests[i] = s.b.request("GET", s.released(), nil, "Origin", s.b.origin)
	}
	var wg sync.WaitGroup
	for i := range codes {
		wg.Go(func() { codes[i] = serve(s.srv, requests[i]).Code })
	}
	wg.Wait()
	for _, code := range codes {
		if code != 200 {
			t.Fatal(codes)
		}
	}
	if n := s.questions("upmgr") - ask; n != 1 {
		t.Fatalf("asked %d times for %d requests at once", n, len(codes))
	}
}

// A no that was asked for one release and comes late doesn't end the next one.
func TestReleaseIsNotEndedByAnEarlierQuestion(t *testing.T) {
	s := newReleaseScene(t)
	first := s.release()
	good, asked, answer := s.f.standing, make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	s.f.standing = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("sub") != "upmgr" || !once.CompareAndSwap(false, true) {
			good(w, r)
			return
		}
		close(asked)
		<-answer
		w.Write([]byte(strings.Replace(standingGood, `"may_open":true`, `"may_open":false`, 1)))
	}
	old, code := s.b.request("GET", s.released(), nil, "Origin", s.b.origin), make(chan int)
	go func() { code <- serve(s.srv, old).Code }()
	<-asked
	s.staff("POST", "/"+first.ID+"/revoke", `{}`, 204)
	stepUpSession(t, s.st, s.m.session["staff"], "")
	s.release()
	next := make(chan int, 1)
	req := s.b.request("GET", s.released(), nil, "Origin", s.b.origin)
	go func() { next <- serve(s.srv, req).Code }()
	select {
	case c := <-next:
		if c != 200 {
			t.Errorf("the new release: %d", c)
		}
	case <-time.After(time.Second):
		t.Error("the new release waits for the question of the old one")
	}
	close(answer)
	if c := <-code; c != 404 {
		t.Errorf("the revoked release: %d", c)
	}
	s.get(s.b, s.released(), 200)
}

// cutWriter runs on after the first piece of the answer.
type cutWriter struct {
	*httptest.ResponseRecorder
	on   func()
	most int
}

func (w *cutWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(b)
	w.most = max(w.most, n)
	if w.on != nil {
		w.on()
		w.on = nil
	}
	return n, err
}

func TestReleaseCutsARunningDownload(t *testing.T) {
	s := newReleaseScene(t)
	file, body := uuid.NewString(), s.seal(make([]byte, 300<<10))
	s.open(func() {
		s.place(file)
		s.put(s.mgrA, "usr_upmgr", s.mgrKey, file, 1, body)
	})
	now := time.Now()
	api.SetClockForTest(s.srv, func() time.Time { return now })
	s.b.now = func() time.Time { return now }

	download := func(on func()) (w *cutWriter, cut bool) {
		w = &cutWriter{ResponseRecorder: httptest.NewRecorder(), on: on}
		defer func() {
			if e := recover(); e != nil {
				if e != http.ErrAbortHandler {
					panic(e)
				}
				cut = true
			}
		}()
		s.srv.ServeHTTP(w, s.b.request("GET", s.root()+"/files/"+file+"/versions/1", nil, "Origin", s.b.origin))
		return w, false
	}
	rel := s.release()
	if w, cut := download(func() { now = now.Add(6 * time.Second) }); cut || w.Code != 200 || w.Body.String() != string(body) || w.most > 32<<10 {
		t.Fatalf("cut=%v %d, %d of %d bytes, pieces of %d", cut, w.Code, w.Body.Len(), len(body), w.most)
	}
	if w, cut := download(func() { now = now.Add(6 * time.Second); s.say("upmgr", "") }); !cut || w.Body.Len() > 32<<10 {
		t.Fatalf("paused: cut=%v after %d bytes", cut, w.Body.Len())
	}
	s.say("upmgr", standingGood)
	if _, cut := download(nil); cut {
		t.Fatal("the pause ended the release")
	}
	if w, cut := download(func() {
		now = now.Add(time.Second)
		s.sql(`UPDATE drive_vault_releases SET until=opened WHERE release_id=?`, rel.ID)
	}); !cut || w.Body.Len() > 32<<10 || s.why(rel.ID) != "expired" {
		t.Fatalf("expired: cut=%v after %d bytes", cut, w.Body.Len())
	}
	stepUpSession(t, s.st, s.m.session["staff"], "")
	rel = s.release()
	if w, cut := download(func() {
		now = now.Add(6 * time.Second)
		s.say("upmgr", strings.Replace(standingGood, `"person_active":true`, `"person_active":false`, 1))
	}); !cut || w.Body.Len() > 32<<10 || s.why(rel.ID) != "directory" {
		t.Fatalf("no: cut=%v after %d bytes", cut, w.Body.Len())
	}
}

// Another manager of the closed workspace hears that somebody reads it.
func TestReleaseIsKnownToTheOtherManagers(t *testing.T) {
	s := newReleaseScene(t)
	other := s.browserOf("upzed")
	s.open(func() { s.setRole(vault.Manager) })
	s.refused("no release", other, "release_ended")
	rel := s.release()
	var got struct {
		Until int64 `json:"until_ms"`
		Yours bool
		User  string
	}
	if err := json.Unmarshal(s.get(other, s.root(), 200).Body.Bytes(), &got); err != nil || got.Yours || got.User != "usr_upmgr" || got.Until != rel.Until {
		t.Fatalf("%+v, %v", got, err)
	}
	s.get(other, s.released(), 404)
	if s.ended(rel.ID) {
		t.Fatal("another person's question ended the release")
	}
}

func (s *releaseScene) ended(id string) bool {
	return s.m.count(s.t, `SELECT COUNT(*) FROM drive_vault_releases WHERE release_id=? AND ended<>0`, id) != 0
}

// A self-hosted workspace stays readable after a restore, so there is nothing to release there.
// A manager whose app is turned off can't be named, and must not hide the rest from staff, least of
// all an open release.
func TestPausedManagerLeavesTheStaffListWhole(t *testing.T) { // not parallel: newFakeKySignOn
	s := newReleaseScene(t)
	rel := s.release()
	list := func() (managers []string, open bool) {
		t.Helper()
		var got struct {
			Closed   []drive.ClosedVault  `json:"closed"`
			Releases []drive.VaultRelease `json:"releases"`
		}
		if err := json.Unmarshal(s.staff("GET", "", "", 200).Body.Bytes(), &got); err != nil || len(got.Closed) != 1 {
			t.Fatalf("%d closed workspaces, %v", len(got.Closed), err)
		}
		return got.Closed[0].Managers, len(got.Releases) == 1 && got.Releases[0].ID == rel.ID && got.Releases[0].Ended == 0
	}
	if managers, open := list(); !slices.Contains(managers, "usr_upmgr") || !open {
		t.Fatalf("managers %v, release open %t", managers, open)
	}
	s.sql(`UPDATE users SET status=? WHERE id='usr_upmgr'`, drive.UserPaused)
	if managers, open := list(); slices.Contains(managers, "usr_upmgr") || !open {
		t.Fatalf("with a paused manager: managers %v, release open %t", managers, open)
	}
	s.staff("POST", "/"+rel.ID+"/revoke", `{}`, 204)
}

func TestReleaseIsForHostedOnly(t *testing.T) {
	singleTenantOnly(t)
	srv, st, _ := setupTestServer(t)
	admin := loginAs(t, srv, st, "staffer", "admin")
	stepUpSession(t, st, admin, "")
	body := `{"vault":"` + uuid.NewString() + `","user":"usr_staffer","confirmed_by":"boss","reason":"ticket","until":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `","administrators":"told"}`
	for _, c := range [][3]string{{"GET", "", ""}, {"POST", "", body}, {"POST", "/" + uuid.NewString() + "/revoke", ""}} {
		if w := send(t, srv, c[0], "/api/staff/vault-releases"+c[1], c[2], admin, ""); w.Code != 404 {
			t.Errorf("%s %s: %d %s", c[0], c[1], w.Code, w.Body)
		}
	}
}
