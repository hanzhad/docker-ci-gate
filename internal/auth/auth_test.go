package auth

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

type stubResolver struct {
	login string
	err   error
}

func (s stubResolver) GetAuthenticatedUser(_ context.Context, _ string) (string, error) {
	return s.login, s.err
}

func TestPATStorePermissionsAndRoundTrip(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pat.d")
	store := NewPATStore(dir)

	if err := store.WriteOwnerPAT("../evil", "secret"); err == nil {
		t.Fatalf("expected error for invalid owner")
	}
	if err := store.WriteOwnerPAT("acme", "tok-123"); err != nil {
		t.Fatalf("WriteOwnerPAT failed: %v", err)
	}
	got, err := store.TokenForOwner("acme")
	if err != nil || got != "tok-123" {
		t.Fatalf("TokenForOwner = (%q, %v), want (tok-123, nil)", got, err)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(dir)
		if err != nil {
			t.Fatalf("stat pat dir: %v", err)
		}
		if st.Mode().Perm() != 0o700 {
			t.Fatalf("pat dir perm = %o, want 700", st.Mode().Perm())
		}
		fst, err := os.Stat(filepath.Join(dir, "acme"))
		if err != nil {
			t.Fatalf("stat pat file: %v", err)
		}
		if fst.Mode().Perm() != 0o600 {
			t.Fatalf("pat file perm = %o, want 600", fst.Mode().Perm())
		}
	}
}

func TestEnsureAPITokenCreatesValid64HexAndIsIdempotent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	tok1, err := EnsureAPIToken(dir)
	if err != nil {
		t.Fatalf("EnsureAPIToken failed: %v", err)
	}
	if len(tok1) != 64 {
		t.Fatalf("expected 64-hex token, got len=%d", len(tok1))
	}
	tok2, err := EnsureAPIToken(dir)
	if err != nil {
		t.Fatalf("second EnsureAPIToken failed: %v", err)
	}
	if tok1 != tok2 {
		t.Fatalf("EnsureAPIToken must be idempotent")
	}
}

func TestResolveUnlockOwnerDefaultsToGetUser(t *testing.T) {
	owner, err := ResolveUnlockOwner(context.Background(), "", "tok", stubResolver{login: "octocat"})
	if err != nil || owner != "octocat" {
		t.Fatalf("ResolveUnlockOwner = (%q, %v), want (octocat, nil)", owner, err)
	}
	explicit, err := ResolveUnlockOwner(context.Background(), "my-org", "tok", nil)
	if err != nil || explicit != "my-org" {
		t.Fatalf("explicit owner = (%q, %v), want (my-org, nil)", explicit, err)
	}
}
