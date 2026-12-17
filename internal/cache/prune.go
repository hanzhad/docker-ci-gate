package cache

import (
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// ProtectionWindow prevents deleting any cache file or directory touched within the last hour.
	ProtectionWindow = time.Hour
	// PruneTargetPercent is the target utilization percentage of maxBytes when pruning triggers.
	PruneTargetPercent = 80
)

type lruUnit struct {
	path     string
	size     int64
	lastUsed time.Time
	isDir    bool
}

// PruneHostCache enforces an LRU ceiling on root. When total regular-file bytes
// exceed maxBytes, it deletes the oldest units ranked by max(atime, mtime) until
// remaining bytes are <= 80% of maxBytes, strictly skipping any file or directory
// whose max(atime, mtime) is within ProtectionWindow relative to now.
func PruneHostCache(root string, maxBytes int64, now time.Time) (reclaimedBytes int64, remainingBytes int64, err error) {
	if maxBytes < 0 {
		maxBytes = 0
	}
	if now.IsZero() {
		now = time.Now()
	}

	cleanRoot := filepath.Clean(root)
	var units []lruUnit
	var totalBytes int64
	var candidateEmptyDirs []string
	prePruneDirLastUsed := make(map[string]time.Time)

	err = filepath.WalkDir(cleanRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if path != cleanRoot && os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		rel, relErr := filepath.Rel(cleanRoot, path)
		if relErr != nil {
			return relErr
		}
		if rel == "." {
			return nil
		}

		slashRel := filepath.ToSlash(rel)
		parts := strings.Split(slashRel, "/")

		if d.IsDir() {
			dirInfo, infoErr := d.Info()
			if infoErr != nil {
				if os.IsNotExist(infoErr) {
					return nil
				}
				return infoErr
			}
			prePruneDirLastUsed[path] = fileLastUsed(dirInfo)

			isSubtreeRoot := (len(parts) == 1 && (parts[0] == "xdg" || parts[0] == "toolcache"))
			if !isSubtreeRoot && (parts[0] == "xdg" || parts[0] == "toolcache") {
				candidateEmptyDirs = append(candidateEmptyDirs, path)
			}

			isToolcacheVersion := len(parts) == 3 && parts[0] == "toolcache"
			isPlaywrightEntry := len(parts) == 3 && parts[0] == "xdg" && parts[1] == "ms-playwright"
			if isToolcacheVersion || isPlaywrightEntry {
				unit, ok, collectErr := collectAtomicDirUnit(path, dirInfo)
				if collectErr != nil {
					return collectErr
				}
				if ok {
					units = append(units, unit)
					totalBytes += unit.size
				}
				return filepath.SkipDir
			}
			return nil
		}

		if !d.Type().IsRegular() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			if os.IsNotExist(infoErr) {
				return nil
			}
			return infoErr
		}
		size := info.Size()
		totalBytes += size
		units = append(units, lruUnit{
			path:     path,
			size:     size,
			lastUsed: fileLastUsed(info),
			isDir:    false,
		})
		return nil
	})
	if err != nil {
		return 0, 0, err
	}

	if totalBytes <= maxBytes {
		return 0, totalBytes, nil
	}

	targetBytes := percentOf(maxBytes, PruneTargetPercent)
	cutoff := now.Add(-ProtectionWindow)

	sort.Slice(units, func(i, j int) bool {
		if !units[i].lastUsed.Equal(units[j].lastUsed) {
			return units[i].lastUsed.Before(units[j].lastUsed)
		}
		return units[i].path < units[j].path
	})

	var reclaimed int64
	var deleted bool
	for _, unit := range units {
		if totalBytes <= targetBytes {
			break
		}
		if !unit.lastUsed.Before(cutoff) {
			continue
		}

		var rmErr error
		if unit.isDir {
			rmErr = os.RemoveAll(unit.path)
		} else {
			rmErr = os.Remove(unit.path)
			if os.IsNotExist(rmErr) {
				rmErr = nil
			}
		}
		if rmErr != nil {
			return reclaimed, totalBytes, rmErr
		}

		deleted = true
		totalBytes -= unit.size
		reclaimed += unit.size
	}

	if deleted {
		cleanupEmptyDirs(candidateEmptyDirs, cutoff, prePruneDirLastUsed)
	}

	return reclaimed, totalBytes, nil
}

func collectAtomicDirUnit(dirPath string, rootInfo fs.FileInfo) (lruUnit, bool, error) {
	var size int64
	maxLastUsed := fileLastUsed(rootInfo)

	err := filepath.WalkDir(dirPath, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if path != dirPath && os.IsNotExist(walkErr) {
				return nil
			}
			return walkErr
		}
		if path == dirPath {
			return nil
		}

		info, infoErr := d.Info()
		if infoErr != nil {
			if os.IsNotExist(infoErr) {
				return nil
			}
			return infoErr
		}
		if t := fileLastUsed(info); t.After(maxLastUsed) {
			maxLastUsed = t
		}

		if d.Type()&os.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.IsDir() && d.Type().IsRegular() {
			size += info.Size()
		}
		return nil
	})
	if err != nil {
		if os.IsNotExist(err) {
			return lruUnit{}, false, nil
		}
		return lruUnit{}, false, err
	}

	return lruUnit{
		path:     dirPath,
		size:     size,
		lastUsed: maxLastUsed,
		isDir:    true,
	}, true, nil
}

func cleanupEmptyDirs(dirs []string, cutoff time.Time, prePruneDirLastUsed map[string]time.Time) {
	if len(dirs) == 0 {
		return
	}

	sorted := append([]string(nil), dirs...)
	sort.Slice(sorted, func(i, j int) bool {
		di := strings.Count(filepath.ToSlash(sorted[i]), "/")
		dj := strings.Count(filepath.ToSlash(sorted[j]), "/")
		if di != dj {
			return di > dj
		}
		return sorted[i] < sorted[j]
	})

	for _, dirPath := range sorted {
		dirInfo, err := os.Lstat(dirPath)
		if err != nil || dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
			continue
		}

		lastUsed := fileLastUsed(dirInfo)
		if recorded, ok := prePruneDirLastUsed[dirPath]; ok {
			lastUsed = recorded
		}
		if !lastUsed.Before(cutoff) {
			continue
		}

		entries, err := os.ReadDir(dirPath)
		if err != nil || len(entries) != 0 {
			continue
		}

		_ = os.Remove(dirPath)
	}
}

func percentOf(total int64, pct int64) int64 {
	if total <= 0 || pct <= 0 {
		return 0
	}
	return (total/100)*pct + ((total%100)*pct)/100
}
