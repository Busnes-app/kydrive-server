package sso

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"testing"

	"golang.org/x/oauth2"
)

// TestRefreshNotPresented: only an error that proves the refresh token was never spent lets a
// caller present it again; every other failure leaves the outcome unknown.
func TestRefreshNotPresented(t *testing.T) {
	answer := func(status int, code string) error {
		return &oauth2.RetrieveError{Response: &http.Response{StatusCode: status}, ErrorCode: code}
	}
	for name, c := range map[string]struct {
		err  error
		want bool
	}{
		"none":                    {nil, false},
		"invalid_grant":           {answer(400, "invalid_grant"), false},
		"invalid_request":         {answer(400, "invalid_request"), true},
		"invalid_client":          {answer(401, "invalid_client"), true},
		"rate limited":            {answer(429, ""), true},
		"4xx without an error":    {answer(400, ""), false},
		"server error":            {answer(500, "server_error"), false},
		"bad gateway":             {answer(502, ""), false},
		"discovery failed":        {errors.Join(errRefreshNotSent, errors.New("no provider")), true},
		"dial refused":            {&url.Error{Op: "Post", Err: &net.OpError{Op: "dial", Err: errors.New("refused")}}, true},
		"name not resolved":       {&url.Error{Op: "Post", Err: &net.DNSError{Err: "no such host"}}, true},
		"read after the request":  {&url.Error{Op: "Post", Err: &net.OpError{Op: "read", Err: errors.New("reset")}}, false},
		"timeout after sending":   {&url.Error{Op: "Post", Err: context.DeadlineExceeded}, false},
		"unreadable token answer": {errors.New("oauth2: server response missing access_token"), false},
	} {
		if got := RefreshNotPresented(c.err); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}

	// A token endpoint nothing listens on: oauth2 keeps the dial error.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	config := oauth2.Config{ClientID: "c", Endpoint: oauth2.Endpoint{TokenURL: "http://" + addr + "/token", AuthStyle: oauth2.AuthStyleInHeader}}
	_, err = config.TokenSource(context.Background(), &oauth2.Token{RefreshToken: "r"}).Token()
	if err == nil || !RefreshNotPresented(err) {
		t.Fatalf("refused connection: %v", err)
	}
}
