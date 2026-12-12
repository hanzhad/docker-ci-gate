package gitmirror

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func TestHardenedGitEnvSetsSecurityFlagsAndAuth(t *testing.T) {
	env := HardenedGitEnv([]string{"PATH=/usr/bin", "GIT_CONFIG_COUNT=99"}, "https://github.com/", "secret-tok", false)
	joined := strings.Join(env, "\n")
	for _, want := range []string{
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=5",
		"protocol.file.allow",
		"never",
		"http.followRedirects",
		"false",
		"core.hooksPath",
		"/dev/null",
		"core.fsmonitor",
		"http.https://github.com/.extraheader",
		"Authorization: Basic ",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in hardened env:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "GIT_CONFIG_COUNT=99") {
		t.Fatalf("prior GIT_CONFIG_COUNT must be stripped")
	}
}

func TestSyncAndOneWayExportSeed(t *testing.T) {
	tmp := t.TempDir()
	originDir := filepath.Join(tmp, "origin")
	if err := os.MkdirAll(originDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, originDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(originDir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, originDir, "add", "README.md")
	runGitTest(t, originDir, "commit", "-m", "initial")

	mirrorBase := filepath.Join(tmp, "mirrors")
	m := New(mirrorBase)

	ctx := context.Background()
	if err := m.syncFromURL(ctx, "acme", "app", originDir, "", "", true); err != nil {
		t.Fatalf("syncFromURL failed: %v", err)
	}

	// Simulate an evil hook left in the mirror before export.
	mirrorPath, err := m.MirrorPath("acme", "app")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(mirrorPath, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mirrorPath, "hooks", "post-checkout"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	scratchRoot := filepath.Join(tmp, "scratch")
	scratchDir := filepath.Join(scratchRoot, "pod-1")
	seedDir, err := m.ExportSeed(ctx, "acme", "app", scratchDir)
	if err != nil {
		t.Fatalf("ExportSeed failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(seedDir, "hooks")); !os.IsNotExist(err) {
		t.Fatalf("hooks must never be copied into git-seed")
	}

	// Verify a fresh clone from git-seed succeeds and reads README.md.
	workDir := filepath.Join(tmp, "work")
	runGitTest(t, tmp, "clone", seedDir, workDir)
	content, err := os.ReadFile(filepath.Join(workDir, "README.md"))
	if err != nil || string(content) != "hello\n" {
		t.Fatalf("unexpected cloned README.md: %q err=%v", string(content), err)
	}

	if err := CleanupScratch(scratchRoot, scratchDir); err != nil {
		t.Fatalf("CleanupScratch failed: %v", err)
	}
	if _, err := os.Stat(scratchDir); !os.IsNotExist(err) {
		t.Fatalf("scratch directory should be deleted")
	}
}

func TestValidateRepoSlugAndCleanupScratchContainment(t *testing.T) {
	if err := ValidateRepoSlug("..", "app"); err == nil {
		t.Fatalf("expected error for .. owner")
	}
	if err := ValidateRepoSlug("acme", "a/b"); err == nil {
		t.Fatalf("expected error for slash in repo")
	}

	base := t.TempDir()
	scratchRoot := filepath.Join(base, "scratch")
	sibling := filepath.Join(base, "x")
	if err := os.MkdirAll(scratchRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}

	badTargets := []string{
		"..",
		"../x",
		"/tmp",
		scratchRoot,
		filepath.Join(scratchRoot, "..", "x"),
		"",
		"   ",
	}
	for _, target := range badTargets {
		if err := CleanupScratch(scratchRoot, target); err == nil {
			t.Fatalf("expected CleanupScratch(%q, %q) to fail", scratchRoot, target)
		}
	}
	if _, err := os.Stat(scratchRoot); err != nil {
		t.Fatalf("scratchRoot must remain intact: %v", err)
	}
	if _, err := os.Stat(sibling); err != nil {
		t.Fatalf("sibling directory must remain intact: %v", err)
	}
}
