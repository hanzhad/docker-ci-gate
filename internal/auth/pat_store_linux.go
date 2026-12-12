//go:build linux

package auth

import (
	"fmt"
	"syscall"
)

func defaultTmpfsChecker(path string) error {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return fmt.Errorf("statfs %q: %w", path, err)
	}
	if int64(st.Type) != TmpfsMagic {
		return fmt.Errorf("%w: %q has filesystem magic 0x%x", ErrNotTmpfs, path, uint64(st.Type))
	}
	return nil
}
