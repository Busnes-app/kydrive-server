package api_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
	"github.com/Busnes-app/kydrive-server/internal/api"
	"github.com/Busnes-app/kydrive-server/internal/auth"
	"github.com/Busnes-app/kydrive-server/internal/config"
	"github.com/Busnes-app/kydrive-server/internal/drive"
	"github.com/Busnes-app/kydrive-server/internal/objects"
	"github.com/Busnes-app/kydrive-server/internal/store"
	"github.com/Busnes-app/kydrive-server/internal/testdb"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
)

// wire counts what crosses one delayed link and, while tracing, records it in order.
type wire struct {
	mu        sync.Mutex
	tracing   bool
	start     time.Time
	events    []string
	trips     atomic.Int64 // PostgreSQL client flights or S3 requests
	conns     atomic.Int64 // new connections
	expects   atomic.Int64 // S3 requests that asked for 100 Continue
	rollbacks atomic.Int64 // PostgreSQL transactions rolled back
	stmts     map[string]string
}

func (w *wire) note(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tracing {
		w.events = append(w.events, fmt.Sprintf("%7.1fms ", float64(time.Since(w.start).Microseconds())/1000)+fmt.Sprintf(format, args...))
	}
}

func (w *wire) trace(on bool) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tracing, w.start = on, time.Now()
	out := w.events
	w.events = nil
	return out
}

// pgLink is a TCP proxy to PostgreSQL that delays each client flight by rtt, so every
// round trip costs rtt, and names the statements in each flight.
func pgLink(t *testing.T, target string, rtt time.Duration) (string, *wire) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	w := &wire{stmts: map[string]string{}}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			w.conns.Add(1)
			w.note("pg   new connection")
			go func() {
				defer c.Close()
				u, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer u.Close()
				go func() { _, _ = io.Copy(c, u); c.Close() }()
				buf := make([]byte, 64<<10)
				first := true
				for {
					n, err := c.Read(buf)
					if n > 0 {
						if !first {
							w.trips.Add(1)
							w.note("pg   %s", w.describe(buf[:n]))
						}
						first = false
						time.Sleep(rtt)
						if _, err := u.Write(buf[:n]); err != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()
	return l.Addr().String(), w
}

// describe names the statements in one flight of frontend messages.
func (w *wire) describe(b []byte) string {
	var parts []string
	for len(b) >= 5 {
		typ, n := b[0], int(binary.BigEndian.Uint32(b[1:5]))
		if n < 4 || len(b) < 1+n {
			break
		}
		body := b[5 : 1+n]
		field := func(i int) string {
			f := bytes.Split(body, []byte{0})
			if i < len(f) {
				return string(f[i])
			}
			return ""
		}
		short := func(q string) string {
			q = strings.Join(strings.Fields(q), " ")
			if len(q) > 90 {
				q = q[:90] + "…"
			}
			return q
		}
		switch typ {
		case 'Q':
			if strings.EqualFold(field(0), "rollback") {
				w.rollbacks.Add(1)
			}
			parts = append(parts, "Q "+short(field(0)))
		case 'P':
			w.mu.Lock()
			w.stmts[field(0)] = field(1)
			w.mu.Unlock()
			parts = append(parts, "P "+short(field(1)))
		case 'B':
			w.mu.Lock()
			q := w.stmts[field(1)]
			w.mu.Unlock()
			parts = append(parts, "B "+short(q))
		}
		b = b[1+n:]
	}
	if len(parts) == 0 {
		return "(protocol)"
	}
	return strings.Join(parts, " | ")
}

// slowConn delays its first read, as the client's TCP and TLS 1.3 handshakes would.
type slowConn struct {
	net.Conn
	once  sync.Once
	delay time.Duration
}

func (c *slowConn) Read(p []byte) (int, error) {
	c.once.Do(func() { time.Sleep(c.delay) })
	return c.Conn.Read(p)
}

type slowListener struct {
	net.Listener
	delay time.Duration
	w     *wire
}

func (l slowListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.w.conns.Add(1)
		l.w.note("s3   new connection (+%s handshake)", l.delay)
	}
	return &slowConn{Conn: c, delay: l.delay}, err
}

// s3Link proxies S3 with rtt per request and two round trips per new connection.
func s3Link(t *testing.T, endpoint string, rtt time.Duration) (string, *wire) {
	upstream, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(upstream) // preserve the S3 signature's Host
	w := &wire{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		w.trips.Add(1)
		if r.Header.Get("Expect") != "" {
			w.expects.Add(1)
		}
		kind := r.Method
		if r.URL.Query().Has("uploads") || r.URL.Query().Has("uploadId") {
			kind += " (multipart)"
		}
		start := time.Now()
		time.Sleep(rtt)
		proxy.ServeHTTP(rw, r)
		w.note("s3   %s %s range=%q %d bytes in, %s", kind, r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], r.Header.Get("Range"), r.ContentLength, time.Since(start).Round(time.Millisecond))
	}))
	srv.Listener = slowListener{srv.Listener, 2 * rtt, w}
	srv.Start()
	t.Cleanup(srv.Close)
	return srv.URL, w
}

func percentile(d []time.Duration, p float64) time.Duration {
	s := slices.Clone(d)
	slices.Sort(s)
	return s[min(len(s)-1, int(float64(len(s))*p))]
}

// TestHostedSmallUploadLatency counts the object-storage requests hosted uploads and downloads
// make. With KY_TEST_LATENCY=1 it puts object storage 100 ms and PostgreSQL 1.5 ms away,
// prints traced requests and reports latency percentiles.
func TestHostedSmallUploadLatency(t *testing.T) {
	endpoint := os.Getenv("KY_TEST_S3_ENDPOINT")
	if endpoint == "" || !testdb.Postgres() {
		t.Skip("requires PostgreSQL and S3")
	}
	const cell = "test-cell"
	s3RTT, pgRTT, n := time.Duration(0), time.Duration(0), 6
	if os.Getenv("KY_TEST_LATENCY") != "" {
		s3RTT, pgRTT, n = 100*time.Millisecond, 1500*time.Microsecond, 40
	}
	dsn, err := url.Parse(os.Getenv("KY_TEST_POSTGRES_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	pgAddr, pg := pgLink(t, dsn.Host, pgRTT)
	dsn.Host = pgAddr
	t.Setenv("KY_TEST_POSTGRES_DSN", dsn.String())
	s3URL, s3w := s3Link(t, endpoint, s3RTT)

	cfg := config.ObjectStorageConfig{Endpoint: endpoint, Bucket: "drive-latency-" + uuid.NewString(), Region: "us-east-1", PathStyle: true,
		Prefix: objects.DefaultAppPrefix, AccessKey: os.Getenv("KY_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("KY_TEST_S3_SECRET_KEY")}
	admin := s3.New(s3.Options{BaseEndpoint: &endpoint, Region: cfg.Region, UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: cfg.AccessKey, SecretAccessKey: cfg.SecretKey}, nil
		}),
	})
	if _, err := admin.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: &cfg.Bucket}); err != nil {
		t.Fatal(err)
	}
	m := setupEmptyMultiServer(t, cell)
	cfg.Endpoint = s3URL
	cfg.HedgeDelay = 800 * time.Millisecond
	m.cfg.ObjectStorage = cfg
	m.srv = api.NewServer(m.cfg, m.st)
	api.SetHostedPlaintextForTest(m.srv, true) // reaches the plaintext routes hosted refuses (hosted_plaintext.go)
	if err := m.srv.StorageConfigurationError(); err != nil {
		t.Fatal(err)
	}
	bucket, err := objects.NewBucket(cfg.S3(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = bucket.PurgePrefix(ctx, "cells/")
		_, _ = admin.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &cfg.Bucket})
	})
	d := m.st.Drive()
	if err := d.ConfigureCells(t.Context()); err != nil {
		t.Fatal(err)
	}
	org := suitedir.Org{ID: uuid.NewString(), HomeRegion: cell, Status: suitedir.OrgActive, Revision: 1, Enabled: true}
	if _, err := d.ApplyOrgs(t.Context(), []suitedir.Org{org}, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := m.db.Exec(`UPDATE drive_orgs SET grant_ceiling=1073741824,grant_expires=unixepoch()+900 WHERE id=?`, org.ID); err != nil {
		t.Fatal(err)
	}
	sm := auth.NewSessionManager(m.st, m.cfg.Security)
	type person struct {
		cookie *http.Cookie
		ws     string
	}
	newPerson := func(i int) person {
		id := fmt.Sprint("member-", i)
		user := &store.User{ID: id, Username: id, Email: id + "@test.local", Role: "user", Status: "active"}
		if _, err := m.db.Exec(`INSERT INTO users(id,username,email,display_name,password_hash,role,status,sso_provider,recovery_codes_hash,created_at,updated_at,org_id) VALUES(?,?,?,'','','user','active','local','[]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,?)`, id, id, user.Email, org.ID); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		if _, _, err := sm.IssueSession(t.Context(), rec, httptest.NewRequest(http.MethodPost, "/", nil), user); err != nil {
			t.Fatal(err)
		}
		ws, err := d.EnsurePersonalWorkspace(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return person{rec.Result().Cookies()[0], ws}
	}
	h := httptest.NewServer(m.srv)
	defer h.Close()
	call := func(p person, method, route string, body []byte) (int, []byte, time.Duration, time.Duration) {
		req, err := http.NewRequest(method, h.URL+route, bytes.NewReader(body))
		if err != nil {
			t.Error(err)
			return 0, nil, 0, 0
		}
		req.AddCookie(p.cookie)
		api.SignCSRFForTest(m.srv, req)
		start := time.Now()
		res, err := h.Client().Do(req)
		if err != nil {
			t.Error(err)
			return 0, nil, 0, 0
		}
		defer res.Body.Close()
		first := time.Since(start)
		data, err := io.ReadAll(res.Body)
		if err != nil {
			t.Error(err)
			return 0, nil, 0, 0
		}
		return res.StatusCode, data, first, time.Since(start)
	}
	upload := func(p person, name string, size int) (string, time.Duration) {
		payload := make([]byte, size)
		_, _ = rand.Read(payload)
		status, data, _, total := call(p, http.MethodPost, fmt.Sprintf("/api/drive/workspaces/%s/uploads?name=%s.bin&revision=0", p.ws, name), payload)
		var f drive.File
		if status != http.StatusCreated || json.Unmarshal(data, &f) != nil {
			t.Errorf("upload %s: %d %s", name, status, data)
		}
		return f.ID, total
	}
	download := func(p person, f string) (time.Duration, time.Duration) {
		status, _, first, total := call(p, http.MethodGet, "/api/drive/files/"+f+"/download", nil)
		if status != http.StatusOK {
			t.Errorf("download %s: %d", f, status)
		}
		return first, total
	}
	small := func(i int) int { return 4<<10 + i*(252<<10)/n } // 4–256 KiB
	traced := func(label string, f func()) {
		s3w.trace(true)
		pg.trace(true)
		f()
		t.Logf("%s:\n%s", label, strings.Join(append(s3w.trace(false), pg.trace(false)...), "\n"))
	}
	alice := newPerson(0)
	for i := range 5 { // warm both pools, as on a running replica
		upload(alice, fmt.Sprint("warm", i), small(i))
	}

	var ups []time.Duration
	var files []string
	s3Before, pgBefore := s3w.trips.Load(), pg.trips.Load()
	for i := range n {
		var f string
		var took time.Duration
		if i == n/2 {
			traced(fmt.Sprintf("traced %d KiB upload", small(i)>>10), func() { f, took = upload(alice, fmt.Sprint("f", i), small(i)) })
		} else {
			f, took = upload(alice, fmt.Sprint("f", i), small(i))
		}
		ups, files = append(ups, took), append(files, f)
	}
	s3Up := float64(s3w.trips.Load()-s3Before) / float64(n)
	pgUp := float64(pg.trips.Load()-pgBefore) / float64(n)

	var ttfb, downs []time.Duration
	s3Before = s3w.trips.Load()
	for i, f := range files {
		var first, total time.Duration
		if i == n/2 {
			traced("traced small download", func() { first, total = download(alice, f) })
		} else {
			first, total = download(alice, f)
		}
		ttfb, downs = append(ttfb, first), append(downs, total)
	}
	s3Down := float64(s3w.trips.Load()-s3Before) / float64(n)
	t.Logf("LATENCY uploads=%d (4–256 KiB) p50=%s p95=%s; object-storage requests/upload=%.2f; PostgreSQL round trips/upload=%.2f",
		n, percentile(ups, .5).Round(time.Millisecond), percentile(ups, .95).Round(time.Millisecond), s3Up, pgUp)
	t.Logf("LATENCY downloads=%d TTFB p50=%s p95=%s; total p50=%s p95=%s; object-storage requests/download=%.2f",
		n, percentile(ttfb, .5).Round(time.Millisecond), percentile(ttfb, .95).Round(time.Millisecond), percentile(downs, .5).Round(time.Millisecond), percentile(downs, .95).Round(time.Millisecond), s3Down)
	if s3Up != 1 || s3Down != 1 {
		t.Errorf("a small upload or download should make exactly one object-storage request; got %.2f and %.2f", s3Up, s3Down)
	}

	// 3 MiB crosses the SDK's 2 MB Expect: 100-continue threshold; 6 MiB spans two read windows.
	expectBefore := s3w.expects.Load()
	_, mid := upload(alice, "mid", 3<<20)
	big, bigUp := upload(alice, "big", 6<<20)
	s3Before = s3w.trips.Load()
	var bigFirst, bigTotal time.Duration
	traced("traced 6 MiB download", func() { bigFirst, bigTotal = download(alice, big) })
	bigGets := s3w.trips.Load() - s3Before
	t.Logf("LATENCY 3 MiB upload=%s; 6 MiB upload=%s; 6 MiB download TTFB=%s total=%s, object-storage requests=%d",
		mid.Round(time.Millisecond), bigUp.Round(time.Millisecond), bigFirst.Round(time.Millisecond), bigTotal.Round(time.Millisecond), bigGets)
	if got := s3w.expects.Load() - expectBefore; got != 0 {
		t.Errorf("%d PUTs waited for 100 Continue", got)
	}
	if bigGets != 3 { // the first window, the final chunk the sealed reader checks, the rest
		t.Errorf("a 6 MiB download should make 3 object-storage requests; got %d", bigGets)
	}

	// Several people in one org at once.
	people, each := 4, 2
	if os.Getenv("KY_TEST_LATENCY") != "" {
		people, each = 24, 4
	}
	crowd := make([]person, people)
	for i := range crowd {
		crowd[i] = newPerson(i + 1)
	}
	var mu sync.Mutex
	var cu, cd []time.Duration
	connsBefore, rollbacksBefore := s3w.conns.Load(), pg.rollbacks.Load()
	var wg sync.WaitGroup
	for i, p := range crowd {
		wg.Go(func() {
			for j := range each {
				f, took := upload(p, fmt.Sprint("c", j), small(i*each+j))
				_, got := download(p, f)
				mu.Lock()
				cu, cd = append(cu, took), append(cd, got)
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	t.Logf("LATENCY concurrent=%d people in one org x %d: upload p50=%s p95=%s; download p50=%s p95=%s; new S3 connections=%d; PostgreSQL rollbacks=%d",
		people, each, percentile(cu, .5).Round(time.Millisecond), percentile(cu, .95).Round(time.Millisecond),
		percentile(cd, .5).Round(time.Millisecond), percentile(cd, .95).Round(time.Millisecond), s3w.conns.Load()-connsBefore, pg.rollbacks.Load()-rollbacksBefore)
	if got := pg.rollbacks.Load() - rollbacksBefore; got != 0 {
		t.Errorf("one replica's publications in one org should take turns, not abort; %d transactions rolled back", got)
	}
}
