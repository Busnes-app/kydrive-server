package sso

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// TestRefreshNotPresented: only a refresh whose token request provably never left KyDrive lets
// a caller present the token again. Any answer from the token endpoint, whatever its status or
// OAuth error, and any failure after a connection was made leave the outcome unknown.
func TestRefreshNotPresented(t *testing.T) {
	answer := func(status int, code string) error {
		return &oauth2.RetrieveError{Response: &http.Response{StatusCode: status}, ErrorCode: code}
	}
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"none":             {nil, false},
		"discovery failed": {errors.Join(errRefreshNotSent, errors.New("no provider")), true},
		"invalid_grant":    {answer(400, "invalid_grant"), false},
		// A status alone proves nothing: the provider or a proxy may have spent the token first.
		"invalid_request":   {answer(400, "invalid_request"), false},
		"invalid_client":    {answer(401, "invalid_client"), false},
		"rate limited":      {answer(429, ""), false},
		"server error":      {answer(500, "server_error"), false},
		"dial error type":   {&url.Error{Op: "Post", Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}, false},
		"read after a send": {&url.Error{Op: "Post", Err: &net.OpError{Op: "read", Err: errors.New("reset")}}, false},
		"timeout":           {&url.Error{Op: "Post", Err: context.DeadlineExceeded}, false},
	} {
		if got := RefreshNotPresented(c.err); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// TestRefreshClientRefused: only a 401 with the code invalid_client, read from the token
// endpoint's JSON, says the provider refused the client and never looked at the token.
func TestRefreshClientRefused(t *testing.T) {
	for name, c := range map[string]struct {
		status     int
		kind, body string
		want       bool
	}{
		"refused":           {http.StatusUnauthorized, "application/json", `{"error":"invalid_client"}`, true},
		"another status":    {http.StatusBadRequest, "application/json", `{"error":"invalid_client"}`, false},
		"another code":      {http.StatusUnauthorized, "application/json", `{"error":"invalid_grant"}`, false},
		"no code":           {http.StatusUnauthorized, "text/html", `invalid_client`, false},
		"JSON sent as text": {http.StatusUnauthorized, "text/plain; charset=utf-8", `{"error":"invalid_client"}`, false},
	} {
		idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", c.kind)
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		err := refreshAt(t, idp.Client(), idp.URL+"/token")
		idp.Close()
		if got := RefreshClientRefused(err); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	if RefreshClientRefused(nil) || RefreshClientRefused(errors.New("invalid_client")) {
		t.Error("no answer counted as a refusal")
	}
}

// TestRefreshRateLimited: only a 429 whose body is JSON with KyIdentity's own code, however it is
// labelled, says KyIdentity turned the request away before it looked at the token.
func TestRefreshRateLimited(t *testing.T) {
	const own = `{"error":"rate_limit_exceeded","error_description":"Too many requests"}`
	for name, c := range map[string]struct {
		status     int
		kind, body string
		want       bool
	}{
		"as KyIdentity sends it": {http.StatusTooManyRequests, "text/plain; charset=utf-8", own + "\n", true},
		"labelled JSON":          {http.StatusTooManyRequests, "application/json", own, true},
		"another status":         {http.StatusServiceUnavailable, "text/plain; charset=utf-8", own, false},
		"another code":           {http.StatusTooManyRequests, "application/json", `{"error":"slow_down"}`, false},
		"a proxy's text":         {http.StatusTooManyRequests, "text/plain; charset=utf-8", "Too Many Requests", false},
		"the code as a form":     {http.StatusTooManyRequests, "text/plain; charset=utf-8", "error=rate_limit_exceeded", false},
		"cut short":              {http.StatusTooManyRequests, "application/json", own[:40], false},
		"empty":                  {http.StatusTooManyRequests, "application/json", "", false},
	} {
		idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", c.kind)
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		err := refreshAt(t, idp.Client(), idp.URL+"/token")
		idp.Close()
		if got := RefreshRateLimited(err); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	if RefreshRateLimited(nil) || RefreshRateLimited(errors.New("rate_limit_exceeded")) {
		t.Error("no answer counted as KyIdentity's limit")
	}
}

// TestRefreshTryLater: only KyIdentity's two codes in a 503's JSON body allow another try with the
// same token, after its Retry-After, within bounds.
func TestRefreshTryLater(t *testing.T) {
	const own = `{"error":"temporarily_unavailable","error_description":"Keep the refresh token."}`
	for name, c := range map[string]struct {
		status      int
		body, after string
		code        string
		want        time.Duration
	}{
		"temporarily_unavailable": {http.StatusServiceUnavailable, own, "5", "temporarily_unavailable", 5 * time.Second},
		"database_busy":           {http.StatusServiceUnavailable, `{"error":"database_busy"}`, "1", "database_busy", 5 * time.Second},
		"no Retry-After":          {http.StatusServiceUnavailable, own, "", "temporarily_unavailable", 5 * time.Second},
		"unreadable Retry-After":  {http.StatusServiceUnavailable, own, "soon", "temporarily_unavailable", 5 * time.Second},
		"zero Retry-After":        {http.StatusServiceUnavailable, own, "0", "temporarily_unavailable", 5 * time.Second},
		"Retry-After in range":    {http.StatusServiceUnavailable, own, "12", "temporarily_unavailable", 12 * time.Second},
		"negative Retry-After":    {http.StatusServiceUnavailable, own, "-3", "temporarily_unavailable", 5 * time.Second},
		"huge Retry-After":        {http.StatusServiceUnavailable, own, "99999999999999999999", "temporarily_unavailable", 30 * time.Second},
		"long Retry-After":        {http.StatusServiceUnavailable, own, "86400", "temporarily_unavailable", 30 * time.Second},
		"request_timeout":         {http.StatusServiceUnavailable, `{"error":"request_timeout"}`, "5", "", 0},
		"code in the description": {http.StatusServiceUnavailable, `{"error":"server_error","error_description":"temporarily_unavailable"}`, "5", "", 0},
		"another status":          {http.StatusBadGateway, own, "5", "", 0},
		"a proxy's page":          {http.StatusServiceUnavailable, "<html>temporarily_unavailable</html>", "5", "", 0},
		"empty":                   {http.StatusServiceUnavailable, "", "5", "", 0},
	} {
		idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if c.after != "" {
				w.Header().Set("Retry-After", c.after)
			}
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		err := refreshAt(t, idp.Client(), idp.URL+"/token")
		idp.Close()
		if code, after := RefreshTryLater(err); code != c.code || after != c.want {
			t.Errorf("%s: %q after %v, want %q after %v", name, code, after, c.code, c.want)
		}
		if RefreshNotPresented(err) {
			t.Errorf("%s: counted as not presented", name)
		}
	}
	if code, _ := RefreshTryLater(nil); code != "" {
		t.Error("no answer counted as one")
	}
}

// refreshAt presents refresh token "r" once to tokenURL through client, as oauthFlow.refresh does.
func refreshAt(t *testing.T, client *http.Client, tokenURL string) error {
	t.Helper()
	ctx := context.WithValue(context.Background(), oauth2.HTTPClient, client)
	config := &oauth2.Config{ClientID: "c", Endpoint: oauth2.Endpoint{TokenURL: tokenURL, AuthStyle: oauth2.AuthStyleInHeader}}
	_, err := presentRefresh(ctx, config, "r")
	if err == nil {
		t.Fatal("refresh succeeded")
	}
	return err
}

// TestRefreshAnsweredIsUnknown: whatever the token endpoint answers once it has the request, the
// token may be spent, so the failure is never one that allows presenting it again.
func TestRefreshAnsweredIsUnknown(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"rate limited":          {http.StatusTooManyRequests, `{"error":"slow_down"}`},
		"rate limited, no body": {http.StatusTooManyRequests, ``},
		"invalid_request":       {http.StatusBadRequest, `{"error":"invalid_request"}`},
		"invalid_client":        {http.StatusUnauthorized, `{"error":"invalid_client"}`},
		"server error":          {http.StatusInternalServerError, `{"error":"server_error"}`},
		"unreadable":            {http.StatusOK, `{"token_type":`},
	} {
		var calls atomic.Int32
		idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			calls.Add(1) // the request, refresh token included, arrived
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}))
		err := refreshAt(t, idp.Client(), idp.URL+"/token")
		idp.Close()
		if RefreshNotPresented(err) {
			t.Errorf("%s: %v counted as not presented", name, err)
		}
		if n := calls.Load(); n != 1 {
			t.Errorf("%s: %d requests, want 1", name, n)
		}
	}

	// The connection drops after the request arrived, before any answer.
	idp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		conn, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = conn.Close()
		}
	}))
	defer idp.Close()
	if err := refreshAt(t, idp.Client(), idp.URL+"/token"); RefreshNotPresented(err) {
		t.Errorf("dropped after the request: %v counted as not presented", err)
	}
}

// TestRefreshNotSentBeforeConnection: a token endpoint that refuses the connection, or whose TLS
// handshake fails, never received a byte of the request, so the token is still unspent.
func TestRefreshNotSentBeforeConnection(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close() // nothing listens there now
	if err := refreshAt(t, &http.Client{Transport: http.DefaultTransport}, "http://"+addr+"/token"); !RefreshNotPresented(err) {
		t.Errorf("refused connection: %v", err)
	}

	var calls atomic.Int32
	idp := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
	defer idp.Close()
	untrusting := &http.Client{Transport: &http.Transport{}} // does not trust the test CA
	if err := refreshAt(t, untrusting, idp.URL+"/token"); !RefreshNotPresented(err) {
		t.Errorf("failed TLS handshake: %v", err)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("%d requests reached the endpoint", n)
	}
}

// TestRefreshUntracedTransportIsUnknown: a transport that does not report net/http's connection
// trace gives no proof the request was not sent, so even a dial error counts as unknown.
func TestRefreshUntracedTransportIsUnknown(t *testing.T) {
	dialErr := roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, &net.OpError{Op: "dial", Err: errors.New("refused")}
	})
	if err := refreshAt(t, &http.Client{Transport: dialErr}, "http://idp.invalid/token"); RefreshNotPresented(err) {
		t.Errorf("untraced failure: %v counted as not presented", err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
