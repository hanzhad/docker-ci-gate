package config_test

import (
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

func expectedRuntimeArchLabel() (string, bool) {
	switch runtime.GOARCH {
	case "amd64":
		return "X64", true
	case "arm64":
		return "ARM64", true
	default:
		return "", false
	}
}

func TestConfigAcceptanceClaimDelaySeconds(t *testing.T) {
	def := config.DefaultConfig()
	if def.ClaimDelaySeconds != 0 {
		t.Fatalf("DefaultConfig().ClaimDelaySeconds = %d, want 0", def.ClaimDelaySeconds)
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() error = %v", err)
	}

	t.Run("omitted and valid claim_delay_seconds via Parse and Load", func(t *testing.T) {
		cases := []struct {
			name string
			yaml string
			want int
		}{
			{name: "omitted defaults to zero", yaml: "host_tag: vps\n", want: 0},
			{name: "explicit zero", yaml: "claim_delay_seconds: 0\n", want: 0},
			{name: "positive delay", yaml: "claim_delay_seconds: 45\n", want: 45},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				parsed, err := config.Parse([]byte(tc.yaml))
				if err != nil {
					t.Fatalf("Parse() error = %v", err)
				}
				if parsed.ClaimDelaySeconds != tc.want {
					t.Fatalf("Parse().ClaimDelaySeconds = %d, want %d", parsed.ClaimDelaySeconds, tc.want)
				}

				path := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, []byte(tc.yaml), 0o600); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
				loaded, err := config.Load(path)
				if err != nil {
					t.Fatalf("Load() error = %v", err)
				}
				if loaded.ClaimDelaySeconds != tc.want {
					t.Fatalf("Load().ClaimDelaySeconds = %d, want %d", loaded.ClaimDelaySeconds, tc.want)
				}
			})
		}
	})

	t.Run("negative claim_delay_seconds rejected", func(t *testing.T) {
		if _, err := config.Parse([]byte("claim_delay_seconds: -1\n")); err == nil || !strings.Contains(err.Error(), "claim_delay_seconds must be >= 0") {
			t.Fatalf("Parse(-1) error = %v, want claim_delay_seconds >= 0 error", err)
		}

		path := filepath.Join(t.TempDir(), "bad.yaml")
		if err := os.WriteFile(path, []byte("claim_delay_seconds: -3\n"), 0o600); err != nil {
			t.Fatalf("WriteFile() error = %v", err)
		}
		if _, err := config.Load(path); err == nil || !strings.Contains(err.Error(), "claim_delay_seconds must be >= 0") {
			t.Fatalf("Load(-3) error = %v, want claim_delay_seconds >= 0 error", err)
		}

		cfg := config.DefaultConfig()
		cfg.ClaimDelaySeconds = -10
		if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "claim_delay_seconds must be >= 0") {
			t.Fatalf("Validate(-10) error = %v, want claim_delay_seconds >= 0 error", err)
		}
	})
}

func TestConfigAcceptanceNodeLabelsAndResolveLabel(t *testing.T) {
	// Verify default NodeLabels includes OS, runtime architecture, and enabled slots.
	defLabels := config.DefaultConfig().NodeLabels()
	wantBase := []string{"self-hosted", "Linux"}
	if arch, ok := expectedRuntimeArchLabel(); ok {
		wantBase = append(wantBase, arch)
	}
	wantDef := append(slices.Clone(wantBase), "little", "big")
	if !slices.Equal(defLabels, wantDef) {
		t.Fatalf("DefaultConfig().NodeLabels() = %v, want %v", defLabels, wantDef)
	}

	// Verify Load publishes host_tag, enabled slots, and sorted active aliases.
	yamlCfg := `
host_tag: " PC-01 "
slots:
  little:
    count: 1
  big:
    count: 2
  mega:
    count: 1
label_aliases:
  zeta-fast: big
  alpha-small: little
`
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	loaded, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	wantLoaded := append(slices.Clone(wantBase), "little", "big", "mega", "PC-01", "alpha-small", "zeta-fast")
	if got := loaded.NodeLabels(); !slices.Equal(got, wantLoaded) {
		t.Fatalf("loaded.NodeLabels() = %v, want %v", got, wantLoaded)
	}

	// Verify disabled slot aliases are omitted while unvalidated structs stay safe.
	unvalidated := config.DefaultConfig()
	unvalidated.HostTag = "mega"
	unvalidated.LabelAliases = map[string]config.SlotClass{
		"   ":           config.SlotBig,
		"X64":           config.SlotBig,
		"ubuntu-latest": config.SlotLittle,
		"mega-alias":    config.SlotMega,
		"fast":          config.SlotBig,
	}
	wantSafe := append(slices.Clone(wantBase), "little", "big", "fast")
	if got := unvalidated.NodeLabels(); !slices.Equal(got, wantSafe) {
		t.Fatalf("unvalidated.NodeLabels() = %v, want %v", got, wantSafe)
	}

	// Verify exact-case ResolveLabel behavior on public API.
	resolveCases := []struct {
		label  string
		want   config.SlotClass
		wantOK bool
	}{
		{label: "little", want: config.SlotLittle, wantOK: true},
		{label: "big", want: config.SlotBig, wantOK: true},
		{label: "mega", want: config.SlotMega, wantOK: true},
		{label: "alpha-small", want: config.SlotLittle, wantOK: true},
		{label: "zeta-fast", want: config.SlotBig, wantOK: true},
		{label: "Big", want: "", wantOK: false},
		{label: "Alpha-Small", want: "", wantOK: false},
		{label: "PC-01", want: "", wantOK: false},
		{label: "unknown", want: "", wantOK: false},
	}
	for _, tc := range resolveCases {
		got, ok := loaded.ResolveLabel(tc.label)
		if got != tc.want || ok != tc.wantOK {
			t.Fatalf("ResolveLabel(%q) = (%q, %v), want (%q, %v)", tc.label, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestConfigAcceptanceHostTagAndAliasValidation(t *testing.T) {
	for _, tag := range []string{"", "  ", "vps", "pc", "mac-studio"} {
		cfg := config.DefaultConfig()
		cfg.HostTag = tag
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate(HostTag=%q) error = %v", tag, err)
		}
	}

	reservedTags := []string{
		"self-hosted", "SELF-HOSTED", "Linux", " linux ", "macos", "macOS", "windows", "Windows", " macos ", " windows ", "x64", "X64",
		"arm64", "ARM64", "little", "BIG", "mega",
		"ubuntu-latest", "macos-latest", "windows-latest",
	}
	for _, badTag := range reservedTags {
		t.Run("reserved_host_tag_"+strings.TrimSpace(badTag), func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.HostTag = badTag
			if err := cfg.Validate(); err == nil {
				t.Fatalf("Validate(HostTag=%q) = nil, want error", badTag)
			}
			if _, err := config.Parse([]byte("host_tag: " + badTag + "\n")); err == nil {
				t.Fatalf("Parse(host_tag: %q) = nil, want error", badTag)
			}
		})
	}

	invalidAliases := []struct {
		name    string
		hostTag string
		aliases map[string]config.SlotClass
	}{
		{name: "empty key", aliases: map[string]config.SlotClass{"": config.SlotBig}},
		{name: "whitespace key", aliases: map[string]config.SlotClass{" \t ": config.SlotBig}},
		{name: "reserved label linux", aliases: map[string]config.SlotClass{"linux": config.SlotBig}},
		{name: "reserved label macos", aliases: map[string]config.SlotClass{"macos": config.SlotBig}},
		{name: "reserved label macOS", aliases: map[string]config.SlotClass{"macOS": config.SlotLittle}},
		{name: "reserved label windows", aliases: map[string]config.SlotClass{"windows": config.SlotBig}},
		{name: "reserved label Windows", aliases: map[string]config.SlotClass{"Windows": config.SlotLittle}},
		{name: "reserved label arm64", aliases: map[string]config.SlotClass{"arm64": config.SlotBig}},
		{name: "reserved label macos-latest", aliases: map[string]config.SlotClass{"macos-latest": config.SlotLittle}},
		{name: "reserved label big", aliases: map[string]config.SlotClass{"Big": config.SlotBig}},
		{name: "collides with host_tag case-insensitively", hostTag: "VPS", aliases: map[string]config.SlotClass{" vps ": config.SlotBig}},
		{name: "case-insensitive duplicate aliases", aliases: map[string]config.SlotClass{"Fast": config.SlotBig, "fast": config.SlotLittle}},
		{name: "unknown slot target", aliases: map[string]config.SlotClass{"custom": config.SlotClass("xl")}},
	}
	for _, tc := range invalidAliases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig()
			cfg.HostTag = tc.hostTag
			cfg.LabelAliases = tc.aliases
			if err := cfg.Validate(); err == nil {
				t.Fatalf("Validate() = nil for %s, want error", tc.name)
			}
		})
	}

	// Verify Parse rejects duplicate case-insensitive YAML alias keys.
	dupYAML := "label_aliases:\n  Fast: big\n  fast: little\n"
	if _, err := config.Parse([]byte(dupYAML)); err == nil {
		t.Fatal("Parse(duplicate case-insensitive alias) = nil, want error")
	}

	// Verify Parse rejects reserved macos/windows keys in label_aliases.
	for _, reservedAlias := range []string{"macos", "macOS", "windows", "Windows"} {
		if _, err := config.Parse([]byte("label_aliases:\n  " + reservedAlias + ": big\n")); err == nil {
			t.Fatalf("Parse(label_aliases.%s) = nil, want reserved label error", reservedAlias)
		}
	}
}

func TestConfigAcceptanceVMNodeLabelsAndContainerPreservation(t *testing.T) {
	profiles := []struct {
		profile      config.RuntimeProfile
		wantOS       string
		forbiddenOSs []string
	}{
		{profile: config.RuntimeTart, wantOS: "macOS", forbiddenOSs: []string{"Linux", "Windows"}},
		{profile: config.RuntimeQEMU, wantOS: "Windows", forbiddenOSs: []string{"Linux", "macOS"}},
		{profile: config.RuntimeHyperV, wantOS: "Windows", forbiddenOSs: []string{"Linux", "macOS"}},
		{profile: config.RuntimeKataDragonball, wantOS: "Linux", forbiddenOSs: []string{"macOS", "Windows"}},
		{profile: config.RuntimeKataVZ, wantOS: "Linux", forbiddenOSs: []string{"macOS", "Windows"}},
		{profile: config.RuntimeSysbox, wantOS: "Linux", forbiddenOSs: []string{"macOS", "Windows"}},
	}

	for _, tc := range profiles {
		t.Run(string(tc.profile), func(t *testing.T) {
			yamlCfg := "runtime_profile: " + string(tc.profile) + "\n" +
				"host_tag: \" node-01 \"\n" +
				"slots:\n" +
				"  little:\n    count: 1\n" +
				"  big:\n    count: 2\n" +
				"  mega:\n    count: 1\n" +
				"label_aliases:\n" +
				"  zeta-big: big\n" +
				"  alpha-small: little\n"

			parsed, err := config.Parse([]byte(yamlCfg))
			if err != nil {
				t.Fatalf("Parse() error = %v", err)
			}
			cfgPath := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(cfgPath, []byte(yamlCfg), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
			loaded, err := config.Load(cfgPath)
			if err != nil {
				t.Fatalf("Load() error = %v", err)
			}

			want := []string{"self-hosted", tc.wantOS}
			if arch, ok := expectedRuntimeArchLabel(); ok {
				want = append(want, arch)
			}
			want = append(want, "little", "big", "mega", "node-01", "alpha-small", "zeta-big")

			for _, cfg := range []config.Config{parsed, loaded} {
				got := cfg.NodeLabels()
				if !slices.Equal(got, want) {
					t.Fatalf("%s NodeLabels() = %v, want %v", tc.profile, got, want)
				}
				for _, forbidden := range tc.forbiddenOSs {
					if slices.Contains(got, forbidden) {
						t.Fatalf("%s NodeLabels() unexpectedly contains %q: %v", tc.profile, forbidden, got)
					}
				}
			}

			// Unvalidated struct must still strip reserved OS labels in host_tag and label_aliases.
			unvalidated := config.DefaultConfig()
			unvalidated.RuntimeProfile = tc.profile
			unvalidated.HostTag = "Windows"
			unvalidated.LabelAliases = map[string]config.SlotClass{
				"macOS": config.SlotBig,
				"fast":  config.SlotBig,
			}
			gotUnvalidated := unvalidated.NodeLabels()
			wantUnvalidated := []string{"self-hosted", tc.wantOS}
			if arch, ok := expectedRuntimeArchLabel(); ok {
				wantUnvalidated = append(wantUnvalidated, arch)
			}
			wantUnvalidated = append(wantUnvalidated, "little", "big", "fast")
			if !slices.Equal(gotUnvalidated, wantUnvalidated) {
				t.Fatalf("%s unvalidated NodeLabels() = %v, want %v", tc.profile, gotUnvalidated, wantUnvalidated)
			}
		})
	}
}

func TestConfigAcceptanceCacheMaxGB(t *testing.T) {
	def := config.DefaultConfig()
	if config.DefaultCacheMaxGB != 20 || def.CacheMaxGB != 20 {
		t.Fatalf("DefaultCacheMaxGB=%d DefaultConfig().CacheMaxGB=%d, want 20", config.DefaultCacheMaxGB, def.CacheMaxGB)
	}
	if def.CacheMaxBytes() != int64(20)<<30 {
		t.Fatalf("DefaultConfig().CacheMaxBytes() = %d, want %d", def.CacheMaxBytes(), int64(20)<<30)
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() error = %v", err)
	}

	maxAllowed := int(math.MaxInt64 >> 30)
	t.Run("omitted and valid cache_max_gb via Parse and Load", func(t *testing.T) {
		cases := []struct {
			name string
			yaml string
			want int
		}{
			{name: "omitted defaults to 20", yaml: "host_tag: vps\n", want: 20},
			{name: "minimum valid 1", yaml: "cache_max_gb: 1\n", want: 1},
			{name: "custom 64", yaml: "cache_max_gb: 64\n", want: 64},
			{name: "max non-overflowing", yaml: "cache_max_gb: " + strconv.Itoa(maxAllowed) + "\n", want: maxAllowed},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				parsed, err := config.Parse([]byte(tc.yaml))
				if err != nil {
					t.Fatalf("Parse() error = %v", err)
				}
				if parsed.CacheMaxGB != tc.want || parsed.CacheMaxBytes() != int64(tc.want)<<30 {
					t.Fatalf("Parse() CacheMaxGB=%d bytes=%d, want %d", parsed.CacheMaxGB, parsed.CacheMaxBytes(), tc.want)
				}

				path := filepath.Join(t.TempDir(), "config.yaml")
				if err := os.WriteFile(path, []byte(tc.yaml), 0o600); err != nil {
					t.Fatalf("WriteFile() error = %v", err)
				}
				loaded, err := config.Load(path)
				if err != nil {
					t.Fatalf("Load() error = %v", err)
				}
				if loaded.CacheMaxGB != tc.want || loaded.CacheMaxBytes() != int64(tc.want)<<30 {
					t.Fatalf("Load() CacheMaxGB=%d bytes=%d, want %d", loaded.CacheMaxGB, loaded.CacheMaxBytes(), tc.want)
				}
			})
		}
	})

	t.Run("invalid cache_max_gb and legacy cache_mode keys rejected", func(t *testing.T) {
		for _, bad := range []int{0, -1, maxAllowed + 1} {
			raw := "cache_max_gb: " + strconv.Itoa(bad) + "\n"
			if _, err := config.Parse([]byte(raw)); err == nil {
				t.Fatalf("Parse(%d) = nil, want error", bad)
			}
			path := filepath.Join(t.TempDir(), "bad.yaml")
			if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
			if _, err := config.Load(path); err == nil {
				t.Fatalf("Load(%d) = nil, want error", bad)
			}
			cfg := config.DefaultConfig()
			cfg.CacheMaxGB = bad
			if err := cfg.Validate(); err == nil {
				t.Fatalf("Validate(%d) = nil, want error", bad)
			}
		}

		for _, legacy := range []string{
			"cache_mode: shared\n",
			"repo_cache_modes:\n  hanzhad/self-hosted-ci-runners: isolated\n",
		} {
			if _, err := config.Parse([]byte(legacy)); err == nil {
				t.Fatalf("Parse(%q) = nil, want unknown-field error", legacy)
			}
			path := filepath.Join(t.TempDir(), "legacy.yaml")
			if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
				t.Fatalf("WriteFile() error = %v", err)
			}
			if _, err := config.Load(path); err == nil {
				t.Fatalf("Load(%q) = nil, want unknown-field error", legacy)
			}
		}
	})
}
