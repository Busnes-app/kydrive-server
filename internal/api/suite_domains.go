package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/ky-primitives/ssoroute"
	"github.com/Busnes-app/ky-primitives/suitedir"
)

type suiteDomainCache struct {
	mu    sync.Mutex
	list  []string
	until time.Time
}

func (s *Server) signInDomains(ctx context.Context) []string {
	if override := s.config.SSO.EmailDomains; override != "" {
		return strings.Split(override, ",")
	}
	dir, ok := s.suiteClient()
	if !ok {
		return nil
	}
	c := &s.suiteDomains
	c.mu.Lock()
	defer c.mu.Unlock()
	if !s.now().Before(c.until) {
		// Unauthenticated callers share one bounded refresh; a disconnect must not poison it.
		read, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		c.list = readSuiteDomains(read, dir)
		c.until = s.now().Add(10 * time.Second)
	}
	return c.list
}

// suitedir v0.13.1 has no email-domains method; match its issuer and no-redirect rules.
func readSuiteDomains(ctx context.Context, dir suitedir.Client) []string {
	base, err := url.Parse(dir.Issuer)
	if err != nil || base.Hostname() == "" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return nil
	}
	ip, _ := netip.ParseAddr(base.Hostname())
	if base.Scheme != "https" && !(base.Scheme == "http" && ip.IsLoopback()) {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.JoinPath("api", "suite", "email-domains").String(), nil)
	if err != nil {
		return nil
	}
	req.SetBasicAuth(dir.ClientID, dir.ClientSecret)
	req.Header.Set("Accept", "application/json")
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	const limit = 16 << 10 // 50 DNS names of at most 253 bytes, plus JSON framing.
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	var answer struct {
		Domains []string `json:"domains"`
	}
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &answer) != nil || len(answer.Domains) > 50 {
		return nil
	}
	return slices.DeleteFunc(answer.Domains, func(domain string) bool {
		return ssoroute.Decide("a@"+domain, []string{domain}) != ssoroute.SSO
	})
}
