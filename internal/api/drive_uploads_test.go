package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/qmark"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/Busnes-app/kydrive-server/internal/vault"
	"github.com/jackc/pgx/v5/pgconn"
)

func putChunk(t *testing.T, srv *api.Server, cookie *http.Cookie, id, contentRange, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("PUT", "/api/drive/upload-sessions/"+id, strings.NewReader(body))
	req.AddCookie(cookie)
	api.SignCSRFForTest(srv, req)
	if contentRange != "" {
		req.Header.Set("Content-Range", contentRange)
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

func TestResumableUploadRoutes(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	ctx := context.Background()
	loginAs(t, srv, st, "upadmin", "admin")
	user := loginAs(t, srv, st, "uploader", "user")
	other := loginAs(t, srv, st, "bystander", "user")
	if err := st.Groups().ReplaceGroup(ctx, &store.Group{ID: "uploaders", DisplayName: "Uploaders", Members: []string{"usr_uploader", "usr_bystander"}}, true); err != nil {
		t.Fatal(err)
	}
	w, err := st.Drive().CreateWorkspace(ctx, "usr_upadmin", "Uploads", 200<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Drive().Grant(ctx, "usr_upadmin", w.ID, "uploaders", "editor"); err != nil {
		t.Fatal(err)
	}
	out := send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/upload-sessions", `{"name":"big.bin","size":15}`, user, "")
	var session struct {
		ID       string
		Received int64
	}
	if out.Code != 201 || json.Unmarshal(out.Body.Bytes(), &session) != nil || session.ID == "" {
		t.Fatalf("start %d %s", out.Code, out.Body.String())
	}
	for _, c := range []struct {
		rng, body string
		code      int
	}{
		{"", "abcde", 400},
		{"bytes 0-4/16", "abcde", 400},   // total differs from the session
		{"bytes 4-0/15", "abcde", 400},   // backwards
		{"bytes=0-4/15", "abcde", 400},   // not the Content-Range syntax
		{"bytes 0-5/15", "abcde", 400},   // body shorter than the range
		{"bytes 5-9/15", "fghij", 409},   // gap
		{"bytes 0-4/15", "abcde", 204},   // first chunk
		{"bytes 0-4/15", "abcde", 409},   // replayed chunk
		{"bytes 5-9/15", "fghij", 204},   // second chunk
		{"bytes 10-14/15", "klmno", 204}, // last chunk
		{"bytes 15-15/15", "p", 400},     // past the end
	} {
		got := putChunk(t, srv, user, session.ID, c.rng, c.body)
		if got.Code != c.code {
			t.Fatalf("%q: %d %s", c.rng, got.Code, got.Body.String())
		}
		if c.code == 409 && got.Header().Get("Upload-Offset") == "" {
			t.Fatalf("%q: conflict without the current offset", c.rng)
		}
	}
	if got := send(t, srv, "GET", "/api/drive/upload-sessions/"+session.ID, "", other, ""); got.Code != 403 {
		t.Fatalf("other user read %d", got.Code)
	}
	if got := send(t, srv, "POST", "/api/drive/upload-sessions/"+session.ID+"/complete", "", other, ""); got.Code != 403 {
		t.Fatalf("other user completed %d", got.Code)
	}
	out = send(t, srv, "GET", "/api/drive/upload-sessions/"+session.ID, "", user, "")
	if out.Code != 200 || json.Unmarshal(out.Body.Bytes(), &session) != nil || session.Received != 15 {
		t.Fatalf("status %d %s", out.Code, out.Body.String())
	}
	out = send(t, srv, "POST", "/api/drive/upload-sessions/"+session.ID+"/complete", "", user, "")
	var file struct{ ID string }
	if out.Code != 201 || json.Unmarshal(out.Body.Bytes(), &file) != nil {
		t.Fatalf("complete %d %s", out.Code, out.Body.String())
	}
	if got := send(t, srv, "GET", "/api/drive/files/"+file.ID+"/download", "", user, ""); got.Body.String() != "abcdefghijklmno" {
		t.Fatalf("download %d %q", got.Code, got.Body.String())
	}

	// Cancel, then an oversized chunk and an oversized session.
	out = send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/upload-sessions", `{"name":"huge.bin","size":104857600}`, user, "")
	if out.Code != 201 || json.Unmarshal(out.Body.Bytes(), &session) != nil {
		t.Fatalf("start %d %s", out.Code, out.Body.String())
	}
	chunk := strings.Repeat("x", 64<<20+1)
	if got := putChunk(t, srv, user, session.ID, fmt.Sprintf("bytes 0-%d/104857600", len(chunk)-1), chunk); got.Code != 413 {
		t.Fatalf("oversized chunk %d", got.Code)
	}
	if got := send(t, srv, "DELETE", "/api/drive/upload-sessions/"+session.ID, "", user, ""); got.Code != 204 {
		t.Fatalf("cancel %d %s", got.Code, got.Body.String())
	}
	if got := send(t, srv, "GET", "/api/drive/upload-sessions/"+session.ID, "", user, ""); got.Code != 403 {
		t.Fatalf("cancelled session %d", got.Code)
	}
	if got := send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/upload-sessions", `{"name":"x","size":10737418241}`, user, ""); got.Code != 413 {
		t.Fatalf("over max file size %d", got.Code)
	}
	if got := send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/upload-sessions", `{"name":"x","size":1,"extra":1}`, user, ""); got.Code != 400 {
		t.Fatalf("unknown field %d", got.Code)
	}

	// A service token works only inside its own workspace.
	o, err := st.Drive().CreateWorkspace(ctx, "usr_upadmin", "Automation", 8<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Drive().Grant(ctx, "usr_upadmin", o.ID, "uploaders", "manager"); err != nil {
		t.Fatal(err)
	}
	const token = "svc_upload_service_token_for_tests_0123456789"
	if _, err = st.Drive().CreateServiceToken(ctx, "usr_uploader", o.ID, "Robot", "editor", token); err != nil {
		t.Fatal(err)
	}
	if got := send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/upload-sessions", `{"name":"x","size":1}`, nil, token); got.Code != 403 {
		t.Fatalf("service token outside its workspace %d", got.Code)
	}
	if got := send(t, srv, "POST", "/api/drive/workspaces/"+o.ID+"/upload-sessions", `{"name":"x","size":1}`, nil, token); got.Code != 201 {
		t.Fatalf("service token in its workspace %d %s", got.Code, got.Body.String())
	}
}

// Completing a resumable upload re-seals the whole file in one request; its 201 must still
// arrive after the server's write timeout, or the client retries a file already published.
// Sequential: the 20ms timeouts are a wall-clock bound, and parallel load can delay the
// handler past them before it extends the deadline.
func TestCompletionOutlastsServerTimeouts(t *testing.T) {
	srv, st, _ := setupTestServer(t)
	ctx := context.Background()
	loginAs(t, srv, st, "slowupadmin", "admin")
	user := loginAs(t, srv, st, "slowuploader", "user")
	if err := st.Groups().ReplaceGroup(ctx, &store.Group{ID: "slowup", DisplayName: "Slow uploads", Members: []string{"usr_slowuploader"}}, true); err != nil {
		t.Fatal(err)
	}
	w, err := st.Drive().CreateWorkspace(ctx, "usr_slowupadmin", "Slow uploads", 200<<20)
	if err != nil {
		t.Fatal(err)
	}
	if err = st.Drive().Grant(ctx, "usr_slowupadmin", w.ID, "slowup", "editor"); err != nil {
		t.Fatal(err)
	}
	const size, chunk = 32 << 20, 8 << 20
	out := send(t, srv, "POST", "/api/drive/workspaces/"+w.ID+"/upload-sessions", fmt.Sprintf(`{"name":"big.bin","size":%d}`, size), user, "")
	var session struct{ ID string }
	if out.Code != 201 || json.Unmarshal(out.Body.Bytes(), &session) != nil {
		t.Fatalf("start %d %s", out.Code, out.Body.String())
	}
	body := strings.Repeat("x", chunk)
	for start := 0; start < size; start += chunk {
		if got := putChunk(t, srv, user, session.ID, fmt.Sprintf("bytes %d-%d/%d", start, start+chunk-1, size), body); got.Code != 204 {
			t.Fatalf("chunk at %d: %d %s", start, got.Code, got.Body.String())
		}
	}
	ts := httptest.NewUnstartedServer(srv)
	ts.Config.ReadTimeout, ts.Config.WriteTimeout = 20*time.Millisecond, 20*time.Millisecond
	ts.Start()
	defer ts.Close()
	req, _ := http.NewRequest("POST", ts.URL+"/api/drive/upload-sessions/"+session.ID+"/complete", nil)
	req.AddCookie(user)
	api.SignCSRFForTest(srv, req)
	began := time.Now()
	res, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("completion after %v: %v", time.Since(began), err)
	}
	defer res.Body.Close()
	if took := time.Since(began); res.StatusCode != 201 || took < 2*ts.Config.ReadTimeout {
		t.Fatalf("completion: %d after %v (must outlast the 20ms timeouts to prove anything)", res.StatusCode, took)
	}
}

// A completion runs on after its connection drops, so shutdown must wait for it before the store
// closes (WaitDetached); the tracked wrapper on its route is what makes it visible (pass 4 O-R1).
func TestDetachedTrackingCoversACompletionInFlight(t *testing.T) {
	t.Parallel()
	srv, st, _ := setupTestServer(t)
	user := loginAs(t, srv, st, "inflight", "user")
	var mine struct{ ID string }
	if out := send(t, srv, "POST", "/api/drive/personal-workspace", "{}", user, ""); json.Unmarshal(out.Body.Bytes(), &mine) != nil || mine.ID == "" {
		t.Fatalf("personal workspace: %d %s", out.Code, out.Body.String())
	}
	const size, chunk = 48 << 20, 8 << 20
	out := send(t, srv, "POST", "/api/drive/workspaces/"+mine.ID+"/upload-sessions", fmt.Sprintf(`{"name":"big.bin","size":%d}`, size), user, "")
	var session struct{ ID string }
	if out.Code != 201 || json.Unmarshal(out.Body.Bytes(), &session) != nil {
		t.Fatalf("start %d %s", out.Code, out.Body.String())
	}
	body := strings.Repeat("x", chunk)
	for start := 0; start < size; start += chunk {
		if got := putChunk(t, srv, user, session.ID, fmt.Sprintf("bytes %d-%d/%d", start, start+chunk-1, size), body); got.Code != 204 {
			t.Fatalf("chunk at %d: %d %s", start, got.Code, got.Body.String())
		}
	}
	complete := "/api/drive/upload-sessions/" + session.ID + "/complete"
	go send(t, srv, "POST", complete, "", user, "")
	time.Sleep(20 * time.Millisecond) // let it take the claim
	// A second completion answers 409 while the first holds the claim.
	if got := send(t, srv, "POST", complete, "", user, ""); got.Code != http.StatusConflict {
		t.Skipf("the completion was not observed in flight: %d", got.Code)
	}
	srv.WaitDetached()
	if _, err := st.Drive().Upload(context.Background(), "usr_inflight", session.ID); err == nil {
		t.Fatal("WaitDetached returned with a completion still running; shutdown would close the store under it")
	}
}

// File upload completion shares admission and busy mapping with vault completions: every busy or
// deadline path answers 503 with Retry-After: 5 and keeps the session for retry.
func TestFileUploadCompletionBusyIsRetried(t *testing.T) {
	t.Parallel()
	srv, st, cfg := setupTestServer(t)
	user := loginAs(t, srv, st, "filebusy", "user")
	var mine struct{ ID string }
	if out := send(t, srv, "POST", "/api/drive/personal-workspace", "{}", user, ""); json.Unmarshal(out.Body.Bytes(), &mine) != nil || mine.ID == "" {
		t.Fatalf("personal workspace: %d %s", out.Code, out.Body.String())
	}
	stage := func(name, content string) string {
		t.Helper()
		out := send(t, srv, "POST", "/api/drive/workspaces/"+mine.ID+"/upload-sessions", fmt.Sprintf(`{"name":%q,"size":%d}`, name, len(content)), user, "")
		var session struct{ ID string }
		if out.Code != 201 || json.Unmarshal(out.Body.Bytes(), &session) != nil {
			t.Fatalf("start %s: %d %s", name, out.Code, out.Body.String())
		}
		if got := putChunk(t, srv, user, session.ID, fmt.Sprintf("bytes 0-%d/%d", len(content)-1, len(content)), content); got.Code != 204 {
			t.Fatalf("chunk %s: %d %s", name, got.Code, got.Body.String())
		}
		return session.ID
	}
	s1, s2 := stage("one.txt", "one"), stage("two.txt", "two")
	d := st.Drive()
	org, err := d.UserOrg(t.Context(), "usr_filebusy")
	if err != nil {
		t.Fatal(err)
	}
	db := testdb.Open(t, cfg.Database)
	nowMS, leaseMS := time.Now().UnixMilli(), time.Now().Add(time.Hour).UnixMilli()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO drive_completions(session,cell,org,queued,seen,lease) VALUES('held-file-slot','',?,?,?,?)`, org, nowMS, nowMS, leaseMS); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Exec(`DELETE FROM drive_completions WHERE session='held-file-slot'`)
	}()

	checkBusy := func(label, sid string) {
		t.Helper()
		got := send(t, srv, "POST", "/api/drive/upload-sessions/"+sid+"/complete", "", user, "")
		if got.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: status %d, want 503 (%s)", label, got.Code, got.Body.String())
		}
		if ra := got.Header().Get("Retry-After"); ra != "5" {
			t.Fatalf("%s: Retry-After = %q, want 5", label, ra)
		}
		if st := send(t, srv, "GET", "/api/drive/upload-sessions/"+sid, "", user, ""); st.Code != 200 {
			t.Fatalf("%s: session lost (%d)", label, st.Code)
		}
	}

	d.SetAdmission(drive.Admission{Cell: 1, Org: 1, Queue: 1, Wait: time.Minute, WaitFor: func(context.Context, time.Duration, time.Duration) error { return drive.ErrBusy }})
	checkBusy("queued-expired", s1)

	d.SetAdmission(drive.Admission{Cell: 1, Org: 1, Queue: 1, Wait: time.Minute, WaitFor: func(context.Context, time.Duration, time.Duration) error {
		t.Error("queue-full must not wait")
		return drive.ErrBusy
	}})
	checkBusy("queue-full", s2)

	d.SetAdmission(drive.Admission{Cell: 1, Org: 1, Queue: 2, Wait: time.Minute, WaitFor: func(context.Context, time.Duration, time.Duration) error { return context.DeadlineExceeded }})
	checkBusy("deadline-exceeded", s2)

	d.SetAdmission(drive.Admission{Cell: 1, Org: 1, Queue: 1, Wait: 0})
	checkBusy("lookup-timeout", s2)

	if _, err := db.ExecContext(t.Context(), `DELETE FROM drive_completions WHERE session='held-file-slot'`); err != nil {
		t.Fatal(err)
	}
	d.SetAdmission(drive.DefaultAdmission)
	for _, sid := range []string{s1, s2} {
		if got := send(t, srv, "POST", "/api/drive/upload-sessions/"+sid+"/complete", "", user, ""); got.Code != 201 {
			t.Fatalf("retry %s: %d %s", sid, got.Code, got.Body.String())
		}
	}
}

// A save PostgreSQL ends with a serialization failure on every attempt is answered 503 with
// Retry-After, so the same upload is sent to completion later instead of reported as broken.
func TestSaveInterruptedOnEveryAttemptIsRetryable(t *testing.T) {
	t.Parallel()
	if !testdb.Postgres() {
		t.Skip("SQLite has one writer")
	}
	srv, st, cfg := setupTestServer(t)
	user := loginAs(t, srv, st, "interrupted", "user")
	var mine, session struct{ ID string }
	if out := send(t, srv, "POST", "/api/drive/personal-workspace", "{}", user, ""); json.Unmarshal(out.Body.Bytes(), &mine) != nil || mine.ID == "" {
		t.Fatalf("personal workspace: %d %s", out.Code, out.Body.String())
	}
	if out := send(t, srv, "POST", "/api/drive/workspaces/"+mine.ID+"/upload-sessions", `{"name":"a.txt","size":5}`, user, ""); json.Unmarshal(out.Body.Bytes(), &session) != nil || session.ID == "" {
		t.Fatalf("start: %d %s", out.Code, out.Body.String())
	}
	if got := putChunk(t, srv, user, session.ID, "bytes 0-4/5", "hello"); got.Code != 204 {
		t.Fatalf("chunk: %d %s", got.Code, got.Body.String())
	}
	db := testdb.Open(t, cfg.Database)
	for _, q := range []string{
		`CREATE SEQUENCE calls`,
		`CREATE FUNCTION interrupt() RETURNS trigger LANGUAGE plpgsql AS $$BEGIN PERFORM nextval('calls'); RAISE EXCEPTION 'x' USING ERRCODE='40001'; END$$`,
		`CREATE TRIGGER interrupt BEFORE INSERT ON drive_files FOR EACH ROW EXECUTE FUNCTION interrupt()`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	complete := func() *httptest.ResponseRecorder {
		return send(t, srv, "POST", "/api/drive/upload-sessions/"+session.ID+"/complete", "", user, "")
	}
	if got := complete(); got.Code != 503 || got.Header().Get("Retry-After") != "5" || !strings.Contains(got.Body.String(), `"unavailable"`) {
		t.Errorf("interrupted: %d Retry-After=%q %s, want 503 unavailable", got.Code, got.Header().Get("Retry-After"), got.Body.String())
	}
	var calls int
	// An attempt can also be interrupted before it reaches the trigger, so fewer than all are counted.
	if err := db.QueryRow(`SELECT last_value FROM calls`).Scan(&calls); err != nil || calls < 2 || calls > qmark.MaxAttempts {
		t.Errorf("%d attempts reached the file (%v), want 2 to %d", calls, err, qmark.MaxAttempts)
	}
	if _, err := db.Exec(`DROP TRIGGER interrupt ON drive_files`); err != nil {
		t.Fatal(err)
	}
	if got := complete(); got.Code != 201 {
		t.Errorf("the same upload afterwards: %d %s", got.Code, got.Body.String())
	}
}

// faultLogStore fails each audit write, and each session check after the first, with err.
type faultLogStore struct {
	store.Store
	store.AuditStore
	store.SessionStore
	err    error
	checks int
}

func (s *faultLogStore) Audit() store.AuditStore      { return s }
func (s *faultLogStore) Sessions() store.SessionStore { return s }

func (s *faultLogStore) LogAudit(context.Context, *store.AuditRecord) error { return s.err }

func (s *faultLogStore) Authenticate(ctx context.Context, tokenHash string) (store.Authenticated, error) {
	if s.checks++; s.checks > 1 {
		return store.Authenticated{}, s.err
	}
	return s.SessionStore.Authenticate(ctx, tokenHash)
}

// The log names a PostgreSQL error by its code alone. Not parallel: it reads the log.
func TestLogNamesNoDatabaseDetail(t *testing.T) {
	srv, st, cfg := setupTestServer(t)
	conflict := &pgconn.PgError{Severity: "ERROR", Code: "40001", Message: "Payroll.pdf"}
	logged := func(code string, f func()) {
		t.Helper()
		var out bytes.Buffer
		old := log.Writer()
		log.SetOutput(&out)
		defer log.SetOutput(old)
		f()
		if !strings.Contains(out.String(), "PostgreSQL error (SQLSTATE "+code+")") || strings.Contains(out.String(), "Payroll") {
			t.Errorf("%s: logged %q", code, out.String())
		}
	}
	for _, c := range []struct {
		code string
		err  error
	}{
		{"40001", fmt.Errorf("publish Payroll.pdf: %w", conflict)},
		{"40001", errors.New("publish " + conflict.Error())}, // the code only in the text
		{"22P02", fmt.Errorf("%w: %w", drive.ErrHeld, &pgconn.PgError{Severity: "ERROR", Code: "22P02", Message: "Payroll.pdf"})},
	} {
		logged(c.code, func() {
			w := httptest.NewRecorder()
			api.DriveCompletionErrorForTest(srv, w, c.err)
			if w.Code != 503 || w.Header().Get("Retry-After") != "5" || strings.Contains(w.Body.String(), "Payroll") {
				t.Errorf("%s: %d Retry-After=%q %s", c.code, w.Code, w.Header().Get("Retry-After"), w.Body)
			}
		})
	}

	m := setupMultiServer(t)
	ws, err := m.st.Drive().EnsurePersonalWorkspace(t.Context(), "a1")
	if err != nil {
		t.Fatal(err)
	}
	keys, err := m.st.Drive().KeysFor(t.Context(), ws)
	if err != nil {
		t.Fatal(err)
	}
	version, err := drive.WriteBlob(objects.Dir(filepath.Join(m.cfg.Database.DataDir, "blobs")), keys, strings.NewReader("own"), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.st.Drive().Publish(t.Context(), "a1", drive.File{Workspace: ws, Name: "own.txt"}, version, 0); err != nil {
		t.Fatal(err)
	}
	faulty := func(cfg *config.Config, st store.Store) *api.Server {
		s := api.NewServer(cfg, &faultLogStore{Store: st, AuditStore: st.Audit(), SessionStore: st.Sessions(), err: conflict})
		t.Cleanup(s.Close)
		return s
	}
	// An action that succeeded stays a success when its audit record could not be written.
	loginAs(t, srv, st, "alice", "user")
	signIn := faulty(cfg, st)
	logged("40001", func() {
		req := httptest.NewRequest("POST", "/api/auth/login", strings.NewReader(`{"username":"alice","password":"SuperSecretPass123!"}`))
		req.Header.Set("Content-Type", "application/json")
		if w := serve(signIn, req); w.Code != 200 {
			t.Errorf("sign-in: %d %s", w.Code, w.Body)
		}
	})
	// An export whose session check fails part way is cut off.
	export := faulty(m.cfg, m.st)
	logged("40001", func() {
		defer func() {
			if err, _ := recover().(error); !errors.Is(err, http.ErrAbortHandler) {
				t.Errorf("export did not abort: %v", err)
			}
		}()
		w := do(t, export, "GET", "/api/export", m.session["a1"])
		t.Errorf("export finished: %d %s", w.Code, w.Body)
	})
}

// Joined completion errors that carry both a recognized domain refusal and context.DeadlineExceeded
// must preserve the domain status instead of turning into a retryable 503 ErrBusy.
func TestCompletionErrPreservesDomainRefusals(t *testing.T) {
	t.Parallel()
	srv, _, _ := setupTestServer(t)

	driveCases := []struct {
		name           string
		err            error
		wantStatus     int
		wantRetryAfter string
	}{
		{"ErrDenied", drive.ErrDenied, http.StatusForbidden, ""},
		{"ErrNotFound", drive.ErrNotFound, http.StatusNotFound, ""},
		{"ErrPassword", drive.ErrPassword, http.StatusUnauthorized, ""},
		{"ErrGone", drive.ErrGone, http.StatusGone, ""},
		{"ErrInvalid", drive.ErrInvalid, http.StatusBadRequest, ""},
		{"ErrEncrypted", drive.ErrEncrypted, http.StatusConflict, ""},
		{"ErrConflict", drive.ErrConflict, http.StatusConflict, ""},
		{"ErrQuota", drive.ErrQuota, http.StatusRequestEntityTooLarge, ""},
		{"ErrTooLarge", drive.ErrTooLarge, http.StatusRequestEntityTooLarge, ""},
		{"errChunkLimit", api.ErrChunkLimitForTest, http.StatusRequestEntityTooLarge, ""},
		{"MaxBytesError", &http.MaxBytesError{Limit: 1}, http.StatusRequestEntityTooLarge, ""},
		{"ErrPoolRefreshing", drive.ErrPoolRefreshing, http.StatusServiceUnavailable, "10"},
		{"ErrPoolPending", drive.ErrPoolPending, http.StatusServiceUnavailable, "10"},
		// Not "busy": that text and a Retry-After tell a client that nothing was saved.
		{"ErrUnclear", drive.ErrUnclear, http.StatusServiceUnavailable, ""},
	}
	for _, tc := range driveCases {
		for _, joined := range []error{
			errors.Join(tc.err, context.DeadlineExceeded),
			errors.Join(context.DeadlineExceeded, tc.err),
		} {
			w := httptest.NewRecorder()
			api.DriveCompletionErrorForTest(srv, w, joined)
			if w.Code != tc.wantStatus {
				t.Errorf("drive %s (%v): status %d, want %d (%s)", tc.name, joined, w.Code, tc.wantStatus, w.Body.String())
			}
			if ra := w.Header().Get("Retry-After"); ra != tc.wantRetryAfter {
				t.Errorf("drive %s (%v): Retry-After = %q, want %q", tc.name, joined, ra, tc.wantRetryAfter)
			}
		}
	}

	vaultCases := []struct {
		name           string
		err            error
		wantStatus     int
		wantRetryAfter string
	}{
		{"vault.ErrInvalid", vault.ErrInvalid, http.StatusBadRequest, ""},
		{"drive.ErrInvalid", drive.ErrInvalid, http.StatusBadRequest, ""},
		{"vault.ErrDenied", vault.ErrDenied, http.StatusForbidden, ""},
		{"drive.ErrDenied", drive.ErrDenied, http.StatusForbidden, ""},
		{"vault.ErrMissing", vault.ErrMissing, http.StatusNotFound, ""},
		{"drive.ErrQuota", drive.ErrQuota, http.StatusRequestEntityTooLarge, ""},
		{"vault.ErrRestored", vault.ErrRestored, http.StatusConflict, ""},
		{"vault.ErrConflict", vault.ErrConflict, http.StatusConflict, ""},
		{"drive.ErrConflict", drive.ErrConflict, http.StatusConflict, ""},
		{"drive.ErrPoolRefreshing", drive.ErrPoolRefreshing, http.StatusServiceUnavailable, "10"},
		{"drive.ErrPoolPending", drive.ErrPoolPending, http.StatusServiceUnavailable, "10"},
	}
	for _, tc := range vaultCases {
		for _, joined := range []error{
			errors.Join(tc.err, context.DeadlineExceeded),
			errors.Join(context.DeadlineExceeded, tc.err),
		} {
			w := httptest.NewRecorder()
			api.VaultCompletionErrorForTest(srv, w, joined)
			if w.Code != tc.wantStatus {
				t.Errorf("vault %s (%v): status %d, want %d (%s)", tc.name, joined, w.Code, tc.wantStatus, w.Body.String())
			}
			if ra := w.Header().Get("Retry-After"); ra != tc.wantRetryAfter {
				t.Errorf("vault %s (%v): Retry-After = %q, want %q", tc.name, joined, ra, tc.wantRetryAfter)
			}
		}
	}

	// Pure deadline errors with no domain refusal map to 503 with Retry-After: 5.
	for _, err := range []error{context.DeadlineExceeded, fmt.Errorf("work budget: %w", context.DeadlineExceeded)} {
		dw := httptest.NewRecorder()
		api.DriveCompletionErrorForTest(srv, dw, err)
		if dw.Code != http.StatusServiceUnavailable || dw.Header().Get("Retry-After") != "5" {
			t.Errorf("drive deadline %v: %d Retry-After=%q, want 503 Retry-After=5", err, dw.Code, dw.Header().Get("Retry-After"))
		}
		vw := httptest.NewRecorder()
		api.VaultCompletionErrorForTest(srv, vw, err)
		if vw.Code != http.StatusServiceUnavailable || vw.Header().Get("Retry-After") != "5" {
			t.Errorf("vault deadline %v: %d Retry-After=%q, want 503 Retry-After=5", err, vw.Code, vw.Header().Get("Retry-After"))
		}
	}

	// Non-deadline unknown errors stay non-busy.
	unknown := errors.New("storage failure")
	dw := httptest.NewRecorder()
	api.DriveCompletionErrorForTest(srv, dw, unknown)
	if dw.Code != http.StatusInternalServerError || dw.Header().Get("Retry-After") != "" {
		t.Errorf("drive unknown: %d Retry-After=%q, want 500 empty", dw.Code, dw.Header().Get("Retry-After"))
	}
	vw := httptest.NewRecorder()
	api.VaultCompletionErrorForTest(srv, vw, unknown)
	if vw.Code != http.StatusServiceUnavailable || vw.Header().Get("Retry-After") != "" {
		t.Errorf("vault unknown: %d Retry-After=%q, want 503 empty", vw.Code, vw.Header().Get("Retry-After"))
	}
}
