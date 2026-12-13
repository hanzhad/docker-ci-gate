//go:build linux

package podinit

import (
	"errors"
	"os"
	"path/filepath"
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
