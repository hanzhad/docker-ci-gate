package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	ownerRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,38}$`)
	hexTokenRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// UserResolver resolves the authenticated GitHub login for a PAT via GET /user.
type UserResolver interface {
	GetAuthenticatedUser(ctx context.Context, token string) (string, error)
}

// ValidateOwner checks that owner is a safe single-segment GitHub login or org name.
func ValidateOwner(owner string) error {
	if !ownerRE.MatchString(owner) {
		return fmt.Errorf("invalid owner %q", owner)
	}
	return nil
}

// PATStore stores per-owner GitHub PATs in a 0700 directory (tmpfs /run/gate/pat.d).
type PATStore struct {
	Dir string
}

// NewPATStore creates a PATStore rooted at dir.
func NewPATStore(dir string) *PATStore {
	return &PATStore{Dir: dir}
}

// EnsureDir creates the PAT directory with mode 0700.
func (s *PATStore) EnsureDir() error {
	if err := os.MkdirAll(s.Dir, 0o700); err != nil {
		return fmt.Errorf("mkdir pat dir: %w", err)
	}
	if err := os.Chmod(s.Dir, 0o700); err != nil {
		return fmt.Errorf("chmod pat dir: %w", err)
	}
	return nil
}

// WriteOwnerPAT atomically writes a 0600 PAT file for owner.
func (s *PATStore) WriteOwnerPAT(owner, token string) error {
	if err := ValidateOwner(owner); err != nil {
		return err
	}
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return errors.New("PAT must not be empty")
	}
	if err := s.EnsureDir(); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(s.Dir, ".pat-*")
	if err != nil {
		return fmt.Errorf("create temp pat file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(trimmed + "\n"); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}

	target := filepath.Join(s.Dir, owner)
	if err := os.Rename(tmpPath, target); err != nil {
		return fmt.Errorf("install pat for %s: %w", owner, err)
	}
	cleanup = false
	return nil
}

// TokenForOwner reads the RAM-only PAT for owner on demand.
func (s *PATStore) TokenForOwner(owner string) (string, error) {
	if err := ValidateOwner(owner); err != nil {
		return "", err
	}
	raw, err := os.ReadFile(filepath.Join(s.Dir, owner))
	if err != nil {
		return "", fmt.Errorf("read pat for %s: %w", owner, err)
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", fmt.Errorf("empty pat for %s", owner)
	}
	return tok, nil
}

// ListOwners returns sorted owner names currently present in pat.d.
func (s *PATStore) ListOwners() ([]string, error) {
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var owners []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if ValidateOwner(e.Name()) == nil {
			owners = append(owners, e.Name())
		}
	}
	sort.Strings(owners)
	return owners, nil
}

// ResolveUnlockOwner returns requestedOwner if non-empty, or resolves the default
// owner from GitHub GET /user using the provided PAT.
func ResolveUnlockOwner(ctx context.Context, requestedOwner, token string, resolver UserResolver) (string, error) {
	owner := strings.TrimSpace(requestedOwner)
	if owner != "" {
		if err := ValidateOwner(owner); err != nil {
			return "", err
		}
		return owner, nil
	}
	if resolver == nil {
		return "", errors.New("owner is required when user resolver is unavailable")
	}
	login, err := resolver.GetAuthenticatedUser(ctx, strings.TrimSpace(token))
	if err != nil {
		return "", fmt.Errorf("resolve default owner via GET /user: %w", err)
	}
	if err := ValidateOwner(login); err != nil {
		return "", fmt.Errorf("invalid owner returned by GET /user: %w", err)
	}
	return login, nil
}

// EnsureAPIToken ensures stateDir (0700) contains a valid 64-hex api.token (0600).
func EnsureAPIToken(stateDir string) (string, error) {
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return "", fmt.Errorf("mkdir state dir: %w", err)
	}
	_ = os.Chmod(stateDir, 0o700)

	tokenPath := filepath.Join(stateDir, "api.token")
	if raw, err := os.ReadFile(tokenPath); err == nil {
		tok := strings.TrimSpace(string(raw))
		if hexTokenRE.MatchString(tok) {
			return tok, nil
		}
		return "", fmt.Errorf("invalid api.token format at %s", tokenPath)
	} else if !os.IsNotExist(err) {
		return "", err
	}

	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate api.token: %w", err)
	}
	tok := hex.EncodeToString(buf)

	tmp, err := os.CreateTemp(stateDir, ".api.token-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if _, err := tmp.WriteString(tok + "\n"); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, tokenPath); err != nil {
		return "", err
	}
	cleanup = false
	return tok, nil
}
