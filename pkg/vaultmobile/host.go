package vaultmobile

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"time"
)

// formatHeader names the vault format this client speaks; KyDrive refuses a request without it.
const formatHeader, format = "KyDrive-Vault-Format", "2"

// Answer is one HTTP answer, whatever its status.
type Answer struct {
	Status     int
	RetryAfter int // seconds, 0 without the header
	Body       []byte
}

// Host is what the app does for the client: it sends requests to KyDrive, adding the sign-in and the
// device's request signature, and holds the device key.
type Host interface {
	// Do sends one request to path at KyDrive's origin. headers is a JSON object of strings to
	// send as they are. An error means no answer came. The app stops reading an answer after limit
	// bytes, which is an error too, and gives up on one that no longer arrives.
	Do(method, path string, headers, body []byte, limit int64) (*Answer, error)
	// Sign signs a SHA-256 digest with the device key (P-256, ASN.1).
	Sign(digest []byte) ([]byte, error)
	// PublicKey is the device key's public half, as SubjectPublicKeyInfo.
	PublicKey() []byte
}

// Codes of an answer that ends every request of the link, whatever was asked. codeSignInAgain is one too.
const (
	codeDeviceRevoked = "device_revoked"
	codeWipePending   = "device_wipe_pending"
	codeDeviceClock   = "device_clock"
)

// answerError is an answer that was not a success. Code is the server's, when it gave one.
type answerError struct {
	Status  int
	Code    string
	Message string
	Wipe    bool // with device_revoked: the person asked for this phone's files to go too
}

func (e *answerError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("KyDrive answered %d", e.Status)
}

// isStatus reports whether err is an answer with this status.
func isStatus(err error, status int) bool {
	var a *answerError
	return errors.As(err, &a) && a.Status == status
}

func failed(a *Answer) *answerError {
	var v struct {
		Code  string `json:"code"`
		Error string `json:"error"`
		Wipe  bool   `json:"wipe"`
	}
	_ = json.Unmarshal(a.Body, &v) // a proxy's page has neither
	if v.Code == "" {
		switch v.Error {
		case codeDeviceRevoked, codeWipePending, codeDeviceClock, codeSignInAgain:
			v.Code = v.Error
		}
	}
	return &answerError{a.Status, v.Code, v.Error, v.Wipe}
}

// Bounds of one Check, repeats and waits included. They lie above every answer and workspace the servers
// allow: the largest page is a feed's, 1,000 entries of up to 14 KB, and the largest account record about
// 470 MB. A phone may have too little memory for less.
const (
	maxAnswer     = 32 << 20
	maxCheckBytes = 1 << 30
	maxCheckTime  = 15 * time.Minute
	maxFeed       = 1 << 17 // entries of one feed
)

var (
	errAnswerSize = errors.New("KyDrive's answer is too long")
	errCheckSize  = errors.New("The check needs too much data")
	errCheckTime  = errors.New("The check took too long")
)

// client sends a check's requests. It keeps an answer that ends the link or the sign-in or names a wrong clock, which
// the check then reports (Client.Check), and the bound the check ran into, after which it sends nothing.
type client struct {
	host       Host
	sleep      func(time.Duration)
	closed     func() bool
	now        func() time.Time
	begun      time.Time // of the first request
	bytes      int64     // of all answers
	spent      error
	ended      *answerError
	noDeadline bool // chunked uploads outlast maxCheckTime; each request still has its own timeout
}

// do sends one request and notes an answer that ends every request. One about the link counts most.
func (c *client) do(method, path string, headers map[string]string, body []byte) (*Answer, error) {
	a, err := c.send(method, path, headers, body)
	if err != nil || a.Status != http.StatusUnauthorized {
		return a, err
	}
	switch e := failed(a); e.Code {
	case codeDeviceRevoked, codeWipePending:
		c.ended = e
	case codeDeviceClock, codeSignInAgain:
		if c.ended == nil {
			c.ended = e
		}
	}
	return a, nil
}

// send sends one request. The error is that no answer came.
func (c *client) send(method, path string, headers map[string]string, body []byte) (*Answer, error) {
	if c.closed() {
		return nil, errClosed
	}
	if c.begun.IsZero() {
		c.begun = c.now()
	}
	if err := c.late(); err != nil {
		return nil, err
	}
	all := map[string]string{formatHeader: format}
	if body != nil {
		all["Content-Type"] = "application/json"
	}
	for k, v := range headers {
		all[k] = v
	}
	h, err := json.Marshal(all)
	if err != nil {
		return nil, err
	}
	a, err := c.host.Do(method, path, h, body, maxAnswer)
	if err != nil {
		return nil, err
	}
	if a == nil {
		return nil, errors.New("No answer from KyDrive")
	}
	c.bytes += int64(len(a.Body))
	switch {
	case len(a.Body) > maxAnswer:
		c.spent = errAnswerSize
	case c.bytes > maxCheckBytes:
		c.spent = errCheckSize
	}
	if err := c.late(); err != nil { // the answer itself may have taken too long
		return nil, err
	}
	return a, nil
}

// late is the bound the check ran into, its time included.
func (c *client) late() error {
	if c.spent == nil && !c.noDeadline && !c.begun.IsZero() && c.now().Sub(c.begun) > maxCheckTime {
		c.spent = errCheckTime
	}
	return c.spent
}

// get reads JSON into out. Any other answer than a success is an *answerError.
func (c *client) get(path string, headers map[string]string, out any) error {
	return c.call("GET", path, headers, nil, out)
}

func (c *client) call(method, path string, headers map[string]string, in, out any) error {
	return c.callRetry(method, path, headers, in, out, false)
}

func (c *client) callRetry(method, path string, headers map[string]string, in, out any, retry503 bool) error {
	var body []byte
	if in != nil {
		var err error
		if body, err = json.Marshal(in); err != nil {
			return err
		}
	}
	a, err := c.sendRetry(method, path, headers, body, retry503)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if json.Unmarshal(a.Body, out) != nil {
		return errors.New("KyDrive's answer can't be read")
	}
	return nil
}

func (c *client) sendRetry(method, path string, headers map[string]string, body []byte, retry503 bool) (*Answer, error) {
	p := patience{sleep: c.sleep}
	for {
		a, err := c.do(method, path, headers, body)
		if err != nil {
			return nil, err
		}
		retryable := a.Status == http.StatusTooManyRequests || (retry503 && a.Status == http.StatusServiceUnavailable)
		if retryable && p.paused(a) {
			if c.closed() {
				return nil, errClosed
			}
			continue
		}
		if a.Status/100 != 2 {
			return nil, failed(a)
		}
		return a, nil
	}
}

// revoked asks the two endpoints that name a link's state, and reports a revocation only when both do: one
// answer alone must never cost the phone its keys. wipe is true when both ask for the files too.
func (c *client) revoked() (ok, wipe bool, err error) {
	wipe = true
	for _, path := range []string{"/api/drive/device", "/api/vault/account"} {
		a, err := c.send("GET", path, nil, nil)
		if err != nil {
			return false, false, err
		}
		e := failed(a)
		if a.Status != http.StatusUnauthorized || e.Code != codeDeviceRevoked {
			return false, false, nil
		}
		wipe = wipe && e.Wipe
	}
	return true, wipe, nil
}

// patience waits out 429 and 503 for up to a minute in a row.
type patience struct {
	sleep  func(time.Duration)
	tries  int
	waited time.Duration
}

const maxPatience = time.Minute

// paused waits and reports true when the request should be sent again.
func (p *patience) paused(a *Answer) bool {
	if a.Status != http.StatusTooManyRequests && a.Status != http.StatusServiceUnavailable {
		p.tries, p.waited = 0, 0
		return false
	}
	wait := min(time.Second<<min(p.tries, 4), 15*time.Second)
	wait += rand.N(wait/2 + 1)
	if a.RetryAfter > 0 {
		wait = max(wait, time.Duration(min(a.RetryAfter, 15))*time.Second)
	}
	if p.waited+wait > maxPatience {
		return false
	}
	p.tries++
	p.waited += wait
	p.sleep(wait)
	return true
}
