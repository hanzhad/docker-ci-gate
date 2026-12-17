package vm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

var (
	ErrCapacityReached = errors.New("vm capacity reached")
	validNameRe        = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

type (
	CommandRunner     func(ctx context.Context, name string, args ...string) ([]byte, error)
	StdinRunner       func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)
	BackgroundStarter func(ctx context.Context, name string, args ...string) (Process, error)
	Process           interface {
		PID() int
		Done() <-chan error
		Kill() error
	}
	Spec struct {
		Name, Repo, RunnerID, JITConfig, BaseImage, WorkDir, Binary, SwitchName, SSHUser, SSHKeyPath, EgressProxy string
		JobID                                                                                                     int64
		SlotClass, JobClass                                                                                       config.SlotClass
		CPUs, MemoryMiB                                                                                           int
		EgressMode                                                                                                config.EgressMode
		Headless                                                                                                  bool
	}
	Instance struct {
		Name, Repo, RunnerName string
		JobID                  int64
		SlotClass, JobClass    config.SlotClass
		CreatedAt              time.Time
		Running, Managed       bool
	}
	Driver interface {
		CreateAndStart(ctx context.Context, spec Spec) error
		Stop(ctx context.Context, name string, force bool) error
		Delete(ctx context.Context, name string) error
		List(ctx context.Context) ([]Instance, error)
		CleanupExited(ctx context.Context) error
	}
	Manager struct {
		prof       config.RuntimeProfile
		drv        Driver
		dir, stDir string
		mu         sync.Mutex
		slots      map[string]uint8
		slotGen    map[string]uint64
		gen        uint64
	}
)

func NewManager(profile config.RuntimeProfile, driver Driver, workDir string) (*Manager, error) {
	if !profile.IsVM() || driver == nil {
		return nil, errors.New("invalid vm profile or driver")
	}
	wd := filepath.Clean(def(workDir, filepath.Join(os.TempDir(), "ci-runners-vms")))
	m := &Manager{prof: profile, drv: driver, dir: wd, stDir: filepath.Join(wd, "state"), slots: map[string]uint8{}, slotGen: map[string]uint64{}}
	if profile == config.RuntimeTart {
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if insts, err := driver.List(c); err == nil {
			m.reconcileTart(insts, 0)
		}
		cancel()
	}
	return m, nil
}
func (m *Manager) Start(ctx context.Context, s Spec) error {
	if !validNameRe.MatchString(s.Name) || strings.TrimSpace(s.Repo) == "" || strings.TrimSpace(s.JITConfig) == "" || strings.TrimSpace(s.BaseImage) == "" {
		return errors.New("invalid vm spec")
	}
	s.WorkDir, s.RunnerID, s.JobClass, s.EgressMode = def(s.WorkDir, m.dir), def(s.RunnerID, s.Name), config.SlotClass(def(string(s.JobClass), string(s.SlotClass))), config.EgressMode(def(string(s.EgressMode), string(config.EgressModeAllowlist)))
	if m.prof == config.RuntimeTart {
		m.mu.Lock()
		g := m.gen
		m.mu.Unlock()
		insts, err := m.drv.List(ctx)
		if err != nil {
			return redactErr(err, s.JITConfig)
		}
		m.mu.Lock()
		if m.reconcileTart(insts, g) >= config.MaxTartConcurrentVMs {
			m.mu.Unlock()
			return ErrCapacityReached
		}
	} else {
		m.mu.Lock()
	}
	if m.slots[s.Name] != 0 {
		m.mu.Unlock()
		return fmt.Errorf("vm %q exists", s.Name)
	}
	m.slots[s.Name] = 1
	m.gen++
	m.slotGen[s.Name] = m.gen
	m.mu.Unlock()
	b, _ := json.Marshal(Instance{Name: s.Name, Repo: s.Repo, RunnerName: s.RunnerID, JobID: s.JobID, SlotClass: s.SlotClass, JobClass: s.JobClass, CreatedAt: time.Now().UTC()})
	if err := os.MkdirAll(m.stDir, 0o700); err != nil || os.WriteFile(filepath.Join(m.stDir, s.Name+".json"), b, 0o600) != nil {
		m.setSlot(s.Name, 0)
		return errors.New("write state failed")
	}
	if err := m.drv.CreateAndStart(ctx, s); err != nil || ctx.Err() != nil {
		if err == nil {
			err = ctx.Err()
		}
		cc, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_ = m.drv.Stop(cc, s.Name, true)
		_ = m.drv.Delete(cc, s.Name)
		cancel()
		m.drop(s.Name)
		return redactErr(err, s.JITConfig)
	}
	m.setSlot(s.Name, 2)
	return nil
}
func (m *Manager) Stop(ctx context.Context, name string) error { return m.teardown(ctx, name, false) }
func (m *Manager) ForceRemove(ctx context.Context, name string) error {
	return m.teardown(ctx, name, true)
}
func (m *Manager) teardown(ctx context.Context, name string, force bool) error {
	if _, err := os.Stat(filepath.Join(m.stDir, name+".json")); !validNameRe.MatchString(name) || err != nil {
		return fmt.Errorf("vm %q not managed", name)
	}
	se := m.drv.Stop(ctx, name, force)
	if se != nil && !force {
		return se
	}
	de := m.drv.Delete(ctx, name)
	if de == nil {
		m.drop(name)
	}
	return errors.Join(se, de)
}
func (m *Manager) List(ctx context.Context) ([]Instance, error) {
	m.mu.Lock()
	g := m.gen
	m.mu.Unlock()
	insts, err := m.drv.List(ctx)
	if err != nil {
		return nil, err
	}
	if m.prof == config.RuntimeTart {
		m.mu.Lock()
		m.reconcileTart(insts, g)
		m.mu.Unlock()
	}
	st := m.states()
	for i := range insts {
		if v, ok := st[insts[i].Name]; ok {
			insts[i].Repo, insts[i].RunnerName, insts[i].JobID, insts[i].SlotClass, insts[i].JobClass, insts[i].CreatedAt, insts[i].Managed = v.Repo, v.RunnerName, v.JobID, v.SlotClass, v.JobClass, v.CreatedAt, true
		}
	}
	return insts, nil
}
func (m *Manager) CleanupExited(ctx context.Context) error {
	m.mu.Lock()
	g := m.gen
	m.mu.Unlock()
	insts, err := m.drv.List(ctx)
	if err != nil {
		return err
	}
	run, st := map[string]bool{}, m.states()
	for _, i := range insts {
		run[i.Name] = i.Running
	}
	var errs []error
	for n := range st {
		if !m.isProtected(n, g) && !run[n] {
			if err := m.drv.Delete(ctx, n); err != nil {
				errs = append(errs, err)
			} else {
				m.drop(n)
			}
		}
	}
	if ents, err := os.ReadDir(m.dir); err == nil {
		for _, e := range ents {
			if n := e.Name(); e.IsDir() && n != "state" && n[0] != '.' && !m.isProtected(n, g) && !run[n] && st[n].Name == "" {
				_ = os.RemoveAll(filepath.Join(m.dir, n))
			}
		}
	}
	return errors.Join(append(errs, m.drv.CleanupExited(ctx))...)
}
func (m *Manager) isProtected(n string, listGen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.slots[n] == 1 || m.slotGen[n] > listGen
}
func (m *Manager) drop(n string) {
	_ = os.Remove(filepath.Join(m.stDir, n+".json"))
	_ = os.RemoveAll(filepath.Join(m.dir, n))
	m.setSlot(n, 0)
}
func (m *Manager) reconcileTart(insts []Instance, startGen uint64) int {
	seen := map[string]bool{}
	for _, i := range insts {
		if i.Running {
			seen[i.Name] = true
		}
	}
	if startGen == m.gen {
		for k, v := range m.slots {
			if v == 2 && !seen[k] {
				delete(m.slots, k)
				delete(m.slotGen, k)
			}
		}
	}
	n := len(seen)
	for k := range m.slots {
		if !seen[k] {
			n++
		}
	}
	return n
}
func (m *Manager) setSlot(n string, val uint8) {
	m.mu.Lock()
	m.gen++
	if val == 0 {
		delete(m.slots, n)
		delete(m.slotGen, n)
	} else {
		m.slots[n] = val
		m.slotGen[n] = m.gen
	}
	m.mu.Unlock()
}
func (m *Manager) states() map[string]Instance {
	out := map[string]Instance{}
	if ents, err := os.ReadDir(m.stDir); err == nil {
		for _, e := range ents {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
				if raw, err := os.ReadFile(filepath.Join(m.stDir, e.Name())); err == nil {
					var st Instance
					if json.Unmarshal(raw, &st) == nil && st.Name != "" {
						out[st.Name] = st
					}
				}
			}
		}
	}
	return out
}
func def(v, fb string) string {
	if s := strings.TrimSpace(v); s != "" {
		return s
	}
	return fb
}
func defaultCmd(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}
func defaultStdin(ctx context.Context, in []byte, name string, args ...string) ([]byte, error) {
	c := exec.CommandContext(ctx, name, args...)
	c.Stdin = bytes.NewReader(in)
	return c.CombinedOutput()
}

type osProcess struct {
	*exec.Cmd
	done chan error
}

func (p *osProcess) PID() int           { return p.Process.Pid }
func (p *osProcess) Done() <-chan error { return p.done }
func (p *osProcess) Kill() error        { return p.Process.Kill() }
func defaultBG(ctx context.Context, name string, args ...string) (Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c := exec.Command(name, args...)
	if err := c.Start(); err != nil {
		return nil, err
	}
	d := make(chan error, 1)
	go func() { d <- c.Wait(); close(d) }()
	return &osProcess{c, d}, nil
}
func cmdErr(op string, out []byte, err error) error {
	return fmt.Errorf("%s: %w (%s)", op, err, bytes.TrimSpace(out))
}
func redactErr(err error, secret string) error {
	if err != nil && secret != "" && strings.Contains(err.Error(), secret) {
		return errors.New(strings.ReplaceAll(err.Error(), secret, "[REDACTED]"))
	}
	return err
}
func isNotFound(out []byte, err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(string(out) + " " + err.Error())
	return strings.Contains(s, "not found") || strings.Contains(s, "does not exist") || strings.Contains(s, "no such") || strings.Contains(s, "not running")
}
func psJSON(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	for _, r := range string(b) {
		if r == '\'' || r > 0x7f {
			fmt.Fprintf(&sb, `\u%04x`, r)
		} else {
			sb.WriteRune(r)
		}
	}
	return sb.String(), nil
}
func winLaunch(shut string) string {
	return `$b64=[Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes(($c|ConvertTo-Json -Compress)));$in='$g=[Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('''+$b64+'''))|ConvertFrom-Json;$env:JITCONFIG=$g.JIT;$env:CI_RUNNERS_EGRESS_MODE=$g.Mode;if($g.Proxy){$env:HTTP_PROXY=$g.Proxy;$env:HTTPS_PROXY=$g.Proxy};& Runner.Listener.exe --jitconfig $env:JITCONFIG;` + shut + `';Start-Process powershell.exe -WindowStyle Hidden -ArgumentList '-NoProfile','-NonInteractive','-EncodedCommand',[Convert]::ToBase64String([Text.Encoding]::Unicode.GetBytes($in))`
}
