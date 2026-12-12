//go:build windows

package auth

import "os"

func checkFileMode(_ os.FileInfo, _ os.FileMode) error {
	return nil
}

func readFileNoFollow(path string) ([]byte, error) {
	return os.ReadFile(path)
}
