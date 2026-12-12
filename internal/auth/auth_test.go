package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func okTmpfs(_ string) error {
	return nil
}

func TestPATStoreNormalizeOwnerValidation(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"octocat", "octocat"},
		{"Octo-Cat-1", "octo-cat-1"},
		{"a", "a"},
		{"123", "123"},
		{"a--b", "a--b"},
		{"Acme", "acme"},
	}
	for _, tc := range valid {
		got, err := NormalizeOwner(tc.in)
		if err != nil {
			t.Fatalf("NormalizeOwner(%q) unexpected error: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("NormalizeOwner(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"",
		" ",
		".",
		"..",
		"-a",
		"a-",
		"a/b",
		"../a",
		"octo_cat",
		"octo.cat",
		"octo cat",
		"octo@example",
	}
	for _, in := range invalid {
		if _, err := NormalizeOwner(in); !errors.Is(err, ErrInvalidOwner) {
			t.Fatalf("NormalizeOwner(%q) err = %v, want ErrInvalidOwner", in, err)
		}
	}
}

func TestPATStoreSetGetListAndRedaction(t *testing.T) {
	base := t.TempDir()
	patDir := filepath.Join(base, "pat.d")
	store := NewPATStore(patDir, WithTmpfsChecker(okTmpfs))

	const tokAlpha = "synthetic-pat-alpha-0001"
	const tokBeta = "synthetic-pat-beta-0002"

	if err := store.Set("Alpha-Org", tokAlpha, "2027-03-15"); err != nil {
		t.Fatalf("Set(Alpha-Org) failed: %v", err)
	}
	if err := store.Set("beta", tokBeta, "unknown"); err != nil {
		t.Fatalf("Set(beta) failed: %v", err)
	}

	gotAlpha, err := store.GetToken("alpha-org")
	if err != nil {
		t.Fatalf("GetToken(alpha-org) failed: %v", err)
	}
	if gotAlpha != tokAlpha {
		t.Fatalf("GetToken(alpha-org) = %q, want %q", gotAlpha, tokAlpha)
	}

	gotBeta, err := store.GetToken("BETA")
	if err != nil {
		t.Fatalf("GetToken(BETA) failed: %v", err)
	}
	if gotBeta != tokBeta {
		t.Fatalf("GetToken(BETA) = %q, want %q", gotBeta, tokBeta)
	}

	owners, err := store.ListOwners()
	if err != nil {
		t.Fatalf("ListOwners failed: %v", err)
	}
	if len(owners) != 2 {
		t.Fatalf("ListOwners len = %d, want 2", len(owners))
	}

	if owners[0].Owner != "alpha-org" || owners[0].Expires == nil || *owners[0].Expires != "2027-03-15" {
		t.Fatalf("owners[0] = %+v, want alpha-org expiring 2027-03-15", owners[0])
	}
	if owners[1].Owner != "beta" || owners[1].Expires != nil {
		t.Fatalf("owners[1] = %+v, want beta with nil expires", owners[1])
	}

	encoded, err := json.Marshal(owners)
	if err != nil {
		t.Fatalf("json.Marshal(owners) failed: %v", err)
	}
	jsonStr := string(encoded)
	if strings.Contains(jsonStr, tokAlpha) || strings.Contains(jsonStr, tokBeta) {
		t.Fatalf("ListOwners JSON leaked raw PAT: %s", jsonStr)
	}
	if !strings.Contains(jsonStr, `"expires":null`) {
		t.Fatalf("expected JSON null for unknown expiry, got %s", jsonStr)
	}
}

func TestPATStoreTmpfsCheckedOnBothWriteAndRead(t *testing.T) {
	base := t.TempDir()
	patDir := filepath.Join(base, "pat.d")

	allow := true
	store := NewPATStore(patDir, WithTmpfsChecker(func(_ string) error {
		if !allow {
			return fmt.Errorf("%w: injected failure", ErrNotTmpfs)
		}
		return nil
	}))

	// Fail on write when tmpfs check fails.
	allow = false
	if err := store.Set("alpha", "synthetic-pat-alpha-0001", "unknown"); !errors.Is(err, ErrNotTmpfs) {
		t.Fatalf("Set without tmpfs err = %v, want ErrNotTmpfs", err)
	}

	// Succeed on write when tmpfs check passes.
	allow = true
	if err := store.Set("alpha", "synthetic-pat-alpha-0001", "2027-01-01"); err != nil {
		t.Fatalf("Set with tmpfs failed: %v", err)
	}

	// Fail on GetToken and ListOwners when tmpfs check fails on read.
	allow = false
	if _, err := store.GetToken("alpha"); !errors.Is(err, ErrNotTmpfs) {
		t.Fatalf("GetToken without tmpfs err = %v, want ErrNotTmpfs", err)
	}
	if _, err := store.ListOwners(); !errors.Is(err, ErrNotTmpfs) {
		t.Fatalf("ListOwners without tmpfs err = %v, want ErrNotTmpfs", err)
	}
}

func TestPATStoreDefaultTmpfsRejectsDiskTempDirOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux tmpfs statfs check")
	}
	// /tmp inside a container may or may not be tmpfs; only assert if statfs != TmpfsMagic.
	base := t.TempDir()
	if err := defaultTmpfsChecker(base); err == nil {
		t.Skip("temp dir in this environment is itself mounted on tmpfs")
	}

	store := NewPATStore(filepath.Join(base, "pat.d"))
	if err := store.Set("alpha", "synthetic-pat-alpha-0001", "unknown"); !errors.Is(err, ErrNotTmpfs) {
		t.Fatalf("default Set on non-tmpfs err = %v, want ErrNotTmpfs", err)
	}
}

func TestPATStoreRedactsTokenOnError(t *testing.T) {
	base := t.TempDir()
	patDir := filepath.Join(base, "pat.d")
	const secret = "synthetic-pat-secret-7777"
	store := NewPATStore(patDir, WithTmpfsChecker(func(_ string) error {
		return fmt.Errorf("%w: denied", ErrNotTmpfs)
	}))

	err := store.Set("alpha", secret, "2027-01-01")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked raw PAT: %v", err)
	}
}

func TestAPITokenLoadCreateVerifyAndRedaction(t *testing.T) {
	dir := t.TempDir()
	tokenPath := filepath.Join(dir, "state", "api.token")

	// LoadAPIToken fails when missing.
	if _, err := LoadAPIToken(tokenPath); err == nil {
		t.Fatal("LoadAPIToken on missing file succeeded, want error")
	}

	// LoadOrCreateAPIToken creates 0700 parent and 0600 64-hex token.
	created, err := LoadOrCreateAPIToken(tokenPath)
	if err != nil {
		t.Fatalf("LoadOrCreateAPIToken failed: %v", err)
	}
	if len(created.Value()) != 64 || !isValidHexToken(created.Value()) {
		t.Fatalf("created token invalid format: len=%d", len(created.Value()))
	}
	if created.String() != "[REDACTED]" {
		t.Fatalf("String() = %q, want [REDACTED]", created.String())
	}
	if fmt.Sprintf("%#v", created) == created.Value() || strings.Contains(fmt.Sprintf("%v", created), created.Value()) {
		t.Fatal("fmt formatting leaked APIToken secret")
	}

	if runtime.GOOS != "windows" {
		pInfo, err := os.Stat(filepath.Dir(tokenPath))
		if err != nil {
			t.Fatalf("stat parent failed: %v", err)
		}
		if pInfo.Mode().Perm() != 0o700 {
			t.Fatalf("parent mode = %04o, want 0700", pInfo.Mode().Perm())
		}
		fInfo, err := os.Stat(tokenPath)
		if err != nil {
			t.Fatalf("stat token file failed: %v", err)
		}
		if fInfo.Mode().Perm() != 0o600 {
			t.Fatalf("token file mode = %04o, want 0600", fInfo.Mode().Perm())
		}
	}

	// Second LoadOrCreateAPIToken and LoadAPIToken return identical token.
	loaded, err := LoadAPIToken(tokenPath)
	if err != nil {
		t.Fatalf("LoadAPIToken failed: %v", err)
	}
	if loaded.Value() != created.Value() {
		t.Fatal("LoadAPIToken returned different value than LoadOrCreateAPIToken")
	}
	loadedAgain, err := LoadOrCreateAPIToken(tokenPath)
	if err != nil {
		t.Fatalf("second LoadOrCreateAPIToken failed: %v", err)
	}
	if loadedAgain.Value() != created.Value() {
		t.Fatal("second LoadOrCreateAPIToken overwrote existing token")
	}

	// Constant-time Bearer verification.
	if !loaded.VerifyBearer("Bearer " + created.Value()) {
		t.Fatal("VerifyBearer rejected valid header")
	}
	if loaded.VerifyBearer("bearer " + created.Value()) {
		t.Fatal("VerifyBearer accepted lowercase scheme")
	}
	if loaded.VerifyBearer("Bearer " + strings.Repeat("0", 64)) {
		t.Fatal("VerifyBearer accepted wrong token")
	}
	if loaded.VerifyBearer(created.Value()) {
		t.Fatal("VerifyBearer accepted header without Bearer prefix")
	}
}

func TestLoadOrCreateAPITokenConcurrent(t *testing.T) {
	const workers = 32
	tokenPath := filepath.Join(t.TempDir(), "state", "api.token")

	start := make(chan struct{})
	type result struct {
		val string
		err error
	}
	results := make([]result, workers)

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			<-start
			tok, err := LoadOrCreateAPIToken(tokenPath)
			results[idx] = result{val: tok.Value(), err: err}
		}(i)
	}
	close(start)
	wg.Wait()

	diskBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("ReadFile(%q) failed: %v", tokenPath, err)
	}
	loaded, err := LoadAPIToken(tokenPath)
	if err != nil {
		t.Fatalf("LoadAPIToken(%q) failed: %v", tokenPath, err)
	}
	if string(diskBytes) != loaded.Value() {
		t.Fatalf("on-disk bytes %q != LoadAPIToken().Value() %q", string(diskBytes), loaded.Value())
	}

	for i, res := range results {
		if res.err != nil {
			t.Fatalf("worker %d LoadOrCreateAPIToken error = %v", i, res.err)
		}
		if res.val != loaded.Value() {
			t.Fatalf("worker %d returned %q != persisted %q", i, res.val, loaded.Value())
		}
	}
}

func TestAPITokenRejectsBadContent(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name    string
		content string
	}{
		{"too-short", "0123456789abcdef"},
		{"non-hex", strings.Repeat("z", 64)},
		{"extra-newline", strings.Repeat("a", 64) + "\n\n"},
	}

	for _, tc := range cases {
		p := filepath.Join(dir, tc.name+".token")
		if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
			t.Fatalf("WriteFile(%s) failed: %v", tc.name, err)
		}
		if _, err := LoadAPIToken(p); !errors.Is(err, ErrInvalidAPIToken) {
			t.Fatalf("LoadAPIToken(%s) err = %v, want ErrInvalidAPIToken", tc.name, err)
		}
	}
}

func TestUnlockValidateAndStoreOwnerDiscoveryAndExpiry(t *testing.T) {
	const testToken = "synthetic-pat-unlock-0001"

	var seenAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		seenAuth = r.Header.Get("Authorization")
		w.Header().Set("GitHub-Authentication-Token-Expiration", "2027-06-01 00:00:00 UTC")
		_, _ = io.WriteString(w, `{"login":"Octo-User"}`)
	}))
	defer srv.Close()

	patDir := filepath.Join(t.TempDir(), "pat.d")
	client := &UnlockClient{
		PATDir:        patDir,
		GitHubBaseURL: srv.URL,
		TmpfsChecker:  okTmpfs,
	}

	if err := client.ValidateAndStore(context.Background(), []byte(testToken), ""); err != nil {
		t.Fatalf("ValidateAndStore failed: %v", err)
	}
	if seenAuth != "Bearer "+testToken {
		t.Fatalf("Authorization header = %q, want Bearer <token>", seenAuth)
	}

	store := NewPATStore(patDir, WithTmpfsChecker(okTmpfs))
	got, err := store.GetToken("octo-user")
	if err != nil {
		t.Fatalf("GetToken(octo-user) failed: %v", err)
	}
	if got != testToken {
		t.Fatalf("stored token = %q, want %q", got, testToken)
	}

	owners, err := store.ListOwners()
	if err != nil {
		t.Fatalf("ListOwners failed: %v", err)
	}
	if len(owners) != 1 || owners[0].Owner != "octo-user" || owners[0].Expires == nil || *owners[0].Expires != "2027-06-01" {
		t.Fatalf("owners = %+v, want octo-user with expiry 2027-06-01", owners)
	}
}

func TestUnlockRejectsEmptyStdinAndRedirects(t *testing.T) {
	client := &UnlockClient{
		PATDir:       filepath.Join(t.TempDir(), "pat.d"),
		TmpfsChecker: okTmpfs,
	}

	if err := client.Unlock(context.Background(), UnlockOptions{
		Stdin: strings.NewReader("   \n\t "),
	}); err == nil {
		t.Fatal("Unlock with empty stdin succeeded, want error")
	}

	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("redirect target should never be contacted, got Auth=%q", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectTarget.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirectTarget.URL+"/user", http.StatusFound)
	}))
	defer srv.Close()

	client.GitHubBaseURL = srv.URL
	var logBuf bytes.Buffer
	client.LogWriter = &logBuf

	const secret = "synthetic-pat-redirect-0001"
	err := client.ValidateAndStore(context.Background(), []byte(secret), "octo")
	if err == nil {
		t.Fatal("ValidateAndStore on redirect succeeded, want error")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(logBuf.String(), secret) {
		t.Fatal("redirect failure leaked token")
	}
}

func TestParseTokenExpirationFormats(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "unknown"},
		{"   ", "unknown"},
		{"not-a-date", "unknown"},
		{"2027-08-15 00:00:00 UTC", "2027-08-15"},
		{"2027-08-15T23:30:00-02:00", "2027-08-16"},
		{"2027-08-15", "2027-08-15"},
	}
	for _, tc := range cases {
		if got := parseTokenExpiration(tc.in); got != tc.want {
			t.Errorf("parseTokenExpiration(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
