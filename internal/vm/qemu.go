package vm

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

type GuestExecFunc func(ctx context.Context, sockPath, path string, args []string, stdin []byte) error
type QEMUDriver struct {
	cmd       CommandRunner
	gx        GuestExecFunc
	dir, sock string
	mu        sync.Mutex
	dirs      map[string]string
}

func NewQEMUDriver(cmd CommandRunner, guestExec GuestExecFunc, workDir, socketDir string) *QEMUDriver {
	if cmd == nil {
		cmd = defaultCmd
	}
	if guestExec == nil {
		guestExec = defaultQEMUGuestExec
	}
	return &QEMUDriver{cmd: cmd, gx: guestExec, dir: filepath.Clean(def(workDir, filepath.Join(os.TempDir(), "ci-runners-vms"))), sock: filepath.Clean(def(socketDir, filepath.Join(os.TempDir(), "ci-vm"))), dirs: map[string]string{}}
}

func (d *QEMUDriver) socks(name string) (string, string, error) {
	sum := sha256.Sum256([]byte(name))
	h := hex.EncodeToString(sum[:4])
	qmp, qga := filepath.Join(d.sock, h+"-qmp.sock"), filepath.Join(d.sock, h+"-qga.sock")
	if len(qmp) > 104 || len(qga) > 104 {
		return "", "", errors.New("socket path > 104 bytes")
	}
	return qmp, qga, nil
}
func (d *QEMUDriver) dirFor(name string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return def(d.dirs[name], d.dir)
}

func (d *QEMUDriver) CreateAndStart(ctx context.Context, s Spec) error {
	wd := filepath.Clean(def(s.WorkDir, d.dir))
	d.mu.Lock()
	d.dirs[s.Name] = wd
	d.mu.Unlock()
	vmDir := filepath.Join(wd, s.Name)
	if err := errors.Join(os.MkdirAll(vmDir, 0o700), os.MkdirAll(d.sock, 0o700), os.Chmod(d.sock, 0o700)); err != nil {
		return err
	}
	qmp, qga, err := d.socks(s.Name)
	if err != nil {
		return err
	}
	ov, pid := filepath.Join(vmDir, "overlay.qcow2"), filepath.Join(vmDir, "qemu.pid")
	if out, err := d.cmd(ctx, "qemu-img", "create", "-f", "qcow2", "-F", "qcow2", "-b", s.BaseImage, ov); err != nil {
		return cmdErr("qemu-img", out, err)
	}
	netdev := fmt.Sprintf("user,id=net0,restrict=on,guestfwd=tcp:10.0.2.250:3128-tcp:%s", proxyHostPort(s.EgressProxy))
	if s.EgressMode == config.EgressModeDirect {
		netdev = "user,id=net0"
		if sw := strings.TrimSpace(s.SwitchName); sw != "" {
			netdev = "bridge,id=net0,br=" + sw
		}
	}
	bin := "qemu-system-x86_64"
	if runtime.GOARCH == "arm64" {
		bin = "qemu-system-aarch64"
	}
	args := []string{"-enable-kvm", "-cpu", "host"}
	if s.CPUs > 0 {
		args = append(args, "-smp", strconv.Itoa(s.CPUs))
	}
	if s.MemoryMiB > 0 {
		args = append(args, "-m", strconv.Itoa(s.MemoryMiB))
	}
	args = append(args, "-drive", "file="+ov+",if=virtio,format=qcow2", "-display", "none", "-daemonize", "-pidfile", pid, "-qmp", "unix:"+qmp+",server,nowait", "-device", "virtio-serial", "-chardev", "socket,path="+qga+",server=on,wait=off,id=qga0", "-device", "virtserialport,chardev=qga0,name=org.qemu.guest-agent.0", "-netdev", netdev, "-device", "virtio-net-pci,netdev=net0")
	if out, err := d.cmd(ctx, def(s.Binary, bin), args...); err != nil {
		return cmdErr("qemu start", out, err)
	}
	if _, err := os.Stat(qga); err == nil && os.Chmod(qga, 0o600) != nil {
		return errors.New("chmod qga failed")
	}
	px := ""
	if s.EgressMode != config.EgressModeDirect {
		px = "http://10.0.2.250:3128"
	}
	j, err := psJSON(struct{ JIT, Mode, Proxy string }{s.JITConfig, string(s.EgressMode), px})
	if err != nil {
		return err
	}
	return redactErr(d.gx(ctx, qga, "powershell.exe", []string{"-NoProfile", "-NonInteractive", "-Command", "-"}, []byte("$c='"+j+"'|ConvertFrom-Json;"+winLaunch("shutdown /s /t 0")+"\n")), s.JITConfig)
}

func (d *QEMUDriver) Stop(ctx context.Context, name string, force bool) error {
	pid := 0
	if raw, err := os.ReadFile(filepath.Join(d.dirFor(name), name, "qemu.pid")); err == nil {
		pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
	}
	if force {
		if pid > 0 {
			return killProcess(pid)
		}
		return nil
	}
	if qmp, _, err := d.socks(name); err == nil {
		if c, e := net.DialTimeout("unix", qmp, 2*time.Second); e == nil {
			_, _ = c.Write([]byte("{\"execute\":\"qmp_capabilities\"}\n{\"execute\":\"system_powerdown\"}\n"))
			_ = c.Close()
		}
	}
	for dl := time.Now().Add(2 * time.Second); pid > 0 && isProcessAlive(pid) && time.Now().Before(dl) && ctx.Err() == nil; {
		time.Sleep(50 * time.Millisecond)
	}
	return nil
}

func (d *QEMUDriver) Delete(_ context.Context, name string) error {
	qmp, qga, _ := d.socks(name)
	for _, p := range []string{qmp, qga} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	wd := d.dirFor(name)
	d.mu.Lock()
	delete(d.dirs, name)
	d.mu.Unlock()
	return os.RemoveAll(filepath.Join(wd, name))
}

func (d *QEMUDriver) List(context.Context) ([]Instance, error) {
	seenDirs := map[string]bool{d.dir: true}
	d.mu.Lock()
	for _, wd := range d.dirs {
		seenDirs[wd] = true
	}
	d.mu.Unlock()
	seenVMs := map[string]bool{}
	var out []Instance
	for wd := range seenDirs {
		ents, err := os.ReadDir(wd)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		for _, e := range ents {
			if n := e.Name(); e.IsDir() && n != "state" && n[0] != '.' && !seenVMs[n] {
				if raw, err := os.ReadFile(filepath.Join(wd, n, "qemu.pid")); err == nil {
					pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
					seenVMs[n] = true
					out = append(out, Instance{Name: n, Running: isProcessAlive(pid), Managed: true})
				}
			}
		}
	}
	return out, nil
}
func (d *QEMUDriver) CleanupExited(context.Context) error { return nil }

func defaultQEMUGuestExec(ctx context.Context, sockPath, path string, args []string, stdin []byte) error {
	var dl net.Dialer
	c, err := dl.DialContext(ctx, "unix", sockPath)
	if err != nil {
		return err
	}
	defer c.Close()
	if t, ok := ctx.Deadline(); ok {
		_ = c.SetDeadline(t)
	}
	b, _ := json.Marshal(map[string]any{"execute": "guest-exec", "arguments": map[string]any{"path": path, "arg": args, "input-data": base64.StdEncoding.EncodeToString(stdin), "capture-output": false}})
	if _, err := c.Write(append(b, '\n')); err != nil {
		return err
	}
	line, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		return err
	}
	var resp struct{ Error *struct{ Desc string } }
	if json.Unmarshal(line, &resp) == nil && resp.Error != nil {
		return errors.New(resp.Error.Desc)
	}
	return nil
}

func proxyHostPort(raw string) string {
	s := strings.TrimSpace(raw)
	if u, err := url.Parse(s); strings.Contains(s, "://") && err == nil && u.Host != "" {
		s = u.Host
	}
	if _, _, err := net.SplitHostPort(s); err == nil {
		return s
	}
	return "127.0.0.1:3128"
}
