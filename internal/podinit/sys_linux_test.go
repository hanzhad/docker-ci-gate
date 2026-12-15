//go:build linux

package podinit

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestPrepareKataFSPropagatesErrorsAndToleratesENOENTOrEINVAL(t *testing.T) {
	// Tolerating ENOENT/EINVAL on unmount while remounting /sys and /sys/fs/cgroup succeeds.
	err := prepareKataFSWith(
		func(target string, _ int) error {
			if target == "/proc/sys" {
				return syscall.EINVAL
			}
			return syscall.ENOENT
		},
		func(_, _ string, _ string, _ uintptr, _ string) error {
			return nil
		},
	)
	if err != nil {
		t.Fatalf("expected ENOENT/EINVAL unmounts to be tolerated, got: %v", err)
	}

	// Non-ENOENT/EINVAL unmount error (e.g. EPERM) must fail.
	err = prepareKataFSWith(
		func(target string, _ int) error {
			if target == "/proc/sys" {
				return syscall.EPERM
			}
			return nil
		},
		func(_, _ string, _ string, _ uintptr, _ string) error { return nil },
	)
	if err == nil {
		t.Fatalf("expected EPERM unmount error to be returned")
	}

	// Remounting /sys rw failing (e.g. EROFS) must fail.
	err = prepareKataFSWith(
		func(_ string, _ int) error { return nil },
		func(_, target, _ string, _ uintptr, _ string) error {
			if target == "/sys" {
				return syscall.EROFS
			}
			return nil
		},
	)
	if err == nil {
		t.Fatalf("expected /sys remount error to be returned")
	}
}

func TestEvacuateCgroupsAtFailsOnNonCreatableRoot(t *testing.T) {
	tmp := t.TempDir()
	// Create a regular file where the cgroup root is expected so MkdirAll(root/runner) fails.
	fileAsRoot := filepath.Join(tmp, "not-a-dir")
	if err := os.WriteFile(fileAsRoot, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EvacuateCgroupsAt(fileAsRoot); err == nil {
		t.Fatalf("expected EvacuateCgroupsAt to fail when runner cgroup cannot be created")
	}
}

func TestMkdev(t *testing.T) {
	cases := []struct {
		name  string
		major uint32
		minor uint32
		want  uint64
	}{
		{name: "loop-control", major: 10, minor: 237, want: 0x0aed},
		{name: "loop0", major: 7, minor: 0, want: 0x0700},
		{name: "loop5", major: 7, minor: 5, want: 0x0705},
		{name: "high-minor", major: 7, minor: 256, want: 0x100700},
		{name: "high-major", major: 4096, minor: 1, want: (uint64(4096) << 32) | 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mkdev(tc.major, tc.minor); got != tc.want {
				t.Fatalf("mkdev(%d, %d) = 0x%x, want 0x%x", tc.major, tc.minor, got, tc.want)
			}
		})
	}
}

func TestEnsureDeviceNodeWith(t *testing.T) {
	t.Run("existing-node-skips-mknod", func(t *testing.T) {
		called := false
		err := ensureDeviceNodeWith(
			"/dev/loop-control",
			syscall.S_IFCHR|0o660,
			10, 237,
			func(string) (os.FileInfo, error) { return nil, nil },
			func(string, uint32, int) error {
				called = true
				return nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if called {
			t.Fatalf("mknod should not be called when device node already exists")
		}
	})

	t.Run("missing-char-node-calls-mknod", func(t *testing.T) {
		var gotPath string
		var gotMode uint32
		var gotDev int
		err := ensureDeviceNodeWith(
			"/dev/loop-control",
			syscall.S_IFCHR|0o660,
			10, 237,
			func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			func(path string, mode uint32, dev int) error {
				gotPath, gotMode, gotDev = path, mode, dev
				return nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotPath != "/dev/loop-control" || gotMode != syscall.S_IFCHR|0o660 || gotDev != int(mkdev(10, 237)) {
			t.Fatalf("mknod called with (%q, 0%o, 0x%x)", gotPath, gotMode, gotDev)
		}
	})

	t.Run("missing-block-node-tolerates-eexist", func(t *testing.T) {
		var gotPath string
		var gotMode uint32
		var gotDev int
		err := ensureDeviceNodeWith(
			"/dev/loop3",
			syscall.S_IFBLK|0o660,
			7, 3,
			func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			func(path string, mode uint32, dev int) error {
				gotPath, gotMode, gotDev = path, mode, dev
				return syscall.EEXIST
			},
		)
		if err != nil {
			t.Fatalf("expected EEXIST to be treated as success, got: %v", err)
		}
		if gotPath != "/dev/loop3" || gotMode != syscall.S_IFBLK|0o660 || gotDev != int(mkdev(7, 3)) {
			t.Fatalf("mknod called with (%q, 0%o, 0x%x)", gotPath, gotMode, gotDev)
		}
	})

	t.Run("mknod-eperm-propagates", func(t *testing.T) {
		err := ensureDeviceNodeWith(
			"/dev/loop0",
			syscall.S_IFBLK|0o660,
			7, 0,
			func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			func(string, uint32, int) error { return syscall.EPERM },
		)
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("expected EPERM error, got: %v", err)
		}
	})

	t.Run("stat-error-propagates-without-mknod", func(t *testing.T) {
		called := false
		err := ensureDeviceNodeWith(
			"/dev/loop0",
			syscall.S_IFBLK|0o660,
			7, 0,
			func(string) (os.FileInfo, error) { return nil, syscall.EACCES },
			func(string, uint32, int) error {
				called = true
				return nil
			},
		)
		if !errors.Is(err, syscall.EACCES) {
			t.Fatalf("expected EACCES error, got: %v", err)
		}
		if called {
			t.Fatalf("mknod should not be called when stat fails with non-ENOENT")
		}
	})
}

func TestAllocFreeLoopDeviceWith(t *testing.T) {
	t.Run("creates-control-and-block-nodes", func(t *testing.T) {
		type call struct {
			path         string
			mode         uint32
			major, minor uint32
		}
		var calls []call
		dev, err := allocFreeLoopDeviceWith(
			func(path string, mode uint32, major, minor uint32) error {
				calls = append(calls, call{path, mode, major, minor})
				return nil
			},
			func(controlPath string) (int, error) {
				if controlPath != "/dev/loop-control" {
					t.Fatalf("unexpected controlPath: %q", controlPath)
				}
				return 4, nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if dev != "/dev/loop4" {
			t.Fatalf("got %q, want /dev/loop4", dev)
		}
		if len(calls) != 2 {
			t.Fatalf("expected 2 ensureNode calls, got %d", len(calls))
		}
		if calls[0] != (call{"/dev/loop-control", syscall.S_IFCHR | 0o660, 10, 237}) {
			t.Fatalf("unexpected first call: %+v", calls[0])
		}
		if calls[1] != (call{"/dev/loop4", syscall.S_IFBLK | 0o660, 7, 4}) {
			t.Fatalf("unexpected second call: %+v", calls[1])
		}
	})

	t.Run("rejects-negative-loop-index", func(t *testing.T) {
		_, err := allocFreeLoopDeviceWith(
			func(string, uint32, uint32, uint32) error { return nil },
			func(string) (int, error) { return -1, nil },
		)
		if err == nil {
			t.Fatalf("expected error for negative loop index")
		}
	})
}

func TestEvacuateCgroupsForProfile(t *testing.T) {
	setupCgroupFixture := func(t *testing.T, procContent string, withControllers bool) (string, string) {
		t.Helper()
		tmp := t.TempDir()
		cgRoot := filepath.Join(tmp, "cgroup")
		if err := os.MkdirAll(cgRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if withControllers {
			if err := os.WriteFile(filepath.Join(cgRoot, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		procPath := filepath.Join(tmp, "proc_self_cgroup")
		if procContent != "" {
			if err := os.WriteFile(procPath, []byte(procContent), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return cgRoot, procPath
	}

	subtreeErr := func(errno syscall.Errno) error {
		return fmt.Errorf("enable cgroup controllers [+cpu]: %w", errno)
	}

	t.Run("kata-profiles-propagate-all-errors", func(t *testing.T) {
		cgRoot, procPath := setupCgroupFixture(t, "0::/\n", true)
		for _, profile := range []string{"", "kata-dragonball", "kata-vz"} {
			if err := evacuateCgroupsForProfileWith(profile, cgRoot, procPath, func(string) error { return nil }); err != nil {
				t.Fatalf("profile %q unexpected error on nil evacuate: %v", profile, err)
			}
			for _, errno := range []syscall.Errno{syscall.EROFS, syscall.EPERM} {
				err := evacuateCgroupsForProfileWith(profile, cgRoot, procPath, func(string) error {
					return subtreeErr(errno)
				})
				if !errors.Is(err, errno) {
					t.Fatalf("profile %q expected %v to fail, got: %v", profile, errno, err)
				}
			}
		}
	})

	t.Run("sysbox-tolerates-EROFS-and-EPERM-when-isolated", func(t *testing.T) {
		cgRoot, procPath := setupCgroupFixture(t, "0::/\n", true)
		for _, errno := range []syscall.Errno{syscall.EROFS, syscall.EPERM} {
			err := evacuateCgroupsForProfileWith("sysbox", cgRoot, procPath, func(string) error {
				return subtreeErr(errno)
			})
			if err != nil {
				t.Fatalf("sysbox isolated expected %v on subtree_control to be tolerated, got: %v", errno, err)
			}
		}
	})

	t.Run("sysbox-fails-when-not-root-cgroup-namespace", func(t *testing.T) {
		for _, procVal := range []string{"0::/docker/12345\n", "1:name=systemd:/\n0::/user.slice\n", ""} {
			cgRoot, procPath := setupCgroupFixture(t, procVal, true)
			for _, errno := range []syscall.Errno{syscall.EROFS, syscall.EPERM} {
				err := evacuateCgroupsForProfileWith("sysbox", cgRoot, procPath, func(string) error {
					return subtreeErr(errno)
				})
				if err == nil {
					t.Fatalf("sysbox with proc=%q expected %v to fail", procVal, errno)
				}
			}
		}
	})

	t.Run("sysbox-fails-when-controllers-file-missing", func(t *testing.T) {
		cgRoot, procPath := setupCgroupFixture(t, "0::/\n", false)
		err := evacuateCgroupsForProfileWith("sysbox", cgRoot, procPath, func(string) error {
			return subtreeErr(syscall.EROFS)
		})
		if err == nil {
			t.Fatalf("sysbox without cgroup.controllers expected error")
		}
	})

	t.Run("sysbox-fails-on-other-errnos-or-non-subtree-errors", func(t *testing.T) {
		cgRoot, procPath := setupCgroupFixture(t, "0::/\n", true)
		if err := evacuateCgroupsForProfileWith("sysbox", cgRoot, procPath, func(string) error {
			return subtreeErr(syscall.EACCES)
		}); !errors.Is(err, syscall.EACCES) {
			t.Fatalf("sysbox expected EACCES to fail, got: %v", err)
		}
		if err := evacuateCgroupsForProfileWith("sysbox", cgRoot, procPath, func(root string) error {
			return fmt.Errorf("mkdir %s/runner: %w", root, syscall.EPERM)
		}); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("sysbox expected mkdir EPERM to fail, got: %v", err)
		}
	})
}

func TestMountSeedOverlaysProfileScoping(t *testing.T) {
	setupSeedConfig := func(t *testing.T, profile string) PodConfig {
		t.Helper()
		tmp := t.TempDir()
		seedDir := filepath.Join(tmp, "seed")
		nodeBin := filepath.Join(seedDir, "toolcache", "node", "bin")
		npmLib := filepath.Join(seedDir, "toolcache", "node", "lib", "node_modules", "npm", "bin")
		pwDir := filepath.Join(seedDir, "ms-playwright", "chromium")
		for _, dir := range []string{nodeBin, npmLib, pwDir} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(nodeBin, "node"), []byte("node-bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(npmLib, "npm-cli.js"), []byte("npm-cli"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(npmLib, "npx-cli.js"), []byte("npx-cli"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../lib/node_modules/npm/bin/npm-cli.js", filepath.Join(nodeBin, "npm")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../lib/node_modules/npm/bin/npx-cli.js", filepath.Join(nodeBin, "npx")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(pwDir, "chrome"), []byte("chrome-bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		return PodConfig{
			RuntimeProfile: profile,
			SeedDir:        seedDir,
			EphemeralDir:   filepath.Join(tmp, "ephemeral"),
			ToolcacheDir:   filepath.Join(tmp, "opt", "hostedtoolcache"),
			PlaywrightDir:  filepath.Join(tmp, "opt", "ms-playwright"),
			RunnerUID:      os.Getuid(),
			RunnerGID:      os.Getgid(),
		}
	}

	realRunCmd := func(name string, args ...string) ([]byte, error) {
		return exec.Command(name, args...).CombinedOutput()
	}
	noopChown := func(string, int, int) error { return nil }

	for _, profile := range []string{"", "kata-dragonball", "kata-vz"} {
		t.Run("kata-fails-fast-without-retry-"+profile, func(t *testing.T) {
			for _, errno := range []syscall.Errno{syscall.EPERM, syscall.EINVAL} {
				cfg := setupSeedConfig(t, profile)
				var mountOpts []string
				var cmdCalls int
				err := mountSeedOverlaysWith(
					cfg,
					func(_, _, _ string, _ uintptr, data string) error {
						mountOpts = append(mountOpts, data)
						return errno
					},
					func(name string, args ...string) ([]byte, error) {
						cmdCalls++
						return realRunCmd(name, args...)
					},
					noopChown,
				)
				if !errors.Is(err, errno) {
					t.Fatalf("profile %q errno %v: got err=%v", profile, errno, err)
				}
				if len(mountOpts) != 1 {
					t.Fatalf("profile %q expected 1 mount attempt (no retry), got %d (%v)", profile, len(mountOpts), mountOpts)
				}
				if strings.HasPrefix(mountOpts[0], "userxattr,") {
					t.Fatalf("profile %q must not use userxattr,: %q", profile, mountOpts[0])
				}
				if cmdCalls != 0 {
					t.Fatalf("profile %q must not invoke copy fallback, got %d command calls", profile, cmdCalls)
				}
			}
		})
	}

	t.Run("sysbox-retries-with-userxattr-on-EPERM-or-EINVAL", func(t *testing.T) {
		for _, errno := range []syscall.Errno{syscall.EPERM, syscall.EINVAL} {
			cfg := setupSeedConfig(t, "sysbox")
			optsByTarget := map[string][]string{}
			var cmdCalls int
			err := mountSeedOverlaysWith(
				cfg,
				func(_, target, _ string, _ uintptr, data string) error {
					optsByTarget[target] = append(optsByTarget[target], data)
					if len(optsByTarget[target]) == 1 {
						return errno
					}
					return nil
				},
				func(name string, args ...string) ([]byte, error) {
					cmdCalls++
					return realRunCmd(name, args...)
				},
				noopChown,
			)
			if err != nil {
				t.Fatalf("sysbox %v retry error = %v", errno, err)
			}
			if cmdCalls != 0 {
				t.Fatalf("expected 0 copy fallback calls when userxattr succeeds, got %d", cmdCalls)
			}
			for _, target := range []string{cfg.ToolcacheDir, cfg.PlaywrightDir} {
				attempts := optsByTarget[target]
				if len(attempts) != 2 {
					t.Fatalf("target %q expected 2 mount attempts, got %v", target, attempts)
				}
				if strings.HasPrefix(attempts[0], "userxattr,") {
					t.Fatalf("first attempt should not have userxattr,: %q", attempts[0])
				}
				if !strings.HasPrefix(attempts[1], "userxattr,") {
					t.Fatalf("second attempt must prepend userxattr,: %q", attempts[1])
				}
			}
		}
	})

	t.Run("sysbox-does-not-retry-non-EPERM-EINVAL", func(t *testing.T) {
		cfg := setupSeedConfig(t, "sysbox")
		var mountCalls int
		err := mountSeedOverlaysWith(
			cfg,
			func(_, _, _ string, _ uintptr, _ string) error {
				mountCalls++
				return syscall.ENOENT
			},
			realRunCmd,
			noopChown,
		)
		if !errors.Is(err, syscall.ENOENT) {
			t.Fatalf("expected ENOENT, got %v", err)
		}
		if mountCalls != 1 {
			t.Fatalf("expected 1 mount call on ENOENT, got %d", mountCalls)
		}
	})

	t.Run("sysbox-does-not-copy-when-userxattr-returns-EINVAL", func(t *testing.T) {
		cfg := setupSeedConfig(t, "sysbox")
		var mountCalls int
		var cmdCalls int
		err := mountSeedOverlaysWith(
			cfg,
			func(_, _, _ string, _ uintptr, data string) error {
				mountCalls++
				if strings.HasPrefix(data, "userxattr,") {
					return syscall.EINVAL
				}
				return syscall.EPERM
			},
			func(name string, args ...string) ([]byte, error) {
				cmdCalls++
				return realRunCmd(name, args...)
			},
			noopChown,
		)
		if !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("expected EINVAL, got %v", err)
		}
		if mountCalls != 2 {
			t.Fatalf("expected 2 mount calls, got %d", mountCalls)
		}
		if cmdCalls != 0 {
			t.Fatalf("expected 0 copy fallback calls on EINVAL, got %d", cmdCalls)
		}
	})

	t.Run("sysbox-copy-fallback-preserves-symlinks-on-persistent-EPERM", func(t *testing.T) {
		cfg := setupSeedConfig(t, "sysbox")
		var mountOpts []string
		var cmds []string
		err := mountSeedOverlaysWith(
			cfg,
			func(_, _, _ string, _ uintptr, data string) error {
				mountOpts = append(mountOpts, data)
				return syscall.EPERM
			},
			func(name string, args ...string) ([]byte, error) {
				cmds = append(cmds, name+" "+strings.Join(args, " "))
				return realRunCmd(name, args...)
			},
			noopChown,
		)
		if err != nil {
			t.Fatalf("sysbox fallback error = %v", err)
		}
		if len(mountOpts) != 4 {
			t.Fatalf("expected 4 mount attempts (2 per overlay dir), got %d: %v", len(mountOpts), mountOpts)
		}
		hasCP := false
		hasChown := false
		for _, c := range cmds {
			if strings.HasPrefix(c, "cp -a ") {
				hasCP = true
			}
			if strings.HasPrefix(c, "chown -R ") {
				hasChown = true
			}
		}
		if !hasCP || !hasChown {
			t.Fatalf("expected cp -a and chown -R commands, got %v", cmds)
		}

		nodeData, err := os.ReadFile(filepath.Join(cfg.ToolcacheDir, "node", "bin", "node"))
		if err != nil || string(nodeData) != "node-bin" {
			t.Fatalf("copied node binary = %q, err=%v", string(nodeData), err)
		}
		chromeData, err := os.ReadFile(filepath.Join(cfg.PlaywrightDir, "chromium", "chrome"))
		if err != nil || string(chromeData) != "chrome-bin" {
			t.Fatalf("copied chrome binary = %q, err=%v", string(chromeData), err)
		}
		for _, linkCase := range []struct {
			name string
			want string
		}{
			{"npm", "../lib/node_modules/npm/bin/npm-cli.js"},
			{"npx", "../lib/node_modules/npm/bin/npx-cli.js"},
		} {
			dst := filepath.Join(cfg.ToolcacheDir, "node", "bin", linkCase.name)
			info, err := os.Lstat(dst)
			if err != nil {
				t.Fatalf("Lstat(%q) error = %v", dst, err)
			}
			if info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("%q was dereferenced instead of preserved as symlink", dst)
			}
			target, err := os.Readlink(dst)
			if err != nil || target != linkCase.want {
				t.Fatalf("Readlink(%q) = (%q, %v), want %q", dst, target, err, linkCase.want)
			}
		}
	})

	t.Run("sysbox-propagates-copy-fallback-error", func(t *testing.T) {
		cfg := setupSeedConfig(t, "sysbox")
		err := mountSeedOverlaysWith(
			cfg,
			func(_, _, _ string, _ uintptr, _ string) error {
				return syscall.EPERM
			},
			func(string, ...string) ([]byte, error) {
				return []byte("cp failed"), errors.New("exit status 1")
			},
			noopChown,
		)
		if err == nil {
			t.Fatalf("expected error when copy fallback fails")
		}
	})
}

func TestMountSeedOverlaysChownsUpperAndMountedDirsOnly(t *testing.T) {
	cases := []struct {
		name           string
		profile        string
		requireUserXat bool
	}{
		{name: "standard-overlayfs", profile: "kata-dragonball", requireUserXat: false},
		{name: "sysbox-userxattr-overlayfs", profile: "sysbox", requireUserXat: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			seedDir := filepath.Join(tmp, "seed")
			for _, sub := range []string{"toolcache", "ms-playwright"} {
				if err := os.MkdirAll(filepath.Join(seedDir, sub), 0o755); err != nil {
					t.Fatal(err)
				}
			}

			cfg := PodConfig{
				RuntimeProfile: tc.profile,
				SeedDir:        seedDir,
				EphemeralDir:   filepath.Join(tmp, "ephemeral"),
				ToolcacheDir:   filepath.Join(tmp, "opt", "hostedtoolcache"),
				PlaywrightDir:  filepath.Join(tmp, "opt", "ms-playwright"),
				RunnerUID:      1001,
				RunnerGID:      1001,
			}

			populateMounted := func(target string) error {
				switch target {
				case cfg.PlaywrightDir:
					for _, dir := range []string{
						filepath.Join(target, ".links"),
						filepath.Join(target, "chromium"),
					} {
						if err := os.MkdirAll(dir, 0o755); err != nil {
							return err
						}
					}
					if err := os.WriteFile(filepath.Join(target, "chromium", "chrome"), []byte("chrome"), 0o755); err != nil {
						return err
					}
					if err := os.Symlink("../chromium", filepath.Join(target, ".links", "chromium-link")); err != nil {
						return err
					}
				case cfg.ToolcacheDir:
					for _, dir := range []string{
						filepath.Join(target, "node", "bin"),
						filepath.Join(target, "node", "lib", "node_modules", "npm", "bin"),
					} {
						if err := os.MkdirAll(dir, 0o755); err != nil {
							return err
						}
					}
					if err := os.WriteFile(filepath.Join(target, "node", "bin", "node"), []byte("node"), 0o755); err != nil {
						return err
					}
					if err := os.WriteFile(filepath.Join(target, "node", "lib", "node_modules", "npm", "bin", "npm-cli.js"), []byte("npm"), 0o755); err != nil {
						return err
					}
					if err := os.Symlink("../lib/node_modules/npm/bin/npm-cli.js", filepath.Join(target, "node", "bin", "npm")); err != nil {
						return err
					}
				}
				return nil
			}

			chowned := map[string][2]int{}
			err := mountSeedOverlaysWith(
				cfg,
				func(_, target, _ string, _ uintptr, data string) error {
					if tc.requireUserXat && !strings.HasPrefix(data, "userxattr,") {
						return syscall.EPERM
					}
					return populateMounted(target)
				},
				func(name string, args ...string) ([]byte, error) {
					t.Fatalf("unexpected runCmd call: %s %v", name, args)
					return nil, nil
				},
				func(path string, uid, gid int) error {
					chowned[path] = [2]int{uid, gid}
					return nil
				},
			)
			if err != nil {
				t.Fatalf("mountSeedOverlaysWith() error = %v", err)
			}

			wantDirs := []string{
				filepath.Join(cfg.EphemeralDir, "overlay-toolcache-upper"),
				filepath.Join(cfg.EphemeralDir, "overlay-playwright-upper"),
				cfg.PlaywrightDir,
				filepath.Join(cfg.PlaywrightDir, ".links"),
				filepath.Join(cfg.PlaywrightDir, "chromium"),
				cfg.ToolcacheDir,
				filepath.Join(cfg.ToolcacheDir, "node"),
				filepath.Join(cfg.ToolcacheDir, "node", "bin"),
				filepath.Join(cfg.ToolcacheDir, "node", "lib"),
				filepath.Join(cfg.ToolcacheDir, "node", "lib", "node_modules"),
				filepath.Join(cfg.ToolcacheDir, "node", "lib", "node_modules", "npm"),
				filepath.Join(cfg.ToolcacheDir, "node", "lib", "node_modules", "npm", "bin"),
			}
			for _, dir := range wantDirs {
				got, ok := chowned[dir]
				if !ok {
					t.Errorf("expected directory %q to be chowned, got chowned=%v", dir, chowned)
					continue
				}
				if got != [2]int{cfg.RunnerUID, cfg.RunnerGID} {
					t.Errorf("chown(%q) = %v, want [%d %d]", dir, got, cfg.RunnerUID, cfg.RunnerGID)
				}
			}

			forbidden := []string{
				filepath.Join(cfg.PlaywrightDir, "chromium", "chrome"),
				filepath.Join(cfg.PlaywrightDir, ".links", "chromium-link"),
				filepath.Join(cfg.ToolcacheDir, "node", "bin", "node"),
				filepath.Join(cfg.ToolcacheDir, "node", "lib", "node_modules", "npm", "bin", "npm-cli.js"),
				filepath.Join(cfg.ToolcacheDir, "node", "bin", "npm"),
			}
			for _, p := range forbidden {
				if _, ok := chowned[p]; ok {
					t.Errorf("regular file or symlink %q must not be chowned", p)
				}
			}
		})
	}
}

func TestMountSeedOverlaysWithoutSeedEnsuresAndChownsMountDirs(t *testing.T) {
	tmp := t.TempDir()
	cfg := PodConfig{
		RuntimeProfile: "kata-dragonball",
		SeedDir:        filepath.Join(tmp, "absent-seed"),
		EphemeralDir:   filepath.Join(tmp, "ephemeral"),
		ToolcacheDir:   filepath.Join(tmp, "opt", "hostedtoolcache"),
		PlaywrightDir:  filepath.Join(tmp, "opt", "ms-playwright"),
		RunnerUID:      1001,
		RunnerGID:      1001,
	}

	// Pre-populate PlaywrightDir with an existing subdirectory, regular file, and symlink;
	// leave ToolcacheDir absent so MkdirAll must create it.
	existingSubdir := filepath.Join(cfg.PlaywrightDir, "chromium")
	if err := os.MkdirAll(existingSubdir, 0o755); err != nil {
		t.Fatal(err)
	}
	existingFile := filepath.Join(existingSubdir, "chrome")
	if err := os.WriteFile(existingFile, []byte("chrome"), 0o755); err != nil {
		t.Fatal(err)
	}
	existingLink := filepath.Join(cfg.PlaywrightDir, "latest")
	if err := os.Symlink("chromium", existingLink); err != nil {
		t.Fatal(err)
	}

	chowned := map[string][2]int{}
	err := mountSeedOverlaysWith(
		cfg,
		func(source, target, fstype string, _ uintptr, data string) error {
			t.Fatalf("unexpected mount call when seed is absent: %s -> %s (%s %s)", source, target, fstype, data)
			return nil
		},
		func(name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected runCmd call when seed is absent: %s %v", name, args)
			return nil, nil
		},
		func(path string, uid, gid int) error {
			chowned[path] = [2]int{uid, gid}
			return nil
		},
	)
	if err != nil {
		t.Fatalf("mountSeedOverlaysWith() error = %v", err)
	}

	for _, dir := range []string{cfg.ToolcacheDir, cfg.PlaywrightDir, existingSubdir} {
		info, statErr := os.Stat(dir)
		if statErr != nil || !info.IsDir() {
			t.Fatalf("expected directory %q to exist, statErr=%v", dir, statErr)
		}
		got, ok := chowned[dir]
		if !ok {
			t.Errorf("expected directory %q to be chowned, got chowned=%v", dir, chowned)
			continue
		}
		if got != [2]int{cfg.RunnerUID, cfg.RunnerGID} {
			t.Errorf("chown(%q) = %v, want [%d %d]", dir, got, cfg.RunnerUID, cfg.RunnerGID)
		}
	}

	for _, p := range []string{existingFile, existingLink} {
		if _, ok := chowned[p]; ok {
			t.Errorf("regular file or symlink %q must not be chowned", p)
		}
	}
}
