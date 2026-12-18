//go:build unix

package auth

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

func checkFileMode(info os.FileInfo, want os.FileMode) error {
	got := info.Mode().Perm()
	if got != want {
		return fmt.Errorf("%w: got %04o, want %04o", ErrBadPermissions, got, want)
	}
	return nil
}

func readFileNoFollow(path string) ([]byte, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, ErrSymlink
		}
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	if err := checkFileMode(info, patFileMode); err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(f, 64*1024))
}

func scrubFileNoFollow(path string) error {
	fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return ErrSymlink
		}
		return err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	return scrubOpenFile(f)
}
