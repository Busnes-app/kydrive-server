package config

import (
	"fmt"
	"regexp"
	"strings"
)

const ssoEmailDomainsEnv = "KYDRIVE_SSO_EMAIL_DOMAINS"

var domainLabel = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

func parseSSOEmailDomains(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	var domains []string
	for label := range strings.SplitSeq(raw, ",") {
		domain := strings.TrimSpace(label)
		if !validEmailDomain(domain) {
			return "", fmt.Errorf("%s must list exact ASCII DNS names (use A-labels for IDNs)", ssoEmailDomainsEnv)
		}
		domains = append(domains, strings.ToLower(domain))
	}
	return strings.Join(domains, ","), nil
}

func validEmailDomain(domain string) bool {
	if len(domain) > 253 {
		return false
	}
	for label := range strings.SplitSeq(domain, ".") {
		if !domainLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func (c SSOConfig) Configured() bool {
	return c.Enabled && c.KySignOnIssuer != "" && c.KySignOnClientID != ""
}
