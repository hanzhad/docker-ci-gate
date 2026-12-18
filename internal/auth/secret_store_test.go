package auth

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestSecretStoreSetGetHasListDelete(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "secrets.d")
	store := NewSecretStore(root, WithSecretTmpfsChecker(okTmpfs))
	defer func() {
		if err := store.Close(); err != nil {
			t.Fatalf("Close() unexpected error: %v", err)
		}
	}()

	pemPayload := []byte("synthetic-opaque-key-material\nline-2\x00\x01\x02\n")
	if err := store.Set("apps", "org-a.pem", pemPayload); err != nil {
		t.Fatalf("Set(apps, org-a.pem) error: %v", err)
	}
	if err := store.Set("apps", "org-b.pem", []byte("key-b")); err != nil {
		t.Fatalf("Set(apps, org-b.pem) error: %v", err)
	}
	if err := store.Set("tokens", "service-1", []byte("tok-123")); err != nil {
		t.Fatalf("Set(tokens, service-1) error: %v", err)
	}

	got, err := store.Get("apps", "org-a.pem")
	if err != nil {
		t.Fatalf("Get(apps, org-a.pem) error: %v", err)
	}
	if !bytes.Equal(got, pemPayload) {
		t.Fatalf("Get(apps, org-a.pem) = %q, want %q", got, pemPayload)
	}

	has, err := store.Has("apps", "org-a.pem")
	if err != nil || !has {
		t.Fatalf("Has(apps, org-a.pem) = (%v, %v), want (true, nil)", has, err)
	}
	hasMissing, err := store.Has("apps", "missing")
	if err != nil || hasMissing {
		t.Fatalf("Has(apps, missing) = (%v, %v), want (false, nil)", hasMissing, err)
	}
	hasMissingNS, err := store.Has("nonexistent", "key")
	if err != nil || hasMissingNS {
		t.Fatalf("Has(nonexistent, key) = (%v, %v), want (false, nil)", hasMissingNS, err)
	}

	keys, err := store.List("apps")
	if err != nil {
		t.Fatalf("List(apps) error: %v", err)
	}
	wantKeys := []string{"org-a.pem", "org-b.pem"}
	if !reflect.DeepEqual(keys, wantKeys) {
		t.Fatalf("List(apps) = %v, want %v", keys, wantKeys)
	}

	emptyKeys, err := store.List("nonexistent")
	if err != nil {
		t.Fatalf("List(nonexistent) error: %v", err)
	}
	if len(emptyKeys) != 0 {
		t.Fatalf("List(nonexistent) = %v, want empty", emptyKeys)
	}

	if runtime.GOOS != "windows" {
		rootInfo, statErr := os.Lstat(root)
		if statErr != nil {
			t.Fatalf("Lstat root: %v", statErr)
		}
		if rootInfo.Mode().Perm() != 0o700 {
			t.Fatalf("root perm = %04o, want 0700", rootInfo.Mode().Perm())
		}
		nsInfo, statErr := os.Lstat(filepath.Join(root, "apps"))
		if statErr != nil {
			t.Fatalf("Lstat ns: %v", statErr)
		}
		if nsInfo.Mode().Perm() != 0o700 {
			t.Fatalf("ns perm = %04o, want 0700", nsInfo.Mode().Perm())
		}
		fileInfo, statErr := os.Lstat(filepath.Join(root, "apps", "org-a.pem"))
		if statErr != nil {
			t.Fatalf("Lstat secret file: %v", statErr)
		}
		if fileInfo.Mode().Perm() != 0o600 {
			t.Fatalf("secret file perm = %04o, want 0600", fileInfo.Mode().Perm())
		}
	}

	// Update existing secret atomically.
	updated := []byte("rotated-secret-value")
	if err := store.Set("apps", "org-a.pem", updated); err != nil {
		t.Fatalf("update Set error: %v", err)
	}
	gotUpdated, err := store.Get("apps", "org-a.pem")
	if err != nil {
		t.Fatalf("Get after update error: %v", err)
	}
	if !bytes.Equal(gotUpdated, updated) {
		t.Fatalf("Get after update = %q, want %q", gotUpdated, updated)
	}

	// Delete secret and verify removal + idempotency.
	if err := store.Delete("apps", "org-a.pem"); err != nil {
		t.Fatalf("Delete error: %v", err)
	}
	hasAfterDelete, err := store.Has("apps", "org-a.pem")
	if err != nil || hasAfterDelete {
		t.Fatalf("Has after Delete = (%v, %v), want (false, nil)", hasAfterDelete, err)
	}
	if _, err := store.Get("apps", "org-a.pem"); !errors.Is(err, ErrSecretNotFound) {
		t.Fatalf("Get after Delete err = %v, want ErrSecretNotFound", err)
	}
	if err := store.Delete("apps", "org-a.pem"); err != nil {
		t.Fatalf("idempotent Delete error: %v", err)
	}
	keysAfterDelete, err := store.List("apps")
	if err != nil {
		t.Fatalf("List after Delete error: %v", err)
	}
	if !reflect.DeepEqual(keysAfterDelete, []string{"org-b.pem"}) {
		t.Fatalf("List after Delete = %v, want [org-b.pem]", keysAfterDelete)
	}
}

func TestSecretStoreNameAndValueValidation(t *testing.T) {
	base := t.TempDir()
	store := NewSecretStore(filepath.Join(base, "secrets.d"), WithSecretTmpfsChecker(okTmpfs))

	invalidNames := []string{
		"",
		" ",
		".",
		"..",
		".hidden",
		"a/b",
		"a\\b",
		"../escape",
		"bad space",
		"bad@name",
		"null\x00byte",
		strings.Repeat("a", 129),
	}
	for _, bad := range invalidNames {
		if err := store.Set(bad, "valid", []byte("x")); !errors.Is(err, ErrInvalidSecretName) {
			t.Fatalf("Set(ns=%q) err = %v, want ErrInvalidSecretName", bad, err)
		}
		if err := store.Set("valid", bad, []byte("x")); !errors.Is(err, ErrInvalidSecretName) {
			t.Fatalf("Set(key=%q) err = %v, want ErrInvalidSecretName", bad, err)
		}
		if _, err := store.Get("valid", bad); !errors.Is(err, ErrInvalidSecretName) {
			t.Fatalf("Get(key=%q) err = %v, want ErrInvalidSecretName", bad, err)
		}
		if _, err := store.Has("valid", bad); !errors.Is(err, ErrInvalidSecretName) {
			t.Fatalf("Has(key=%q) err = %v, want ErrInvalidSecretName", bad, err)
		}
		if err := store.Delete("valid", bad); !errors.Is(err, ErrInvalidSecretName) {
			t.Fatalf("Delete(key=%q) err = %v, want ErrInvalidSecretName", bad, err)
		}
		if _, err := store.List(bad); !errors.Is(err, ErrInvalidSecretName) {
			t.Fatalf("List(ns=%q) err = %v, want ErrInvalidSecretName", bad, err)
		}
	}

	if err := store.Set("apps", "empty", nil); err == nil {
		t.Fatal("Set with empty value succeeded, want error")
	}
	if err := store.Set("apps", "huge", bytes.Repeat([]byte("a"), 65*1024)); err == nil {
		t.Fatal("Set with oversized value succeeded, want error")
	}
}

func TestSecretStoreSecurityChecks(t *testing.T) {
	t.Run("rejects non-tmpfs", func(t *testing.T) {
		base := t.TempDir()
		store := NewSecretStore(filepath.Join(base, "secrets.d"), WithSecretTmpfsChecker(func(string) error {
			return ErrNotTmpfs
		}))
		if err := store.Set("apps", "k1", []byte("v1")); !errors.Is(err, ErrNotTmpfs) {
			t.Fatalf("Set err = %v, want ErrNotTmpfs", err)
		}
		if _, err := store.Get("apps", "k1"); !errors.Is(err, ErrNotTmpfs) {
			t.Fatalf("Get err = %v, want ErrNotTmpfs", err)
		}
		if _, err := store.Has("apps", "k1"); !errors.Is(err, ErrNotTmpfs) {
			t.Fatalf("Has err = %v, want ErrNotTmpfs", err)
		}
		if _, err := store.List("apps"); !errors.Is(err, ErrNotTmpfs) {
			t.Fatalf("List err = %v, want ErrNotTmpfs", err)
		}
		if err := store.Delete("apps", "k1"); !errors.Is(err, ErrNotTmpfs) {
			t.Fatalf("Delete err = %v, want ErrNotTmpfs", err)
		}
	})

	if runtime.GOOS == "windows" {
		return
	}

	t.Run("rejects symlink secret file", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "secrets.d")
		store := NewSecretStore(root, WithSecretTmpfsChecker(okTmpfs))
		if err := store.Set("apps", "real", []byte("secret")); err != nil {
			t.Fatalf("Set real: %v", err)
		}
		decoy := filepath.Join(base, "decoy")
		if err := os.WriteFile(decoy, []byte("outside"), 0o600); err != nil {
			t.Fatalf("write decoy: %v", err)
		}
		linkPath := filepath.Join(root, "apps", "linked")
		if err := os.Symlink(decoy, linkPath); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		if _, err := store.Get("apps", "linked"); !errors.Is(err, ErrSymlink) {
			t.Fatalf("Get symlink err = %v, want ErrSymlink", err)
		}
		if err := store.Set("apps", "linked", []byte("overwrite")); !errors.Is(err, ErrSymlink) {
			t.Fatalf("Set symlink err = %v, want ErrSymlink", err)
		}
		if err := store.Delete("apps", "linked"); !errors.Is(err, ErrSymlink) {
			t.Fatalf("Delete symlink err = %v, want ErrSymlink", err)
		}
		if _, err := store.List("apps"); !errors.Is(err, ErrSymlink) {
			t.Fatalf("List with symlink err = %v, want ErrSymlink", err)
		}
	})

	t.Run("rejects unsafe permissions", func(t *testing.T) {
		base := t.TempDir()
		root := filepath.Join(base, "secrets.d")
		store := NewSecretStore(root, WithSecretTmpfsChecker(okTmpfs))
		if err := store.Set("apps", "k1", []byte("secret")); err != nil {
			t.Fatalf("Set k1: %v", err)
		}
		secretPath := filepath.Join(root, "apps", "k1")
		if err := os.Chmod(secretPath, 0o644); err != nil {
			t.Fatalf("chmod secret file: %v", err)
		}
		if _, err := store.Get("apps", "k1"); !errors.Is(err, ErrBadPermissions) {
			t.Fatalf("Get bad perm file err = %v, want ErrBadPermissions", err)
		}
		if err := os.Chmod(secretPath, 0o600); err != nil {
			t.Fatalf("restore secret file perm: %v", err)
		}
		nsPath := filepath.Join(root, "apps")
		if err := os.Chmod(nsPath, 0o755); err != nil {
			t.Fatalf("chmod ns dir: %v", err)
		}
		if _, err := store.Get("apps", "k1"); !errors.Is(err, ErrBadPermissions) {
			t.Fatalf("Get bad perm ns dir err = %v, want ErrBadPermissions", err)
		}
	})
}

func TestSecretStoreCoexistsWithPATStore(t *testing.T) {
	base := t.TempDir()
	patStore := NewPATStore(filepath.Join(base, "pat.d"), WithTmpfsChecker(okTmpfs))
	secretStore := NewSecretStore(filepath.Join(base, "secrets.d"), WithSecretTmpfsChecker(okTmpfs))

	if err := patStore.Set("octocat", "pat-value", "2027-01-01"); err != nil {
		t.Fatalf("PATStore.Set error: %v", err)
	}
	if err := secretStore.Set("apps", "octocat.pem", []byte("pem-value")); err != nil {
		t.Fatalf("SecretStore.Set error: %v", err)
	}

	gotPAT, err := patStore.GetToken("octocat")
	if err != nil || gotPAT != "pat-value" {
		t.Fatalf("PATStore.GetToken = (%q, %v), want (pat-value, nil)", gotPAT, err)
	}
	gotPEM, err := secretStore.Get("apps", "octocat.pem")
	if err != nil || string(gotPEM) != "pem-value" {
		t.Fatalf("SecretStore.Get = (%q, %v), want (pem-value, nil)", string(gotPEM), err)
	}
}

type stubTokenProvider struct {
	tokens    map[string]string
	getErr    error
	owners    []OwnerTokenMeta
	listErr   error
	getCalls  int
	listCalls int
}

func (s *stubTokenProvider) GetToken(owner string) (string, error) {
	s.getCalls++
	if s.getErr != nil {
		return "", s.getErr
	}
	if tok, ok := s.tokens[owner]; ok {
		return tok, nil
	}
	return "", ErrTokenNotFound
}

func (s *stubTokenProvider) ListOwners() ([]OwnerTokenMeta, error) {
	s.listCalls++
	if s.listErr != nil {
		return nil, s.listErr
	}
	out := make([]OwnerTokenMeta, len(s.owners))
	copy(out, s.owners)
	return out, nil
}

func TestCompositeTokenProviderFallbackAndPrecedence(t *testing.T) {
	t.Run("falls through non-fatal errors in order", func(t *testing.T) {
		p1 := &stubTokenProvider{getErr: os.ErrNotExist}
		p2 := &stubTokenProvider{getErr: ErrSecretNotFound}
		p3 := &stubTokenProvider{tokens: map[string]string{"acme": "tok-from-p3"}}
		p4 := &stubTokenProvider{tokens: map[string]string{"acme": "tok-from-p4"}}

		comp := NewCompositeTokenProvider(nil, p1, p2, p3, p4)
		got, err := comp.GetToken("acme")
		if err != nil {
			t.Fatalf("GetToken error: %v", err)
		}
		if got != "tok-from-p3" {
			t.Fatalf("GetToken = %q, want tok-from-p3", got)
		}
		if p4.getCalls != 0 {
			t.Fatalf("p4 was called %d times, want 0 (short-circuit on p3)", p4.getCalls)
		}
	})

	t.Run("stops immediately on fatal security errors", func(t *testing.T) {
		for _, fatalErr := range []error{ErrNotTmpfs, ErrSymlink, ErrBadPermissions, ErrInvalidOwner} {
			p1 := &stubTokenProvider{getErr: fatalErr}
			p2 := &stubTokenProvider{tokens: map[string]string{"acme": "fallback"}}
			comp := NewCompositeTokenProvider(p1, p2)

			_, err := comp.GetToken("acme")
			if !errors.Is(err, fatalErr) {
				t.Fatalf("GetToken err = %v, want %v", err, fatalErr)
			}
			if p2.getCalls != 0 {
				t.Fatalf("p2 called %d times after fatal error %v, want 0", p2.getCalls, fatalErr)
			}
		}
	})

	t.Run("returns informative error when all providers miss", func(t *testing.T) {
		p1 := &stubTokenProvider{getErr: ErrTokenNotFound}
		p2 := &stubTokenProvider{getErr: os.ErrNotExist}
		comp := NewCompositeTokenProvider(p1, p2)

		_, err := comp.GetToken("missing-org")
		if err == nil {
			t.Fatal("GetToken succeeded, want error")
		}
		if !strings.Contains(err.Error(), "missing-org") {
			t.Fatalf("error %q should mention owner", err.Error())
		}
		if !errors.Is(err, ErrTokenNotFound) || !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("error %v should wrap underlying provider errors", err)
		}
	})

	t.Run("empty composite handles GetToken and ListOwners", func(t *testing.T) {
		comp := NewCompositeTokenProvider()
		if _, err := comp.GetToken("acme"); err == nil {
			t.Fatal("empty composite GetToken succeeded, want error")
		}
		owners, err := comp.ListOwners()
		if err != nil {
			t.Fatalf("empty composite ListOwners error: %v", err)
		}
		if len(owners) != 0 {
			t.Fatalf("empty composite ListOwners = %v, want empty", owners)
		}
	})

	t.Run("ListOwners merges deduplicates and sorts with first-provider precedence", func(t *testing.T) {
		exp1 := "2027-01-01"
		exp2 := "2028-01-01"
		p1 := &stubTokenProvider{listErr: os.ErrNotExist}
		p2 := &stubTokenProvider{owners: []OwnerTokenMeta{
			{Owner: "beta", Expires: &exp1},
		}}
		p3 := &stubTokenProvider{owners: []OwnerTokenMeta{
			{Owner: "beta", Expires: &exp2},
			{Owner: "alpha", Expires: nil},
		}}

		comp := NewCompositeTokenProvider(p1, p2, p3)
		owners, err := comp.ListOwners()
		if err != nil {
			t.Fatalf("ListOwners error: %v", err)
		}
		want := []OwnerTokenMeta{
			{Owner: "alpha", Expires: nil},
			{Owner: "beta", Expires: &exp1},
		}
		if !reflect.DeepEqual(owners, want) {
			t.Fatalf("ListOwners = %+v, want %+v", owners, want)
		}
	})
}
