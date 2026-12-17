// Package s3test serves tests that need the hosted bucket policy in front of a test S3 server.
package s3test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"testing"
)

// Denied counts the requests a DenyVersionDeletes proxy refused.
type Denied struct{ n atomic.Int64 }

// Count is how many requests were refused.
func (d *Denied) Count() int64 { return d.n.Load() }

// DenyVersionDeletes starts a proxy to the S3 endpoint upstream that enforces the hosted app
// key's policy (ky-kubernetes cell/backup/policies/app.json): s3:DeleteObjectVersion is denied,
// so a DELETE naming a versionId (an object version or a delete marker) and a multi-object
// delete naming any VersionId get 403 AccessDenied. Plain deletes, which write delete markers,
// pass. The proxy keeps the request's Host, so the S3 signature still verifies. It returns the
// proxy's endpoint.
func DenyVersionDeletes(t testing.TB, upstream string) (string, *Denied) {
	t.Helper()
	u, err := url.Parse(upstream)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(u)
	denied := &Denied{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		deny := r.Method == http.MethodDelete && q.Has("versionId")
		if r.Method == http.MethodPost && q.Has("delete") {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			deny = bytes.Contains(body, []byte("<VersionId>"))
		}
		if deny {
			denied.n.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>Access Denied</Message></Error>`)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL, denied
}
