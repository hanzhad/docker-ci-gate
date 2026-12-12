package registry

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	// DefaultCacheCapGB is the default 5 GB hard cap for the pull-through Docker Hub mirror.
	DefaultCacheCapGB = 5
	// DefaultProxyTTL is the default registry:2 pull-through cache TTL.
	DefaultProxyTTL = "168h"
)

// RenderConfigYAML returns a pull-through registry:2 configuration targeting Docker Hub.
func RenderConfigYAML(ttl string) string {
	t := strings.TrimSpace(ttl)
	if t == "" {
		t = DefaultProxyTTL
	}
	return fmt.Sprintf(`version: 0.1
log:
  level: warn
storage:
  filesystem:
    rootdirectory: /var/lib/registry
  delete:
    enabled: true
http:
  addr: :5000
proxy:
  remoteurl: https://registry-1.docker.io
  ttl: %s
`, t)
}

// DirSizeBytes returns the total size in bytes of all regular files under root.
func DirSizeBytes(root string) (int64, error) {
	if strings.TrimSpace(root) == "" {
		return 0, errors.New("root path must not be empty")
	}
	var total int64
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		total += info.Size()
		return nil
	})
	return total, err
}

// EnforceCacheCap checks whether dataDir exceeds capBytes. If exceeded, it invokes
// runGC (e.g. registry garbage-collect) first; if still over capBytes, it purges
// cached blobs and repositories strictly inside dataDir.
func EnforceCacheCap(
	ctx context.Context,
	dataDir string,
	capBytes int64,
	runGC func(context.Context) error,
) (sizeAfter int64, purged bool, err error) {
	if capBytes <= 0 {
		return 0, false, errors.New("capBytes must be > 0")
	}
	trimmed := strings.TrimSpace(dataDir)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return 0, false, fmt.Errorf("unsafe registry dataDir %q", dataDir)
	}
	absRoot, err := filepath.Abs(trimmed)
	if err != nil || absRoot == "" || absRoot == string(filepath.Separator) {
		return 0, false, fmt.Errorf("unsafe registry dataDir %q", dataDir)
	}

	size, err := DirSizeBytes(absRoot)
	if err != nil {
		return 0, false, err
	}
	if size <= capBytes {
		return size, false, nil
	}

	if runGC != nil {
		_ = runGC(ctx)
		size, err = DirSizeBytes(absRoot)
		if err != nil {
			return 0, false, err
		}
		if size <= capBytes {
			return size, false, nil
		}
	}

	// Hard cap still exceeded: purge cached registry v2 store strictly inside absRoot.
	v2Dir := filepath.Join(absRoot, "docker", "registry", "v2")
	for _, sub := range []string{"blobs", "repositories"} {
		target := filepath.Join(v2Dir, sub)
		rel, rerr := filepath.Rel(absRoot, target)
		if rerr != nil || strings.HasPrefix(rel, "..") {
			return 0, false, fmt.Errorf("refusing to purge path outside dataDir: %s", target)
		}
		if err := os.RemoveAll(target); err != nil {
			return 0, false, fmt.Errorf("purge %s: %w", target, err)
		}
	}

	sizeAfter, err = DirSizeBytes(absRoot)
	return sizeAfter, true, err
}
