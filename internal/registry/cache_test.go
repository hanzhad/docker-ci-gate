package registry

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenderConfigYAML(t *testing.T) {
	y := RenderConfigYAML("")
	for _, want := range []string{
		"remoteurl: https://registry-1.docker.io",
		"ttl: 168h",
		"rootdirectory: /var/lib/registry",
	} {
		if !strings.Contains(y, want) {
			t.Fatalf("missing %q in registry config:\n%s", want, y)
		}
	}
}

func TestEnforceCacheCapRunsGCAndPurgesWhenOverCap(t *testing.T) {
	tmp := t.TempDir()
	blobsDir := filepath.Join(tmp, "docker", "registry", "v2", "blobs")
	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	blobFile := filepath.Join(blobsDir, "layer.bin")
	if err := os.WriteFile(blobFile, make([]byte, 2048), 0o644); err != nil {
		t.Fatal(err)
	}

	// Under cap -> no GC, no purge.
	gcCalled := false
	sz, purged, err := EnforceCacheCap(context.Background(), tmp, 4096, func(context.Context) error {
		gcCalled = true
		return nil
	})
	if err != nil || purged || gcCalled || sz != 2048 {
		t.Fatalf("under-cap result: sz=%d purged=%v gc=%v err=%v", sz, purged, gcCalled, err)
	}

	// Over cap with no-op GC -> GC runs, then blobs/repositories purged.
	sz2, purged2, err := EnforceCacheCap(context.Background(), tmp, 1024, func(context.Context) error {
		gcCalled = true
		return nil
	})
	if err != nil || !purged2 || !gcCalled || sz2 != 0 {
		t.Fatalf("over-cap result: sz=%d purged=%v gc=%v err=%v", sz2, purged2, gcCalled, err)
	}
	if _, err := os.Stat(blobFile); !os.IsNotExist(err) {
		t.Fatalf("expected blobFile to be purged")
	}
}
