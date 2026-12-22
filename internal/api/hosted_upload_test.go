package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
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

func TestHostedUploadSaveIsolation(t *testing.T) {
	t.Parallel()
	endpoint := os.Getenv("KY_TEST_S3_ENDPOINT")
	if endpoint == "" || !testdb.Postgres() {
		t.Skip("requires PostgreSQL and S3")
	}
	upstream, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	const cell, orgCount = "test-cell", 4
	cfg := config.ObjectStorageConfig{Endpoint: endpoint, Bucket: "drive-upload-" + uuid.NewString(), Region: "us-east-1", PathStyle: true,
		Prefix: objects.DefaultAppPrefix, AccessKey: os.Getenv("KY_TEST_S3_ACCESS_KEY"), SecretKey: os.Getenv("KY_TEST_S3_SECRET_KEY")}
	bucket, err := objects.NewBucket(cfg.S3(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	admin := s3.New(s3.Options{BaseEndpoint: &endpoint, Region: cfg.Region, UsePathStyle: true,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: cfg.AccessKey, SecretAccessKey: cfg.SecretKey}, nil
		}),
	})
	if _, err := admin.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: &cfg.Bucket}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		if err := bucket.PurgePrefix(ctx, "cells/"); err != nil {
			t.Error(err)
		}
		if _, err := admin.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &cfg.Bucket}); err != nil {
			t.Error(err)
		}
	})
	proxy := httputil.NewSingleHostReverseProxy(upstream) // preserve the S3 signature's Host
	var mu sync.Mutex
	putKeys := map[string]string{}
	var deletes, foreignDeletes int
	var putTime, deleteTime time.Duration
	blockPut, putting, cancelled, release := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	blockDelete, deleteCancelled := make(chan struct{}), make(chan struct{}, 1)
	var hedgeTest atomic.Bool
	var hedgeAttempts atomic.Int32
	hedgeReady, releaseHedge := make(chan struct{}), make(chan struct{})
	primaryCancelled := make(chan struct{})
	var putOnce, cancelOnce sync.Once
	s3Proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		key := r.URL.Path
		if !strings.Contains(key, "/blobs/") {
			proxy.ServeHTTP(w, r)
			return
		}
		switch r.Method {
		case http.MethodPut:
			if hedgeTest.Load() {
				switch hedgeAttempts.Add(1) {
				case 1:
					_, _ = io.Copy(io.Discard, r.Body)
					select {
					case <-r.Context().Done():
						close(primaryCancelled)
					case <-release:
					}
					return
				case 2:
					close(hedgeReady)
					select {
					case <-releaseHedge:
					case <-r.Context().Done():
						return
					}
				default:
					t.Error("more than two PUTs for one sealed blob")
					w.WriteHeader(http.StatusBadRequest)
					return
				}
			}
			select {
			case <-blockPut:
				_, _ = io.Copy(io.Discard, r.Body)
				putOnce.Do(func() { close(putting) })
				select {
				case <-r.Context().Done():
					cancelOnce.Do(func() { close(cancelled) })
				case <-release:
				}
				w.WriteHeader(http.StatusBadRequest)
				return
			default:
			}
			mu.Lock()
			putKeys[path.Base(key)] = key
			mu.Unlock()
			proxy.ServeHTTP(w, r)
			mu.Lock()
			putTime += time.Since(start)
			mu.Unlock()
		case http.MethodDelete:
			select {
			case <-blockDelete:
				select {
				case <-r.Context().Done():
					deleteCancelled <- struct{}{}
				case <-release:
				}
				return
			default:
			}
			mu.Lock()
			foreign := putKeys[path.Base(key)] != key
			deletes++
			if foreign {
				foreignDeletes++
			}
			mu.Unlock()
			if foreign {
				select {
				case <-r.Context().Done():
					return
				case <-time.After(300 * time.Millisecond):
				}
			}
			proxy.ServeHTTP(w, r)
			mu.Lock()
			deleteTime += time.Since(start)
			mu.Unlock()
		default:
			proxy.ServeHTTP(w, r)
		}
	}))
	defer s3Proxy.Close()
	m := setupEmptyMultiServer(t, cell)
	cfg.Endpoint = s3Proxy.URL
	cfg.HedgeDelay = 500 * time.Millisecond
	m.cfg.ObjectStorage = cfg
	m.srv = api.NewServer(m.cfg, m.st)
	api.SetHostedPlaintextForTest(m.srv, true) // reaches the plaintext routes hosted refuses (hosted_plaintext.go)
	if err := m.srv.StorageConfigurationError(); err != nil {
		t.Fatal(err)
	}
	d := m.st.Drive()
	if err := d.ConfigureCells(t.Context()); err != nil {
		t.Fatal(err)
	}
	orgs := make([]suitedir.Org, orgCount)
	for i := range orgs {
		orgs[i] = suitedir.Org{ID: uuid.NewString(), HomeRegion: cell, Status: suitedir.OrgActive, Revision: 1, Enabled: true}
	}
	if _, err := d.ApplyOrgs(t.Context(), orgs, 1); err != nil {
		t.Fatal(err)
	}
	driveHTTP := httptest.NewServer(m.srv)
	defer driveHTTP.Close()
	defer close(release)
	client := driveHTTP.Client()
	client.Timeout = 10 * time.Second
	call := func(ctx context.Context, user, method, route, body string) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, method, driveHTTP.URL+route, strings.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.AddCookie(m.session[user])
		api.SignCSRFForTest(m.srv, req)
		res, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		return res.StatusCode, data, err
	}
	type save struct{ user, route, file string }
	saves := make([]save, orgCount)
	sm := auth.NewSessionManager(m.st, m.cfg.Security)
	for i, org := range orgs {
		if _, err := m.db.Exec(`UPDATE drive_orgs SET grant_ceiling=10485760,grant_expires=unixepoch()+900 WHERE id=?`, org.ID); err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprintf("member-%d", i)
		user := &store.User{ID: id, Username: id, Email: id + "@test.local", Role: "user", Status: "active"}
		if _, err := m.db.Exec(`INSERT INTO users(id,username,email,display_name,password_hash,role,status,sso_provider,recovery_codes_hash,created_at,updated_at,org_id) VALUES(?,?,?,'','','user','active','local','[]',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,?)`, id, id, user.Email, org.ID); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		if _, _, err := sm.IssueSession(t.Context(), w, httptest.NewRequest(http.MethodPost, "/", nil), user); err != nil {
			t.Fatal(err)
		}
		m.session[id] = w.Result().Cookies()[0]
		ws, err := d.EnsurePersonalWorkspace(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		route := "/api/drive/workspaces/" + ws + "/uploads?name=test.bin&revision="
		status, data, err := call(t.Context(), id, http.MethodPost, route+"0", "original")
		var f drive.File
		if err != nil || status != http.StatusCreated || json.Unmarshal(data, &f) != nil || f.ID == "" {
			t.Fatalf("seed upload: %d %s %v", status, data, err)
		}
		saves[i] = save{id, route + "1&file=" + f.ID, f.ID}
	}

	payload := strings.Repeat("k", 512<<10)
	type reply struct {
		status int
		err    error
	}
	var wg sync.WaitGroup
	results := make([][2]reply, orgCount)
	start := time.Now()
	for i, s := range saves {
		for j := range results[i] {
			wg.Go(func() {
				status, _, err := call(t.Context(), s.user, http.MethodPost, s.route, payload)
				results[i][j] = reply{status, err}
			})
		}
	}
	wg.Wait()
	mu.Lock()
	t.Logf("%d concurrent saves across %d orgs: wall=%s, PUT total (including seeds)=%s, DELETE total=%s, DELETE count=%d, foreign DELETE count=%d", 2*orgCount, orgCount, time.Since(start), putTime, deleteTime, deletes, foreignDeletes)
	if deletes != orgCount || foreignDeletes != 0 {
		t.Errorf("want one DELETE in each losing save's own namespace; got %d DELETEs, %d in other namespaces", deletes, foreignDeletes)
	}
	mu.Unlock()
	for i, s := range saves {
		a, b := results[i][0], results[i][1]
		if a.err != nil || b.err != nil || min(a.status, b.status) != http.StatusCreated || max(a.status, b.status) != http.StatusConflict {
			t.Fatalf("save %d: %+v %+v; want one 201 and one 409", i, a, b)
		}
		versions, err := d.Versions(t.Context(), s.user, s.file)
		if err != nil || len(versions) != 2 || max(versions[0].Revision, versions[1].Revision) != 2 {
			t.Fatalf("save %d produced wrong versions: %+v (%v)", i, versions, err)
		}
		status, data, err := call(t.Context(), s.user, http.MethodGet, "/api/drive/files/"+s.file+"/download", "")
		if status != http.StatusOK || err != nil || string(data) != payload {
			t.Fatalf("save %d content: %d, %d bytes, %v", i, status, len(data), err)
		}
	}

	s := saves[0]
	hedgeTest.Store(true)
	hedged := make(chan reply, 1)
	go func() {
		status, _, err := call(t.Context(), s.user, http.MethodPost, strings.Replace(s.route, "revision=1&", "revision=2&", 1), "hedged payload")
		hedged <- reply{status, err}
	}()
	select {
	case <-hedgeReady:
	case got := <-hedged:
		t.Fatalf("save ended before the hedge reached S3: %+v", got)
	case <-time.After(5 * time.Second):
		t.Fatal("no hedge reached S3")
	}
	checkPublication := func(wantVersions, wantUsed int) {
		t.Helper()
		versions, err := d.Versions(t.Context(), s.user, s.file)
		if err != nil || len(versions) != wantVersions {
			t.Fatalf("want %d published versions, got %d (%v)", wantVersions, len(versions), err)
		}
		workspaces, err := d.Workspaces(t.Context(), s.user, false)
		if err != nil || len(workspaces) != 1 || workspaces[0].Used != int64(wantUsed) {
			t.Fatalf("want %d used bytes, got %+v (%v)", wantUsed, workspaces, err)
		}
	}
	checkPublication(2, len("original")+len(payload))
	close(releaseHedge)
	if got := <-hedged; got.err != nil || got.status != http.StatusCreated {
		t.Fatalf("hedged save did not publish: %+v", got)
	}
	select {
	case <-primaryCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("successful hedge did not cancel the primary")
	}
	hedgeTest.Store(false)
	checkPublication(3, len("original")+len(payload)+len("hedged payload"))
	status, content, err := call(t.Context(), s.user, http.MethodGet, "/api/drive/files/"+s.file+"/download", "")
	if err != nil || status != http.StatusOK || string(content) != "hedged payload" {
		t.Fatalf("hedged blob did not download: status=%d err=%v", status, err)
	}

	close(blockDelete)
	cleanupStart := time.Now()
	status, _, err = call(t.Context(), s.user, http.MethodPost, s.route, payload)
	if err != nil || status != http.StatusConflict {
		t.Fatalf("stalled S3 cleanup hid the conflict: status=%d err=%v", status, err)
	}
	select {
	case <-deleteCancelled:
	case <-time.After(time.Second):
		t.Fatal("stalled DELETE was not cancelled")
	}
	t.Logf("conflict reply with a stalled DELETE: %s", time.Since(cleanupStart))

	close(blockPut)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	requestDone := make(chan error, 1)
	go func() {
		_, _, err := call(ctx, s.user, http.MethodPost, strings.Replace(s.route, "revision=1&", "revision=3&", 1), payload)
		requestDone <- err
	}()
	select {
	case <-putting:
	case err := <-requestDone:
		t.Fatalf("save ended before S3 PUT: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("no S3 PUT")
	}
	cancel()
	if err := <-requestDone; err == nil {
		t.Fatal("cancelled save did not stop client")
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("S3 PUT outlived the disconnected upload client")
	}
	checkPublication(3, len("original")+len(payload)+len("hedged payload"))
}
