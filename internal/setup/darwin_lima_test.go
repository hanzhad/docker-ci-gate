package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"gopkg.in/yaml.v3"
)

type limaProvisionStep struct {
	Mode   string `yaml:"mode"`
	Script string `yaml:"script"`
}

type limaPortForward struct {
	GuestIP   string `yaml:"guestIP"`
	GuestPort int    `yaml:"guestPort"`
	HostIP    string `yaml:"hostIP"`
	HostPort  int    `yaml:"hostPort"`
}

type limaTemplate struct {
	VMType               string              `yaml:"vmType"`
	Arch                 string              `yaml:"arch"`
	NestedVirtualization bool                `yaml:"nestedVirtualization"`
	Mounts               []any               `yaml:"mounts"`
	PortForwards         []limaPortForward   `yaml:"portForwards"`
	Provision            []limaProvisionStep `yaml:"provision"`
}

func TestLimaTemplatesValidAndZeroHostMounts(t *testing.T) {
	cases := []struct {
		name               string
		relPath            string
		wantNestedVirt     bool
		requiredProvision  []string
		forbiddenProvision []string
	}{
		{
			name:              "kata-vz",
			relPath:           filepath.Join("..", "..", "lima", "ci-runners-kata-vz.yaml"),
			wantNestedVirt:    true,
			requiredProvision: []string{"io.containerd.kata.v2", "xt_physdev"},
		},
		{
			name:              "sysbox",
			relPath:           filepath.Join("..", "..", "lima", "ci-runners-sysbox.yaml"),
			wantNestedVirt:    false,
			requiredProvision: []string{"sysbox-runc", "sysbox"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := os.ReadFile(tc.relPath)
			if err != nil {
				t.Fatalf("ReadFile(%q) error = %v", tc.relPath, err)
			}

			var tpl limaTemplate
			if err := yaml.Unmarshal(raw, &tpl); err != nil {
				t.Fatalf("yaml.Unmarshal(%q) error = %v", tc.relPath, err)
			}

			if tpl.VMType != "vz" {
				t.Fatalf("vmType = %q, want vz", tpl.VMType)
			}
			if tpl.Arch != "aarch64" {
				t.Fatalf("arch = %q, want aarch64", tpl.Arch)
			}
			if tpl.NestedVirtualization != tc.wantNestedVirt {
				t.Fatalf("nestedVirtualization = %v, want %v", tpl.NestedVirtualization, tc.wantNestedVirt)
			}
			if tpl.Mounts == nil || len(tpl.Mounts) != 0 {
				t.Fatalf("mounts must be an explicit empty list (mounts: []), got %#v", tpl.Mounts)
			}

			hasControlPortForward := false
			for _, pf := range tpl.PortForwards {
				if pf.GuestIP == "127.0.0.1" && pf.GuestPort == 47291 && pf.HostIP == "127.0.0.1" && pf.HostPort == 47291 {
					hasControlPortForward = true
					break
				}
			}
			if !hasControlPortForward {
				t.Fatalf("portForwards must forward 127.0.0.1:47291 -> 127.0.0.1:47291, got %+v", tpl.PortForwards)
			}

			rawText := string(raw)
			if !strings.Contains(rawText, "24.04") && !strings.Contains(strings.ToLower(rawText), "noble") {
				t.Fatalf("template %s must reference Ubuntu 24.04 (noble)", tc.relPath)
			}

			var scripts strings.Builder
			for _, step := range tpl.Provision {
				scripts.WriteString(step.Script)
				scripts.WriteByte('\n')
			}
			allScripts := scripts.String()
			for _, req := range append([]string{"firewall-backend", "iptables", "/etc/modules-load.d/ci-runners.conf", "/run/ci-runners", "/usr/local/bin/ci-runners"}, tc.requiredProvision...) {
				if !strings.Contains(allScripts, req) {
					t.Fatalf("provision scripts in %s missing %q", tc.relPath, req)
				}
			}
			for _, old := range []string{"ci-" + "gate", "/run/" + "gate"} {
				if strings.Contains(rawText, old) {
					t.Fatalf("template %s unexpectedly contains %q", tc.relPath, old)
				}
			}
		})
	}
}

type darwinMockConfig struct {
	goarch           string
	brand            string
	hvSupport        string
	limaCLIError     error
	limaListOutput   string
	limaListError    error
	guestCIGateOK    bool
	guestDockerJSON  string
	guestDockerError error
	guestSysboxVer   string
	guestSysboxError error
	guestKernel      string
	expectedInstance string
	t                *testing.T
}

func newReadyDarwinMock(t *testing.T, brand, instance string) *darwinMockConfig {
	t.Helper()
	return &darwinMockConfig{
		t:                t,
		goarch:           "arm64",
		brand:            brand,
		hvSupport:        "1",
		expectedInstance: instance,
		limaListOutput: fmt.Sprintf(
			`{"name":%q,"status":"Running","vmType":"vz","config":{"mounts":[]}}`+"\n",
			instance,
		),
		guestCIGateOK:   true,
		guestDockerJSON: `{"runc":{"path":"runc"},"kata":{"runtimeType":"io.containerd.kata.v2"},"sysbox-runc":{"path":"sysbox-runc"}}`,
		guestSysboxVer:  "sysbox-runc version 0.7.2\n",
		guestKernel:     "6.8.0-45-generic\n",
	}
}

func (m *darwinMockConfig) runCmd() CommandRunner {
	return func(_ context.Context, name string, args ...string) ([]byte, error) {
		switch name {
		case "sysctl":
			if len(args) >= 2 && args[0] == "-n" {
				switch args[1] {
				case "machdep.cpu.brand_string":
					return []byte(m.brand + "\n"), nil
				case "kern.hv_support":
					return []byte(m.hvSupport + "\n"), nil
				}
			}
		case "limactl":
			if len(args) == 0 {
				return nil, errors.New("missing limactl subcommand")
			}
			switch args[0] {
			case "--version":
				if m.limaCLIError != nil {
					return []byte("limactl not found"), m.limaCLIError
				}
				return []byte("limactl version 1.0.3\n"), nil
			case "list":
				if m.limaListError != nil {
					return []byte("limactl list failed"), m.limaListError
				}
				return []byte(m.limaListOutput), nil
			case "shell":
				if len(args) < 4 || args[2] != "--" {
					return nil, fmt.Errorf("unexpected limactl shell args: %v", args)
				}
				if m.expectedInstance != "" && args[1] != m.expectedInstance {
					m.t.Errorf("limactl shell instance = %q, want %q", args[1], m.expectedInstance)
				}
				guestCmd := strings.Join(args[3:], " ")
				switch {
				case strings.Contains(guestCmd, "ci-runners"):
					if !m.guestCIGateOK {
						return []byte("ci-runners not found"), errors.New("exit status 1")
					}
					return []byte("/usr/local/bin/ci-runners\n"), nil
				case strings.Contains(guestCmd, "docker"):
					if m.guestDockerError != nil {
						return []byte("Cannot connect to the Docker daemon"), m.guestDockerError
					}
					return []byte(m.guestDockerJSON + "\n"), nil
				case strings.Contains(guestCmd, "sysbox-runc"):
					if m.guestSysboxError != nil {
						return []byte("sysbox-runc not found"), m.guestSysboxError
					}
					return []byte(m.guestSysboxVer), nil
				case strings.Contains(guestCmd, "uname"):
					return []byte(m.guestKernel), nil
				}
			}
		}
		return nil, fmt.Errorf("unexpected command: %s %v", name, args)
	}
}

func TestRunDarwinReadyProfilesAndSkipsWSLChecks(t *testing.T) {
	if DefaultLimaInstance != "ci-runners" {
		t.Fatalf("DefaultLimaInstance = %q, want ci-runners", DefaultLimaInstance)
	}

	cases := []struct {
		name           string
		brand          string
		profile        config.RuntimeProfile
		guestProbeMust string
	}{
		{
			name:           "M3 explicit kata-vz",
			brand:          "Apple M3 Max",
			profile:        config.RuntimeKataVZ,
			guestProbeMust: "io.containerd.kata.v2",
		},
		{
			name:           "M4 auto-selects kata-vz",
			brand:          "Apple M4",
			profile:        "",
			guestProbeMust: "io.containerd.kata.v2",
		},
		{
			name:           "M1 explicit sysbox",
			brand:          "Apple M1 Pro",
			profile:        config.RuntimeSysbox,
			guestProbeMust: "sysbox",
		},
		{
			name:           "M2 auto-selects sysbox",
			brand:          "Apple M2",
			profile:        "",
			guestProbeMust: "sysbox",
		},
		{
			name:           "M4 explicit sysbox",
			brand:          "Apple M4 Pro",
			profile:        config.RuntimeSysbox,
			guestProbeMust: "sysbox",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newReadyDarwinMock(t, tc.brand, DefaultLimaInstance)
			// Verify auto-selection drives guest runtime check by removing the other runtime.
			if tc.guestProbeMust == "io.containerd.kata.v2" {
				mock.guestDockerJSON = `{"kata":{"runtimeType":"io.containerd.kata.v2"}}`
			} else {
				mock.guestDockerJSON = `{"sysbox-runc":{"path":"sysbox-runc"}}`
			}

			r := Run(context.Background(), Options{
				GOOS:           "darwin",
				GOARCH:         "arm64",
				RuntimeProfile: tc.profile,
				FS:             &fakeFS{},
				RunCmd:         mock.runCmd(),
				IsWSL:          func() bool { return false },
			})
			if !r.OK {
				t.Fatalf("expected OK=true, got report: %+v", r)
			}

			for _, skipName := range []string{"wsl_systemd", "windows_keepalive_task"} {
				if got := findCheck(t, r, skipName); got.Status != StatusSkip {
					t.Fatalf("%s status = %s, want %s", skipName, got.Status, StatusSkip)
				}
			}
			for _, passName := range []string{"lima_cli", "macos_chip_profile", "lima_instance", "lima_no_mounts", "lima_guest_runtime"} {
				if got := findCheck(t, r, passName); got.Status != StatusPass {
					t.Fatalf("%s status = %s (%s), want %s", passName, got.Status, got.Detail, StatusPass)
				}
			}
		})
	}
}

func TestRunDarwinChipAndProfileRejections(t *testing.T) {
	t.Run("rejects Intel macOS", func(t *testing.T) {
		mock := newReadyDarwinMock(t, "Intel(R) Core(TM) i9", DefaultLimaInstance)
		r := Run(context.Background(), Options{
			GOOS:   "darwin",
			GOARCH: "amd64",
			FS:     &fakeFS{},
			RunCmd: mock.runCmd(),
		})
		if r.OK {
			t.Fatalf("expected OK=false on Intel macOS")
		}
		c := findCheck(t, r, "macos_chip_profile")
		if c.Status != StatusFail || !strings.Contains(strings.ToLower(c.Remediation+c.Detail), "apple silicon") {
			t.Fatalf("unexpected macos_chip_profile result: %+v", c)
		}
	})

	t.Run("rejects kata-dragonball on darwin", func(t *testing.T) {
		mock := newReadyDarwinMock(t, "Apple M3", DefaultLimaInstance)
		r := Run(context.Background(), Options{
			GOOS:           "darwin",
			GOARCH:         "arm64",
			RuntimeProfile: config.RuntimeKataDragonball,
			FS:             &fakeFS{},
			RunCmd:         mock.runCmd(),
		})
		if r.OK {
			t.Fatalf("expected OK=false for kata-dragonball on darwin")
		}
		c := findCheck(t, r, "macos_chip_profile")
		if c.Status != StatusFail || !strings.Contains(c.Remediation, "kata-vz") || !strings.Contains(c.Remediation, "sysbox") {
			t.Fatalf("unexpected macos_chip_profile result: %+v", c)
		}
	})

	for _, brand := range []string{"Apple M1", "Apple M2 Max"} {
		t.Run("rejects kata-vz on "+brand, func(t *testing.T) {
			mock := newReadyDarwinMock(t, brand, DefaultLimaInstance)
			r := Run(context.Background(), Options{
				GOOS:           "darwin",
				GOARCH:         "arm64",
				RuntimeProfile: config.RuntimeKataVZ,
				FS:             &fakeFS{},
				RunCmd:         mock.runCmd(),
			})
			if r.OK {
				t.Fatalf("expected OK=false for kata-vz on %s", brand)
			}
			c := findCheck(t, r, "macos_chip_profile")
			if c.Status != StatusFail || !strings.Contains(c.Remediation, "sysbox") {
				t.Fatalf("unexpected macos_chip_profile result: %+v", c)
			}
		})
	}

	t.Run("limactl missing fails lima_cli", func(t *testing.T) {
		mock := newReadyDarwinMock(t, "Apple M3", DefaultLimaInstance)
		mock.limaCLIError = errors.New("executable file not found")
		r := Run(context.Background(), Options{
			GOOS:           "darwin",
			GOARCH:         "arm64",
			RuntimeProfile: config.RuntimeKataVZ,
			FS:             &fakeFS{},
			RunCmd:         mock.runCmd(),
		})
		if r.OK {
			t.Fatalf("expected OK=false when limactl fails")
		}
		if got := findCheck(t, r, "lima_cli"); got.Status != StatusFail {
			t.Fatalf("lima_cli = %+v, want fail", got)
		}
	})
}

func TestRunDarwinLimaInstanceNDJSONAndMounts(t *testing.T) {
	t.Run("NDJSON skips blank lines and selects matching instance", func(t *testing.T) {
		t.Setenv("CI_"+"GATE_LIMA_INSTANCE", "legacy-vm")
		t.Setenv("CI_RUNNERS_LIMA_INSTANCE", "env-vm")
		mock := newReadyDarwinMock(t, "Apple M3", "env-vm")
		mock.limaListOutput = strings.Join([]string{
			"",
			`{"name":"other-vm","status":"Stopped","vmType":"qemu","config":{"mounts":[{"location":"/tmp/host-data"}]}}`,
			"   ",
			`{"name":"env-vm","status":"Running","vmType":"vz","config":{"mounts":[]}}`,
			"",
		}, "\n")

		r := Run(context.Background(), Options{
			GOOS:           "darwin",
			GOARCH:         "arm64",
			RuntimeProfile: config.RuntimeKataVZ,
			FS:             &fakeFS{},
			RunCmd:         mock.runCmd(),
		})
		if !r.OK {
			t.Fatalf("expected OK=true, got %+v", r)
		}
		if got := findCheck(t, r, "lima_instance"); got.Status != StatusPass {
			t.Fatalf("lima_instance = %+v, want pass", got)
		}
		if got := findCheck(t, r, "lima_no_mounts"); got.Status != StatusPass {
			t.Fatalf("lima_no_mounts = %+v, want pass", got)
		}
	})

	t.Run("ignores legacy Lima env var", func(t *testing.T) {
		t.Setenv("CI_"+"GATE_LIMA_INSTANCE", "legacy-vm")
		t.Setenv("CI_RUNNERS_LIMA_INSTANCE", "")
		mock := newReadyDarwinMock(t, "Apple M3", DefaultLimaInstance)
		r := Run(context.Background(), Options{
			GOOS:           "darwin",
			GOARCH:         "arm64",
			RuntimeProfile: config.RuntimeKataVZ,
			FS:             &fakeFS{},
			RunCmd:         mock.runCmd(),
		})
		if !r.OK {
			t.Fatalf("expected OK=true when legacy Lima env var is ignored, got %+v", r)
		}
	})

	t.Run("Options.LimaInstance overrides env", func(t *testing.T) {
		t.Setenv("CI_RUNNERS_LIMA_INSTANCE", "env-vm")
		mock := newReadyDarwinMock(t, "Apple M3", "opt-vm")
		r := Run(context.Background(), Options{
			GOOS:           "darwin",
			GOARCH:         "arm64",
			RuntimeProfile: config.RuntimeKataVZ,
			LimaInstance:   "opt-vm",
			FS:             &fakeFS{},
			RunCmd:         mock.runCmd(),
		})
		if !r.OK {
			t.Fatalf("expected OK=true, got %+v", r)
		}
	})

	instanceFailures := []struct {
		name   string
		output string
	}{
		{name: "empty output", output: ""},
		{name: "malformed JSON line", output: "{not-json\n"},
		{name: "missing instance", output: `{"name":"other","status":"Running","vmType":"vz","config":{"mounts":[]}}` + "\n"},
		{name: "stopped instance", output: `{"name":"ci-runners","status":"Stopped","vmType":"vz","config":{"mounts":[]}}` + "\n"},
		{name: "wrong vmType", output: `{"name":"ci-runners","status":"Running","vmType":"qemu","config":{"mounts":[]}}` + "\n"},
	}
	for _, tc := range instanceFailures {
		t.Run(tc.name, func(t *testing.T) {
			mock := newReadyDarwinMock(t, "Apple M3", DefaultLimaInstance)
			mock.limaListOutput = tc.output
			r := Run(context.Background(), Options{
				GOOS:           "darwin",
				GOARCH:         "arm64",
				RuntimeProfile: config.RuntimeKataVZ,
				FS:             &fakeFS{},
				RunCmd:         mock.runCmd(),
			})
			if r.OK {
				t.Fatalf("expected OK=false for %s", tc.name)
			}
			if got := findCheck(t, r, "lima_instance"); got.Status != StatusFail {
				t.Fatalf("lima_instance = %+v, want fail", got)
			}
		})
	}

	t.Run("rejects active mount in limactl JSON", func(t *testing.T) {
		mock := newReadyDarwinMock(t, "Apple M3", DefaultLimaInstance)
		mock.limaListOutput = `{"name":"ci-runners","status":"Running","vmType":"vz","config":{"mounts":[{"location":"/tmp/host-data"}]}}` + "\n"
		r := Run(context.Background(), Options{
			GOOS:           "darwin",
			GOARCH:         "arm64",
			RuntimeProfile: config.RuntimeKataVZ,
			FS:             &fakeFS{},
			RunCmd:         mock.runCmd(),
		})
		if r.OK {
			t.Fatalf("expected OK=false when host mount is present")
		}
		if got := findCheck(t, r, "lima_no_mounts"); got.Status != StatusFail {
			t.Fatalf("lima_no_mounts = %+v, want fail", got)
		}
	})

	t.Run("falls back to lima.yaml when config omitted in JSON", func(t *testing.T) {
		fakeHome := t.TempDir()
		t.Setenv("HOME", fakeHome)
		limaYAMLPath := filepath.Join(fakeHome, ".lima", "ci-runners", "lima.yaml")

		yamlCases := []struct {
			name       string
			yamlBody   string
			hasFile    bool
			wantStatus Status
		}{
			{
				name:       "explicit empty mounts passes",
				yamlBody:   "vmType: vz\nmounts: []\n",
				hasFile:    true,
				wantStatus: StatusPass,
			},
			{
				name:       "host mount fails",
				yamlBody:   "vmType: vz\nmounts:\n  - location: /tmp/host-data\n",
				hasFile:    true,
				wantStatus: StatusFail,
			},
			{
				name:       "omitted mounts fails closed",
				yamlBody:   "vmType: vz\n",
				hasFile:    true,
				wantStatus: StatusFail,
			},
			{
				name:       "unreadable lima.yaml fails closed",
				hasFile:    false,
				wantStatus: StatusFail,
			},
		}

		for _, tc := range yamlCases {
			t.Run(tc.name, func(t *testing.T) {
				fsys := &fakeFS{files: map[string]string{}}
				if tc.hasFile {
					fsys.files[limaYAMLPath] = tc.yamlBody
				}
				mock := newReadyDarwinMock(t, "Apple M3", DefaultLimaInstance)
				mock.limaListOutput = `{"name":"ci-runners","status":"Running","vmType":"vz"}` + "\n"
				r := Run(context.Background(), Options{
					GOOS:           "darwin",
					GOARCH:         "arm64",
					RuntimeProfile: config.RuntimeKataVZ,
					FS:             fsys,
					RunCmd:         mock.runCmd(),
				})
				got := findCheck(t, r, "lima_no_mounts")
				if got.Status != tc.wantStatus {
					t.Fatalf("lima_no_mounts = %+v, want %s", got, tc.wantStatus)
				}
			})
		}
	})
}

func TestRunDarwinGuestRuntimeFailures(t *testing.T) {
	cases := []struct {
		name    string
		brand   string
		profile config.RuntimeProfile
		mutate  func(*darwinMockConfig)
	}{
		{
			name:    "missing ci-runners binary",
			brand:   "Apple M3",
			profile: config.RuntimeKataVZ,
			mutate:  func(m *darwinMockConfig) { m.guestCIGateOK = false },
		},
		{
			name:    "docker unreachable",
			brand:   "Apple M3",
			profile: config.RuntimeKataVZ,
			mutate:  func(m *darwinMockConfig) { m.guestDockerError = errors.New("exit status 1") },
		},
		{
			name:    "kata-vz runtime missing",
			brand:   "Apple M3",
			profile: config.RuntimeKataVZ,
			mutate:  func(m *darwinMockConfig) { m.guestDockerJSON = `{"runc":{"path":"runc"}}` },
		},
		{
			name:    "sysbox runtime missing",
			brand:   "Apple M1",
			profile: config.RuntimeSysbox,
			mutate:  func(m *darwinMockConfig) { m.guestDockerJSON = `{"runc":{"path":"runc"}}` },
		},
		{
			name:    "sysbox version too old",
			brand:   "Apple M1",
			profile: config.RuntimeSysbox,
			mutate:  func(m *darwinMockConfig) { m.guestSysboxVer = "sysbox-runc version 0.7.1\n" },
		},
		{
			name:    "sysbox kernel too old",
			brand:   "Apple M1",
			profile: config.RuntimeSysbox,
			mutate:  func(m *darwinMockConfig) { m.guestKernel = "6.2.0-generic\n" },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := newReadyDarwinMock(t, tc.brand, DefaultLimaInstance)
			tc.mutate(mock)
			r := Run(context.Background(), Options{
				GOOS:           "darwin",
				GOARCH:         "arm64",
				RuntimeProfile: tc.profile,
				FS:             &fakeFS{},
				RunCmd:         mock.runCmd(),
			})
			if r.OK {
				t.Fatalf("expected OK=false for %s", tc.name)
			}
			if got := findCheck(t, r, "lima_guest_runtime"); got.Status != StatusFail {
				t.Fatalf("lima_guest_runtime = %+v, want fail", got)
			}
		})
	}
}
