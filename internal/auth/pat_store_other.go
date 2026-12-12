//go:build !linux

package auth

import "fmt"

func defaultTmpfsChecker(path string) error {
	return fmt.Errorf("%w: tmpfs verification requires linux (%s)", ErrNotTmpfs, path)
}
