// Package s3test serves tests that need the hosted bucket policy in front of a test S3 server.
package s3test

import (
	"bytes"
	"encoding/xml"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

// Proxy is a path-style S3 endpoint in front of a test server that answers as the hosted app
// key would (HostedPolicy).
type Proxy struct {
	URL    string
	denied atomic.Int64
	before atomic.Pointer[func(*http.Request)]
	after  atomic.Pointer[func(*http.Request)]
	refuse atomic.Pointer[func(*http.Request) bool]
}

// Refuse makes each allowed request for which fn reports true fail with 500 InternalError
// instead of going upstream, as a provider fault would (nil stops it).
func (p *Proxy) Refuse(fn func(*http.Request) bool) { p.refuse.Store(&fn) }

// Denied is how many requests the policy refused.
func (p *Proxy) Denied() int64 { return p.denied.Load() }

// Before runs fn before each allowed request goes upstream (nil stops it).
func (p *Proxy) Before(fn func(*http.Request)) { p.before.Store(&fn) }

// After runs fn once an allowed request's upstream reply is in, before the client gets it
// (nil stops it). fn may block until the client gives up (r.Context()).
func (p *Proxy) After(fn func(*http.Request)) { p.after.Store(&fn) }

func run(fn *func(*http.Request), r *http.Request) {
	if fn != nil && *fn != nil {
		(*fn)(r)
	}
}

// HostedPolicy starts a proxy to the S3 endpoint upstream that enforces ky-kubernetes
// cell/backup/policies/app.json for bucket and app (the key prefix, without "/"), as AWS
// evaluates it for the requests an S3 client sends:
//   - Allowed on keys under "<app>/": GetObject and GetObjectVersion (GET, HEAD, and a copy's
//     source), PutObject (PUT, a part, a copy, starting or completing a multipart upload),
//     DeleteObject (a plain DELETE, or a multi-object delete naming no VersionId),
//     AbortMultipartUpload (DELETE ?uploadId) and ListMultipartUploadParts (GET ?uploadId).
//   - Allowed on the bucket: ListBucket and ListBucketVersions with a prefix under "<app>/".
//   - Everything else gets 403 AccessDenied. That includes DeleteObjectVersion (a version or a
//     marker, alone or in a multi-object delete), ListMultipartUploads (the bucket's upload
//     list), any bucket configuration read or write, other buckets and keys outside the app
//     prefix.
//
// The proxy keeps the request's Host, so the S3 signature still verifies.
func HostedPolicy(t testing.TB, upstream, bucket, app string) *Proxy {
	t.Helper()
	u, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{}
	rp := httputil.NewSingleHostReverseProxy(u)
	rp.ModifyResponse = func(res *http.Response) error {
		run(p.after.Load(), res.Request)
		return nil
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok, err := allowed(r, bucket, app+"/")
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !ok {
			p.denied.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
			return
		}
		if fn := p.refuse.Load(); fn != nil && *fn != nil && (*fn)(r) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>InternalError</Code><Message>refused by the test</Message></Error>`)
			return
		}
		run(p.before.Load(), r)
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	p.URL = srv.URL
	return p
}

// allowed reports whether app.json lets the app key make r.
func allowed(r *http.Request, bucket, app string) (bool, error) {
	path := strings.TrimPrefix(r.URL.Path, "/")
	b, key, _ := strings.Cut(path, "/")
	if b != bucket {
		return false, nil
	}
	q := r.URL.Query()
	q.Del("x-id")  // the SDK names the operation; the policy decides on the request itself
	if key == "" { // the bucket
		switch {
		case r.Method == http.MethodGet && len(q) > 0 && (q.Get("list-type") == "2" || q.Has("versions")) &&
			only(q, "list-type", "versions", "prefix", "delimiter", "max-keys", "continuation-token", "start-after", "key-marker", "version-id-marker", "encoding-type", "fetch-owner"):
			return strings.HasPrefix(q.Get("prefix"), app), nil
		case r.Method == http.MethodPost && q.Has("delete") && len(q) == 1:
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return false, err
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			var d struct {
				Objects []struct{ Key, VersionId string } `xml:"Object"`
			}
			if err := xml.Unmarshal(body, &d); err != nil {
				return false, err
			}
			for _, o := range d.Objects {
				if o.VersionId != "" || !strings.HasPrefix(o.Key, app) {
					return false, nil
				}
			}
			return len(d.Objects) > 0, nil
		}
		return false, nil
	}
	if !strings.HasPrefix(key, app) {
		return false, nil
	}
	if src := r.Header.Get("X-Amz-Copy-Source"); src != "" {
		if r.Method != http.MethodPut {
			return false, nil
		}
		s, err := url.PathUnescape(strings.TrimPrefix(strings.SplitN(src, "?", 2)[0], "/"))
		if err != nil {
			return false, err
		}
		sb, sk, _ := strings.Cut(s, "/")
		if sb != bucket || !strings.HasPrefix(sk, app) {
			return false, nil
		}
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return only(q, "versionId", "partNumber") || r.Method == http.MethodGet && q.Has("uploadId") && only(q, "uploadId", "max-parts", "part-number-marker"), nil
	case http.MethodPut:
		return len(q) == 0 || (q.Has("partNumber") && q.Has("uploadId") && only(q, "partNumber", "uploadId")), nil
	case http.MethodPost:
		return (q.Has("uploads") && only(q, "uploads")) || (q.Has("uploadId") && only(q, "uploadId")), nil
	case http.MethodDelete:
		return len(q) == 0 || q.Has("uploadId") && only(q, "uploadId"), nil // versionId: DeleteObjectVersion
	}
	return false, nil
}

// only reports whether q names no parameter outside names.
func only(q url.Values, names ...string) bool {
	for k := range q {
		found := false
		for _, n := range names {
			found = found || k == n
		}
		if !found {
			return false
		}
	}
	return true
}
