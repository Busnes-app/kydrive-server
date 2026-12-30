package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/objects/s3test"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
)

// sessionLimit is how long the database keeps a silent session of a replica. A frozen process's
// kernel still answers for its connections, so only a limit like this ends its worker lock. With
// electGrace it stays under the 10 seconds a storage report waits for its answer: the woken worker
// can still read the old one.
const sessionLimit = 3 * time.Second

// replicaSpec is what the test tells a replica process. The S3 keys come from the environment.
type replicaSpec struct {
	DSN, Dir, Bucket, S3, Issuer string
	Port                         int
}

func (p replicaSpec) config() *config.Config {
	cfg := &config.Config{Database: config.DatabaseConfig{Driver: "postgres", DSN: p.DSN, Tenancy: "multi", StaffOrg: fenceStaff, Cells: []string{"eu-1"}, MaxOpenConns: 10, DataDir: p.Dir}}
	cfg.Server.Host, cfg.Server.Port, cfg.Server.AppName = "127.0.0.1", p.Port, "KyDrive"
	cfg.Server.ReadTimeout, cfg.Server.WriteTimeout = 30*time.Second, 30*time.Second
	cfg.Security.EncryptionKey, cfg.Security.SessionSecret = testdb.Key, strings.Repeat("s", 32)
	cfg.Drive.MaxFileSize = 1 << 30
	cfg.SSO.Enabled, cfg.SSO.KySignOnIssuer, cfg.SSO.KySignOnClientID, cfg.SSO.KySignOnSecret, cfg.SSO.KySignOnHMACSecret = true, p.Issuer, "drive", "secret", fenceHook
	cfg.ObjectStorage = config.ObjectStorageConfig{Endpoint: p.S3, Region: "us-east-1", Bucket: p.Bucket, PathStyle: true, Prefix: objects.DefaultAppPrefix,
		AccessKey: os.Getenv("KY_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("KY_TEST_S3_SECRET_KEY")}
	return cfg
}

// serveReplica is runServer in a process of its own, except that its configuration comes from
// the test (an ordinary build refuses multi) and that it ends only when killed.
func serveReplica(t *testing.T, raw string) {
	go func() { // the test is gone
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(1)
	}()
	electRetry = 100 * time.Millisecond
	var spec replicaSpec
	if err := json.Unmarshal([]byte(raw), &spec); err != nil {
		t.Fatal(err)
	}
	cfg, ctx := spec.config(), context.Background()
	st, err := store.Open(ctx, cfg.Database, cfg.Security.EncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := loadInstallerConfiguration(ctx, cfg, st); err != nil {
		t.Fatal(err)
	}
	if _, err := replicaConfig(ctx, cfg, st, false); err != nil {
		t.Fatal(err)
	}
	if err := bootstrapAdmin(ctx, cfg.Database.DataDir, st); err != nil {
		t.Fatal(err)
	}
	srv := api.NewServer(cfg, st)
	if err := srv.StorageConfigurationError(); err != nil {
		t.Fatal(err)
	}
	srv.StartKyPost(ctx)
	go srv.RunSpoolSweep(ctx)
	startJobs(ctx, st, srv.RunRetention, suiteGroupsJob(st, srv), srv.RunSuiteOrgs, srv.RunBlobSealing,
		func(ctx context.Context) { cleanExpiredLoop(ctx, st) }, func(ctx context.Context) { backupLoop(ctx, cfg, st) },
		srv.RunStoragePool, srv.RunVaultRestartReports, srv.RunVaultSelfCheck)
	h := &http.Server{Addr: fmt.Sprintf("%s:%d", cfg.Server.Host, cfg.Server.Port), Handler: srv,
		ReadTimeout: cfg.Server.ReadTimeout, WriteTimeout: cfg.Server.WriteTimeout, MaxHeaderBytes: 64 << 10}
	t.Fatal(h.ListenAndServe())
}

// processLog is a process's output, read while it still writes.
type processLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *processLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *processLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// replica is one server process.
type replica struct {
	name, base string // name is its application_name in the database
	cmd        *exec.Cmd
	log        *processLog
}

func (p *replica) signal(t *testing.T, s os.Signal) {
	t.Helper()
	if err := p.cmd.Process.Signal(s); err != nil {
		t.Fatal(err)
	}
}

// eventually polls ok.
func eventually(t *testing.T, within time.Duration, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(within); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within %v: %s", within, what)
		}
	}
}

// hold keeps back the answer to the first S3 PUT whose path contains part, once the object is stored.
type hold struct {
	part          string
	once          sync.Once
	held, release chan struct{}
}

// replicaPair is two server processes on one database and one bucket, and KyIdentity.
type replicaPair struct {
	t       *testing.T
	db      *sql.DB
	a, b    *replica
	cookie  *http.Cookie
	csrf    string
	client  *http.Client
	saved   map[string][]byte // what each confirmed link must serve
	mu      sync.Mutex
	holds   []*hold
	reports chan suiteReport // each storage report, until answered
}

type suiteReport struct {
	Org    string     `json:"org_id"`
	Used   int64      `json:"used_bytes"`
	Seq    int64      `json:"seq"`
	Want   int64      `json:"want_bytes"`
	answer chan int64 // its ceiling
}

func (r *replicaPair) start(name string, spec replicaSpec) *replica {
	r.t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}
	spec.Port, spec.Dir = l.Addr().(*net.TCPAddr).Port, r.t.TempDir()
	l.Close()
	dsn, err := url.Parse(spec.DSN)
	if err != nil {
		r.t.Fatal(err)
	}
	q := dsn.Query()
	q.Set("application_name", name)
	q.Set("idle_session_timeout", strconv.FormatInt(sessionLimit.Milliseconds(), 10))
	dsn.RawQuery = q.Encode()
	spec.DSN = dsn.String()
	raw, err := json.Marshal(spec)
	if err != nil {
		r.t.Fatal(err)
	}
	p := &replica{name: name, base: fmt.Sprintf("http://127.0.0.1:%d", spec.Port), log: &processLog{}, cmd: exec.Command(os.Args[0], "-test.run=^TestReplicaProcessesSurviveFreezeAndKill$")}
	p.cmd.Env = append(os.Environ(), replicaProcess+"="+string(raw), "PUSH_RELAY_URL=", "APNS_RELAY_URL=")
	p.cmd.Stdout, p.cmd.Stderr = p.log, p.log
	if _, err := p.cmd.StdinPipe(); err != nil { // closed when the test ends, however it ends
		r.t.Fatal(err)
	}
	if err := p.cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() {
		_ = p.cmd.Process.Kill() // frozen or not
		_ = p.cmd.Wait()
		if r.t.Failed() {
			r.t.Logf("%s:\n%s", name, p.log)
		}
	})
	return p
}

// answer is one HTTP exchange.
type answer struct {
	code int // 0: none
	body string
	err  error
}

func (r *replicaPair) do(on *replica, method, path string, body []byte, contentRange string) answer {
	q, err := http.NewRequest(method, on.base+path, bytes.NewReader(body))
	if err != nil {
		return answer{err: err}
	}
	if !strings.HasPrefix(path, "/api/public/") {
		q.AddCookie(r.cookie)
		q.Header.Set(auth.HeaderCSRF, r.csrf)
	}
	if contentRange != "" {
		q.Header.Set("Content-Range", contentRange)
	}
	res, err := r.client.Do(q)
	if err != nil {
		return answer{err: err}
	}
	defer res.Body.Close()
	got, err := io.ReadAll(res.Body)
	return answer{res.StatusCode, string(got), err}
}

func (r *replicaPair) must(want int, on *replica, method, path string, body []byte, contentRange string) []byte {
	r.t.Helper()
	got := r.do(on, method, path, body, contentRange)
	if got.code != want || got.err != nil {
		r.t.Fatalf("%s %s on %s: %d %s %v, want %d", method, path, on.name, got.code, got.body, got.err, want)
	}
	return []byte(got.body)
}

// upload is a public link's upload in two chunks.
type upload struct {
	id   string
	data []byte
}

func (r *replicaPair) begin(on *replica) upload {
	r.t.Helper()
	u := upload{data: make([]byte, 300_000)}
	_, _ = rand.Read(u.data)
	var out struct {
		Link struct {
			ID string `json:"id"`
		} `json:"link"`
	}
	if err := json.Unmarshal(r.must(201, on, "POST", "/api/public-links", fmt.Appendf(nil, `{"size":%d}`, len(u.data)), ""), &out); err != nil || out.Link.ID == "" {
		r.t.Fatal("no link", err)
	}
	u.id = out.Link.ID
	return u
}

func (r *replicaPair) chunk(on *replica, u upload, second bool) answer {
	from, to := 0, len(u.data)/2
	if second {
		from, to = to, len(u.data)
	}
	return r.do(on, "PUT", "/api/public-links/"+u.id+"/upload", u.data[from:to], fmt.Sprintf("bytes %d-%d/%d", from, to-1, len(u.data)))
}

// staged is an upload that has all its bytes, half through each replica.
func (r *replicaPair) staged(first, second *replica) upload {
	r.t.Helper()
	u := r.begin(first)
	for i, on := range []*replica{first, second} {
		if got := r.chunk(on, u, i == 1); got.code != 204 {
			r.t.Fatalf("chunk %d on %s: %+v", i, on.name, got)
		}
	}
	return u
}

func (r *replicaPair) complete(on *replica, u upload) answer {
	return r.do(on, "POST", "/api/public-links/"+u.id+"/complete", nil, "")
}

// confirm completes u, which from then on must never be lost.
func (r *replicaPair) confirm(on *replica, u upload) {
	r.t.Helper()
	if got := r.complete(on, u); got.code != 201 {
		r.t.Fatalf("completing on %s: %d %s %v", on.name, got.code, got.body, got.err)
	}
	r.saved[u.id] = u.data
	r.serves(on, u.id)
}

func (r *replicaPair) serves(on *replica, id string) {
	r.t.Helper()
	if got := r.must(200, on, "GET", "/api/public/"+id+"/content", nil, ""); !bytes.Equal(got, r.saved[id]) {
		r.t.Fatalf("link %s on %s: %d bytes that are not the %d uploaded", id, on.name, len(got), len(r.saved[id]))
	}
}

// holdPut holds the next PUT under part; see hold.
func (r *replicaPair) holdPut(part string) *hold {
	h := &hold{part: part, held: make(chan struct{}), release: make(chan struct{})}
	r.mu.Lock()
	r.holds = append(r.holds, h)
	r.mu.Unlock()
	return h
}

func (r *replicaPair) afterS3(q *http.Request) {
	if q.Method != http.MethodPut {
		return
	}
	r.mu.Lock()
	holds := r.holds
	r.mu.Unlock()
	for _, h := range holds {
		if strings.Contains(q.URL.Path, h.part) {
			h.once.Do(func() {
				close(h.held)
				select {
				case <-h.release:
				case <-q.Context().Done():
				}
			})
		}
	}
}

func (r *replicaPair) wait(c <-chan struct{}, what string) {
	r.t.Helper()
	select {
	case <-c:
	case <-time.After(20 * time.Second):
		r.t.Fatal("never happened: ", what)
	}
}

// report is the next storage report a replica sends.
func (r *replicaPair) report() suiteReport {
	r.t.Helper()
	select {
	case p := <-r.reports:
		return p
	case <-time.After(30 * time.Second):
		r.t.Fatal("no storage report")
		return suiteReport{}
	}
}

func (r *replicaPair) exec(q string, args ...any) {
	r.t.Helper()
	if _, err := r.db.ExecContext(r.t.Context(), q, args...); err != nil {
		r.t.Fatalf("%s: %v", q, err)
	}
}

func (r *replicaPair) text(q string, args ...any) (s string) {
	r.t.Helper()
	if err := r.db.QueryRowContext(r.t.Context(), q, args...).Scan(&s); err != nil {
		r.t.Fatalf("%s: %v", q, err)
	}
	return s
}

// worker is the replica whose session holds the scheduled-worker lock, "" for none.
func (r *replicaPair) worker() string {
	r.t.Helper()
	return r.text(`SELECT COALESCE(MAX(a.application_name),'') FROM pg_locks l JOIN pg_stat_activity a ON a.pid=l.pid
WHERE a.datname=current_database() AND l.locktype='advisory' AND l.classid=3 AND l.granted
AND l.objid::bigint=hashtext(current_schema()||':scheduled-worker')::bigint & 4294967295`)
}

// ceiling is the organization's storage grant, -1 while a report is unanswered.
func (r *replicaPair) ceiling() int64 {
	r.t.Helper()
	n, err := strconv.ParseInt(r.text(`SELECT CASE WHEN report_inflight=1 THEN -1 ELSE COALESCE(grant_ceiling,-1) END FROM drive_orgs WHERE id=?`, fenceOrg), 10, 64)
	if err != nil {
		r.t.Fatal(err)
	}
	return n
}

func (r *replicaPair) blob(u upload) string {
	r.t.Helper()
	return r.text(`SELECT blob FROM drive_public_links WHERE id=?`, u.id)
}

// expire makes u's completion lease and claim (3 and 30 minutes) as old as if that time had passed.
func (r *replicaPair) expire(u upload) {
	r.t.Helper()
	r.exec(`UPDATE drive_completions SET lease=1 WHERE session=? AND lease>0`, u.id)
	r.exec(`UPDATE drive_public_links SET completing=1 WHERE id=? AND completing>0`, u.id)
}

const replicaProcess = "KYDRIVE_TEST_REPLICA"

// Two server processes on one PostgreSQL and one versioned bucket. The one that runs the
// background jobs is frozen while it completes an upload, stores a chunk of a second and waits
// for the answer to a storage report, until the database has ended its silent sessions. The other
// takes over all three. Awake again, the first must write nothing with what it held. Then the
// second is killed while it completes an upload, and the first finishes that one. Every upload a
// client was told is saved is there, once.
//
// The lease and the claim of a completion last minutes, and so does the deadline of a write to
// storage: the test ages them in the database.
func TestReplicaProcessesSurviveFreezeAndKill(t *testing.T) {
	if raw := os.Getenv(replicaProcess); raw != "" {
		serveReplica(t, raw)
		return
	}
	endpoint := os.Getenv("KY_TEST_S3_ENDPOINT")
	if endpoint == "" || !testdb.Postgres() {
		t.Skip("requires PostgreSQL and S3")
	}
	r := &replicaPair{t: t, saved: map[string][]byte{}, client: &http.Client{Timeout: 90 * time.Second}, reports: make(chan suiteReport)}
	admin, bucket := versionedBucket(t, endpoint)
	proxy := s3test.HostedPolicy(t, endpoint, bucket, objects.DefaultAppPrefix)
	proxy.After(r.afterS3)
	idp := httptest.NewServer(http.HandlerFunc(r.kyIdentity))
	t.Cleanup(idp.Close)
	database := ownDatabase(t)
	st, err := store.Open(t.Context(), database, testdb.Key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	r.db = testdb.Open(t, database)
	spec := replicaSpec{DSN: database.DSN, Bucket: bucket, S3: proxy.URL, Issuer: idp.URL}
	r.a, r.b = r.start("replica_1", spec), r.start("replica_2", spec)
	for _, p := range []*replica{r.a, r.b} {
		eventually(t, time.Minute, p.name+" is ready", func() bool {
			res, err := r.client.Get(p.base + "/readyz")
			if err != nil {
				return false
			}
			res.Body.Close()
			return res.StatusCode == http.StatusOK
		})
	}
	first := r.report() // the worker's, once it has the organization
	first.answer <- first.Used + first.Want
	eventually(t, 10*time.Second, "the organization has a storage grant", func() bool {
		return r.ceiling() >= 0
	})
	r.signIn(st, spec.config().Security)
	if r.worker() == r.b.name {
		r.a, r.b = r.b, r.a
	}
	a, b := r.a, r.b
	if r.worker() != a.name {
		t.Fatal("no replica runs the background jobs")
	}

	// Both serve, and each other's uploads.
	one, two := r.staged(a, b), r.staged(b, a)
	r.confirm(a, one)
	r.confirm(b, two)
	r.serves(b, one.id)
	r.serves(a, two.id)

	// a holds a completion, a chunk and a report, each done elsewhere but unanswered.
	late, half := r.staged(b, a), r.begin(b)
	if got := r.chunk(b, half, false); got.code != 204 {
		t.Fatalf("first chunk: %+v", got)
	}
	sealed, stored := r.holdPut("/blobs/"), r.holdPut("/staging/"+half.id+"/")
	lateDone, halfDone := make(chan answer, 1), make(chan answer, 1)
	go func() { lateDone <- r.complete(a, late) }()
	go func() { halfDone <- r.chunk(a, half, true) }()
	r.wait(sealed.held, "the first replica stores the sealed upload")
	r.wait(stored.held, "the first replica stores the chunk")
	r.exec(`UPDATE drive_orgs SET report_due=1 WHERE id=?`, fenceOrg)
	asked := r.report()
	frozen := time.Now()
	a.signal(t, syscall.SIGSTOP)
	close(sealed.release)
	close(stored.release)
	oldCeiling := asked.Used + asked.Want - 1 // no other answer has it
	asked.answer <- oldCeiling

	// While the claim holds, the other one leaves the upload alone.
	if got := r.complete(b, late); got.code != http.StatusConflict {
		t.Fatalf("a completion under way elsewhere: %+v", got)
	}
	r.expire(late)
	r.confirm(b, late)
	if got := r.chunk(b, half, true); got.code != 204 {
		t.Fatalf("the chunk again: %+v", got)
	}
	again := r.report() // from b, the only one running
	if again.Seq != asked.Seq {
		t.Fatalf("the new worker sent report %d, not the unanswered %d", again.Seq, asked.Seq)
	}
	if r.worker() != b.name {
		t.Fatalf("%q runs the background jobs", r.worker())
	}
	again.answer <- again.Used + again.Want
	eventually(t, 10*time.Second, "the new worker's report is answered", func() bool {
		return r.ceiling() == again.Used+again.Want
	})
	r.confirm(b, r.staged(b, b))
	if d := time.Since(frozen); d < sessionLimit {
		t.Fatalf("frozen for %v only", d)
	}
	lateBlob := r.blob(late)

	a.signal(t, syscall.SIGCONT)
	// 503: its first statement met a connection the database had closed meanwhile (sessionLimit).
	if got := <-lateDone; got.code != http.StatusConflict && got.code != http.StatusServiceUnavailable {
		t.Errorf("the woken replica's completion of an upload saved meanwhile: %+v, want 409 or 503", got)
	}
	if got := <-halfDone; got.code != http.StatusConflict && got.code != http.StatusServiceUnavailable {
		t.Errorf("the woken replica's chunk, sent again meanwhile: %+v, want 409 or 503", got)
	}
	applied := false
	for end := time.Now().Add(10 * time.Second); !applied && !strings.Contains(a.log.String(), "lost the scheduled-worker lock; jobs stopped"); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Error("the woken replica goes on with its background jobs")
			break
		}
		applied = r.ceiling() == oldCeiling
	}
	if applied || r.ceiling() == oldCeiling {
		t.Error("the woken replica applied the answer to a report that was answered meanwhile")
	}
	if r.blob(late) != lateBlob {
		t.Error("the woken replica replaced a saved upload")
	}
	if r.worker() != b.name {
		t.Errorf("%q runs the background jobs, not the one that took over", r.worker())
	}
	if t.Failed() {
		t.FailNow()
	}
	r.confirm(a, late) // the client tries again, and hears that it is saved
	if r.blob(late) != lateBlob {
		t.Fatal("trying again replaced a saved upload")
	}
	r.confirm(a, half)
	r.confirm(a, r.staged(a, b))

	// b is killed once the sealed upload is stored, before the database names it.
	cut := r.staged(b, a)
	sealed = r.holdPut("/blobs/")
	cutDone := make(chan answer, 1)
	go func() { cutDone <- r.complete(b, cut) }()
	r.wait(sealed.held, "the second replica stores the sealed upload")
	// Every write still unclear is as old as if its deadline (30 minutes) had passed long ago: the
	// next clean-up settles it. That is this one, and the woken replica's if it could not clear it.
	r.exec(`UPDATE drive_unresolved_writes SET at=? WHERE hidden=0`, time.Now().Add(-time.Hour).UnixMilli())
	b.signal(t, syscall.SIGKILL)
	close(sealed.release)
	if got := <-cutDone; got.err == nil {
		t.Fatalf("a killed server answered: %+v", got)
	}
	r.expire(cut)
	r.confirm(a, cut)
	eventually(t, 20*time.Second, "the first replica runs the background jobs again", func() bool { return r.worker() == a.name })
	r.confirm(a, r.staged(a, a))

	r.once(admin, bucket)
}

// once checks that the surviving replica serves every confirmed upload whole, and that each has
// one row, one event and one blob. A write that a replica could not finish leaves a blob nothing
// names, and its entry in the journal of unfinished writes: the surviving replica's background jobs
// remove it (drive.ReconcileWrites). The sweep of files without an entry waits for hours, so a blob
// that is missing in the journal stays, and fails the test.
func (r *replicaPair) once(admin *s3.Client, bucket string) {
	r.t.Helper()
	var stored map[string]int
	// The jobs look when they start, then every minute.
	eventually(r.t, 90*time.Second, "every blob that no link names is removed", func() bool {
		stored = r.stored(admin, bucket)
		for blob := range stored {
			if r.text(`SELECT COUNT(*) FROM drive_public_links WHERE blob=?`, blob) == "0" {
				return false
			}
		}
		return true
	})
	if r.text(`SELECT COUNT(*) FROM drive_unresolved_writes WHERE key LIKE '%/blobs/%' AND hidden>0`) == "0" {
		r.t.Error("the killed replica's blob was not removed through the journal")
	}
	for id := range r.saved {
		r.serves(r.a, id)
		blob := r.blob(upload{id: id})
		if stored[blob] != 1 {
			r.t.Errorf("link %s: %d stored blobs", id, stored[blob])
		}
		delete(stored, blob) // a second link with it finds none
		if n := r.text(`SELECT COUNT(*) FROM drive_events WHERE action='public_link.uploaded' AND resource=?`, id); n != "1" {
			r.t.Errorf("link %s: saved %s times", id, n)
		}
	}
	if n := r.text(`SELECT COUNT(*) FROM drive_public_links WHERE blob<>''`); n != strconv.Itoa(len(r.saved)) {
		r.t.Errorf("%s saved links, %d were confirmed", n, len(r.saved))
	}
}

// stored counts the current blobs in the bucket by name.
func (r *replicaPair) stored(admin *s3.Client, bucket string) map[string]int {
	r.t.Helper()
	stored := map[string]int{}
	pages := s3.NewListObjectVersionsPaginator(admin, &s3.ListObjectVersionsInput{Bucket: &bucket})
	for pages.HasMorePages() {
		page, err := pages.NextPage(r.t.Context())
		if err != nil {
			r.t.Fatal(err)
		}
		for _, v := range page.Versions {
			if aws.ToBool(v.IsLatest) && strings.Contains(*v.Key, "/blobs/") {
				stored[path.Base(*v.Key)]++
			}
		}
	}
	return stored
}

// signIn makes a person whose organization has paid long enough ago for public links.
func (r *replicaPair) signIn(st store.Store, cfg config.SecurityConfig) {
	r.t.Helper()
	r.exec(`UPDATE drive_orgs SET first_payment_completed_at=? WHERE id=?`, time.Now().AddDate(0, 0, -30).Unix(), fenceOrg)
	r.exec(`INSERT INTO users(id,username,email,display_name,role,status,sso_provider,sso_subject,created_at,updated_at,org_id) VALUES('ann','ann','ann@local.test','Ann','user','active','kysignon','sub-ann',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,?)`, fenceOrg)
	w := httptest.NewRecorder()
	if _, _, err := auth.NewSessionManager(st, cfg).IssueSession(r.t.Context(), w, httptest.NewRequest("GET", "/", nil), &store.User{ID: "ann", Username: "ann", Email: "ann@local.test", Role: "user", Status: "active"}); err != nil {
		r.t.Fatal(err)
	}
	for _, c := range w.Result().Cookies() {
		switch c.Name {
		case auth.SessionCookieName:
			r.cookie = c
		case auth.CSRFCookieName:
			r.csrf = c.Value
		}
	}
	if r.cookie == nil || r.csrf == "" {
		r.t.Fatal("no session")
	}
}

// kyIdentity lists one organization and hands each storage report to the test, which answers it.
func (r *replicaPair) kyIdentity(w http.ResponseWriter, q *http.Request) {
	since, _ := strconv.Atoi(q.URL.Query().Get("since"))
	switch q.URL.Path {
	case "/api/suite/orgs":
		if since > 0 {
			_, _ = io.WriteString(w, `{"orgs":[]}`)
			return
		}
		fmt.Fprintf(w, `{"orgs":[{"id":%q,"status":"active","revision":4,"enabled":true,"home_region":"eu-1","quotas":{}}]}`, fenceOrg)
	case "/api/suite/erased":
		_, _ = io.WriteString(w, `{"subjects":[]}`)
	case "/api/suite/storage":
		var in struct {
			Reports []suiteReport `json:"reports"`
		}
		if err := json.NewDecoder(q.Body).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var results []string
		for _, p := range in.Reports {
			ceiling := p.Used + p.Want
			if p.Org == fenceOrg {
				p.answer = make(chan int64, 1)
				select {
				case r.reports <- p:
					select {
					case ceiling = <-p.answer:
					case <-q.Context().Done(): // the server that asked is gone
						return
					}
				case <-time.After(2 * time.Second): // the test waits for none
				}
			}
			results = append(results, fmt.Sprintf(`{"org_id":%q,"result":"ok","seq":%d,"ceiling_bytes":%d,"ttl_seconds":900,"pool_bytes":1099511627776,"org_used_bytes":%d}`, p.Org, p.Seq, ceiling, p.Used))
		}
		fmt.Fprintf(w, `{"results":[%s]}`, strings.Join(results, ","))
	default:
		http.NotFound(w, q)
	}
}

// versionedBucket is a bucket of the test's own.
func versionedBucket(t *testing.T, endpoint string) (*s3.Client, string) {
	t.Helper()
	cfg := replicaSpec{S3: endpoint, Bucket: "drive-replicas-" + uuid.NewString()}.config().ObjectStorage
	admin := s3.New(s3.Options{BaseEndpoint: &endpoint, Region: cfg.Region, UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: cfg.AccessKey, SecretAccessKey: cfg.SecretKey}, nil
		}),
	})
	if _, err := admin.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: &cfg.Bucket}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		b, err := objects.NewBucket(cfg.S3(), t.TempDir())
		if err == nil {
			err = b.PurgePrefix(ctx, "cells/")
		}
		if err == nil {
			_, err = admin.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &cfg.Bucket})
		}
		if err != nil {
			t.Error(err)
		}
	})
	if _, err := admin.PutBucketVersioning(t.Context(), &s3.PutBucketVersioningInput{Bucket: &cfg.Bucket,
		VersioningConfiguration: &types.VersioningConfiguration{Status: types.BucketVersioningStatusEnabled}}); err != nil {
		t.Fatal(err)
	}
	return admin, cfg.Bucket
}
