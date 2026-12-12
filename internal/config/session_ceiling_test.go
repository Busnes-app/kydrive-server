package config

import (
	"testing"
	"time"
)

func TestSingleTenantSessionTTLDefaultUnchanged(t *testing.T) {
	SingleTenantOnly(t)
	t.Setenv("KY_DATA_DIR", t.TempDir())
	t.Setenv("KY_ENV", "development")
	t.Setenv("KYDRIVE_TENANCY", "single")
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Security.SessionTTL != 7*24*time.Hour {
		t.Fatalf("single-tenant SessionTTL = %v, want 7d", cfg.Security.SessionTTL)
	}
}

func TestMultiTenantSessionTTLDefaultCappedAt24h(t *testing.T) {
	if !multiTenantBuild {
		t.Skip("multi-tenant startup is gated in release builds")
	}
	issuer := "https://id.example.test"
	if hostedBuild {
		issuer = "https://id.krotri.app"
	}
	setMultiEnv(t, issuer)
	cfg, err := LoadFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Security.SessionTTL != 24*time.Hour {
		t.Fatalf("multi-tenant SessionTTL = %v, want 24h", cfg.Security.SessionTTL)
	}
}
