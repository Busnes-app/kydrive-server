package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"sync"
	"time"

	"github.com/Busnes-app/ky-primitives/suitedir"
)

// suiteStandingTTL is how long a yes serves, from when the question was sent (rollback spec §5.4).
const suiteStandingTTL = 5 * time.Second

var errStanding = errors.New("KyIdentity gave no complete answer about the person")

// suiteStanding is what KyIdentity says now about one person of an organisation. An answer that lacks
// a field, or has one more, is none: it may hold a condition this server doesn't know.
type suiteStanding struct {
	OrgActive    *bool `json:"org_active"`
	OrgHeld      *bool `json:"org_held"` // after a restore of KyIdentity, until its staff release it
	PersonActive *bool `json:"person_active"`
	MayOpen      *bool `json:"may_open"` // this app
	OrgAdmin     *bool `json:"org_admin"`
}

func (a suiteStanding) complete() bool {
	return a.OrgActive != nil && a.OrgHeld != nil && a.PersonActive != nil && a.MayOpen != nil && a.OrgAdmin != nil
}

// active and the two after it are for a complete answer only.
func (a suiteStanding) active() bool { return *a.OrgActive && !*a.OrgHeld && *a.PersonActive }
func (a suiteStanding) user() bool   { return a.active() && *a.MayOpen }
func (a suiteStanding) admin() bool  { return a.active() && *a.OrgAdmin }

// standingQuestion is one question about a person; done closes with its answer.
type standingQuestion struct {
	asked  time.Time
	done   chan struct{}
	answer suiteStanding
	err    error
}

// suiteStandingCache is keyed by release, organisation and subject.
type suiteStandingCache struct {
	mu sync.Mutex
	m  map[string]*standingQuestion
}

// userStanding is KyIdentity's answer about the person and when it was asked. Callers at the same time
// share one question, and a yes serves for suiteStandingTTL. A no serves only those who waited for it:
// it ends a release for good, so an old one must not meet a release opened since. For the same reason
// two releases never share a question, not even one still under way.
func (s *Server) userStanding(ctx context.Context, release, org, sub string) (suiteStanding, time.Time, error) {
	c, key := &s.standings, release+"\x00"+org+"\x00"+sub
	c.mu.Lock()
	now := s.now()
	q := c.m[key]
	if q == nil || now.Sub(q.asked) >= suiteStandingTTL {
		if c.m == nil {
			c.m = make(map[string]*standingQuestion)
		}
		for k, old := range c.m {
			if now.Sub(old.asked) >= suiteStandingTTL {
				delete(c.m, k)
			}
		}
		q = &standingQuestion{asked: now, done: make(chan struct{})}
		c.m[key] = q
		go func() {
			q.answer, q.err = s.askStanding(context.WithoutCancel(ctx), org, sub)
			if q.err != nil || !q.answer.user() {
				c.mu.Lock()
				if c.m[key] == q {
					delete(c.m, key)
				}
				c.mu.Unlock()
			}
			close(q.done)
		}()
	}
	c.mu.Unlock()
	select {
	case <-q.done:
		return q.answer, q.asked, q.err
	case <-ctx.Done():
		return suiteStanding{}, q.asked, ctx.Err()
	}
}

// askStanding asks KyIdentity, always.
func (s *Server) askStanding(ctx context.Context, org, sub string) (suiteStanding, error) {
	dir, ok := s.suiteClient()
	if !ok || org == "" || sub == "" {
		return suiteStanding{}, errStanding
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	raw, err := suiteGet(ctx, dir, "standing", url.Values{"org": {org}, "sub": {sub}}, 4<<10)
	if err != nil {
		return suiteStanding{}, err
	}
	var a suiteStanding
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&a) != nil || dec.Decode(new(any)) != io.EOF || !a.complete() {
		return suiteStanding{}, errStanding
	}
	return a, nil
}

// suiteGet reads one of KyIdentity's suite routes that suitedir v0.13.1 has no method for, by its
// issuer and no-redirect rules. Its errors name neither the secret nor the query.
func suiteGet(ctx context.Context, dir suitedir.Client, route string, query url.Values, limit int64) ([]byte, error) {
	base, err := url.Parse(dir.Issuer)
	if err != nil || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return nil, errors.New("KyIdentity's address is not usable")
	}
	ip, _ := netip.ParseAddr(base.Hostname())
	if base.Scheme != "https" && !(base.Scheme == "http" && ip.IsLoopback()) {
		return nil, errors.New("KyIdentity's address is not https")
	}
	u := base.JoinPath("api", "suite", route)
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errors.New("KyIdentity's address is not usable")
	}
	req.SetBasicAuth(dir.ClientID, dir.ClientSecret)
	req.Header.Set("Accept", "application/json")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the URL holds the query
		}
		return nil, fmt.Errorf("suite %s: %w", route, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("suite %s: status %d", route, resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && int64(len(raw)) > limit {
		err = errors.New("answer too large")
	}
	if err != nil {
		return nil, fmt.Errorf("suite %s: %w", route, err)
	}
	return raw, nil
}
