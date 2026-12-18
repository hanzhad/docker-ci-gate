package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestValidateSASLogURL(t *testing.T) {
	allowed := []string{".blob.core.windows.net", ".githubusercontent.com"}
	good := []string{
		"https://pipelines.actions.githubusercontent.com/abc/log?sig=tok",
		"https://storageacct.blob.core.windows.net/logs/job1?sv=2024&sig=tok",
		"https://storageacct.blob.core.windows.net:443/logs/job1?sig=tok",
	}
	for _, u := range good {
		if _, err := ValidateSASLogURL(u, allowed); err != nil {
			t.Fatalf("expected valid SAS URL %q, got %v", u, err)
		}
	}

	bad := []string{
		"http://storageacct.blob.core.windows.net/logs/1",
		"https://storageacct.blob.core.windows.net:8443/logs/1",
		"https://user:pass" + "@" + "storageacct.blob.core.windows.net/logs/1",
		"https://blob.core.windows.net/logs/1",
		"https://.blob.core.windows.net/logs/1",
		"https://githubusercontent.com/logs/1",
		"https://attacker.example.com/logs/1",
	}
	for _, u := range bad {
		if _, err := ValidateSASLogURL(u, allowed); err == nil {
			t.Fatalf("expected error for invalid SAS URL %q", u)
		}
	}
}

func TestFetchJobLogsScrubsErrorsLocationAndAzureXML(t *testing.T) {
	allowed := []string{".blob.core.windows.net", ".githubusercontent.com"}
	secret := "SUPER_SECRET_SAS_SIG_999"
	sasURL := "https://pipelines.actions.githubusercontent.com/logs/42?sig=" + secret

	// 1. Success path: no Authorization header, enforces maxBytes limit.
	trOK := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" {
			t.Fatalf("SAS request must be unauthenticated")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader("line1\nline2\nline3")),
		}, nil
	})
	got, err := FetchJobLogs(context.Background(), sasURL, 11, trOK, allowed)
	if err != nil || got != "line1\nline2" {
		t.Fatalf("FetchJobLogs limited = (%q, %v), want (line1\\nline2, nil)", got, err)
	}

	// 2. Redirect (302) must NOT be followed and must NOT leak Location.
	trRedir := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		h := make(http.Header)
		h.Set("Location", "https://leak.example.com/?token="+secret)
		return &http.Response{
			StatusCode: http.StatusFound,
			Header:     h,
			Body:       io.NopCloser(strings.NewReader("redirect")),
		}, nil
	})
	_, err = FetchJobLogs(context.Background(), sasURL, 1024, trRedir, allowed)
	if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "leak.example.com") {
		t.Fatalf("302 error leaked secret/Location or was nil: %v", err)
	}

	// 3. 403 Azure XML body must NOT leak into error message.
	trXML := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Body:       io.NopCloser(strings.NewReader("<Error><Message>Signature failed: " + secret + "</Message></Error>")),
		}, nil
	})
	_, err = FetchJobLogs(context.Background(), sasURL, 1024, trXML, allowed)
	if err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "<Error>") {
		t.Fatalf("403 error leaked Azure XML or secret: %v", err)
	}

	// 4. Transport error must scrub *url.Error URL so secret never leaks.
	trFail := roundTripFunc(func(_ *http.Request) (*http.Response, error) {
		return nil, errors.New("dial tcp timeout")
	})
	_, err = FetchJobLogs(context.Background(), sasURL, 1024, trFail, allowed)
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("transport error leaked SAS URL secret: %v", err)
	}
}

func TestMCPServerStdioToolsFlow(t *testing.T) {
	srv := &Server{
		Version: "2.0.0",
		Handlers: Handlers{
			FetchStatus: func(context.Context) (json.RawMessage, error) {
				return json.RawMessage(`{"schema":1,"paused":false}`), nil
			},
			RunDoctor: func(context.Context) (json.RawMessage, error) {
				return json.RawMessage(`{"ok":true}`), nil
			},
		},
	}

	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"ci_status","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"ci_doctor","arguments":{}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	if err := srv.Serve(context.Background(), strings.NewReader(input), &out); err != nil {
		t.Fatalf("Serve failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("expected 4 JSON-RPC responses (notification skipped), got %d:\n%s", len(lines), out.String())
	}
	if !strings.Contains(lines[1], `"ci_job_logs"`) || !strings.Contains(lines[2], `\"schema\":1`) || !strings.Contains(lines[3], `\"ok\":true`) {
		t.Fatalf("unexpected MCP responses:\n%s", out.String())
	}
	var initResp struct {
		Result struct {
			ServerInfo struct {
				Name    string `json:"name"`
				Version string `json:"version"`
			} `json:"serverInfo"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &initResp); err != nil {
		t.Fatalf("unmarshal initialize response: %v", err)
	}
	if initResp.Result.ServerInfo.Name != "ci-runners" {
		t.Fatalf("serverInfo.name = %q, want ci-runners", initResp.Result.ServerInfo.Name)
	}
	if strings.Contains(out.String(), "ci-"+"gate") {
		t.Fatalf("MCP responses unexpectedly contain legacy server name:\n%s", out.String())
	}
}
