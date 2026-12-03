package config

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

func FuzzParseCells(f *testing.F) {
	validSlug := regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
	for _, seed := range []string{"hel1", "hel1, fsn1", "", "hel1,hel1", "HEL1", "hel1,,fsn1"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 4096 {
			return
		}
		cells, err := ParseCells(raw)
		if err != nil {
			return
		}
		if len(cells) == 0 || len(cells) > MaxCells || !slices.IsSorted(cells) {
			t.Fatalf("invalid cell list: %q", cells)
		}
		if len(slices.Compact(slices.Clone(cells))) != len(cells) {
			t.Fatalf("duplicate cells: %q", cells)
		}
		for _, cell := range cells {
			if !validSlug.MatchString(cell) {
				t.Fatalf("invalid cell slug: %q", cell)
			}
		}
		again, err := ParseCells(strings.Join(cells, ","))
		if err != nil || !slices.Equal(cells, again) {
			t.Fatalf("canonical cells do not round-trip: %q, %v", cells, err)
		}
	})
}

func FuzzParseTrustedProxies(f *testing.F) {
	for _, seed := range []string{"", "192.0.2.1", "192.0.2.0/24,2001:db8::/64", "::ffff:192.0.2.1", "0.0.0.0/0", "invalid"} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		if len(raw) > 4096 {
			return
		}
		prefixes, err := ParseTrustedProxies(raw)
		if err != nil {
			return
		}
		canonical := make([]string, len(prefixes))
		for i, prefix := range prefixes {
			if !prefix.IsValid() || prefix.Bits() == 0 || prefix != prefix.Masked() || prefix.Addr().Is4In6() {
				t.Fatalf("invalid trusted proxy prefix: %v", prefix)
			}
			canonical[i] = prefix.String()
		}
		again, err := ParseTrustedProxies(strings.Join(canonical, ","))
		if err != nil || !slices.Equal(prefixes, again) {
			t.Fatalf("canonical proxies do not round-trip: %v, %v", prefixes, err)
		}
	})
}
