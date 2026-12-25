package objects

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const testHedgeDelay = 100 * time.Millisecond

func hedgeBucket(t testing.TB, handle func(http.ResponseWriter, *http.Request, int)) *Bucket {
	t.Helper()
	var mu sync.Mutex
	attempts := map[string]int{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		attempts[r.URL.String()]++
		n := attempts[r.URL.String()]
		mu.Unlock()
		handle(w, r, n)
	}))
	t.Cleanup(s.Close)
	b, err := NewBucket(S3Config{Endpoint: s.URL, Bucket: "drive", Prefix: "kydrive", Region: "us-east-1",
		AccessKey: "fake-key", SecretKey: "fake-secret", PathStyle: true}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func publishTestBlob(ctx context.Context, st Store, key, payload string) error {
	d, err := st.Create(ctx, key)
	if err != nil {
		return err
	}
	defer d.Discard()
	if _, err := io.WriteString(d, payload); err != nil {
		return err
	}
	return d.Publish()
}

func receive[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for fake S3")
		var zero T
		return zero
	}
}

func TestS3HedgeWinsWithIdenticalPayloadAndHeaders(t *testing.T) {
	type request struct {
		method, path, host, body string
		length                   int64
		headers                  http.Header
	}
	seen := make(chan request, 2)
	cancelled := make(chan struct{})
	payload := strings.Repeat("sealed\x00\xff", 8<<10)
	b := hedgeBucket(t, func(w http.ResponseWriter, r *http.Request, attempt int) {
		body, err := io.ReadAll(r.Body)
		if err != nil || attempt > 2 {
			t.Errorf("unexpected PUT: attempt=%d read=%v", attempt, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		h := r.Header.Clone()
		// Each SDK call is independently signed and has its own invocation ID.
		for _, name := range []string{"Authorization", "X-Amz-Date", "Amz-Sdk-Invocation-Id"} {
			h.Del(name)
		}
		seen <- request{r.Method, r.URL.Path, r.Host, string(body), r.ContentLength, h}
		if attempt == 1 {
			select {
			case <-r.Context().Done():
				close(cancelled)
			case <-time.After(2 * time.Second):
				w.WriteHeader(http.StatusOK)
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	// Exactly partSize must still be a single PUT.
	oldSize := partSize
	partSize = int64(len(payload))
	t.Cleanup(func() { partSize = oldSize })
	start := time.Now()
	if err := publishTestBlob(t.Context(), b.BlobStore("org/blobs/", testHedgeDelay), "unique", payload); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("stalled primary held the upload for %s", elapsed)
	}
	receive(t, cancelled)
	a, h := receive(t, seen), receive(t, seen)
	if a.method != http.MethodPut || a.path != "/drive/kydrive/org/blobs/unique" || a.body != payload || a.length != int64(len(payload)) ||
		a.headers.Get("X-Amz-Content-Sha256") == "" || !reflect.DeepEqual(a, h) {
		t.Fatalf("PUT mismatch: key=%q payload_equal=%t headers_equal=%t checksum=%q", a.path, a.body == h.body,
			reflect.DeepEqual(a.headers, h.headers), a.headers.Get("X-Amz-Checksum-Crc32"))
	}
	if files, err := os.ReadDir(b.spool); err != nil || len(files) != 0 {
		t.Fatalf("spool was not discarded: %v, %v", files, err)
	}
}

func TestS3HedgeSkipsCompletedPrimary(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			reqs := make(chan int, 8)
			b := hedgeBucket(t, func(w http.ResponseWriter, r *http.Request, attempt int) {
				_, _ = io.Copy(io.Discard, r.Body)
				reqs <- attempt
				w.WriteHeader(status)
			})
			err := publishTestBlob(t.Context(), b.BlobStore("org/blobs/", time.Second), "unique", "sealed")
			if (err == nil) != (status == http.StatusOK) || len(reqs) != 1 {
				t.Fatalf("got %v and %d PUTs for HTTP %d", err, len(reqs), status)
			}
		})
	}
}

func TestS3HedgeSurvivesEitherFailure(t *testing.T) {
	for _, tc := range []struct {
		name           string
		primary, hedge int
	}{
		{"primary-wins", http.StatusOK, http.StatusForbidden},
		{"hedge-wins", http.StatusForbidden, http.StatusOK},
		{"both-fail", http.StatusForbidden, http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			arrived := make(chan struct{})
			b := hedgeBucket(t, func(w http.ResponseWriter, r *http.Request, attempt int) {
				_, _ = io.Copy(io.Discard, r.Body)
				if attempt == 2 {
					close(arrived)
					if tc.hedge == http.StatusOK {
						select {
						case <-r.Context().Done():
							return
						case <-time.After(150 * time.Millisecond):
						}
					}
					w.WriteHeader(tc.hedge)
					return
				}
				select {
				case <-arrived:
				case <-r.Context().Done():
					return
				}
				if tc.primary == http.StatusOK {
					select {
					case <-r.Context().Done():
						return
					case <-time.After(150 * time.Millisecond):
					}
				}
				w.WriteHeader(tc.primary)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			err := publishTestBlob(ctx, b.BlobStore("org/blobs/", testHedgeDelay), "unique", "sealed")
			if tc.primary != http.StatusOK && tc.hedge != http.StatusOK {
				if err == nil || !strings.Contains(err.Error(), "Forbidden") {
					t.Fatalf("want primary Forbidden; got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(putHedgeSlot) != 0 {
				t.Fatal("hedge slot leaked")
			}
		})
	}
}

func TestS3HedgeCancelsBothPUTs(t *testing.T) {
	started, cancelled := make(chan struct{}, 2), make(chan struct{}, 2)
	b := hedgeBucket(t, func(w http.ResponseWriter, r *http.Request, attempt int) {
		_, _ = io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		<-r.Context().Done()
		cancelled <- struct{}{}
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- publishTestBlob(ctx, b.BlobStore("org/blobs/", testHedgeDelay), "unique", "sealed") }()
	receive(t, started)
	receive(t, started)
	cancel()
	if err := receive(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("want cancellation; got %v", err)
	}
	receive(t, cancelled)
	receive(t, cancelled)
	if len(putHedgeSlot) != 0 {
		t.Fatal("hedge slot leaked")
	}
	if files, err := os.ReadDir(b.spool); err != nil || len(files) != 0 {
		t.Fatalf("spool was not discarded: %v, %v", files, err)
	}
}

func TestS3HedgeCapAcrossBuckets(t *testing.T) {
	const n = 8
	started, held := make(chan struct{}, n), make(chan struct{}, 1)
	unexpected := make(chan int, n)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := hedgeBucket(t, func(w http.ResponseWriter, r *http.Request, attempt int) {
		_, _ = io.Copy(io.Discard, r.Body)
		if attempt == 2 {
			held <- struct{}{}
		}
		<-r.Context().Done()
	})
	done := make(chan error, n+1)
	go func() { done <- publishTestBlob(ctx, a.BlobStore("one/blobs/", testHedgeDelay), "held", "sealed") }()
	receive(t, held)
	b := hedgeBucket(t, func(w http.ResponseWriter, r *http.Request, attempt int) {
		_, _ = io.Copy(io.Discard, r.Body)
		if attempt == 1 {
			started <- struct{}{}
		} else {
			unexpected <- attempt
		}
		<-r.Context().Done()
	})
	before := putHedgeRejected.Load()
	for i := range n {
		go func() {
			done <- publishTestBlob(ctx, b.BlobStore("two/blobs/", testHedgeDelay), fmt.Sprint(i), "sealed")
		}()
	}
	for range n {
		receive(t, started)
	}
	select {
	case i := <-unexpected:
		t.Fatalf("cap allowed another PUT: attempt %d", i)
	case <-time.After(5 * testHedgeDelay):
	}
	if rejected := putHedgeRejected.Load() - before; rejected != n {
		t.Fatalf("cap rejected %d hedges, want %d", rejected, n)
	}
	cancel()
	for range n + 1 {
		if err := receive(t, done); !errors.Is(err, context.Canceled) {
			t.Fatalf("want cancellation; got %v", err)
		}
	}
}

func TestS3HedgeOnlyForSingleBlobPUT(t *testing.T) {
	oldSize := partSize
	partSize = 6
	t.Cleanup(func() { partSize = oldSize })
	for _, tc := range []struct {
		name, payload, method string
		store                 func(*Bucket) Store
	}{
		{"disabled", "sealed", http.MethodPut, func(b *Bucket) Store { return b.BlobStore("blobs/", 0) }},
		{"cache", "sealed", http.MethodPut, func(b *Bucket) Store { return b.Store("cache/") }},
		{"staging", "sealed", http.MethodPut, func(b *Bucket) Store { return b.Tree("staging/").Sub("session") }},
		{"multipart", "sealed+", http.MethodPost, func(b *Bucket) Store { return b.BlobStore("blobs/", testHedgeDelay) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			methods := make(chan string, 4)
			b := hedgeBucket(t, func(w http.ResponseWriter, r *http.Request, attempt int) {
				_, _ = io.Copy(io.Discard, r.Body)
				methods <- r.Method
				<-time.After(3 * testHedgeDelay)
				w.WriteHeader(http.StatusForbidden)
			})
			if err := publishTestBlob(t.Context(), tc.store(b), "unique", tc.payload); err == nil {
				t.Fatal("failed S3 operation reported success")
			}
			if got, extra := receive(t, methods), len(methods); got != tc.method || extra != 0 {
				t.Fatalf("wanted one %s, got %s and %d more requests", tc.method, got, extra)
			}
		})
	}
}

func TestS3HedgeLeavesSDKRetriesEnabled(t *testing.T) {
	b := hedgeBucket(t, func(w http.ResponseWriter, r *http.Request, attempt int) {
		_, _ = io.Copy(io.Discard, r.Body)
		if attempt == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Amz-Sdk-Request"), "attempt=2") {
			t.Errorf("not an SDK retry: attempt %d, %q", attempt, r.Header.Get("Amz-Sdk-Request"))
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	if err := publishTestBlob(t.Context(), b.BlobStore("org/blobs/", 10*time.Second), "unique", "sealed"); err != nil {
		t.Fatal(err)
	}
}

func BenchmarkS3HedgeP99(b *testing.B) {
	for _, delay := range []time.Duration{0, 80 * time.Millisecond} {
		b.Run(delay.String(), func(b *testing.B) {
			bucket := hedgeBucket(b, func(w http.ResponseWriter, r *http.Request, attempt int) {
				_, _ = io.Copy(io.Discard, r.Body)
				latency := 8 * time.Millisecond
				if attempt == 1 && strings.HasSuffix(r.URL.Path, "-stall") {
					latency = 400 * time.Millisecond
				}
				select {
				case <-r.Context().Done():
				case <-time.After(latency):
					w.WriteHeader(http.StatusOK)
				}
			})
			st := bucket.BlobStore("org/blobs/", delay)
			payload := strings.Repeat("z", 64<<10)
			samples := make([]time.Duration, 0, b.N)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				key := fmt.Sprintf("blob-%03d", i)
				if i%50 == 0 {
					key += "-stall"
				}
				start := time.Now()
				if err := publishTestBlob(b.Context(), st, key, payload); err != nil {
					b.Fatal(err)
				}
				samples = append(samples, time.Since(start))
			}
			b.StopTimer()
			slices.Sort(samples)
			b.ReportMetric(float64(samples[(99*len(samples)+99)/100-1])/float64(time.Millisecond), "p99-ms")
		})
	}
}
