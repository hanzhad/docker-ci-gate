package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type staticTokens map[string]string

func (s staticTokens) TokenForOwner(owner string) (string, error) {
	t, ok := s[owner]
	if !ok {
		return "", fmt.Errorf("no token for %s", owner)
	}
	return t, nil
}

func TestFormatRunnerNameTruncatesPrefixBeforeUUID(t *testing.T) {
	uuid := "12345678-1234-5678-9abc-1234567890ab"
	name := FormatRunnerName("very-long-workstation-hostname", "extremely-long-repository-name-here", uuid)
	if len(name) > 64 {
		t.Fatalf("runner name exceeds 64 chars: len=%d name=%q", len(name), name)
	}
	if !strings.HasSuffix(name, "-"+uuid) {
		t.Fatalf("UUID suffix must remain intact, got %q", name)
	}
}

func TestCheckRepoPrivateFailClosedAndETag(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path == "/repos/acme/pub" {
			w.Header().Set("ETag", `"pub-v1"`)
			_, _ = w.Write([]byte(`{"private":false}`))
			return
		}
		if r.Header.Get("If-None-Match") == `"priv-v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"priv-v1"`)
		_, _ = w.Write([]byte(`{"private":true}`))
	}))
	defer srv.Close()

	adapter := NewGitHubAdapter(srv.URL, staticTokens{"acme": "tok"}, srv.Client())
	ok, err := adapter.CheckRepoPrivate(context.Background(), "acme", "priv")
	if err != nil || !ok {
		t.Fatalf("expected private repo ok, got ok=%v err=%v", ok, err)
	}
	ok, err = adapter.CheckRepoPrivate(context.Background(), "acme", "priv")
	if err != nil || !ok {
		t.Fatalf("expected 304 cached private repo ok, got ok=%v err=%v", ok, err)
	}
	ok, err = adapter.CheckRepoPrivate(context.Background(), "acme", "pub")
	if ok || !errors.Is(err, ErrRepoNotPrivate) {
		t.Fatalf("expected ErrRepoNotPrivate for public repo, got ok=%v err=%v", ok, err)
	}
}

func TestListQueuedJobsTraversesPage2WhenPage1Returns304(t *testing.T) {
	var page1Calls atomic.Int32
	var page2Calls atomic.Int32
	var srvURL string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/acme/app":
			w.Header().Set("ETag", `"r1"`)
			_, _ = w.Write([]byte(`{"private":true}`))
		case r.URL.Path == "/repos/acme/app/actions/runs":
			if r.URL.Query().Get("status") == "queued" {
				_, _ = w.Write([]byte(`{"workflow_runs":[{"id":10,"run_attempt":1,"created_at":"2026-01-01T00:00:00Z"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
		case r.URL.Path == "/repos/acme/app/actions/runs/10/attempts/1/jobs":
			if r.URL.Query().Get("page") == "2" {
				page2Calls.Add(1)
				w.Header().Set("ETag", `"p2-v2"`)
				_, _ = w.Write([]byte(`{"jobs":[{"id":202,"name":"job2","status":"queued","labels":["self-hosted","local-docker"]}]}`))
				return
			}
			c := page1Calls.Add(1)
			if c >= 2 && r.Header.Get("If-None-Match") == `"p1-v1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"p1-v1"`)
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/app/actions/runs/10/attempts/1/jobs?per_page=100&page=2>; rel="next"`, srvURL))
			_, _ = w.Write([]byte(`{"jobs":[{"id":101,"name":"job1","status":"queued","labels":["self-hosted","local-docker-light"]}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	adapter := NewGitHubAdapter(srv.URL, staticTokens{"acme": "tok"}, srv.Client())
	jobs1, err := adapter.ListQueuedJobs(context.Background(), "acme", "app")
	if err != nil {
		t.Fatalf("first ListQueuedJobs failed: %v", err)
	}
	if len(jobs1) != 2 {
		t.Fatalf("expected 2 jobs on first poll, got %d", len(jobs1))
	}

	jobs2, err := adapter.ListQueuedJobs(context.Background(), "acme", "app")
	if err != nil {
		t.Fatalf("second ListQueuedJobs failed: %v", err)
	}
	if len(jobs2) != 2 {
		t.Fatalf("expected 2 jobs when page 1 returns 304, got %d", len(jobs2))
	}
	if page2Calls.Load() != 2 {
		t.Fatalf("expected page 2 to be fetched on both polls, got %d calls", page2Calls.Load())
	}
}

func TestGenerateJITConfigPreservesOriginalLabels(t *testing.T) {
	var receivedLabels []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name   string   `json:"name"`
			Labels []string `json:"labels"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		receivedLabels = body.Labels
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"runner":{"id":77,"name":"` + body.Name + `"},"encoded_jit_config":"abc123"}`))
	}))
	defer srv.Close()

	adapter := NewGitHubAdapter(srv.URL, staticTokens{"acme": "tok"}, srv.Client())
	orig := []string{"self-hosted", "Linux", "local-docker"}
	jit, err := adapter.GenerateJITConfig(context.Background(), "acme", "app", "ws1", "uuid-1", orig)
	if err != nil {
		t.Fatalf("GenerateJITConfig failed: %v", err)
	}
	if jit.RunnerID != 77 || jit.EncodedJITConfig != "abc123" {
		t.Fatalf("unexpected jit result: %+v", jit)
	}
	if strings.Join(receivedLabels, ",") != strings.Join(orig, ",") {
		t.Fatalf("labels modified: got %v want %v", receivedLabels, orig)
	}
}

func TestDeleteRunnerDistinguishesDeletedAndBusy(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/1"):
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/2"):
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/3"):
			w.WriteHeader(http.StatusUnprocessableEntity)
		}
	}))
	defer srv.Close()

	adapter := NewGitHubAdapter(srv.URL, staticTokens{"acme": "tok"}, srv.Client())
	if out, err := adapter.DeleteRunner(context.Background(), "acme", "app", 1); err != nil || out != DeleteDeleted {
		t.Fatalf("expected DeleteDeleted on 204, got %v %v", out, err)
	}
	if out, err := adapter.DeleteRunner(context.Background(), "acme", "app", 2); err != nil || out != DeleteDeleted {
		t.Fatalf("expected DeleteDeleted on 404, got %v %v", out, err)
	}
	if out, err := adapter.DeleteRunner(context.Background(), "acme", "app", 3); err != nil || out != DeleteBusy {
		t.Fatalf("expected DeleteBusy on 422, got %v %v", out, err)
	}
}

func TestPerOwnerRateLimitCircuitBreaker(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/ownerA/") {
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("X-RateLimit-Remaining", "4999")
		_, _ = w.Write([]byte(`{"private":true}`))
	}))
	defer srv.Close()

	adapter := NewGitHubAdapter(srv.URL, staticTokens{"ownerA": "tA", "ownerB": "tB"}, srv.Client())
	adapter.Now = func() time.Time { return now }

	if _, err := adapter.CheckRepoPrivate(context.Background(), "ownerA", "repo1"); err == nil {
		t.Fatalf("expected error on 403 rate limit")
	}
	if _, err := adapter.CheckRepoPrivate(context.Background(), "ownerA", "repo1"); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("expected ErrCircuitOpen for ownerA, got %v", err)
	}
	if ok, err := adapter.CheckRepoPrivate(context.Background(), "ownerB", "repo2"); err != nil || !ok {
		t.Fatalf("ownerB must not be blocked by ownerA circuit breaker: ok=%v err=%v", ok, err)
	}
}
