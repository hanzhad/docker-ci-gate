package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	forgegithub "github.com/hanzhad/self-hosted-ci-runners/internal/forge/github"
)

func TestCLIUnlockAppStoresValidatedPEMInSecretStore(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "RSA PRIVATE KEY",
		Bytes: x509.MarshalPKCS1PrivateKey(key),
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/app" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"slug":"cli-test-app"}`))
	}))
	defer srv.Close()

	secretsDir := filepath.Join(t.TempDir(), "secrets.d")
	deps := defaultCLIDeps()
	deps.tmpfsChecker = func(string) error { return nil }

	var stdout, stderr bytes.Buffer
	code := runCLI(
		[]string{"unlock", "--app", "--app-id", "42", "--secrets-dir", secretsDir, "--github-url", srv.URL, "--stdin"},
		bytes.NewReader(pemBytes),
		&stdout,
		&stderr,
		deps,
	)
	if code != 0 {
		t.Fatalf("unlock --app exit code = %d, stderr = %s", code, stderr.String())
	}
	if strings.TrimSpace(stdout.String()) != "unlocked" {
		t.Fatalf("stdout = %q, want unlocked", stdout.String())
	}

	store := auth.NewSecretStore(secretsDir, auth.WithSecretTmpfsChecker(deps.tmpfsChecker))
	got, err := store.Get(forgegithub.AppSecretNamespace, forgegithub.AppPrivateKeySecret)
	if err != nil {
		t.Fatalf("store.Get(): %v", err)
	}
	if !bytes.Equal(got, pemBytes) {
		t.Fatal("stored PEM bytes do not match unlocked PEM")
	}
}
