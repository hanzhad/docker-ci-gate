package vm

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

type HyperVDriver struct {
	stdin    StdinRunner
	dir, bin string
	mu       sync.Mutex
	dirs     map[string]string
}

func NewHyperVDriver(stdin StdinRunner, workDir, binary string) *HyperVDriver {
	if stdin == nil {
		stdin = defaultStdin
	}
	return &HyperVDriver{stdin: stdin, dir: filepath.Clean(def(workDir, filepath.Join(os.TempDir(), "ci-runners-vms"))), bin: def(binary, "powershell.exe"), dirs: map[string]string{}}
}
func (d *HyperVDriver) runPS(ctx context.Context, bin string, payload any, body string) ([]byte, error) {
	j, err := psJSON(payload)
	if err != nil {
		return nil, err
	}
	return d.stdin(ctx, []byte("$ErrorActionPreference='Stop'\n$c='"+j+"'|ConvertFrom-Json\n"+body), def(bin, d.bin), "-NoProfile", "-NonInteractive", "-Command", "-")
}
func (d *HyperVDriver) CreateAndStart(ctx context.Context, s Spec) error {
	wd := filepath.Clean(def(s.WorkDir, d.dir))
	d.mu.Lock()
	d.dirs[s.Name] = wd
	d.mu.Unlock()
	vmDir := filepath.Join(wd, s.Name)
	if err := os.MkdirAll(vmDir, 0o700); err != nil {
		return err
	}
	px := ""
	if s.EgressMode != config.EgressModeDirect {
		px = strings.TrimSpace(s.EgressProxy)
	}
	p := struct {
		Name, Base, Diff, Sw, JIT, Mode, Proxy string
		CPUs, Mem                              int
	}{s.Name, s.BaseImage, filepath.Join(vmDir, "diff.vhdx"), s.SwitchName, s.JITConfig, string(s.EgressMode), px, s.CPUs, s.MemoryMiB}
	body := "New-VHD -Path $c.Diff -ParentPath $c.Base -Differencing|Out-Null\n$a=@{Name=$c.Name;VHDPath=$c.Diff;MemoryStartupBytes=([int64]$c.Mem*1MB);Generation=2}\nif($c.Sw){$a.SwitchName=$c.Sw}\nNew-VM @a|Out-Null\nif($c.CPUs -gt 0){Set-VMProcessor -VMName $c.Name -Count $c.CPUs}\nDisable-VMIntegrationService -VMName $c.Name -Name 'Guest Service Interface' -ErrorAction SilentlyContinue\nStart-VM -Name $c.Name\n$dl=(Get-Date).AddSeconds(30)\nwhile((Get-Date) -lt $dl){$hb=Get-VMIntegrationService -VMName $c.Name -Name 'Heartbeat' -ErrorAction SilentlyContinue;if($hb -and $hb.PrimaryStatusDescription -eq 'OK'){break};Start-Sleep -Milliseconds 500}\nInvoke-Command -VMName $c.Name -ScriptBlock {param($c)\n" + winLaunch("Stop-Computer -Force") + "\n} -ArgumentList $c\n"
	if out, err := d.runPS(ctx, s.Binary, p, body); err != nil {
		return redactErr(cmdErr("hyperv start", out, err), s.JITConfig)
	}
	return nil
}
func (d *HyperVDriver) Stop(ctx context.Context, name string, force bool) error {
	if out, err := d.runPS(ctx, "", struct {
		Name  string
		Force bool
	}{name, force}, `if($c.Force){Stop-VM -Name $c.Name -TurnOff -Force -ErrorAction SilentlyContinue}else{Stop-VM -Name $c.Name -Force -ErrorAction SilentlyContinue}`); err != nil && !isNotFound(out, err) {
		return cmdErr("hyperv stop", out, err)
	}
	return nil
}
func (d *HyperVDriver) Delete(ctx context.Context, name string) error {
	if out, err := d.runPS(ctx, "", struct{ Name string }{name}, `Remove-VM -Name $c.Name -Force -ErrorAction SilentlyContinue`); err != nil && !isNotFound(out, err) {
		return cmdErr("hyperv remove", out, err)
	}
	d.mu.Lock()
	wd := def(d.dirs[name], d.dir)
	delete(d.dirs, name)
	d.mu.Unlock()
	return os.RemoveAll(filepath.Join(wd, name))
}
func (d *HyperVDriver) List(ctx context.Context) ([]Instance, error) {
	out, err := d.runPS(ctx, "", struct{}{}, `Get-VM|Select-Object Name,State|ConvertTo-Json -Compress`)
	if err != nil {
		return nil, cmdErr("hyperv list", out, err)
	}
	raw := bytes.TrimSpace(out)
	if len(raw) == 0 {
		return nil, nil
	}
	if raw[0] == '{' {
		raw = append(append([]byte{'['}, raw...), ']')
	}
	var rows []struct {
		Name  string
		State any
	}
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, err
	}
	insts := make([]Instance, 0, len(rows))
	for _, r := range rows {
		if r.Name != "" {
			st, ok := r.State.(string)
			f, fok := r.State.(float64)
			insts = append(insts, Instance{Name: r.Name, Running: (ok && strings.EqualFold(st, "Running")) || (fok && int(f) == 2)})
		}
	}
	return insts, nil
}
func (d *HyperVDriver) CleanupExited(context.Context) error { return nil }
