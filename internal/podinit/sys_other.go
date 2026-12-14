//go:build !linux

package podinit

import (
	"errors"
	"syscall"
)

// WithScopedUmask executes fn directly on non-Linux hosts.
func WithScopedUmask(_ int, fn func() error) error {
	return fn()
}

// ChownSocket is a no-op on non-Linux hosts.
func ChownSocket(_ string, _, _ int) error {
	return nil
}

// PrepareKataFS is only supported on Linux micro-VMs.
func PrepareKataFS() error {
	return errors.New("ci-pod-init requires Linux")
}

// SetupEphemeralExt4 is only supported on Linux micro-VMs.
func SetupEphemeralExt4(_ PodConfig) error {
	return errors.New("ci-pod-init requires Linux")
}

// MountSeedOverlays is only supported on Linux micro-VMs.
func MountSeedOverlays(_ PodConfig) error {
	return errors.New("ci-pod-init requires Linux")
}

// EvacuateCgroups is only supported on Linux micro-VMs.
func EvacuateCgroups() error {
	return errors.New("ci-pod-init requires Linux")
}

// EvacuateCgroupsAt is only supported on Linux micro-VMs.
func EvacuateCgroupsAt(_ string) error {
	return errors.New("ci-pod-init requires Linux")
}

// EvacuateCgroupsForProfile is only supported on Linux pods.
func EvacuateCgroupsForProfile(_ string) error {
	return errors.New("ci-pod-init requires Linux")
}

// RunnerCredential returns nil on non-Linux hosts.
func RunnerCredential(_, _ int) *syscall.SysProcAttr {
	return nil
}
