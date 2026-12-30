package api

import (
	"context"
	"encoding/json"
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

func readSuiteDomains(ctx context.Context, dir suitedir.Client) []string {
	raw, err := suiteGet(ctx, dir, "email-domains", nil, 16<<10) // 50 DNS names of at most 253 bytes, plus JSON framing
	var answer struct {
		Domains []string `json:"domains"`
	}
	if err != nil || json.Unmarshal(raw, &answer) != nil || len(answer.Domains) > 50 {
		return nil
	}
	return slices.DeleteFunc(answer.Domains, func(domain string) bool {
		return ssoroute.Decide("a@"+domain, []string{domain}) != ssoroute.SSO
	})
}
