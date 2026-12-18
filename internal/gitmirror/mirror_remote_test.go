package gitmirror

import (
	"context"
	"strings"
	"testing"
)

func TestMirrorSyncFailsClosedWithoutRemoteURLBuilder(t *testing.T) {
	m := New(t.TempDir())
	err := m.Sync(context.Background(), "acme", "app", "tok")
	if err == nil {
		t.Fatal("Sync without remote URL builder succeeded, want error")
	}
}

func TestMirrorSyncRejectsEmptyOrInvalidRemoteURL(t *testing.T) {
	mEmpty := New(t.TempDir(), WithRemoteURL(func(string, string) string {
		return "   "
	}))
	if err := mEmpty.Sync(context.Background(), "acme", "app", "tok"); err == nil {
		t.Fatal("Sync with empty remote URL succeeded, want error")
	}

	mNoHost := New(t.TempDir(), WithRemoteURL(func(string, string) string {
		return "/local/path/repo.git"
	}))
	if err := mNoHost.Sync(context.Background(), "acme", "app", "tok"); err == nil {
		t.Fatal("Sync with scheme-less remote URL succeeded, want error")
	}
}

func TestHardenedGitEnvOmitsAuthHeaderWhenRemoteHostEmpty(t *testing.T) {
	env := HardenedGitEnv([]string{"PATH=/usr/bin"}, "", "secret-tok", false)
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "extraheader") {
		t.Fatalf("HardenedGitEnv with empty remoteHost must not inject extraheader:\n%s", joined)
	}
	if !strings.Contains(joined, "GIT_CONFIG_COUNT=4") {
		t.Fatalf("expected 4 security config entries without auth header:\n%s", joined)
	}
}
