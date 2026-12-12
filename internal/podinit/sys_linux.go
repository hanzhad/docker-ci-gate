//go:build linux

package podinit

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const loopCtlGetFree = 0x4C82

// WithScopedUmask runs fn under a temporary process umask and restores the prior mask.
func WithScopedUmask(mask int, fn func() error) error {
	prev := syscall.Umask(mask)
	defer syscall.Umask(prev)
	return fn()
}

// ChownSocket updates Unix socket ownership.
func ChownSocket(path string, uid, gid int) error {
	return os.Chown(path, uid, gid)
}

// PrepareKataFS unmounts maskedPaths/readonlyPaths and remounts /sys and /sys/fs/cgroup rw.
func PrepareKataFS() error {
	unmountPaths := []string{
		"/proc/sys",
		"/proc/acpi",
		"/proc/kcore",
		"/proc/keys",
		"/proc/latency_stats",
		"/proc/timer_list",
		"/proc/sched_debug",
		"/sys/firmware",
	}
	for _, p := range unmountPaths {
		_ = syscall.Unmount(p, syscall.MNT_DETACH)
	}
	for _, rwPath := range []string{"/sys", "/sys/fs/cgroup"} {
		_ = syscall.Mount("", rwPath, "", syscall.MS_REMOUNT, "")
	}
	return nil
}

// AllocFreeLoopDevice queries /dev/loop-control via LOOP_CTL_GET_FREE and returns /dev/loop<N>.
func AllocFreeLoopDevice() (string, error) {
	f, err := os.OpenFile("/dev/loop-control", os.O_RDWR, 0)
	if err != nil {
		return "", fmt.Errorf("open /dev/loop-control: %w", err)
	}
	defer f.Close()

	num, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), loopCtlGetFree, 0)
	if errno != 0 {
		return "", fmt.Errorf("LOOP_CTL_GET_FREE: %w", errno)
	}
	return fmt.Sprintf("/dev/loop%d", int(num)), nil
}

// SetupEphemeralExt4 creates a sparse ext4 image inside /mnt/pod-scratch, attaches it
// via a free loop device (direct-io=off), and mounts it on /mnt/ephemeral.
func SetupEphemeralExt4(cfg PodConfig) error {
	if err := os.MkdirAll(cfg.ScratchDir, 0o755); err != nil {
		return fmt.Errorf("mkdir scratch dir: %w", err)
	}
	if err := os.MkdirAll(cfg.EphemeralDir, 0o755); err != nil {
		return fmt.Errorf("mkdir ephemeral dir: %w", err)
	}

	imgPath := filepath.Join(cfg.ScratchDir, "ephemeral.img")
	f, err := os.OpenFile(imgPath, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create sparse ephemeral image: %w", err)
	}
	sizeBytes := int64(cfg.EphemeralSizeGB) << 30
	if err := f.Truncate(sizeBytes); err != nil {
		_ = f.Close()
		return fmt.Errorf("truncate sparse image: %w", err)
	}
	if err := f.Close(); err != nil {
		return err
	}

	if out, err := exec.Command("mkfs.ext4", "-q", "-F", "-m", "0", imgPath).CombinedOutput(); err != nil {
		return fmt.Errorf("mkfs.ext4: %w (%s)", err, strings.TrimSpace(string(out)))
	}

	loopDev, err := AllocFreeLoopDevice()
	if err != nil {
		return err
	}
	if out, err := exec.Command("losetup", "--direct-io=off", loopDev, imgPath).CombinedOutput(); err != nil {
		return fmt.Errorf("losetup %s: %w (%s)", loopDev, err, strings.TrimSpace(string(out)))
	}
	if err := syscall.Mount(loopDev, cfg.EphemeralDir, "ext4", 0, ""); err != nil {
		return fmt.Errorf("mount %s on %s: %w", loopDev, cfg.EphemeralDir, err)
	}
	return nil
}

// MountSeedOverlays mounts /mnt/seed:ro subdirectories onto /opt/hostedtoolcache and
// /opt/ms-playwright via overlayfs with writable upperdirs on /mnt/ephemeral.
func MountSeedOverlays(cfg PodConfig) error {
	overlays := []struct {
		name  string
		lower string
		mount string
	}{
		{"toolcache", filepath.Join(cfg.SeedDir, "toolcache"), cfg.ToolcacheDir},
		{"playwright", filepath.Join(cfg.SeedDir, "ms-playwright"), cfg.PlaywrightDir},
	}
	for _, ov := range overlays {
		if _, err := os.Stat(ov.lower); err != nil {
			continue
		}
		upper := filepath.Join(cfg.EphemeralDir, "overlay-"+ov.name+"-upper")
		work := filepath.Join(cfg.EphemeralDir, "overlay-"+ov.name+"-work")
		for _, dir := range []string{upper, work, ov.mount} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("mkdir %s: %w", dir, err)
			}
		}
		_ = os.Chown(upper, cfg.RunnerUID, cfg.RunnerGID)
		opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", ov.lower, upper, work)
		if err := syscall.Mount("overlay", ov.mount, "overlay", 0, opts); err != nil {
			return fmt.Errorf("mount overlay %s: %w", ov.mount, err)
		}
	}
	return nil
}

// EvacuateCgroups moves current cgroup v2 processes into /sys/fs/cgroup/runner
// and enables controllers in cgroup.subtree_control for inner dockerd.
func EvacuateCgroups() error {
	const root = "/sys/fs/cgroup"
	runnerCG := filepath.Join(root, "runner")
	if err := os.MkdirAll(runnerCG, 0o755); err != nil {
		return nil
	}
	procsRaw, err := os.ReadFile(filepath.Join(root, "cgroup.procs"))
	if err == nil {
		for _, line := range strings.Fields(string(procsRaw)) {
			if _, err := strconv.Atoi(line); err != nil {
				continue
			}
			_ = os.WriteFile(filepath.Join(runnerCG, "cgroup.procs"), []byte(line+"\n"), 0o644)
		}
	}
	availRaw, err := os.ReadFile(filepath.Join(root, "cgroup.controllers"))
	if err == nil {
		var enable []string
		for _, ctrl := range strings.Fields(string(availRaw)) {
			switch ctrl {
			case "cpu", "memory", "pids", "io":
				enable = append(enable, "+"+ctrl)
			}
		}
		if len(enable) > 0 {
			_ = os.WriteFile(filepath.Join(root, "cgroup.subtree_control"), []byte(strings.Join(enable, " ")+"\n"), 0o644)
		}
	}
	return nil
}

// RunnerCredential returns SysProcAttr configured to drop privileges to runner UID/GID.
func RunnerCredential(uid, gid int) *syscall.SysProcAttr {
	return &syscall.SysProcAttr{
		Credential: &syscall.Credential{
			Uid: uint32(uid),
			Gid: uint32(gid),
		},
	}
}
