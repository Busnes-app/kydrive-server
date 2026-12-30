package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/drive"
)

// plaintextIDs names the items the plaintext routes act on.
type plaintextIDs struct{ ws, folder, file, revision, sid, guest, drop string }

type plaintextRoute struct {
	method, path, body string
	headers            []string
}

// plaintextRoutes is every route hosted refuses (hosted_plaintext.go), with a body that would
// succeed in single mode. TestPlaintextRoutesAreGuarded keeps it in step with the source.
func plaintextRoutes(id plaintextIDs) []plaintextRoute {
	ws := "/api/drive/workspaces/" + id.ws
	return []plaintextRoute{
		{"POST", ws + "/uploads?name=new.txt&revision=0", "contents", nil},
		{"POST", ws + "/uploads?name=shared.txt&parent=" + id.folder + "&revision=0", "contents", nil},
		{"POST", ws + "/uploads?name=plan.txt&file=" + id.file + "&revision=" + id.revision, "contents", nil},
		{"POST", ws + "/upload-sessions", `{"name":"later.txt","size":4}`, nil},
		{"GET", "/api/drive/upload-sessions/" + id.sid, "", nil},
		{"PUT", "/api/drive/upload-sessions/" + id.sid, "abcd", []string{"Content-Range", "bytes 0-3/4"}},
		{"POST", "/api/drive/upload-sessions/" + id.sid + "/complete", "", nil},
		{"POST", ws + "/documents", `{"name":"board","kind":"whiteboard"}`, nil},
		{"GET", "/api/drive/files/" + id.file + "/download", "", nil},
		{"POST", "/api/drive/files/" + id.file + "/guest-links", `{"days":1}`, nil},
		{"GET", "/api/drive/files/" + id.file + "/guest-links", "", nil},
		{"POST", "/api/drive/folders/" + id.folder + "/guest-links", `{"days":1}`, nil},
		{"GET", "/api/drive/folders/" + id.folder + "/guest-links", "", nil},
		{"POST", "/api/public/links/view", `{"token":"` + id.guest + `"}`, nil},
		{"POST", "/api/public/links/download", url.Values{"token": {id.guest}, "file": {id.file}}.Encode(), []string{"Content-Type", "application/x-www-form-urlencoded"}},
		{"POST", "/api/public/links/upload?name=dropped.txt", "dropped", []string{"X-Link-Token", id.drop}},
		{"POST", ws + "/folders", `{"parent":"","name":"New folder"}`, nil},
		{"PUT", "/api/drive/folders/" + id.folder + "/location", `{"parent":"","name":"Renamed folder"}`, nil},
		// The third upload above made revision 2.
		{"PUT", "/api/drive/files/" + id.file + "/location", `{"revision":2,"workspace":"` + id.ws + `","parent":"","name":"renamed.txt"}`, nil},
		{"POST", "/api/drive/files/" + id.file + "/copy", `{"workspace":"` + id.ws + `","parent":"","name":"copy.txt"}`, nil},
	}
}

// readSpy records whether a handler read the request body.
type readSpy struct {
	io.Reader
	read bool
}

func (r *readSpy) Read(p []byte) (int, error) { r.read = true; return r.Reader.Read(p) }

// callPlaintext sends rt with one credential and reports whether the body was read.
func callPlaintext(srv *api.Server, rt plaintextRoute, cookie *http.Cookie, bearer string) (*httptest.ResponseRecorder, bool) {
	req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(rt.body))
	for i := 0; i+1 < len(rt.headers); i += 2 {
		req.Header.Set(rt.headers[i], rt.headers[i+1])
	}
	if cookie != nil {
		req.AddCookie(cookie)
		api.SignCSRFForTest(srv, req)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
		signIfDevice(req, []byte(rt.body))
	}
	spy := &readSpy{Reader: strings.NewReader(rt.body)}
	req.Body = io.NopCloser(spy)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w, spy.read
}

// storedState renders every content row and stored object, so a test can tell nothing changed.
func storedState(t *testing.T, query func(string) *strings.Builder, dataDir string) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT id||workspace||parent||name||revision||trashed FROM drive_files ORDER BY id`,
		`SELECT id||workspace||parent||name||trashed FROM drive_folders ORDER BY id`,
		`SELECT file_id||revision||blob||digest FROM drive_versions ORDER BY file_id,revision`,
		`SELECT id||received||completing FROM drive_upload_sessions ORDER BY id`,
		`SELECT session||start||path||size FROM drive_upload_segments ORDER BY session,start`,
		`SELECT id||revoked FROM drive_links ORDER BY id`,
	} {
		b.WriteString(query(q).String())
	}
	for _, sub := range []string{"blobs", "staging"} {
		_ = filepath.WalkDir(filepath.Join(dataDir, sub), func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				info, _ := d.Info()
				b.WriteString(p + " " + info.ModTime().String() + "\n")
			}
			return nil
		})
	}
	return b.String()
}

// Hosted stores only end-to-end encrypted vault ciphertext (whole-drive E2E): every plaintext
// upload, upload session, blank whiteboard, download and guest route, and every route that takes
// the name of a file or folder, answers 403 e2e_only to every credential, before authentication,
// the body or storage, and stores nothing. A program linked before gets its own 401 there.
func TestHostedRefusesPlaintext(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	ctx, d, ids := context.Background(), m.st.Drive(), m.ids["org-a"]
	if _, err := m.db.Exec(`INSERT INTO server_settings(key,value,updated_at) VALUES('drive_guest_links','on',CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	_, guest, err := d.CreateGuestLink(ctx, "a1", "file", ids["file"], time.Now().Add(time.Hour).Unix(), "", false, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	_, drop, err := d.CreateGuestLink(ctx, "a1", "folder", ids["folder"], time.Now().Add(time.Hour).Unix(), "", true, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	service := strings.Repeat("5", 64)
	if _, err := d.CreateServiceToken(ctx, "a1", ids["workspace"], "robot", "editor", service); err != nil {
		t.Fatal(err)
	}
	stepUpSession(t, m.st, m.session["a1"], "approve")
	drive.AdmitOlderProgramsForTest(d, true)
	device := redeemToken(t, m.srv, approveStepped(t, m.srv, m.session["a1"]))
	drive.AdmitOlderProgramsForTest(d, false)
	// Real upload sessions, so a request that reached its handler would change one.
	session := func(name string) string {
		u, err := d.StartUpload(ctx, "a1", drive.UploadSession{Workspace: ids["workspace"], Name: name, Size: 4}, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		return u.ID
	}
	routes := plaintextRoutes(plaintextIDs{ws: ids["workspace"], folder: ids["folder"], file: ids["file"], revision: "1", sid: session("a.txt"), guest: guest, drop: drop})
	query := func(q string) *strings.Builder {
		var b strings.Builder
		rows, err := m.db.Query(q)
		if err != nil {
			t.Fatal(q, err)
		}
		defer rows.Close()
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			b.WriteString(s + "\n")
		}
		return &b
	}
	before := storedState(t, query, m.cfg.Database.DataDir)
	credentials := []struct {
		name   string
		cookie *http.Cookie
		bearer string
	}{{"anonymous", nil, ""}, {"session", m.session["a1"], ""}, {"staff session", m.session["staff"], ""}, {"device", nil, device}, {"service token", nil, service}}
	want := `{"code":"e2e_only","error":"This service stores only end-to-end encrypted files. Use the Krotri Drive app."}`
	for _, rt := range routes {
		for _, c := range credentials {
			got, read := callPlaintext(m.srv, rt, c.cookie, c.bearer)
			code, want := http.StatusForbidden, want
			if c.bearer == device { // a program linked before hears the same on every route
				code, want = http.StatusUnauthorized, programRefusal
			}
			if got.Code != code || strings.TrimSpace(got.Body.String()) != want {
				t.Errorf("%s %s as %s: %d %s, want %d %s", rt.method, rt.path, c.name, got.Code, got.Body.String(), code, want)
			}
			if read {
				t.Errorf("%s %s as %s: the body was read before the refusal", rt.method, rt.path, c.name)
			}
		}
	}
	if after := storedState(t, query, m.cfg.Database.DataDir); after != before {
		t.Errorf("hosted stored something:\n%s\nbecame\n%s", before, after)
	}
	// The same calls reach their handlers once the guard is lifted, so the refusals above were
	// the guard's and not some later check's.
	api.SetHostedPlaintextForTest(m.srv, true)
	if got, _ := callPlaintext(m.srv, routes[8], m.session["a1"], ""); got.Code != http.StatusOK || got.Body.String() != "secret plan of org-a" {
		t.Fatalf("download without the guard: %d %s", got.Code, got.Body.String())
	}
}

// Hosted still cancels an upload session from before it took encrypted files only, for its owner alone.
func TestHostedCancelsOwnUpload(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	ctx, d := context.Background(), m.st.Drive()
	u, err := d.StartUpload(ctx, "a1", drive.UploadSession{Workspace: m.ids["org-a"]["workspace"], Name: "old.txt", Size: 4}, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/drive/upload-sessions/" + u.ID
	for _, c := range []struct {
		who, method string
		want        int
	}{{"b1", "DELETE", 403}, {"staff", "DELETE", 403}, {"a1", "GET", 403}, {"a1", "DELETE", 204}, {"a1", "DELETE", 403}} {
		if got := send(t, m.srv, c.method, path, "", m.session[c.who], ""); got.Code != c.want {
			t.Errorf("%s by %s: %d %s, want %d", c.method, c.who, got.Code, got.Body, c.want)
		}
	}
	if got := do(t, m.srv, "DELETE", path, nil); got.Code != 401 {
		t.Errorf("signed out: %d %s", got.Code, got.Body)
	}
}

// Single-tenant and self-hosted drives keep every plaintext route: the same calls succeed.
func TestSingleTenantKeepsPlaintext(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	ctx, d := context.Background(), st.Drive()
	admin := loginAs(t, srv, st, "plainadmin", "admin")
	owner := loginAs(t, srv, st, "plainowner", "user")
	if got := send(t, srv, "PUT", "/api/drive/guest-links-policy", `{"enabled":true,"max_days":30}`, admin, ""); got.Code != 200 {
		t.Fatalf("guest policy: %d %s", got.Code, got.Body.String())
	}
	var ws struct{ ID string }
	if got := send(t, srv, "POST", "/api/drive/personal-workspace", "", owner, ""); got.Code != 200 || json.Unmarshal(got.Body.Bytes(), &ws) != nil {
		t.Fatalf("personal workspace: %d %s", got.Code, got.Body.String())
	}
	folder, err := d.AddFolder(ctx, "usr_plainowner", ws.ID, "", "Plans")
	if err != nil {
		t.Fatal(err)
	}
	var file struct{ ID string }
	if got := send(t, srv, "POST", "/api/drive/workspaces/"+ws.ID+"/uploads?name=plan.txt&revision=0", "plain plan", owner, ""); got.Code != 201 || json.Unmarshal(got.Body.Bytes(), &file) != nil {
		t.Fatalf("seed upload: %d %s", got.Code, got.Body.String())
	}
	_, guest, err := d.CreateGuestLink(ctx, "usr_plainowner", "file", file.ID, time.Now().Add(time.Hour).Unix(), "", false, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	_, drop, err := d.CreateGuestLink(ctx, "usr_plainowner", "folder", folder.ID, time.Now().Add(time.Hour).Unix(), "", true, 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	session := func(name string) string {
		u, err := d.StartUpload(ctx, "usr_plainowner", drive.UploadSession{Workspace: ws.ID, Name: name, Size: 4}, 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		return u.ID
	}
	for _, rt := range plaintextRoutes(plaintextIDs{ws: ws.ID, folder: folder.ID, file: file.ID, revision: "1", sid: session("a.txt"), guest: guest, drop: drop}) {
		got, _ := callPlaintext(srv, rt, owner, "")
		if got.Code >= 300 || strings.Contains(got.Body.String(), "e2e_only") {
			t.Errorf("%s %s: %d %s", rt.method, rt.path, got.Code, got.Body.String())
		}
	}
}

// guardedRoute is a route registration line; plaintextMarker names what stores or serves file
// bytes or takes the name of a file or folder. Vault and public link routes carry ciphertext;
// KyPost's ticket routes have TestHostedRefusesKyPostTickets, and cancelling an upload only takes
// bytes away (TestHostedCancelsOwnUpload).
var (
	guardedRoute    = regexp.MustCompile(`HandleFunc\("([A-Z]+) ([^"]*)"(\+kind\+"([^"]*)")?`)
	plaintextMarker = regexp.MustCompile(`upload|download|/documents"|guest-links"|/api/public/|"(POST|PUT) [^"]*/(folders|location|copy)"`)
	plaintextExempt = regexp.MustCompile(`/api/vault|/api/suite/kypost/|/api/public-links/|/api/public/\{id\}|DELETE /api/drive/upload-sessions/`)
)

// unguardedDriveWrites is every other route that changes a drive. None takes the name of a file
// or folder, and singleTenantAdmin answers 404 on hosted. A route that takes one belongs in
// plaintextRoutes, wrapped in s.plaintext.
var unguardedDriveWrites = []string{
	"POST /api/drive/files/{id}/restore",
	"POST /api/drive/people-folders", // the name is sealed in the vault's records
	"POST /api/drive/people-folders/{id}/leave",
	"POST /api/drive/people-folders/{id}/restore",
	"POST /api/drive/personal-workspace",
	"POST /api/drive/tokens/{id}/renew",
	"POST /api/drive/workspaces singleTenantAdmin",
	"POST /api/drive/workspaces/{id}/restore",
	"POST /api/drive/workspaces/{id}/tokens", // the name of a script's token
	"PUT /api/drive/device-policy",
	"PUT /api/drive/files/{id}/shares",
	"PUT /api/drive/files/{id}/trash",
	"PUT /api/drive/folders/{id}/shares",
	"PUT /api/drive/folders/{id}/trash",
	"PUT /api/drive/guest-links-policy",
	"PUT /api/drive/kypost",
	"PUT /api/drive/people-folders/{id}/name", // sealed
	"PUT /api/drive/trash-retention",
	"PUT /api/drive/workspaces/{id}/grants/{group}",
	"PUT /api/drive/workspaces/{id}/name singleTenantAdmin",
	"PUT /api/drive/workspaces/{id}/quota singleTenantAdmin",
	"PUT /api/drive/workspaces/{id}/retention singleTenantAdmin",
	"PUT /api/drive/workspaces/{id}/sharing",
}

// Every route registration that names an upload, download, document, guest link or public
// route, or takes the name of a file or folder, is wrapped in s.plaintext, and the wrapped routes
// are exactly plaintextRoutes. Every other route that changes a drive is in unguardedDriveWrites,
// so a new one has to be placed in either list. Only
// export_test.go may lift the guard.
func TestPlaintextRoutesAreGuarded(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var guarded, unguarded []string
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(f, "_test.go") {
			if f != "export_test.go" && f != "hosted_plaintext_test.go" && bytes.Contains(src, []byte("plaintextForTest")) {
				t.Errorf("%s touches plaintextForTest", f)
			}
			continue
		}
		if f != "hosted_plaintext.go" && f != "server.go" && bytes.Contains(src, []byte("plaintextForTest")) {
			t.Errorf("%s touches plaintextForTest", f)
		}
		for _, line := range strings.Split(string(src), "\n") {
			m := guardedRoute.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			if !plaintextMarker.MatchString(line) || plaintextExempt.MatchString(line) {
				if strings.HasPrefix(m[2], "/api/drive/") && slices.Contains([]string{"POST", "PUT", "PATCH"}, m[1]) {
					admin := ""
					if strings.Contains(line, "s.singleTenantAdmin(") {
						admin = " singleTenantAdmin"
					}
					for _, kind := range []string{"files", "folders"} {
						route := m[1] + " " + m[2]
						if m[3] != "" {
							route += kind + m[4]
						}
						unguarded = append(unguarded, route+admin)
					}
				}
				continue
			}
			if !strings.Contains(line, ", s.plaintext(") {
				t.Errorf("%s: plaintext route without s.plaintext: %s", f, strings.TrimSpace(line))
				continue
			}
			for _, kind := range []string{"files", "folders"} {
				route := m[1] + " " + m[2]
				if m[3] != "" {
					route += kind + m[4]
				} else if kind == "folders" {
					break
				}
				guarded = append(guarded, route)
			}
		}
	}
	var listed []string
	param := regexp.MustCompile(`/(workspaces|files|folders|upload-sessions)/[^/?]+`)
	for _, rt := range plaintextRoutes(plaintextIDs{ws: "x", folder: "x", file: "x", sid: "x"}) {
		p, _, _ := strings.Cut(rt.path, "?")
		p = param.ReplaceAllStringFunc(p, func(s string) string {
			if strings.HasPrefix(s, "/upload-sessions/") {
				return "/upload-sessions/{sid}"
			}
			return s[:strings.LastIndex(s, "/")] + "/{id}"
		})
		listed = append(listed, rt.method+" "+p)
	}
	sort.Strings(guarded)
	listed = compact(listed)
	if strings.Join(guarded, "\n") != strings.Join(listed, "\n") {
		t.Errorf("guarded routes:\n%s\nplaintextRoutes covers:\n%s", strings.Join(guarded, "\n"), strings.Join(listed, "\n"))
	}
	if got := compact(unguarded); !slices.Equal(got, unguardedDriveWrites) {
		t.Errorf("unguarded routes that change a drive:\n%s\nunguardedDriveWrites:\n%s", strings.Join(got, "\n"), strings.Join(unguardedDriveWrites, "\n"))
	}
	if len(guarded) < 18 {
		t.Fatalf("found only %d guarded routes; the scan is broken", len(guarded))
	}
}

func compact(s []string) []string {
	sort.Strings(s)
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// TestSettingsAdvertiseE2EOnly: the public settings tell web and app clients, before sign-in,
// that hosted refuses plaintext content; single mode never says so.
func TestSettingsAdvertiseE2EOnly(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	if w := do(t, m.srv, http.MethodGet, "/api/settings", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"e2e_only":true`) {
		t.Fatalf("hosted settings: %d %s", w.Code, w.Body)
	}
	srv, _, _ := setupTestServer(t)
	if w := do(t, srv, http.MethodGet, "/api/settings", nil); w.Code != 200 || strings.Contains(w.Body.String(), "e2e_only") {
		t.Fatalf("single settings: %d %s", w.Code, w.Body)
	}
}

// KyPost tickets store server-readable files too (U5-1), so hosted refuses issuing one and
// uploading through one, even a ticket issued earlier, until KyPost's encrypted drop box exists.
func TestHostedRefusesKyPostTickets(t *testing.T) {
	t.Parallel()
	m := setupMultiServer(t)
	m.cfg.SSO.KySignOnIssuer = kypostIssuer
	m.cfg.Server.AppURL = "https://drive.example"
	m.srv = api.NewServer(m.cfg, m.st)
	api.SetKyPostForTest(m.srv, kypostOrigin, kypostSecret, "kyidentity")
	if _, err := m.db.Exec(`UPDATE users SET sso_provider='kysignon',sso_subject='sub-a1' WHERE id='a1'`); err != nil {
		t.Fatal(err)
	}
	w := &kypostWorld{t: t, srv: m.srv, st: m.st, cfg: m.cfg}
	ticket := func() *httptest.ResponseRecorder {
		return w.signed("/api/suite/kypost/upload-tickets", "kypost.drive.ticket", "", map[string]any{"sub": "sub-a1", "issuer": kypostIssuer, "org_id": "org-a", "name": "payslip.pdf", "size": 6}, kypostSecret)
	}
	// A ticket from before the guard: only the guard stands between it and storage.
	api.SetHostedPlaintextForTest(m.srv, true)
	rec := ticket()
	var out struct {
		URL string `json:"upload_url"`
	}
	if rec.Code != 201 || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("ticket without the guard: %d %s", rec.Code, rec.Body.String())
	}
	path := strings.TrimPrefix(out.URL, "https://drive.example")
	api.SetHostedPlaintextForTest(m.srv, false)

	files := func() (n int) {
		if err := m.db.QueryRow(`SELECT COUNT(*) FROM drive_files`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := files()
	code(t, ticket(), http.StatusForbidden, "e2e_only")
	for _, origin := range []string{"", kypostOrigin} {
		code(t, w.put(path, origin, "", "salary"), http.StatusForbidden, "e2e_only")
	}
	if files() != before {
		t.Error("hosted stored a ticket upload")
	}
	// The refusals were the guard's: the same ticket stores once it is lifted.
	api.SetHostedPlaintextForTest(m.srv, true)
	if rec := w.put(path, "", "", "salary"); rec.Code != http.StatusCreated {
		t.Fatalf("upload without the guard: %d %s", rec.Code, rec.Body.String())
	}
}
