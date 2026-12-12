package config

import (
	"path/filepath"
	"testing"
)

func TestResolvePathsFromDefaultsAndOverrides(t *testing.T) {
	emptyEnv := func(string) string { return "" }
	p := ResolvePathsFrom("/home/user", emptyEnv)
	if p.ConfigFile != filepath.Join("/home/user", ".config", "ci-gate", "config.yaml") {
		t.Fatalf("unexpected default ConfigFile: %s", p.ConfigFile)
	}
	if p.APITokenFile != filepath.Join("/home/user", ".local", "state", "ci-gate", "api.token") {
		t.Fatalf("unexpected default APITokenFile: %s", p.APITokenFile)
	}

	customEnv := func(k string) string {
		switch k {
		case "XDG_CONFIG_HOME":
			return "/tmp/cfg"
		case "XDG_STATE_HOME":
			return "/tmp/state"
		case "CI_GATE_CONFIG":
			return "/tmp/custom.yaml"
		default:
			return ""
		}
	}
	p2 := ResolvePathsFrom("/home/user", customEnv)
	if p2.ConfigDir != filepath.Join("/tmp/cfg", "ci-gate") {
		t.Fatalf("unexpected ConfigDir: %s", p2.ConfigDir)
	}
	if p2.ConfigFile != "/tmp/custom.yaml" {
		t.Fatalf("unexpected CI_GATE_CONFIG override: %s", p2.ConfigFile)
	}
	if p2.APITokenFile != filepath.Join("/tmp/state", "ci-gate", "api.token") {
		t.Fatalf("unexpected APITokenFile: %s", p2.APITokenFile)
	}
}

func TestParseAppliesBuiltInAliasesAndDefaults(t *testing.T) {
	raw := []byte(`
repos:
  - example/app
slots:
  little:
    count: 1
  big:
    count: 1
  mega:
    count: 0
`)
	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if cfg.LabelAliases["local-docker-light"] != ClassLittle {
		t.Fatalf("missing local-docker-light alias")
	}
	if cfg.LabelAliases["local-docker"] != ClassBig {
		t.Fatalf("missing local-docker alias")
	}
	if cfg.LabelAliases["local-docker-mega"] != ClassMega {
		t.Fatalf("missing local-docker-mega alias")
	}
	if cfg.RegistryCacheCapGB != 5 {
		t.Fatalf("expected RegistryCacheCapGB=5, got %d", cfg.RegistryCacheCapGB)
	}
	labels := cfg.NodeLabels()
	if _, ok := labels[ClassMega]; ok {
		t.Fatalf("mega must be omitted from NodeLabels when slots.mega.count == 0")
	}
	if _, ok := labels["local-docker-mega"]; ok {
		t.Fatalf("local-docker-mega must be omitted when slots.mega.count == 0")
	}
	if _, ok := labels["local-docker"]; !ok {
		t.Fatalf("local-docker must be present in NodeLabels")
	}
}

func TestValidateRejectsZeroBigSlots(t *testing.T) {
	cfg := Default()
	cfg.Slots.Big.Count = 0
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected error when slots.big.count == 0")
	}
}

func TestValidateRejectsInvalidAliasTarget(t *testing.T) {
	cfg := Default()
	cfg.LabelAliases["custom"] = "huge"
	if err := cfg.Validate(); err == nil {
		t.Fatalf("expected error for unknown alias target")
	}
}

func TestNodeLabelsIncludesLittleWhenBigSteals(t *testing.T) {
	cfg := Default()
	cfg.Slots.Little.Count = 0
	cfg.Slots.Big.Count = 1
	labels := cfg.NodeLabels()
	if _, ok := labels[ClassLittle]; !ok {
		t.Fatalf("little should be enabled when big slots can steal it")
	}
	if _, ok := labels["local-docker-light"]; !ok {
		t.Fatalf("local-docker-light should be enabled when big slots can steal little")
	}
}
