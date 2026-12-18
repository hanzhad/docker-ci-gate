package config

import (
	"strings"
	"testing"
)

func TestConfigForgeBackwardCompatibility(t *testing.T) {
	raw := []byte("host_tag: runner-box\nrepos:\n  - acme/widget\n")
	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse() without forge section failed: %v", err)
	}
	if len(cfg.Forge) != 0 {
		t.Fatalf("Forge map = %v, want empty", cfg.Forge)
	}

	var decoded struct {
		AppID int64 `yaml:"app_id"`
	}
	found, err := cfg.DecodeForgeConfig("acme", &decoded)
	if err != nil {
		t.Fatalf("DecodeForgeConfig() error = %v, want nil", err)
	}
	if found {
		t.Fatal("DecodeForgeConfig() found = true, want false when forge section omitted")
	}
}

func TestConfigDecodeForgeConfig(t *testing.T) {
	type sampleProviderConfig struct {
		AppID         int64            `yaml:"app_id"`
		AuthMode      string           `yaml:"auth_mode,omitempty"`
		Installations map[string]int64 `yaml:"installations,omitempty"`
	}

	t.Run("decodes provider config case-insensitively", func(t *testing.T) {
		raw := []byte(`
repos:
  - acme/widget
forge:
  acme:
    app_id: 4242
    auth_mode: app
    installations:
      acme: 9001
  empty_provider: null
`)
		cfg, err := Parse(raw)
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}

		var got sampleProviderConfig
		found, err := cfg.DecodeForgeConfig("ACME", &got)
		if err != nil {
			t.Fatalf("DecodeForgeConfig() error = %v", err)
		}
		if !found {
			t.Fatal("DecodeForgeConfig() found = false, want true")
		}
		if got.AppID != 4242 || got.AuthMode != "app" || got.Installations["acme"] != 9001 {
			t.Fatalf("decoded config = %+v, want app_id=4242 auth_mode=app installations[acme]=9001", got)
		}

		var missing sampleProviderConfig
		found, err = cfg.DecodeForgeConfig("other", &missing)
		if err != nil || found {
			t.Fatalf("DecodeForgeConfig(other) = (%v, %v), want (false, nil)", found, err)
		}

		found, err = cfg.DecodeForgeConfig("empty_provider", &missing)
		if err != nil || found {
			t.Fatalf("DecodeForgeConfig(empty_provider) = (%v, %v), want (false, nil)", found, err)
		}
	})

	t.Run("rejects unknown fields in provider config", func(t *testing.T) {
		raw := []byte(`
forge:
  acme:
    app_id: 4242
    unknown_field: true
`)
		cfg, err := Parse(raw)
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}

		var got sampleProviderConfig
		found, err := cfg.DecodeForgeConfig("acme", &got)
		if !found {
			t.Fatal("DecodeForgeConfig() found = false, want true")
		}
		if err == nil || !strings.Contains(err.Error(), "unknown_field") {
			t.Fatalf("DecodeForgeConfig() error = %v, want unknown_field error", err)
		}
	})

	t.Run("rejects nil target", func(t *testing.T) {
		raw := []byte("forge:\n  acme:\n    app_id: 1\n")
		cfg, err := Parse(raw)
		if err != nil {
			t.Fatalf("Parse() error = %v", err)
		}
		if _, err := cfg.DecodeForgeConfig("acme", nil); err == nil {
			t.Fatal("DecodeForgeConfig(nil) error = nil, want non-nil")
		}
	})

	t.Run("rejects duplicate case-insensitive forge provider keys", func(t *testing.T) {
		raw := []byte(`
forge:
  acme:
    app_id: 1
  ACME:
    app_id: 2
`)
		if _, err := Parse(raw); err == nil {
			t.Fatal("Parse() with case-insensitive duplicate forge keys succeeded, want error")
		}
	})
}
