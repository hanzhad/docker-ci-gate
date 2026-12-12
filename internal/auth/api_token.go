package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	apiTokenByteLen = 32
	apiTokenHexLen  = apiTokenByteLen * 2
)

var (
	// ErrInvalidAPIToken indicates api.token content is not a valid 64-hex token.
	ErrInvalidAPIToken = errors.New("invalid api token format")
)

// APIToken holds the local Control API Bearer secret with redacted formatting.
type APIToken struct {
	value string
}

// String implements fmt.Stringer without exposing the secret value.
func (t APIToken) String() string {
	return "[REDACTED]"
}

// GoString implements fmt.GoStringer without exposing the secret value.
func (t APIToken) GoString() string {
	return "APIToken{[REDACTED]}"
}

// Value returns the raw 64-hex token for authenticated client requests.
func (t APIToken) Value() string {
	return t.value
}

// VerifyToken checks candidate against the stored token in constant time.
func (t APIToken) VerifyToken(candidate string) bool {
	if len(t.value) != apiTokenHexLen || len(candidate) != apiTokenHexLen {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(t.value)) == 1
}

// VerifyBearer validates an HTTP Authorization header containing "Bearer <64-hex>".
func (t APIToken) VerifyBearer(authHeader string) bool {
	token, ok := strings.CutPrefix(authHeader, "Bearer ")
	if !ok {
		return false
	}
	return t.VerifyToken(token)
}

// LoadAPIToken reads an existing api.token in read-only mode, rejecting symlinks,
// non-0600 permissions, and non-64-hex contents.
func LoadAPIToken(path string) (APIToken, error) {
	if strings.TrimSpace(path) == "" {
		return APIToken{}, errors.New("api token path must not be empty")
	}
	cleanPath := filepath.Clean(path)
	parent := filepath.Dir(cleanPath)

	parentInfo, err := os.Lstat(parent)
	if err != nil {
		return APIToken{}, fmt.Errorf("stat api token dir %q: %w", parent, err)
	}
	if parentInfo.Mode()&os.ModeSymlink != 0 {
		return APIToken{}, fmt.Errorf("api token dir %q: %w", parent, ErrSymlink)
	}
	if !parentInfo.IsDir() {
		return APIToken{}, fmt.Errorf("api token dir %q is not a directory", parent)
	}

	if err := verifyRegularFile0600(cleanPath); err != nil {
		return APIToken{}, fmt.Errorf("api token %q: %w", cleanPath, err)
	}

	data, err := readFileNoFollow(cleanPath)
	if err != nil {
		return APIToken{}, fmt.Errorf("read api token %q: %w", cleanPath, err)
	}

	raw := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	if !isValidHexToken(raw) {
		return APIToken{}, fmt.Errorf("api token %q: %w: expected %d hex characters", cleanPath, ErrInvalidAPIToken, apiTokenHexLen)
	}

	return APIToken{value: raw}, nil
}

// LoadOrCreateAPIToken loads api.token if present, or creates a 0700 parent directory
// and a 0600 64-hex random token from crypto/rand if absent.
func LoadOrCreateAPIToken(path string) (APIToken, error) {
	if strings.TrimSpace(path) == "" {
		return APIToken{}, errors.New("api token path must not be empty")
	}
	cleanPath := filepath.Clean(path)

	if _, err := os.Lstat(cleanPath); err == nil {
		return LoadAPIToken(cleanPath)
	} else if !os.IsNotExist(err) {
		return APIToken{}, fmt.Errorf("stat api token %q: %w", cleanPath, err)
	}

	parent := filepath.Dir(cleanPath)
	if err := ensureParentDir0700(parent); err != nil {
		return APIToken{}, err
	}

	buf := make([]byte, apiTokenByteLen)
	if _, err := rand.Read(buf); err != nil {
		return APIToken{}, fmt.Errorf("generate api token: %w", err)
	}
	token := hex.EncodeToString(buf)
	for i := range buf {
		buf[i] = 0
	}

	if err := writeFileExclusive0600(parent, cleanPath, []byte(token)); err != nil {
		if errors.Is(err, os.ErrExist) {
			return LoadAPIToken(cleanPath)
		}
		return APIToken{}, fmt.Errorf("write api token %q: %w", cleanPath, err)
	}

	return APIToken{value: token}, nil
}

func writeFileExclusive0600(dir, targetPath string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()

	if err := tmp.Chmod(patFileMode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Link(tmpName, targetPath)
}

func ensureParentDir0700(parent string) error {
	info, err := os.Lstat(parent)
	if err != nil {
		if !os.IsNotExist(err) {
			return fmt.Errorf("stat api token dir %q: %w", parent, err)
		}
		if mkErr := os.MkdirAll(parent, patDirMode); mkErr != nil {
			return fmt.Errorf("create api token dir %q: %w", parent, mkErr)
		}
		if chErr := os.Chmod(parent, patDirMode); chErr != nil {
			return fmt.Errorf("chmod api token dir %q: %w", parent, chErr)
		}
		info, err = os.Lstat(parent)
		if err != nil {
			return fmt.Errorf("stat api token dir %q: %w", parent, err)
		}
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("api token dir %q: %w", parent, ErrSymlink)
	}
	if !info.IsDir() {
		return fmt.Errorf("api token dir %q is not a directory", parent)
	}
	return nil
}

func isValidHexToken(s string) bool {
	if len(s) != apiTokenHexLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		isDigit := c >= '0' && c <= '9'
		isLower := c >= 'a' && c <= 'f'
		isUpper := c >= 'A' && c <= 'F'
		if !isDigit && !isLower && !isUpper {
			return false
		}
	}
	return true
}
