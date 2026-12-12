//go:build linux

package podinit

import (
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
