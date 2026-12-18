package auth

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
)

type stubCredentialValidator struct {
	validateFn func(ctx context.Context, token []byte) (string, string, error)
}

func (s stubCredentialValidator) Validate(ctx context.Context, token []byte) (string, string, error) {
	return s.validateFn(ctx, token)
}

func TestUnlockClientUsesInjectedValidator(t *testing.T) {
	const testToken = "synthetic-injected-validator-token-001"

	var receivedToken string
	patDir := filepath.Join(t.TempDir(), "pat.d")
	client := &UnlockClient{
		PATDir:       patDir,
		TmpfsChecker: okTmpfs,
		Validator: stubCredentialValidator{
			validateFn: func(_ context.Context, token []byte) (string, string, error) {
				receivedToken = string(token)
				return "Forge-User", "2028-04-15T00:00:00Z", nil
			},
		},
	}

	if err := client.ValidateAndStore(context.Background(), []byte("  "+testToken+"\n"), ""); err != nil {
		t.Fatalf("ValidateAndStore failed: %v", err)
	}
	if receivedToken != testToken {
		t.Fatalf("validator received token %q, want %q", receivedToken, testToken)
	}

	store := NewPATStore(patDir, WithTmpfsChecker(okTmpfs))
	got, err := store.GetToken("forge-user")
	if err != nil {
		t.Fatalf("GetToken(forge-user) failed: %v", err)
	}
	if got != testToken {
		t.Fatalf("stored token = %q, want %q", got, testToken)
	}

	owners, err := store.ListOwners()
	if err != nil {
		t.Fatalf("ListOwners failed: %v", err)
	}
	if len(owners) != 1 || owners[0].Owner != "forge-user" || owners[0].Expires == nil || *owners[0].Expires != "2028-04-15" {
		t.Fatalf("owners = %+v, want forge-user with expiry 2028-04-15", owners)
	}
}

func TestUnlockClientFailsClosedWithoutValidator(t *testing.T) {
	client := &UnlockClient{
		PATDir:       filepath.Join(t.TempDir(), "pat.d"),
		TmpfsChecker: okTmpfs,
	}

	err := client.ValidateAndStore(context.Background(), []byte("synthetic-token-no-validator"), "acme")
	if err == nil {
		t.Fatal("ValidateAndStore without Validator succeeded, want error")
	}
	if !isPermanentUnlockError(err) {
		t.Fatalf("expected permanent unlock error when Validator is nil, got %v", err)
	}
}

func TestUnlockClientClassifiesValidatorErrors(t *testing.T) {
	cases := []struct {
		name      string
		valErr    error
		permanent bool
	}{
		{
			name:      "permanent auth error",
			valErr:    fmt.Errorf("%w: HTTP 401", forge.ErrPermanentAuth),
			permanent: true,
		},
		{
			name:      "rate limited is retryable",
			valErr:    fmt.Errorf("%w: HTTP 429", forge.ErrRateLimited),
			permanent: false,
		},
		{
			name:      "unexpected status is retryable",
			valErr:    fmt.Errorf("%w: HTTP 503", forge.ErrUnexpectedStatus),
			permanent: false,
		},
		{
			name:      "transient network error is retryable",
			valErr:    errors.New("dial tcp timeout"),
			permanent: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &UnlockClient{
				PATDir:       filepath.Join(t.TempDir(), "pat.d"),
				TmpfsChecker: okTmpfs,
				Validator: stubCredentialValidator{
					validateFn: func(context.Context, []byte) (string, string, error) {
						return "", "", tc.valErr
					},
				},
			}
			err := client.ValidateAndStore(context.Background(), []byte("synthetic-token-classify"), "acme")
			if err == nil {
				t.Fatal("expected error from ValidateAndStore, got nil")
			}
			if got := isPermanentUnlockError(err); got != tc.permanent {
				t.Fatalf("isPermanentUnlockError(%v) = %t, want %t", err, got, tc.permanent)
			}
		})
	}
}
