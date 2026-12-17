package vm

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

type tartVM struct {
	bin  string
	proc Process
}
type TartDriver struct {
	cmd   CommandRunner
	stdin StdinRunner
	bg    BackgroundStarter
	mu    sync.Mutex
	bin   string
	vms   map[string]tartVM
}

func NewTartDriver(cmd CommandRunner, stdin StdinRunner, bg BackgroundStarter) *TartDriver {
	if cmd == nil {
		cmd = defaultCmd
	}
	if stdin == nil {
		stdin = defaultStdin
	}
	if bg == nil {
		bg = defaultBG
	}
	return &TartDriver{cmd: cmd, stdin: stdin, bg: bg, bin: "tart", vms: map[string]tartVM{}}
}

func (d *TartDriver) CreateAndStart(ctx context.Context, s Spec) error {
	bin := def(s.Binary, "tart")
	d.mu.Lock()
	if strings.TrimSpace(s.Binary) != "" {
		d.bin = bin
	}
	d.vms[s.Name] = tartVM{bin: bin}
	d.mu.Unlock()
	if out, err := d.cmd(ctx, bin, "clone", s.BaseImage, s.Name); err != nil {
		return cmdErr("tart clone", out, err)
	}
	if args := []string{"set", s.Name}; s.CPUs > 0 || s.MemoryMiB > 0 {
		if s.CPUs > 0 {
			args = append(args, "--cpu", strconv.Itoa(s.CPUs))
		}
		if s.MemoryMiB > 0 {
			args = append(args, "--memory", strconv.Itoa(s.MemoryMiB))
		}
		if out, err := d.cmd(ctx, bin, args...); err != nil {
			return cmdErr("tart set", out, err)
		}
	}
	proc, err := d.bg(ctx, bin, "run", "--no-graphics", s.Name)
	if err != nil {
		return err
	}
	d.mu.Lock()
	d.vms[s.Name] = tartVM{bin: bin, proc: proc}
	d.mu.Unlock()
	ic, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		out, e := d.cmd(ic, bin, "ip", "--wait", "30", s.Name)
		if e != nil {
			e = cmdErr("tart ip", out, e)
		}
		done <- e
	}()
	select {
	case err := <-done:
		cancel()
		if err != nil {
			return err
		}
	case e := <-proc.Done():
		cancel()
		<-done
		return fmt.Errorf("tart exited early: %v", e)
	}
	q := func(v string) string { return "'" + strings.ReplaceAll(v, "'", "'\"'\"'") + "'" }
	px := ""
	if s.EgressMode != config.EgressModeDirect && strings.TrimSpace(s.EgressProxy) != "" {
		p := q(strings.TrimSpace(s.EgressProxy))
		px = "export HTTP_PROXY=" + p + " HTTPS_PROXY=" + p + "\n"
	}
	sc := "export JITCONFIG=" + q(s.JITConfig) + "\nexport CI_RUNNERS_EGRESS_MODE=" + q(string(s.EgressMode)) + "\n" + px + "nohup sh -c 'Runner.Listener --jitconfig \"$JITCONFIG\" || true; sudo shutdown -h now' >/dev/null 2>&1 </dev/null &\n"
	if out, err := d.stdin(ctx, []byte(sc), bin, "exec", "-i", s.Name, "sh", "-s"); err != nil {
		return redactErr(cmdErr("tart exec", out, err), s.JITConfig)
	}
	return nil
}

func (d *TartDriver) Stop(ctx context.Context, name string, force bool) error {
	d.mu.Lock()
	vm, defBin := d.vms[name], def(d.bin, "tart")
	d.mu.Unlock()
	out, err := d.cmd(ctx, def(vm.bin, defBin), "stop", name)
	if force && vm.proc != nil {
		_ = vm.proc.Kill()
	}
	if err != nil && !isNotFound(out, err) {
		return cmdErr("tart stop", out, err)
	}
	return nil
}

func (d *TartDriver) Delete(ctx context.Context, name string) error {
	d.mu.Lock()
	bin := def(d.vms[name].bin, def(d.bin, "tart"))
	delete(d.vms, name)
	d.mu.Unlock()
	if out, err := d.cmd(ctx, bin, "delete", name); err != nil && !isNotFound(out, err) {
		return cmdErr("tart delete", out, err)
	}
	return nil
}

func (d *TartDriver) List(ctx context.Context) ([]Instance, error) {
	d.mu.Lock()
	bin := def(d.bin, "tart")
	d.mu.Unlock()
	out, err := d.cmd(ctx, bin, "list", "--format", "json")
	if err != nil {
		return nil, cmdErr("tart list", out, err)
	}
	if len(strings.TrimSpace(string(out))) == 0 {
		return nil, nil
	}
	var raw []struct {
		Name, State string
		Running     bool
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, err
	}
	insts := make([]Instance, 0, len(raw))
	for _, r := range raw {
		if r.Name != "" {
			insts = append(insts, Instance{Name: r.Name, Running: r.Running || strings.EqualFold(r.State, "running")})
		}
	}
	return insts, nil
}
func (d *TartDriver) CleanupExited(context.Context) error { return nil }
