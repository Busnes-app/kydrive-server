package drive

import (
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"github.com/Busnes-app/ky-primitives/hybridsig"
)

func TestLRUEvictionWithoutFullWipe(t *testing.T) {
	t.Parallel()
	var c lruCache[string, int]
	const cap = 8
	for i := range cap {
		c.put(fmt.Sprintf("k-%d", i), i, cap)
	}
	// Touch k-0 so k-1 becomes the least recently used entry.
	if v, ok := c.get("k-0"); !ok || v != 0 {
		t.Fatalf("get k-0 = (%d, %v), want (0, true)", v, ok)
	}
	// Adding one more entry must evict ONLY k-1, keeping all other 7 entries intact.
	c.put("k-new", 99, cap)
	if c.len() != cap {
		t.Fatalf("len = %d, want %d", c.len(), cap)
	}
	if _, ok := c.get("k-1"); ok {
		t.Fatal("k-1 was not evicted as LRU")
	}
	for _, k := range []string{"k-0", "k-2", "k-3", "k-4", "k-5", "k-6", "k-7", "k-new"} {
		if _, ok := c.get(k); !ok {
			t.Fatalf("expected %s to remain cached after single LRU eviction", k)
		}
	}
}

func TestOrgKeysLRUEvictionAndExpiry(t *testing.T) {
	t.Parallel()
	var okCache orgKeys
	future := time.Now().Add(time.Minute)
	// Insert more than old cap (4096) and verify all remain cached up to orgKeyCap (16384).
	for i := range 5000 {
		okCache.put(fmt.Sprintf("org-%05d", i), dataKey{until: future})
	}
	if got := okCache.cache.len(); got != 5000 {
		t.Fatalf("cached org keys = %d, want 5000 (no wipe at 4096)", got)
	}
	if _, ok := okCache.get("org-00000"); !ok {
		t.Fatal("org-00000 missing after 5000 inserts")
	}
	// Expired entry is dropped on read without disturbing live entries.
	okCache.put("org-expired", dataKey{until: time.Now().Add(-time.Second)})
	if _, ok := okCache.get("org-expired"); ok {
		t.Fatal("expired org key returned")
	}
	if _, ok := okCache.get("org-04999"); !ok {
		t.Fatal("live org key dropped after expired read")
	}
}

func BenchmarkDeviceKeyCache(b *testing.B) {
	priv, err := hybridsig.Generate()
	if err != nil {
		b.Fatal(err)
	}
	raw := priv.Public().Bytes()
	encoded := base64.StdEncoding.EncodeToString(raw)

	b.Run("UncachedParse", func(b *testing.B) {
		for b.Loop() {
			dec, err := base64.StdEncoding.DecodeString(encoded)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := ParseDeviceKey(dec); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("CachedLRU", func(b *testing.B) {
		var s Store
		if _, err := s.cachedDeviceKey("dev-1", encoded); err != nil {
			b.Fatal(err)
		}
		b.ResetTimer()
		for b.Loop() {
			if _, err := s.cachedDeviceKey("dev-1", encoded); err != nil {
				b.Fatal(err)
			}
		}
	})
}
