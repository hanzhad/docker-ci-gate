package cache

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeSizedFile(t *testing.T, path string, size int, atime, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q) error = %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, make([]byte, size), 0o644); err != nil {
		t.Fatalf("WriteFile(%q) error = %v", path, err)
	}
	if err := os.Chtimes(path, atime, mtime); err != nil {
		t.Fatalf("Chtimes(%q) error = %v", path, err)
	}
}

func assertExists(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); err != nil {
		t.Fatalf("expected %q to exist, got error: %v", path, err)
	}
}

func assertMissing(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("expected %q to be deleted, got err=%v", path, err)
	}
}

func TestPruneHostCacheNoOpAtOrBelowMaxBytes(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	old := now.Add(-5 * time.Hour)

	f1 := filepath.Join(root, "xdg", "pip", "a.whl")
	f2 := filepath.Join(root, "toolcache", "node", "20.0.0", "bin", "node")
	writeSizedFile(t, f1, 400, old, old)
	writeSizedFile(t, f2, 600, old, old)

	reclaimed, remaining, err := PruneHostCache(root, 1000, now)
	if err != nil {
		t.Fatalf("PruneHostCache(exact) error = %v", err)
	}
	if reclaimed != 0 || remaining != 1000 {
		t.Fatalf("PruneHostCache(exact) = (reclaimed=%d, remaining=%d), want (0, 1000)", reclaimed, remaining)
	}
	assertExists(t, f1)
	assertExists(t, f2)

	reclaimed, remaining, err = PruneHostCache(root, 2000, now)
	if err != nil {
		t.Fatalf("PruneHostCache(below) error = %v", err)
	}
	if reclaimed != 0 || remaining != 1000 {
		t.Fatalf("PruneHostCache(below) = (reclaimed=%d, remaining=%d), want (0, 1000)", reclaimed, remaining)
	}
	assertExists(t, f1)
	assertExists(t, f2)
}

func TestPruneHostCacheTargetsEightyPercentByMaxAtimeMtime(t *testing.T) {
	root := t.TempDir()
	now := time.Now()

	// Total = 1200 bytes, maxBytes = 1000 => target = 800 bytes.
	// Oldest (effective -6h) deleted first (300 -> 900 remaining, still > 800).
	// Next oldest (effective -4h: old mtime -10h, atime -4h) deleted next (300 -> 600 <= 800).
	// Remaining two (effective -3h and -2h) stay intact.
	oldest := filepath.Join(root, "xdg", "go-build", "01.bin")
	secondOldest := filepath.Join(root, "xdg", "go-build", "02.bin")
	third := filepath.Join(root, "xdg", "go-build", "03.bin")
	newest := filepath.Join(root, "xdg", "go-build", "04.bin")

	writeSizedFile(t, oldest, 300, now.Add(-6*time.Hour), now.Add(-6*time.Hour))
	writeSizedFile(t, secondOldest, 300, now.Add(-4*time.Hour), now.Add(-10*time.Hour))
	writeSizedFile(t, third, 300, now.Add(-3*time.Hour), now.Add(-3*time.Hour))
	writeSizedFile(t, newest, 300, now.Add(-2*time.Hour), now.Add(-2*time.Hour))

	reclaimed, remaining, err := PruneHostCache(root, 1000, now)
	if err != nil {
		t.Fatalf("PruneHostCache error = %v", err)
	}
	if reclaimed != 600 || remaining != 600 {
		t.Fatalf("PruneHostCache = (reclaimed=%d, remaining=%d), want (600, 600)", reclaimed, remaining)
	}

	assertMissing(t, oldest)
	assertMissing(t, secondOldest)
	assertExists(t, third)
	assertExists(t, newest)
}

func TestPruneHostCacheProtectionWindowAndMaxAtimeMtime(t *testing.T) {
	root := t.TempDir()
	now := time.Now()

	// Protected by recent atime (mtime 5h old, atime 10m ago).
	recentAtime := filepath.Join(root, "xdg", "pip", "recent-atime.bin")
	// Protected by recent mtime (atime 5h old, mtime 10m ago).
	recentMtime := filepath.Join(root, "xdg", "pip", "recent-mtime.bin")
	// Protected exactly at cutoff boundary (now - 3600s is !Before(cutoff)).
	atBoundary := filepath.Join(root, "xdg", "pip", "boundary.bin")
	// Unprotected (3601s old).
	stale := filepath.Join(root, "xdg", "pip", "stale.bin")

	writeSizedFile(t, recentAtime, 200, now.Add(-10*time.Minute), now.Add(-5*time.Hour))
	writeSizedFile(t, recentMtime, 200, now.Add(-5*time.Hour), now.Add(-10*time.Minute))
	writeSizedFile(t, atBoundary, 200, now.Add(-ProtectionWindow), now.Add(-ProtectionWindow))
	writeSizedFile(t, stale, 200, now.Add(-ProtectionWindow-time.Second), now.Add(-ProtectionWindow-time.Second))

	reclaimed, remaining, err := PruneHostCache(root, 0, now)
	if err != nil {
		t.Fatalf("PruneHostCache error = %v", err)
	}
	if reclaimed != 200 || remaining != 600 {
		t.Fatalf("PruneHostCache = (reclaimed=%d, remaining=%d), want (200, 600)", reclaimed, remaining)
	}

	assertMissing(t, stale)
	assertExists(t, recentAtime)
	assertExists(t, recentMtime)
	assertExists(t, atBoundary)
}

func TestPruneHostCacheAtomicToolcacheAndPlaywrightUnits(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	old := now.Add(-5 * time.Hour)
	mid := now.Add(-3 * time.Hour)
	recent := now.Add(-15 * time.Minute)

	// Atomic toolcache unit 1 (old overall, 500 bytes across 2 files) -> should be deleted completely.
	tcOldDir := filepath.Join(root, "toolcache", "node", "18.0.0")
	tcOld1 := filepath.Join(tcOldDir, "bin", "node")
	tcOld2 := filepath.Join(tcOldDir, "lib", "core.js")
	writeSizedFile(t, tcOld1, 300, old, old)
	writeSizedFile(t, tcOld2, 200, old, old)
	for _, d := range []string{filepath.Dir(tcOld1), filepath.Dir(tcOld2), tcOldDir} {
		if err := os.Chtimes(d, old, old); err != nil {
			t.Fatal(err)
		}
	}

	// Atomic toolcache unit 2 (one old file 400B, one recent file 100B) -> max lastUsed is recent -> entire dir protected.
	tcMixedDir := filepath.Join(root, "toolcache", "node", "20.0.0")
	tcMixedOld := filepath.Join(tcMixedDir, "bin", "node")
	tcMixedRecent := filepath.Join(tcMixedDir, "lib", "active.js")
	writeSizedFile(t, tcMixedOld, 400, old, old)
	writeSizedFile(t, tcMixedRecent, 100, recent, recent)

	// Atomic ms-playwright unit (2 files, mid = -3h, total 400B) -> deleted completely when needed.
	pwDir := filepath.Join(root, "xdg", "ms-playwright", "chromium-1140")
	pw1 := filepath.Join(pwDir, "chrome-linux", "chrome")
	pw2 := filepath.Join(pwDir, "DEPENDENCIES_VALIDATED")
	writeSizedFile(t, pw1, 350, mid, mid)
	writeSizedFile(t, pw2, 50, mid, mid)
	for _, d := range []string{filepath.Dir(pw1), pwDir} {
		if err := os.Chtimes(d, mid, mid); err != nil {
			t.Fatal(err)
		}
	}

	// Total = 500 + 500 + 400 = 1400. Max = 1000 => target = 800.
	// Deleting node/18.0.0 (500B, -5h) leaves 900 > 800, so chromium-1140 (400B, -3h) is also deleted -> 500 <= 800.
	reclaimed, remaining, err := PruneHostCache(root, 1000, now)
	if err != nil {
		t.Fatalf("PruneHostCache error = %v", err)
	}
	if reclaimed != 900 || remaining != 500 {
		t.Fatalf("PruneHostCache = (reclaimed=%d, remaining=%d), want (900, 500)", reclaimed, remaining)
	}

	assertMissing(t, tcOldDir)
	assertMissing(t, pwDir)
	assertExists(t, tcMixedOld)
	assertExists(t, tcMixedRecent)
}

func TestPruneHostCacheEmptyDirCleanupAndRootPreservation(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	old := now.Add(-4 * time.Hour)
	recent := now.Add(-15 * time.Minute)

	xdgDir := filepath.Join(root, "xdg")
	toolcacheDir := filepath.Join(root, "toolcache")
	if err := os.MkdirAll(xdgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(toolcacheDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Per-file XDG cache where one file is old and another sibling in the same subtree is recent.
	staleFile := filepath.Join(xdgDir, "pip", "http", "stale.bin")
	keepFile := filepath.Join(xdgDir, "pip", "wheels", "keep.whl")
	writeSizedFile(t, staleFile, 500, old, old)
	writeSizedFile(t, keepFile, 100, recent, recent)
	// Make xdg/pip/http old so it gets removed once stale.bin is pruned.
	if err := os.Chtimes(filepath.Join(xdgDir, "pip", "http"), old, old); err != nil {
		t.Fatal(err)
	}

	// Pre-existing empty nested dirs under xdg: one stale (removed) and one fresh (preserved).
	staleEmptyLeaf := filepath.Join(xdgDir, "stale-parent", "stale-leaf")
	freshEmptyDir := filepath.Join(xdgDir, "fresh-empty")
	if err := os.MkdirAll(staleEmptyLeaf, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(freshEmptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(staleEmptyLeaf, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filepath.Join(xdgDir, "stale-parent"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(freshEmptyDir, recent, recent); err != nil {
		t.Fatal(err)
	}

	// Atomic toolcache version dir that becomes empty and leaves its parent tool dir empty and stale.
	tcTool := filepath.Join(toolcacheDir, "python")
	tcVer := filepath.Join(tcTool, "3.11.0")
	tcFile := filepath.Join(tcVer, "python.tar")
	writeSizedFile(t, tcFile, 400, old, old)
	if err := os.Chtimes(tcVer, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(tcTool, old, old); err != nil {
		t.Fatal(err)
	}

	// Make root/xdg and root/toolcache old too to ensure they are NEVER deleted.
	if err := os.Chtimes(xdgDir, old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(toolcacheDir, old, old); err != nil {
		t.Fatal(err)
	}

	// Total = 1000, max = 200 => target = 160. Old files (500 + 400) deleted, leaving 100.
	reclaimed, remaining, err := PruneHostCache(root, 200, now)
	if err != nil {
		t.Fatalf("PruneHostCache error = %v", err)
	}
	if reclaimed != 900 || remaining != 100 {
		t.Fatalf("PruneHostCache = (reclaimed=%d, remaining=%d), want (900, 100)", reclaimed, remaining)
	}

	assertMissing(t, staleFile)
	assertMissing(t, filepath.Join(xdgDir, "pip", "http"))
	assertExists(t, keepFile)
	assertExists(t, filepath.Join(xdgDir, "pip", "wheels"))

	assertMissing(t, staleEmptyLeaf)
	assertMissing(t, filepath.Join(xdgDir, "stale-parent"))
	assertExists(t, freshEmptyDir)

	assertMissing(t, tcVer)
	assertMissing(t, tcTool)

	// Root, xdg, and toolcache must always be preserved.
	assertExists(t, root)
	assertExists(t, xdgDir)
	assertExists(t, toolcacheDir)
}

func TestPruneHostCacheIgnoresSymlinksAndHandlesStrayFiles(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	old := now.Add(-5 * time.Hour)
	recent := now.Add(-5 * time.Minute)

	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "external.bin")
	writeSizedFile(t, outsideFile, 10000, old, old)

	// Symlink to external directory and symlink to external file must not be traversed or summed.
	if mkErr := os.MkdirAll(filepath.Join(root, "xdg"), 0o755); mkErr != nil {
		t.Fatal(mkErr)
	}
	if err := os.Symlink(outside, filepath.Join(root, "xdg", "link-dir")); err != nil {
		t.Fatalf("symlink dir failed: %v", err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(root, "xdg", "link-file")); err != nil {
		t.Fatalf("symlink file failed: %v", err)
	}

	// Stray files under root, toolcache/<file>, toolcache/<tool>/<file>, and xdg/ms-playwright/<file>.
	strayRoot := filepath.Join(root, "stray.bin")
	strayTC := filepath.Join(root, "toolcache", "stray-tc.bin")
	strayTool := filepath.Join(root, "toolcache", "node", "stray-node.bin")
	strayPW := filepath.Join(root, "xdg", "ms-playwright", "stray-pw.bin")
	keepPW := filepath.Join(root, "xdg", "ms-playwright", "chromium-1", "chrome")

	writeSizedFile(t, strayRoot, 100, old, old)
	writeSizedFile(t, strayTC, 100, old, old)
	writeSizedFile(t, strayTool, 100, old, old)
	writeSizedFile(t, strayPW, 100, old, old)
	writeSizedFile(t, keepPW, 100, recent, recent)

	// Total = 500 (symlinks ignored), max = 200 => target = 160.
	reclaimed, remaining, err := PruneHostCache(root, 200, now)
	if err != nil {
		t.Fatalf("PruneHostCache error = %v", err)
	}
	if reclaimed != 400 || remaining != 100 {
		t.Fatalf("PruneHostCache = (reclaimed=%d, remaining=%d), want (400, 100)", reclaimed, remaining)
	}

	assertMissing(t, strayRoot)
	assertMissing(t, strayTC)
	assertMissing(t, strayTool)
	assertMissing(t, strayPW)
	assertExists(t, keepPW)
	assertExists(t, outsideFile)
}
