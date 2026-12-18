package mcp

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestValidateSASLogURLInjectedDomainsAndFailClosed(t *testing.T) {
	allowed := []string{".logs.example.test", "artifacts.forge.test"}

	good := []string{
		"https://job1.logs.example.test/runs/42?sig=tok",
		"https://node1.artifacts.forge.test:443/runs/42?sig=tok",
	}
	for _, u := range good {
		if _, err := ValidateSASLogURL(u, allowed); err != nil {
			t.Fatalf("expected valid log URL %q, got %v", u, err)
		}
	}

	bad := []string{
		"https://logs.example.test/runs/42",
		"https://.logs.example.test/runs/42",
		"https://other.example.net/runs/42",
	}
	for _, u := range bad {
		if _, err := ValidateSASLogURL(u, allowed); err == nil {
			t.Fatalf("expected error for disallowed log URL %q", u)
		}
	}

	// Fail closed when allowed domains list is empty or blank.
	for _, empty := range [][]string{nil, {}, {"", "   ", "."}} {
		if _, err := ValidateSASLogURL("https://job1.logs.example.test/runs/42", empty); err == nil {
			t.Fatalf("expected fail-closed error for empty allowed domains %v", empty)
		}
	}
}

func TestFetchJobLogsFailsClosedWithEmptyDomains(t *testing.T) {
	called := false
	tr := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		called = true
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("ok")),
		}, nil
	})

	if _, err := FetchJobLogs(context.Background(), "https://job1.logs.example.test/log", 1024, tr, nil); err == nil {
		t.Fatal("expected FetchJobLogs with nil allowedDomains to fail closed")
	}
	if called {
		t.Fatal("transport must not be called when allowedDomains is empty")
	}
}

func TestMCPServerJobLogsUsesInjectedAllowedDomains(t *testing.T) {
	tr := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("hello log")),
		}, nil
	})

	reqLine := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ci_job_logs","arguments":{"sas_url":"https://job1.logs.example.test/log"}}}` + "\n"

	// Without AllowedLogDomains -> fails closed.
	srvEmpty := &Server{
		Version: "2.0.0",
		Handlers: Handlers{
			LogTransport: tr,
		},
	}
	var outEmpty bytes.Buffer
	if err := srvEmpty.Serve(context.Background(), strings.NewReader(reqLine), &outEmpty); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	if !strings.Contains(outEmpty.String(), `"isError":true`) {
		t.Fatalf("expected ci_job_logs to fail closed without AllowedLogDomains, got: %s", outEmpty.String())
	}

	// With matching AllowedLogDomains -> succeeds.
	srvAllowed := &Server{
		Version: "2.0.0",
		Handlers: Handlers{
			LogTransport:      tr,
			AllowedLogDomains: []string{".logs.example.test"},
		},
	}
	var outAllowed bytes.Buffer
	if err := srvAllowed.Serve(context.Background(), strings.NewReader(reqLine), &outAllowed); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	if !strings.Contains(outAllowed.String(), `"isError":false`) || !strings.Contains(outAllowed.String(), "hello log") {
		t.Fatalf("expected ci_job_logs to succeed with injected AllowedLogDomains, got: %s", outAllowed.String())
	}
}
