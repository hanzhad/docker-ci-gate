package daemon

import (
	"context"
	"errors"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/scheduler"
	"github.com/hanzhad/self-hosted-ci-runners/internal/vm"
)

var _ DockerClient = (*VMPodClient)(nil)
var errNilVMManager = errors.New("vm manager must not be nil")

// VMPodClient adapts *vm.Manager to DockerClient for native VM runtime profiles.
type VMPodClient struct {
	mgr   *vm.Manager
	vmCfg config.VMConfig
}

// NewVMPodClient constructs a DockerClient backed by mgr and static VM config.
func NewVMPodClient(mgr *vm.Manager, vmCfg config.VMConfig) *VMPodClient {
	return &VMPodClient{mgr: mgr, vmCfg: vmCfg}
}

func (c *VMPodClient) ListPods(ctx context.Context) ([]scheduler.PodState, error) {
	if c == nil || c.mgr == nil {
		return nil, errNilVMManager
	}
	insts, err := c.mgr.List(ctx)
	if err != nil {
		return nil, err
	}
	pods := make([]scheduler.PodState, 0, len(insts))
	for _, inst := range insts {
		if !inst.Running || !inst.Managed {
			continue
		}
		rn, jc := inst.RunnerName, inst.JobClass
		if rn == "" {
			rn = inst.Name
		}
		if jc == "" {
			jc = inst.SlotClass
		}
		pods = append(pods, scheduler.PodState{Name: inst.Name, Repo: inst.Repo, RunnerName: rn, JobID: inst.JobID, SlotClass: inst.SlotClass, JobClass: jc, CreatedAt: inst.CreatedAt})
	}
	return pods, nil
}

func (c *VMPodClient) CleanupExitedPods(ctx context.Context) error {
	if c == nil || c.mgr == nil {
		return errNilVMManager
	}
	return c.mgr.CleanupExited(ctx)
}

func (c *VMPodClient) RunPod(ctx context.Context, spec RunPodSpec) error {
	if c == nil || c.mgr == nil {
		return errNilVMManager
	}
	return c.mgr.Start(ctx, vm.Spec{
		Name: spec.Name, Repo: spec.Repo, RunnerID: spec.RunnerID, JITConfig: spec.JITConfig,
		BaseImage: c.vmCfg.BaseImage, WorkDir: c.vmCfg.WorkDir, Binary: c.vmCfg.Binary,
		SwitchName: c.vmCfg.SwitchName, SSHUser: c.vmCfg.SSHUser, SSHKeyPath: c.vmCfg.SSHKeyPath,
		EgressProxy: spec.EgressProxy, JobID: spec.JobID, SlotClass: spec.SlotClass,
		JobClass: spec.JobClass, CPUs: spec.CPUs, MemoryMiB: spec.MemoryMiB,
		EgressMode: spec.EgressMode, Headless: c.vmCfg.Headless == nil || *c.vmCfg.Headless,
	})
}

func (c *VMPodClient) StopPod(ctx context.Context, podName string) error {
	if c == nil || c.mgr == nil {
		return errNilVMManager
	}
	return c.mgr.Stop(ctx, podName)
}

func (c *VMPodClient) ForceRemovePod(ctx context.Context, podName string) error {
	if c == nil || c.mgr == nil {
		return errNilVMManager
	}
	return c.mgr.ForceRemove(ctx, podName)
}
