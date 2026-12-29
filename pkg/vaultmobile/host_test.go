package vaultmobile

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Busnes-app/kydrive-server/pkg/vaultclient/vaulttest"
)

// scripted answers with one Answer after the other, the last one again and again.
type scripted struct {
	answers []Answer
	calls   int
}

func (h *scripted) Do(string, string, []byte, []byte, int64) (*Answer, error) {
	a := h.answers[min(h.calls, len(h.answers)-1)]
	h.calls++
	return &a, nil
}
func (*scripted) Sign([]byte) ([]byte, error) { return nil, errors.New("not used") }
func (*scripted) PublicKey() []byte           { return nil }

func TestRequestsWait(t *testing.T) {
	t.Parallel()
	busy, ok := Answer{Status: http.StatusTooManyRequests, RetryAfter: 10}, Answer{Status: http.StatusOK, Body: []byte(`{}`)}
	for name, c := range map[string]struct {
		answers  []Answer
		status   int // 0: succeeds
		calls    int
		min, max time.Duration
	}{
		"busy once":         {[]Answer{busy, ok}, 0, 2, 10 * time.Second, 10 * time.Second},
		"busy for good":     {[]Answer{busy}, http.StatusTooManyRequests, 0, 30 * time.Second, maxPatience},
		"a very long wait":  {[]Answer{{Status: http.StatusTooManyRequests, RetryAfter: 86400}, ok}, 0, 2, 15 * time.Second, 15 * time.Second},
		"down is not asked": {[]Answer{{Status: http.StatusServiceUnavailable}}, http.StatusServiceUnavailable, 1, 0, 0},
	} {
		var waited time.Duration
		h := &scripted{answers: c.answers}
		cl := &client{host: h, sleep: func(d time.Duration) { waited += d }, closed: func() bool { return false }, now: time.Now}
		err := cl.get("/x", nil, &struct{}{})
		if c.status == 0 && err != nil || c.status != 0 && !isStatus(err, c.status) || c.calls != 0 && h.calls != c.calls || waited < c.min || waited > c.max {
			t.Errorf("%s: %v after %d calls and %v", name, err, h.calls, waited)
		}
	}
}

func TestClosedAccountSendsNothing(t *testing.T) {
	t.Parallel()
	h := &scripted{answers: []Answer{{Status: 200}}}
	cl := &client{host: h, sleep: func(time.Duration) {}, closed: func() bool { return true }, now: time.Now}
	if err := cl.get("/x", nil, nil); !errors.Is(err, errClosed) || h.calls != 0 {
		t.Fatalf("%v after %d calls", err, h.calls)
	}
}

func open() bool { return false }

// A check ends at its bounds, and nothing is asked after them.
func TestRequestsAreBounded(t *testing.T) {
	t.Parallel()
	page := Answer{Status: http.StatusOK, Body: append(make([]byte, 0, maxAnswer), `{}`...)}
	page.Body = append(page.Body, bytes.Repeat([]byte(" "), maxAnswer-2)...)
	long := Answer{Status: http.StatusOK, Body: append(bytes.Clone(page.Body), ' ')}
	for name, c := range map[string]struct {
		answer Answer
		step   time.Duration
		calls  int
		want   error
	}{
		"one long answer":     {long, 0, 1, errAnswerSize},
		"many whole answers":  {page, 0, maxCheckBytes/maxAnswer + 1, errCheckSize},
		"a server that waits": {Answer{Status: http.StatusOK, Body: []byte(`{}`)}, time.Minute, int(maxCheckTime/time.Minute) + 1, errCheckTime},
	} {
		clock, h := time.Now(), &scripted{answers: []Answer{c.answer}}
		cl := &client{host: h, sleep: func(time.Duration) {}, closed: open, now: func() time.Time { return clock }}
		var err error
		for err == nil && h.calls < 1000 {
			err = cl.get("/x", nil, nil)
			clock = clock.Add(c.step)
		}
		if !errors.Is(err, c.want) || h.calls != c.calls {
			t.Errorf("%s: %v after %d calls", name, err, h.calls)
		}
		if again := cl.get("/x", nil, nil); !errors.Is(again, c.want) || h.calls != c.calls {
			t.Errorf("%s, asked again: %v after %d calls", name, again, h.calls)
		}
	}
}

// slow is a server whose answers each take step.
type slow struct {
	scripted
	clock *time.Time
	step  time.Duration
}

func (h *slow) Do(m, p string, headers, body []byte, limit int64) (*Answer, error) {
	*h.clock = h.clock.Add(h.step)
	return h.scripted.Do(m, p, headers, body, limit)
}

func TestLateAnswerIsRefused(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusOK, http.StatusUnauthorized} {
		for step, want := range map[time.Duration]error{maxCheckTime: nil, maxCheckTime + 1: errCheckTime} {
			clock := time.Now()
			h := &slow{scripted{answers: []Answer{{Status: status, Body: []byte(`{"error":"device_revoked"}`)}}}, &clock, step}
			cl := &client{host: h, sleep: func(time.Duration) {}, closed: open, now: func() time.Time { return clock }}
			if err := cl.late(); err != nil {
				t.Errorf("before the first request: %v", err)
			}
			a, err := cl.do("GET", "/x", nil, nil)
			if !errors.Is(err, want) || (a == nil) != (want != nil) || want != nil && cl.ended != nil {
				t.Errorf("%d after %v: %v, %v", status, step, a, err)
			}
			clock = clock.Add(1) // verifying the answer passes the limit
			if err := cl.late(); !errors.Is(err, errCheckTime) {
				t.Errorf("%d after %v and verifying: %v", status, step, err)
			}
		}
	}
}

// TestLateResultIsNotShown: verifying the last answer can pass the limit too.
func TestLateResultIsNotShown(t *testing.T) {
	t.Parallel()
	refused := []string{vaulttest.Refused, codeNotListed, codeKeyChanged, codeFounderChanged}
	for _, code := range slices.Concat(shownCodes, openCodes, refused) {
		clock := time.Now()
		cl := &client{begun: clock, now: func() time.Time { return clock }}
		out, v := Outcome{Result: vaulttest.Result{Code: code}}, &Vault{}
		clock = clock.Add(maxCheckTime)
		if got, err := cl.checked(out, v); err != nil || got.Vault() != v || got.outcome.Code != code {
			t.Errorf("%s in time: %v, %v", code, got, err)
		}
		clock = clock.Add(1)
		got, err := cl.checked(out, v)
		if slices.Contains(refused, code) {
			if err != nil || got.outcome.Code != code {
				t.Errorf("%s late: %v, %v", code, got, err)
			}
		} else if !errors.Is(err, errCheckTime) || got != nil {
			t.Errorf("%s late: %v, %v", code, got, err)
		}
	}
}

// pagedFeed is a server whose feed never ends.
type pagedFeed struct {
	scripted
	body []byte
}

func (h *pagedFeed) Do(string, string, []byte, []byte, int64) (*Answer, error) {
	h.calls++
	return &Answer{Status: http.StatusOK, Body: fmt.Appendf(nil, `{"next":%d,"more":true,"entries":%s}`, h.calls, h.body)}, nil
}

func TestFeedIsBounded(t *testing.T) {
	t.Parallel()
	h := &pagedFeed{body: []byte("[" + strings.Repeat("{},", 9999) + "{}]")}
	cl := &client{host: h, sleep: func(time.Duration) {}, closed: open, now: time.Now}
	if _, err := newTransport(cl, nil, "x", nil).Feed(); !errors.Is(err, errCheckSize) || h.calls != maxFeed/10000+1 {
		t.Errorf("%v after %d pages", err, h.calls)
	}
}

func TestRevokedNeedsBothAnswers(t *testing.T) {
	t.Parallel()
	answer := func(status int, body string) Answer { return Answer{Status: status, Body: []byte(body)} }
	keep, wipe := answer(401, `{"error":"device_revoked","wipe":false}`), answer(401, `{"error":"device_revoked","wipe":true}`)
	for name, c := range map[string]struct {
		first, second Answer
		ok, wipe      bool
	}{
		"both":                 {keep, keep, true, false},
		"both with files":      {wipe, wipe, true, true},
		"files from one":       {wipe, keep, true, false},
		"files from the other": {keep, wipe, true, false},
		"only the first":       {wipe, answer(200, `{}`), false, false},
		"only the second":      {answer(200, `{}`), wipe, false, false},
		"a sign-in over":       {wipe, answer(401, `{"error":"sign_in_again"}`), false, false},
		"still deciding":       {wipe, answer(401, `{"error":"device_wipe_pending"}`), false, false},
		"another status":       {wipe, answer(403, `{"error":"device_revoked","wipe":true}`), false, false},
		"a server down":        {answer(503, ``), wipe, false, false},
	} {
		cl := &client{host: &scripted{answers: []Answer{c.first, c.second}}, sleep: func(time.Duration) {}, closed: open, now: time.Now}
		if ok, w, err := cl.revoked(); err != nil || ok != c.ok || w != c.wipe {
			t.Errorf("%s: revoked %v, wipe %v, %v", name, ok, w, err)
		}
	}
}

// What ends every request is kept: the first answer about the clock or the sign-in, unless one is about the link.
func TestEndedAnswers(t *testing.T) {
	t.Parallel()
	for want, codes := range map[string][]string{
		codeSignInAgain:   {codeSignInAgain, codeDeviceClock},
		codeDeviceClock:   {codeDeviceClock, codeSignInAgain},
		codeDeviceRevoked: {codeSignInAgain, codeDeviceRevoked, codeSignInAgain},
		codeWipePending:   {codeWipePending, codeSignInAgain},
	} {
		h := &scripted{}
		cl := &client{host: h, sleep: func(time.Duration) {}, closed: open, now: time.Now}
		for _, code := range codes {
			h.answers = append(h.answers, Answer{Status: http.StatusUnauthorized, Body: []byte(`{"error":"` + code + `"}`)})
			if _, err := cl.do("GET", "/x", nil, nil); err != nil {
				t.Fatal(err)
			}
		}
		if cl.ended == nil || cl.ended.Code != want {
			t.Errorf("%q: %+v", codes, cl.ended)
		}
	}
}

func TestEndedAnswersHideNoRefusal(t *testing.T) {
	t.Parallel()
	for ended, hides := range map[string]bool{codeSignInAgain: false, codeDeviceClock: false, codeDeviceRevoked: true, codeWipePending: true} {
		e := &answerError{Code: ended}
		for _, refusal := range []string{vaulttest.RolledBack, vaulttest.Refused, codeNotListed, codeFounderChanged, codeKeyChanged} {
			if e.outranks(refusal) != hides {
				t.Errorf("%s over %s", ended, refusal)
			}
		}
		for _, found := range []string{vaulttest.OK, vaulttest.Unrecorded, codeBusy} {
			if !e.outranks(found) {
				t.Errorf("%s under %s", ended, found)
			}
		}
	}
}
