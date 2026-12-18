package auth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const (
	// DefaultSecretsDir is the default tmpfs directory for generic namespaced secrets.
	DefaultSecretsDir   = "/run/ci-runners/secrets.d"
	maxSecretBytes      = 64 * 1024
	maxSecretSegmentLen = 128
)

var (
	// ErrInvalidSecretName indicates a namespace or secret key failed validation.
	ErrInvalidSecretName = errors.New("invalid secret name")
	// ErrSecretNotFound indicates the requested secret does not exist.
	ErrSecretNotFound = errors.New("secret not found")
)

// SecretStoreOption configures optional behavior on SecretStore.
type SecretStoreOption func(*SecretStore)

// WithSecretTmpfsChecker overrides the tmpfs verification function (for non-root tests).
func WithSecretTmpfsChecker(fn TmpfsChecker) SecretStoreOption {
	return func(s *SecretStore) {
		if fn != nil {
			s.tmpfsChecker = fn
		}
	}
}

// SecretStore manages opaque binary secrets under <rootDir>/<namespace>/<key>
// on a tmpfs-verified directory with 0700 dirs, 0600 files, and symlink rejection.
type SecretStore struct {
	mu           sync.Mutex
	baseDir      string
	rootDir      string
	tmpfsChecker TmpfsChecker
}

// NewSecretStore creates a SecretStore rooted at rootDir.
func NewSecretStore(rootDir string, opts ...SecretStoreOption) *SecretStore {
	cleanRoot := filepath.Clean(rootDir)
	s := &SecretStore{baseDir: filepath.Dir(cleanRoot), rootDir: cleanRoot, tmpfsChecker: defaultTmpfsChecker}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// Set validates inputs and atomically writes the secret with 0600 permissions.
func (s *SecretStore) Set(namespace, key string, value []byte) error {
	if len(value) == 0 || len(value) > maxSecretBytes {
		return fmt.Errorf("secret value length must be between 1 and %d bytes", maxSecretBytes)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	nsDir, target, _, err := s.resolveTarget(namespace, key, true)
	if err != nil {
		return err
	}
	if err := rejectExistingSymlinkOrDir(target); err != nil {
		return err
	}
	buf := append([]byte(nil), value...)
	defer scrubBytes(buf)
	return writeFileAtomic0600(nsDir, target, buf)
}

// Get verifies directory/file safety and tmpfs backing, then returns the secret bytes.
func (s *SecretStore) Get(namespace, key string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, target, exists, err := s.resolveTarget(namespace, key, false)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%w: %s/%s", ErrSecretNotFound, namespace, key)
	}
	if err := verifyRegularFile0600(target); err != nil {
		return nil, wrapSecretErr(namespace, key, err)
	}
	data, err := readFileNoFollow(target)
	if err != nil {
		return nil, wrapSecretErr(namespace, key, err)
	}
	return data, nil
}

// Delete overwrites the secret file with zeros and removes it. Missing secrets return nil.
func (s *SecretStore) Delete(namespace, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, target, exists, err := s.resolveTarget(namespace, key, false)
	if err != nil || !exists {
		return err
	}
	if err := verifyRegularFile0600(target); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("secret %s/%s: %w", namespace, key, err)
	}
	if err := scrubFileNoFollow(target); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("scrub secret %s/%s: %w", namespace, key, err)
	}
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove secret %s/%s: %w", namespace, key, err)
	}
	return nil
}

// List returns sorted keys stored under namespace, or an empty slice if absent.
func (s *SecretStore) List(namespace string) ([]string, error) {
	ns, err := validateSecretSegment(namespace)
	if err != nil {
		return nil, fmt.Errorf("namespace %q: %w", namespace, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	nsDir, exists, err := s.resolveNamespaceDir(ns, false)
	if err != nil || !exists {
		return []string{}, err
	}
	entries, err := os.ReadDir(nsDir)
	if err != nil {
		return nil, fmt.Errorf("read secret namespace %q: %w", ns, err)
	}
	keys := make([]string, 0, len(entries))
	for _, entry := range entries {
		if name := entry.Name(); !strings.HasPrefix(name, ".") {
			if err := verifyRegularFile0600(filepath.Join(nsDir, name)); err != nil {
				return nil, fmt.Errorf("secret file %s/%s: %w", ns, name, err)
			}
			keys = append(keys, name)
		}
	}
	sort.Strings(keys)
	return keys, nil
}

// Has reports whether a valid secret file exists for namespace and key.
func (s *SecretStore) Has(namespace, key string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, target, exists, err := s.resolveTarget(namespace, key, false)
	if err != nil || !exists {
		return false, err
	}
	err = verifyRegularFile0600(target)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

// Close releases store resources. SecretStore retains no plaintext secrets in memory.
func (s *SecretStore) Close() error { return nil }

func (s *SecretStore) resolveTarget(namespace, key string, create bool) (string, string, bool, error) {
	ns, err := validateSecretSegment(namespace)
	if err != nil {
		return "", "", false, fmt.Errorf("namespace %q: %w", namespace, err)
	}
	k, err := validateSecretSegment(key)
	if err != nil {
		return "", "", false, fmt.Errorf("key %q: %w", key, err)
	}
	nsDir, exists, err := s.resolveNamespaceDir(ns, create)
	if err != nil || !exists {
		return "", "", false, err
	}
	return nsDir, filepath.Join(nsDir, k), true, nil
}

func (s *SecretStore) resolveNamespaceDir(ns string, create bool) (string, bool, error) {
	if err := (&PATStore{baseDir: s.baseDir}).verifyBaseDir(); err != nil {
		return "", false, err
	}
	if err := s.tmpfsChecker(s.baseDir); err != nil {
		return "", false, err
	}
	nsDir := filepath.Join(s.rootDir, ns)
	for _, dir := range []string{s.rootDir, nsDir} {
		if create {
			if err := (&PATStore{baseDir: filepath.Dir(dir), patDir: dir, tmpfsChecker: s.tmpfsChecker}).ensureWriteDir(); err != nil {
				return "", false, err
			}
			continue
		}
		info, err := os.Lstat(dir)
		if os.IsNotExist(err) {
			return "", false, nil
		}
		if err != nil {
			return "", false, fmt.Errorf("stat dir %q: %w", dir, err)
		}
		if err := verifyPATDirInfo(dir, info); err != nil {
			return "", false, err
		}
		if err := s.tmpfsChecker(dir); err != nil {
			return "", false, err
		}
	}
	return nsDir, true, nil
}

func scrubOpenFile(f *os.File) error {
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		if err != nil {
			return err
		}
		return errors.New("not a regular file")
	}
	if size := min(info.Size(), int64(maxSecretBytes)); size > 0 {
		zeros := make([]byte, size)
		defer scrubBytes(zeros)
		if _, err := f.WriteAt(zeros, 0); err != nil {
			return err
		}
		return f.Sync()
	}
	return nil
}

func wrapSecretErr(ns, k string, err error) error {
	if os.IsNotExist(err) {
		return fmt.Errorf("%w: %s/%s", ErrSecretNotFound, ns, k)
	}
	return fmt.Errorf("secret %s/%s: %w", ns, k, err)
}

func validateSecretSegment(raw string) (string, error) {
	if raw == "" || len(raw) > maxSecretSegmentLen || raw == "." || raw == ".." || strings.HasPrefix(raw, ".") {
		return "", ErrInvalidSecretName
	}
	for i := 0; i < len(raw); i++ {
		if c := raw[i]; !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
			return "", ErrInvalidSecretName
		}
	}
	return strings.ToLower(raw), nil
}
