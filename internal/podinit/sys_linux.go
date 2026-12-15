//go:build linux

package podinit

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

const (
	loopCtlGetFree   = 0x4C82
	loopControlPath  = "/dev/loop-control"
	loopControlMajor = 10
	loopControlMinor = 237
	loopBlockMajor   = 7
)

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
	return prepareKataFSWith(syscall.Unmount, syscall.Mount)
}

func prepareKataFSWith(
	unmount func(target string, flags int) error,
	mount func(source, target, fstype string, flags uintptr, data string) error,
) error {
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
		if err := unmount(p, syscall.MNT_DETACH); err != nil {
			if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.EINVAL) {
				continue
			}
			return fmt.Errorf("unmount %s: %w", p, err)
		}
	}
	for _, rwPath := range []string{"/sys", "/sys/fs/cgroup"} {
		if err := mount("", rwPath, "", syscall.MS_REMOUNT, ""); err != nil {
			return fmt.Errorf("remount %s rw: %w", rwPath, err)
		}
	}
	return nil
}

// mkdev encodes Linux major/minor device numbers into the kernel dev_t layout.
func mkdev(major, minor uint32) uint64 {
	dev := (uint64(major) & 0x00000fff) << 8
	dev |= (uint64(major) & 0xfffff000) << 32
	dev |= (uint64(minor) & 0x000000ff) << 0
	dev |= (uint64(minor) & 0xffffff00) << 12
	return dev
}

// ensureDeviceNode creates a character or block device node if path does not exist.
func ensureDeviceNode(path string, mode uint32, major, minor uint32) error {
	return ensureDeviceNodeWith(path, mode, major, minor, os.Stat, syscall.Mknod)
}

func ensureDeviceNodeWith(
	path string,
	mode uint32,
	major, minor uint32,
	statFn func(string) (os.FileInfo, error),
	mknodFn func(string, uint32, int) error,
) error {
	_, err := statFn(path)
	if err == nil {
		return nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	if err := mknodFn(path, mode, int(mkdev(major, minor))); err != nil && !errors.Is(err, syscall.EEXIST) {
		return fmt.Errorf("mknod %s (%d:%d): %w", path, major, minor, err)
	}
	return nil
}

// AllocFreeLoopDevice queries /dev/loop-control via LOOP_CTL_GET_FREE and returns /dev/loop<N>.
// It creates /dev/loop-control and /dev/loop<N> via mknod when missing.
func AllocFreeLoopDevice() (string, error) {
	return allocFreeLoopDeviceWith(ensureDeviceNode, loopCtlGetFreeIndex)
}

func allocFreeLoopDeviceWith(
	ensureNode func(path string, mode uint32, major, minor uint32) error,
	getFree func(controlPath string) (int, error),
) (string, error) {
	if err := ensureNode(loopControlPath, syscall.S_IFCHR|0o660, loopControlMajor, loopControlMinor); err != nil {
		return "", err
	}
	idx, err := getFree(loopControlPath)
	if err != nil {
		return "", err
	}
	if idx < 0 || uint64(idx) > math.MaxUint32 {
		return "", fmt.Errorf("LOOP_CTL_GET_FREE: invalid loop index %d", idx)
	}
	devPath := fmt.Sprintf("/dev/loop%d", idx)
	if err := ensureNode(devPath, syscall.S_IFBLK|0o660, loopBlockMajor, uint32(idx)); err != nil {
		return "", err
	}
	return devPath, nil
}

func loopCtlGetFreeIndex(controlPath string) (int, error) {
	f, err := os.OpenFile(controlPath, os.O_RDWR, 0)
	if err != nil {
		return -1, fmt.Errorf("open %s: %w", controlPath, err)
	}
	defer f.Close()

	num, _, errno := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), loopCtlGetFree, 0)
	if errno != 0 {
		return -1, fmt.Errorf("LOOP_CTL_GET_FREE: %w", errno)
	}
	return int(num), nil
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
	return mountSeedOverlaysWith(cfg, syscall.Mount, func(name string, args ...string) ([]byte, error) {
		return exec.Command(name, args...).CombinedOutput()
	}, os.Chown)
}

func chownDirs(root string, uid, gid int, chownFn func(string, int, int) error) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		if err := chownFn(path, uid, gid); err != nil {
			return fmt.Errorf("chown %s: %w", path, err)
		}
		return nil
	})
}

func mountSeedOverlaysWith(
	cfg PodConfig,
	mountFn func(source, target, fstype string, flags uintptr, data string) error,
	runCmd func(name string, args ...string) ([]byte, error),
	chownFn func(string, int, int) error,
) error {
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
			if err := os.MkdirAll(ov.mount, 0o755); err != nil {
				return fmt.Errorf("mkdir %s: %w", ov.mount, err)
			}
			if err := chownDirs(ov.mount, cfg.RunnerUID, cfg.RunnerGID, chownFn); err != nil {
				return err
			}
			continue
		}
		upper := filepath.Join(cfg.EphemeralDir, "overlay-"+ov.name+"-upper")
		work := filepath.Join(cfg.EphemeralDir, "overlay-"+ov.name+"-work")
		for _, dir := range []string{upper, work, ov.mount} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("mkdir %s: %w", dir, err)
			}
		}
		if err := chownFn(upper, cfg.RunnerUID, cfg.RunnerGID); err != nil {
			return fmt.Errorf("chown %s: %w", upper, err)
		}
		opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", ov.lower, upper, work)
		err := mountFn("overlay", ov.mount, "overlay", 0, opts)
		if err == nil {
			if err := chownDirs(ov.mount, cfg.RunnerUID, cfg.RunnerGID, chownFn); err != nil {
				return err
			}
			continue
		}
		if cfg.RuntimeProfile != "sysbox" {
			return fmt.Errorf("mount overlay %s: %w", ov.mount, err)
		}
		if !errors.Is(err, syscall.EPERM) && !errors.Is(err, syscall.EINVAL) {
			return fmt.Errorf("mount overlay %s: %w", ov.mount, err)
		}
		retryErr := mountFn("overlay", ov.mount, "overlay", 0, "userxattr,"+opts)
		if retryErr == nil {
			if err := chownDirs(ov.mount, cfg.RunnerUID, cfg.RunnerGID, chownFn); err != nil {
				return err
			}
			continue
		}
		if !errors.Is(retryErr, syscall.EPERM) {
			return fmt.Errorf("mount overlay %s (userxattr): %w", ov.mount, retryErr)
		}
		src := strings.TrimRight(ov.lower, "/") + "/."
		if out, cpErr := runCmd("cp", "-a", src, ov.mount); cpErr != nil {
			return fmt.Errorf("copy seed %s to %s: %w (%s)", ov.lower, ov.mount, cpErr, strings.TrimSpace(string(out)))
		}
		owner := fmt.Sprintf("%d:%d", cfg.RunnerUID, cfg.RunnerGID)
		if out, chownErr := runCmd("chown", "-R", owner, ov.mount); chownErr != nil {
			return fmt.Errorf("chown seed %s: %w (%s)", ov.mount, chownErr, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

// EvacuateCgroups moves current cgroup v2 processes into /sys/fs/cgroup/runner
// and enables controllers in cgroup.subtree_control for inner dockerd.
func EvacuateCgroups() error {
	return EvacuateCgroupsAt("/sys/fs/cgroup")
}

// EvacuateCgroupsForProfile moves cgroup processes and enables controllers for profile.
// When profile is sysbox, EROFS or EPERM on cgroup.subtree_control is tolerated only
// inside an isolated root cgroup v2 namespace with cgroup.controllers present.
func EvacuateCgroupsForProfile(profile string) error {
	return evacuateCgroupsForProfileWith(profile, "/sys/fs/cgroup", "/proc/self/cgroup", EvacuateCgroupsAt)
}

func evacuateCgroupsForProfileWith(
	profile string,
	cgroupRoot string,
	procSelfCgroupPath string,
	evacuate func(string) error,
) error {
	err := evacuate(cgroupRoot)
	if err == nil {
		return nil
	}
	if profile != "sysbox" {
		return err
	}
	if !errors.Is(err, syscall.EROFS) && !errors.Is(err, syscall.EPERM) {
		return err
	}
	if !strings.Contains(err.Error(), "enable cgroup controllers") && !strings.Contains(err.Error(), "cgroup.subtree_control") {
		return err
	}
	if !isIsolatedRootCgroupV2(cgroupRoot, procSelfCgroupPath) {
		return err
	}
	return nil
}

func isIsolatedRootCgroupV2(cgroupRoot, procSelfCgroupPath string) bool {
	if _, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers")); err != nil {
		return false
	}
	raw, err := os.ReadFile(procSelfCgroupPath)
	if err != nil {
		return false
	}
	hasRootV2 := false
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "0::") {
			if trimmed != "0::/" {
				return false
			}
			hasRootV2 = true
		}
	}
	return hasRootV2
}

// EvacuateCgroupsAt moves processes in root/cgroup.procs into root/runner
// and enables supported controllers in root/cgroup.subtree_control.
func EvacuateCgroupsAt(root string) error {
	runnerCG := filepath.Join(root, "runner")
	if err := os.MkdirAll(runnerCG, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", runnerCG, err)
	}
	procsRaw, err := os.ReadFile(filepath.Join(root, "cgroup.procs"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s/cgroup.procs: %w", root, err)
	}
	if err == nil {
		for _, line := range strings.Fields(string(procsRaw)) {
			if _, err := strconv.Atoi(line); err != nil {
				continue
			}
			if werr := os.WriteFile(filepath.Join(runnerCG, "cgroup.procs"), []byte(line+"\n"), 0o644); werr != nil && !errors.Is(werr, syscall.ESRCH) {
				return fmt.Errorf("move pid %s to %s: %w", line, runnerCG, werr)
			}
		}
	}
	availRaw, err := os.ReadFile(filepath.Join(root, "cgroup.controllers"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s/cgroup.controllers: %w", root, err)
	}
	if err == nil {
		var enable []string
		for _, ctrl := range strings.Fields(string(availRaw)) {
			switch ctrl {
			case "cpu", "memory", "pids", "io":
				enable = append(enable, "+"+ctrl)
			}
		}
		if len(enable) > 0 {
			if werr := os.WriteFile(filepath.Join(root, "cgroup.subtree_control"), []byte(strings.Join(enable, " ")+"\n"), 0o644); werr != nil {
				return fmt.Errorf("enable cgroup controllers %v: %w", enable, werr)
			}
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
