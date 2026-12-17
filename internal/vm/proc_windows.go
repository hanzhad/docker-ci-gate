//go:build windows

package vm

import (
	"os"
	"syscall"
	"unsafe"
)

var pExit = syscall.NewLazyDLL("kernel32.dll").NewProc("GetExitCodeProcess")

func isProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(0x1000, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var c uint32
	r, _, _ := pExit.Call(uintptr(h), uintptr(unsafe.Pointer(&c)))
	return r != 0 && c == 259
}
func killProcess(pid int) error {
	if p, err := os.FindProcess(pid); pid > 0 && err == nil {
		_ = p.Kill()
	}
	return nil
}
