package config

import (
	"strings"
	"testing"
)

func TestAndroidAssetLinks(t *testing.T) {
	const statement = `{"relation":["delegate_permission/common.handle_all_urls"],"target":{"namespace":"android_app"}}`
	t.Run("single", func(t *testing.T) {
		SingleTenantOnly(t)
		t.Setenv("KY_DATA_DIR", t.TempDir())
		if cfg, err := LoadFromEnv(); err != nil || cfg.Server.AndroidAssetLinks != "" {
			t.Fatalf("not off by default: %v", err)
		}
		t.Setenv("KY_ANDROID_ASSETLINKS_JSON", "["+statement+"]")
		if _, err := LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KYDRIVE_TENANCY=multi") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("hosted", func(t *testing.T) {
		if !multiTenantBuild {
			t.Skip("needs a build that has multi mode")
		}
		issuer := "https://id.krotri.app"
		if !hostedBuild {
			issuer = "https://id.e2e.test"
		}
		setMultiEnv(t, issuer)
		t.Setenv("KY_ANDROID_ASSETLINKS_JSON", " ["+statement+"]\n")
		cfg, err := LoadFromEnv()
		if err != nil || cfg.Server.AndroidAssetLinks != "["+statement+"]" {
			t.Fatalf("got %v", err)
		}
		for _, bad := range []string{"{}", "[]", "[null]", "nonsense", statement, `[{"relation":[],"target":{"a":1}}]`, `[{"relation":[" "],"target":{"a":1}}]`, `[{"relation":["a"]}]`, "[" + statement + "] x"} {
			t.Setenv("KY_ANDROID_ASSETLINKS_JSON", bad)
			if _, err := LoadFromEnv(); err == nil || !strings.Contains(err.Error(), "KY_ANDROID_ASSETLINKS_JSON") {
				t.Errorf("%s: %v", bad, err)
			}
		}
	})
}
