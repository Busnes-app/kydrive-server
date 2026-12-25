package objects

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// partsService is an S3 service that keeps one multipart upload. fail names a request to refuse.
type partsService struct {
	parts    map[string]string
	object   string
	requests []string
	fail     string
	spool    func()
}

func (s *partsService) serve(w http.ResponseWriter, r *http.Request, _ int) {
	body, _ := io.ReadAll(r.Body)
	q := r.URL.Query()
	what := map[string]string{http.MethodPost: "start", http.MethodPut: "part" + q.Get("partNumber"), http.MethodDelete: "abort"}[r.Method]
	if r.Method == http.MethodPost && q.Has("uploadId") {
		what = "join"
	}
	s.requests = append(s.requests, what)
	if s.fail == what {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	switch {
	case what == "start":
		s.parts = map[string]string{}
		fmt.Fprint(w, `<InitiateMultipartUploadResult><UploadId>up</UploadId></InitiateMultipartUploadResult>`)
	case what == "join":
		var in struct {
			Part []struct{ PartNumber, ETag string }
		}
		if err := xml.Unmarshal(body, &in); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, p := range in.Part {
			s.object += s.parts[p.PartNumber]
		}
		fmt.Fprint(w, `<CompleteMultipartUploadResult/>`)
	case strings.HasPrefix(what, "part"):
		s.spool()
		s.parts[q.Get("partNumber")] = string(body)
		w.Header().Set("ETag", `"e`+q.Get("partNumber")+`"`)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// A draft larger than one part leaves while it is written: the spool never holds more than one
// part. Whatever fails, nothing is published, the upload is aborted, and only a request that may
// have made the object appear leaves its key in the journal.
func TestS3PartsLeaveWhileWriting(t *testing.T) {
	SetPartSizeForTest(t, 10, func(int32) {})
	const payload = "0123456789abcdefghijABCDEF"
	all := []string{"start", "part1", "part2", "part3", "join"}
	for _, tc := range []struct {
		fail    string
		drop    bool // the caller gives the draft up
		want    []string
		pending int
	}{
		{want: all},
		{fail: "start", want: all[:1]},
		{fail: "part2", want: []string{"start", "part1", "part2", "abort"}},
		{fail: "part3", want: []string{"start", "part1", "part2", "part3", "abort"}},
		{fail: "join", want: append(slices.Clone(all), "abort"), pending: 1},
		{drop: true, want: []string{"start", "part1", "part2", "abort"}},
	} {
		t.Run(fmt.Sprintf("%s,drop=%t", tc.fail, tc.drop), func(t *testing.T) {
			s := &partsService{fail: tc.fail}
			b := hedgeBucket(t, s.serve)
			spooled := func() (n int64) {
				files, _ := filepath.Glob(filepath.Join(b.spool, "*"))
				for _, f := range files {
					if info, err := os.Stat(f); err == nil {
						n += info.Size()
					}
				}
				return n
			}
			s.spool = func() {
				if n := spooled(); n > 10 {
					t.Errorf("the spool holds %d bytes", n)
				}
			}
			j := &fakeJournal{pending: map[string]time.Time{}}
			b.SetJournal(j)
			w, err := b.BlobStore("blobs/", testHedgeDelay).Create(t.Context(), uuid.NewString())
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.WriteString(w, payload[:3])
			if err == nil {
				_, err = io.WriteString(w, payload[3:])
			}
			if tc.fail != "" && tc.fail != "part3" && tc.fail != "join" && err == nil {
				t.Fatal("a failed part was not reported")
			}
			if tc.drop {
				err = w.Discard()
			} else { // even a caller that overlooked the failed write publishes nothing
				err = w.Publish()
			}
			if (err != nil) != (tc.fail != "") {
				t.Fatal(err)
			}
			if !slices.Equal(s.requests, tc.want) {
				t.Fatalf("requests %v, want %v", s.requests, tc.want)
			}
			if want := map[bool]string{true: payload}[tc.fail == "" && !tc.drop]; s.object != want {
				t.Fatalf("stored %q, want %q", s.object, want)
			}
			if len(j.pending) != tc.pending || j.begins != 1 {
				t.Fatalf("journal: %v after %d records", j.pending, j.begins)
			}
			if n := spooled(); n != 0 {
				t.Fatalf("%d bytes left in the spool", n)
			}
		})
	}
}

// Nothing is sent that the journal could not record.
func TestS3PartsWaitForTheJournal(t *testing.T) {
	SetPartSizeForTest(t, 10, func(int32) {})
	s := &partsService{}
	b := hedgeBucket(t, s.serve)
	b.SetJournal(&fakeJournal{beginErr: errors.New("database unavailable")})
	if err := publishTestBlob(context.Background(), b.Store("blobs/"), "unique", "more than one part"); err == nil || len(s.requests) != 0 {
		t.Fatalf("%v after %v", err, s.requests)
	}
}

// The spool sweep removes what a crash left, not what may still be written, nor other files.
func TestSweepSpool(t *testing.T) {
	b := hedgeBucket(t, nil)
	now := time.Now()
	for name, age := range map[string]time.Duration{".upload-old": 3 * time.Hour, ".upload-new": time.Hour, "other": 3 * time.Hour} {
		f := filepath.Join(b.spool, name)
		if err := os.WriteFile(f, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(f, now.Add(-age), now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := b.SweepSpool(now.Add(-2 * time.Hour)); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	if _, err := os.Stat(filepath.Join(b.spool, ".upload-old")); !os.IsNotExist(err) {
		t.Fatal("the old draft stays")
	}
	if left, _ := os.ReadDir(b.spool); len(left) != 2 {
		t.Fatalf("left %v", left)
	}
}
