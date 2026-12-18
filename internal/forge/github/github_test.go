package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
)

type stubTokenProvider struct {
	mu     sync.RWMutex
	tokens map[string]string
}

func newStubTokens(initial map[string]string) *stubTokenProvider {
	cp := make(map[string]string, len(initial))
	for k, v := range initial {
		cp[k] = v
	}
	return &stubTokenProvider{tokens: cp}
}

func (s *stubTokenProvider) GetToken(owner string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tok, ok := s.tokens[owner]
	if !ok {
		return "", fmt.Errorf("missing token for owner %q", owner)
	}
	return tok, nil
}

func (s *stubTokenProvider) SetToken(owner, tok string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[owner] = tok
}

func (s *stubTokenProvider) ListOwners() ([]auth.OwnerTokenMeta, error) {
	return nil, nil
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock {
	return &fakeClock{now: t.UTC()}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func TestCheckPrivateFailClosedAndETag304(t *testing.T) {
	var mode atomic.Int32 // 0=private true, 1=private false, 2=missing private, 3=malformed, 4=404
	var reqCount atomic.Int32
	var sawIfNoneMatch atomic.Value

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		if r.URL.Path != "/repos/acme/app" {
			http.NotFound(w, r)
			return
		}
		if inm := r.Header.Get("If-None-Match"); inm != "" {
			sawIfNoneMatch.Store(inm)
			if mode.Load() == 0 && inm == `"repo-etag-1"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
		}

		switch mode.Load() {
		case 0:
			w.Header().Set("ETag", `"repo-etag-1"`)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1,"private":true}`))
		case 1:
			w.Header().Set("ETag", `"repo-etag-2"`)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1,"private":false}`))
		case 2:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":1}`))
		case 3:
			_, _ = w.Write([]byte(`{not-json`))
		case 4:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tokens := newStubTokens(map[string]string{"acme": "tok-acme-001"})
	adapter := NewGitHubAdapter(tokens, WithBaseURL(srv.URL))
	ctx := context.Background()

	// 1. private: true -> OK and caches ETag
	if err := adapter.CheckPrivate(ctx, "acme/app"); err != nil {
		t.Fatalf("expected private repo to pass, got: %v", err)
	}
	// 2. Second call sends If-None-Match and reuses cached body on 304
	if err := adapter.CheckPrivate(ctx, "acme/app"); err != nil {
		t.Fatalf("expected 304 cached private repo to pass, got: %v", err)
	}
	if got, _ := sawIfNoneMatch.Load().(string); got != `"repo-etag-1"` {
		t.Fatalf("If-None-Match = %q, want %q", got, `"repo-etag-1"`)
	}
	if reqCount.Load() != 2 {
		t.Fatalf("reqCount = %d, want 2", reqCount.Load())
	}

	// 3. private: false -> fail closed
	mode.Store(1)
	if err := adapter.CheckPrivate(ctx, "acme/app"); !errors.Is(err, forge.ErrRepoNotPrivate) {
		t.Fatalf("private=false error = %v, want forge.ErrRepoNotPrivate", err)
	}

	// 4. missing private field -> fail closed
	mode.Store(2)
	if err := adapter.CheckPrivate(ctx, "acme/app"); !errors.Is(err, forge.ErrRepoNotPrivate) {
		t.Fatalf("missing private error = %v, want forge.ErrRepoNotPrivate", err)
	}

	// 5. malformed JSON -> fail closed
	mode.Store(3)
	if err := adapter.CheckPrivate(ctx, "acme/app"); !errors.Is(err, forge.ErrRepoNotPrivate) {
		t.Fatalf("malformed JSON error = %v, want forge.ErrRepoNotPrivate", err)
	}

	// 6. 404 -> fail closed
	mode.Store(4)
	if err := adapter.CheckPrivate(ctx, "acme/app"); err == nil {
		t.Fatal("expected 404 to fail closed")
	}

	// 7. Invalid repo format -> forge.ErrInvalidRepo
	if err := adapter.CheckPrivate(ctx, "invalid-repo"); !errors.Is(err, forge.ErrInvalidRepo) {
		t.Fatalf("invalid repo error = %v, want forge.ErrInvalidRepo", err)
	}
}

func TestPerOwnerAuthAndFingerprintInvalidation(t *testing.T) {
	var mu sync.Mutex
	seenAuth := make([]string, 0)
	seenINM := make([]string, 0)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		seenINM = append(seenINM, r.Header.Get("If-None-Match"))
		mu.Unlock()

		switch strings.ToLower(r.URL.Path) {
		case "/repos/alpha/repo1":
			if r.Header.Get("If-None-Match") == `"etag-alpha"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"etag-alpha"`)
			_, _ = w.Write([]byte(`{"private":true}`))
		case "/repos/beta/repo2":
			if r.Header.Get("If-None-Match") == `"etag-beta"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"etag-beta"`)
			_, _ = w.Write([]byte(`{"private":true}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	tokens := newStubTokens(map[string]string{
		"alpha": "tok-alpha-v1",
		"beta":  "tok-beta-v1",
	})
	adapter := NewGitHubAdapter(tokens, WithBaseURL(srv.URL))
	ctx := context.Background()

	// Warm caches for alpha (mixed-case owner in repo arg should still use lowercased key) and beta.
	if err := adapter.CheckPrivate(ctx, "Alpha/repo1"); err != nil {
		t.Fatalf("alpha call 1 failed: %v", err)
	}
	if err := adapter.CheckPrivate(ctx, "beta/repo2"); err != nil {
		t.Fatalf("beta call 1 failed: %v", err)
	}

	// Rotate alpha token; beta stays unchanged.
	tokens.SetToken("alpha", "tok-alpha-v2")

	if err := adapter.CheckPrivate(ctx, "Alpha/repo1"); err != nil {
		t.Fatalf("alpha call 2 failed: %v", err)
	}
	if err := adapter.CheckPrivate(ctx, "beta/repo2"); err != nil {
		t.Fatalf("beta call 2 failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	wantAuth := []string{
		"Bearer tok-alpha-v1",
		"Bearer tok-beta-v1",
		"Bearer tok-alpha-v2",
		"Bearer tok-beta-v1",
	}
	if !slices.Equal(seenAuth, wantAuth) {
		t.Fatalf("seenAuth = %v, want %v", seenAuth, wantAuth)
	}
	// Index 2 (alpha after rotation) must NOT send If-None-Match; index 3 (beta) MUST send "etag-beta".
	if seenINM[2] != "" {
		t.Fatalf("alpha after token change sent If-None-Match=%q, want empty", seenINM[2])
	}
	if seenINM[3] != `"etag-beta"` {
		t.Fatalf("beta sent If-None-Match=%q, want %q", seenINM[3], `"etag-beta"`)
	}
}

func TestListQueuedRunsDedupAndOrdering(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(10 * time.Second)
	t2 := t0.Add(20 * time.Second)

	var srvURL string
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqCount.Add(1)
		if r.URL.Path != "/repos/acme/app/actions/runs" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("per_page") != "30" {
			http.Error(w, fmt.Sprintf("expected per_page=30, got %q", r.URL.RawQuery), http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("status") != "" {
			http.Error(w, fmt.Sprintf("expected no status query, got %q", r.URL.RawQuery), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/app/actions/runs?per_page=30&page=2>; rel="next"`, srvURL))
		_ = json.NewEncoder(w).Encode(map[string]any{
			"workflow_runs": []map[string]any{
				{"id": 30, "run_attempt": 1, "name": "ci", "head_branch": "main", "status": "queued", "created_at": t2},
				{"id": 20, "run_attempt": 2, "name": "ci", "head_branch": "feat", "status": "queued", "created_at": t1},
				// Duplicate ID 20, plus tie on CreatedAt t1 with lower ID 15, earliest t0 ID 5, and completed run 1.
				{"id": 20, "run_attempt": 2, "name": "ci", "head_branch": "feat", "status": "in_progress", "created_at": t1},
				{"id": 15, "run_attempt": 1, "name": "ci", "head_branch": "fix", "status": "in_progress", "created_at": t1, "run_started_at": t2},
				{"id": 5, "run_attempt": 1, "name": "ci", "head_branch": "init", "status": "in_progress", "created_at": t0},
				{"id": 1, "run_attempt": 1, "name": "ci", "head_branch": "old", "status": "completed", "created_at": t0.Add(-time.Minute)},
			},
		})
	}))
	defer srv.Close()
	srvURL = srv.URL

	adapter := NewGitHubAdapter(newStubTokens(map[string]string{"acme": "tok-acme"}), WithBaseURL(srv.URL))
	runs, err := adapter.ListQueuedRuns(context.Background(), "acme/app")
	if err != nil {
		t.Fatalf("ListQueuedRuns failed: %v", err)
	}
	if reqCount.Load() != 1 {
		t.Fatalf("request count = %d, want 1", reqCount.Load())
	}

	gotIDs := make([]int64, len(runs))
	for i, run := range runs {
		gotIDs[i] = run.ID
	}
	wantIDs := []int64{5, 15, 20, 30}
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("run IDs = %v, want %v", gotIDs, wantIDs)
	}
	if runs[1].Attempt != 1 || runs[1].RunStartedAt.IsZero() {
		t.Fatalf("expected run 15 metadata preserved, got %+v", runs[1])
	}
}

func TestListQueuedRunsPaginationStopsOnNonActiveOrEmptyPage(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(10 * time.Second)
	t2 := t0.Add(20 * time.Second)

	t.Run("follows next link while all runs are active then stops on completed run", func(t *testing.T) {
		var srvURL string
		var p1Reqs, p2Reqs, p3Reqs atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/repos/acme/app/actions/runs" {
				http.NotFound(w, r)
				return
			}
			if r.URL.Query().Get("status") != "" {
				http.Error(w, fmt.Sprintf("unexpected status query %q", r.URL.RawQuery), http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("page") {
			case "", "1":
				p1Reqs.Add(1)
				if r.URL.Query().Get("per_page") != "30" {
					http.Error(w, fmt.Sprintf("expected per_page=30, got %q", r.URL.RawQuery), http.StatusBadRequest)
					return
				}
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/app/actions/runs?per_page=30&page=2>; rel="next"`, srvURL))
				_ = json.NewEncoder(w).Encode(map[string]any{
					"workflow_runs": []map[string]any{
						{"id": 30, "run_attempt": 1, "name": "ci", "head_branch": "main", "status": "queued", "created_at": t2},
						{"id": 20, "run_attempt": 1, "name": "ci", "head_branch": "feat", "status": "in_progress", "created_at": t1},
					},
				})
			case "2":
				p2Reqs.Add(1)
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/app/actions/runs?per_page=30&page=3>; rel="next"`, srvURL))
				_ = json.NewEncoder(w).Encode(map[string]any{
					"workflow_runs": []map[string]any{
						{"id": 10, "run_attempt": 1, "name": "ci", "head_branch": "fix", "status": "in_progress", "created_at": t0},
						{"id": 5, "run_attempt": 1, "name": "ci", "head_branch": "old", "status": "completed", "created_at": t0.Add(-time.Minute)},
					},
				})
			default:
				p3Reqs.Add(1)
				http.Error(w, "should not request page 3", http.StatusInternalServerError)
			}
		}))
		defer srv.Close()
		srvURL = srv.URL

		adapter := NewGitHubAdapter(newStubTokens(map[string]string{"acme": "tok-acme"}), WithBaseURL(srv.URL))
		runs, err := adapter.ListQueuedRuns(context.Background(), "acme/app")
		if err != nil {
			t.Fatalf("ListQueuedRuns failed: %v", err)
		}
		if p1Reqs.Load() != 1 || p2Reqs.Load() != 1 || p3Reqs.Load() != 0 {
			t.Fatalf("page request counts = (%d, %d, %d), want (1, 1, 0)", p1Reqs.Load(), p2Reqs.Load(), p3Reqs.Load())
		}
		gotIDs := make([]int64, len(runs))
		for i, run := range runs {
			gotIDs[i] = run.ID
		}
		wantIDs := []int64{10, 20, 30}
		if !slices.Equal(gotIDs, wantIDs) {
			t.Fatalf("run IDs = %v, want %v", gotIDs, wantIDs)
		}
	})

	t.Run("stops immediately on empty page even with next link", func(t *testing.T) {
		var srvURL string
		var reqCount atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/app/actions/runs?per_page=30&page=2>; rel="next"`, srvURL))
			_, _ = w.Write([]byte(`{"workflow_runs":[]}`))
		}))
		defer srv.Close()
		srvURL = srv.URL

		adapter := NewGitHubAdapter(newStubTokens(map[string]string{"acme": "tok-acme"}), WithBaseURL(srv.URL))
		runs, err := adapter.ListQueuedRuns(context.Background(), "acme/app")
		if err != nil {
			t.Fatalf("ListQueuedRuns failed: %v", err)
		}
		if len(runs) != 0 {
			t.Fatalf("expected 0 runs, got %d", len(runs))
		}
		if reqCount.Load() != 1 {
			t.Fatalf("request count = %d, want 1", reqCount.Load())
		}
	})
}

func TestListQueuedRunsETag304AndDropOnDecodeError(t *testing.T) {
	t0 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	var mode atomic.Int32 // 0=normal with ETag, 1=malformed JSON with ETag
	var notModifiedCount atomic.Int32
	var mu sync.Mutex
	seenINM := make([]string, 0)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/app/actions/runs" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("per_page") != "30" || r.URL.Query().Get("status") != "" {
			http.Error(w, fmt.Sprintf("unexpected query %q", r.URL.RawQuery), http.StatusBadRequest)
			return
		}
		inm := r.Header.Get("If-None-Match")
		mu.Lock()
		seenINM = append(seenINM, inm)
		mu.Unlock()

		if mode.Load() == 1 {
			w.Header().Set("ETag", `"runs-bad"`)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{not-json`))
			return
		}

		if inm == `"runs-1"` {
			notModifiedCount.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"runs-1"`)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"workflow_runs": []map[string]any{
				{"id": 10, "run_attempt": 1, "name": "ci", "head_branch": "main", "status": "queued", "created_at": t0},
				{"id": 20, "run_attempt": 1, "name": "ci", "head_branch": "feat", "status": "in_progress", "created_at": t0.Add(time.Second)},
				{"id": 30, "run_attempt": 1, "name": "ci", "head_branch": "old", "status": "completed", "created_at": t0.Add(-time.Second)},
			},
		})
	}))
	defer srv.Close()

	adapter := NewGitHubAdapter(newStubTokens(map[string]string{"acme": "tok-acme"}), WithBaseURL(srv.URL))
	ctx := context.Background()

	runs1, err := adapter.ListQueuedRuns(ctx, "acme/app")
	if err != nil {
		t.Fatalf("ListQueuedRuns call 1 failed: %v", err)
	}
	if len(runs1) != 2 || runs1[0].ID != 10 || runs1[1].ID != 20 {
		t.Fatalf("call 1 runs = %+v, want IDs [10 20]", runs1)
	}

	// Second call must send If-None-Match and reuse cached body on 304.
	runs2, err := adapter.ListQueuedRuns(ctx, "acme/app")
	if err != nil {
		t.Fatalf("ListQueuedRuns call 2 (304) failed: %v", err)
	}
	if len(runs2) != 2 || runs2[0].ID != 10 || runs2[1].ID != 20 {
		t.Fatalf("call 2 (304) runs = %+v, want IDs [10 20]", runs2)
	}
	if notModifiedCount.Load() != 1 {
		t.Fatalf("304 count = %d, want 1", notModifiedCount.Load())
	}

	// Malformed JSON response must drop the cached ETag so the next call does not send it.
	mode.Store(1)
	if _, err := adapter.ListQueuedRuns(ctx, "acme/app"); err == nil {
		t.Fatal("expected JSON decode error on malformed workflow runs payload")
	}

	mode.Store(0)
	if _, err := adapter.ListQueuedRuns(ctx, "acme/app"); err != nil {
		t.Fatalf("ListQueuedRuns recovery call failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	wantINM := []string{"", `"runs-1"`, `"runs-1"`, ""}
	if !slices.Equal(seenINM, wantINM) {
		t.Fatalf("If-None-Match history = %q, want %q", seenINM, wantINM)
	}
}

func TestListRunnersETag304AndDropOnDecodeError(t *testing.T) {
	var srvURL string
	var mode atomic.Int32 // 0=normal with ETag + pagination, 1=malformed JSON with ETag
	var notModifiedCount atomic.Int32
	var mu sync.Mutex
	seenP1INM := make([]string, 0)
	seenP2INM := make([]string, 0)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/app/actions/runners" {
			http.NotFound(w, r)
			return
		}
		page := r.URL.Query().Get("page")
		inm := r.Header.Get("If-None-Match")
		if page == "" || page == "1" {
			mu.Lock()
			seenP1INM = append(seenP1INM, inm)
			mu.Unlock()
			if mode.Load() == 1 {
				w.Header().Set("ETag", `"runners-bad"`)
				_, _ = w.Write([]byte(`{not-json`))
				return
			}
			if inm == `"runners-p1"` {
				notModifiedCount.Add(1)
				// Omit Link header on 304 to verify cached Link reuse.
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"runners-p1"`)
			w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/app/actions/runners?per_page=100&page=2>; rel="next"`, srvURL))
			_, _ = w.Write([]byte(`{"runners":[{"id":1,"name":"runner-1","status":"online","busy":false}]}`))
			return
		}
		if page == "2" {
			mu.Lock()
			seenP2INM = append(seenP2INM, inm)
			mu.Unlock()
			if inm == `"runners-p2"` {
				notModifiedCount.Add(1)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"runners-p2"`)
			_, _ = w.Write([]byte(`{"runners":[{"id":2,"name":"runner-2","status":"online","busy":true}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	srvURL = srv.URL

	adapter := NewGitHubAdapter(newStubTokens(map[string]string{"acme": "tok-acme"}), WithBaseURL(srv.URL))
	ctx := context.Background()

	runners1, err := adapter.ListRunners(ctx, "acme/app")
	if err != nil {
		t.Fatalf("ListRunners call 1 failed: %v", err)
	}
	if len(runners1) != 2 || runners1[0].ID != 1 || runners1[1].ID != 2 {
		t.Fatalf("call 1 runners = %+v, want IDs [1 2]", runners1)
	}

	// Second call must hit 304 on both page 1 and page 2.
	runners2, err := adapter.ListRunners(ctx, "acme/app")
	if err != nil {
		t.Fatalf("ListRunners call 2 (304) failed: %v", err)
	}
	if len(runners2) != 2 || runners2[0].ID != 1 || runners2[1].ID != 2 {
		t.Fatalf("call 2 (304) runners = %+v, want IDs [1 2]", runners2)
	}
	if notModifiedCount.Load() != 2 {
		t.Fatalf("304 count = %d, want 2", notModifiedCount.Load())
	}

	// Malformed JSON response must drop the cached ETag so the next call sends empty If-None-Match.
	mode.Store(1)
	if _, err := adapter.ListRunners(ctx, "acme/app"); err == nil {
		t.Fatal("expected JSON decode error on malformed runners payload")
	}

	mode.Store(0)
	if _, err := adapter.ListRunners(ctx, "acme/app"); err != nil {
		t.Fatalf("ListRunners recovery call failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenP1INM) != 4 || seenP1INM[1] != `"runners-p1"` || seenP1INM[3] != "" {
		t.Fatalf("page 1 If-None-Match history = %q, want [\"\" \"\\\"runners-p1\\\"\" \"\\\"runners-p1\\\"\" \"\"]", seenP1INM)
	}
	if len(seenP2INM) < 2 || seenP2INM[1] != `"runners-p2"` {
		t.Fatalf("page 2 If-None-Match history = %q, want second entry \"\\\"runners-p2\\\"\"", seenP2INM)
	}
}

func TestListRunJobsFilteringPaginatedETagAndEviction(t *testing.T) {
	var srvURL string
	var p1Reqs, p2Reqs atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/app/actions/runs/77/jobs":
			page := r.URL.Query().Get("page")
			if page == "" || page == "1" {
				p1Reqs.Add(1)
				if r.Header.Get("If-None-Match") == `"jobs-p1"` {
					// Intentionally omit Link header on 304 to verify cached Link reuse.
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("ETag", `"jobs-p1"`)
				w.Header().Set("Link", fmt.Sprintf(`<%s/repos/acme/app/actions/runs/77/jobs?per_page=100&page=2>; rel="next"`, srvURL))
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jobs": []map[string]any{
						{"id": 101, "run_id": 77, "name": "q1", "status": "queued", "labels": []string{"self-hosted", "Linux", "big"}},
						{"id": 102, "run_id": 77, "name": "running", "status": "in_progress", "labels": []string{"self-hosted", "Linux", "big"}},
						{"id": 103, "run_id": 77, "name": "done", "status": "completed", "labels": []string{"self-hosted", "Linux", "little"}},
					},
				})
				return
			}
			if page == "2" {
				p2Reqs.Add(1)
				if r.Header.Get("If-None-Match") == `"jobs-p2"` {
					w.WriteHeader(http.StatusNotModified)
					return
				}
				w.Header().Set("ETag", `"jobs-p2"`)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jobs": []map[string]any{
						{"id": 104, "run_id": 77, "name": "q2", "status": "queued", "labels": []string{"self-hosted", "Linux", "big"}},
					},
				})
				return
			}
			http.NotFound(w, r)

		case "/repos/acme/app/actions/runs/88/jobs", "/repos/acme/app/actions/runs/99/jobs":
			w.Header().Set("ETag", fmt.Sprintf(`"etag-%s"`, r.URL.Path))
			_, _ = w.Write([]byte(`{"jobs":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	// Cap ETag cache at 2 entries to test LRU eviction too.
	adapter := NewGitHubAdapter(
		newStubTokens(map[string]string{"acme": "tok-acme"}),
		WithBaseURL(srv.URL),
		WithMaxETagEntries(2),
	)
	ctx := context.Background()

	// First call fetches both pages and populates 2 ETag entries.
	jobs1, err := adapter.ListRunJobs(ctx, "acme/app", 77)
	if err != nil {
		t.Fatalf("ListRunJobs call 1 failed: %v", err)
	}
	if len(jobs1) != 2 || jobs1[0].ID != 101 || jobs1[1].ID != 104 {
		t.Fatalf("unexpected queued jobs: %+v", jobs1)
	}
	if jobs1[0].Repo != "acme/app" {
		t.Fatalf("expected job.Repo = acme/app, got %q", jobs1[0].Repo)
	}

	// Second call hits 304 on BOTH page 1 and page 2.
	jobs2, err := adapter.ListRunJobs(ctx, "acme/app", 77)
	if err != nil {
		t.Fatalf("ListRunJobs call 2 (304) failed: %v", err)
	}
	if len(jobs2) != 2 || jobs2[0].ID != 101 || jobs2[1].ID != 104 {
		t.Fatalf("unexpected queued jobs on 304: %+v", jobs2)
	}
	if p1Reqs.Load() != 2 || p2Reqs.Load() != 2 {
		t.Fatalf("expected 2 requests per page, got p1=%d p2=%d", p1Reqs.Load(), p2Reqs.Load())
	}

	// Poll two other runs (88, 99) -> evicts run 77's 2 ETag entries.
	if _, err := adapter.ListRunJobs(ctx, "acme/app", 88); err != nil {
		t.Fatalf("run 88 failed: %v", err)
	}
	if _, err := adapter.ListRunJobs(ctx, "acme/app", 99); err != nil {
		t.Fatalf("run 99 failed: %v", err)
	}

	// Polling run 77 again should still work cleanly after eviction.
	jobs3, err := adapter.ListRunJobs(ctx, "acme/app", 77)
	if err != nil {
		t.Fatalf("ListRunJobs after eviction failed: %v", err)
	}
	if len(jobs3) != 2 {
		t.Fatalf("expected 2 jobs after eviction, got %d", len(jobs3))
	}
}

func TestLinkNextValidationAndPaginationLimit(t *testing.T) {
	var linkValue atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if link, _ := linkValue.Load().(string); link != "" {
			w.Header().Set("Link", link)
		}
		_, _ = w.Write([]byte(`{"jobs":[]}`))
	}))
	defer srv.Close()

	adapter := NewGitHubAdapter(
		newStubTokens(map[string]string{"acme": "tok-acme"}),
		WithBaseURL(srv.URL),
		WithMaxPages(3),
	)
	ctx := context.Background()

	badLinks := []struct {
		name string
		link string
		want error
	}{
		{
			name: "scheme mismatch",
			link: `<https://127.0.0.1/repos/acme/app/actions/runs/10/jobs?page=2>; rel="next"`,
			want: forge.ErrInvalidNextLink,
		},
		{
			name: "host mismatch",
			link: `<http://evil.example.com/repos/acme/app/actions/runs/10/jobs?page=2>; rel="next"`,
			want: forge.ErrInvalidNextLink,
		},
		{
			name: "userinfo smuggling",
			link: fmt.Sprintf(`<%s/repos/acme/app/actions/runs/10/jobs?page=2>; rel="next"`, "http://user@"+srv.Listener.Addr().String()),
			want: forge.ErrInvalidNextLink,
		},
		{
			name: "wrong repo path",
			link: fmt.Sprintf(`<%s/repos/other/app/actions/runs/10/jobs?page=2>; rel="next"`, srv.URL),
			want: forge.ErrInvalidNextLink,
		},
		{
			name: "wrong runID path",
			link: fmt.Sprintf(`<%s/repos/acme/app/actions/runs/999/jobs?page=2>; rel="next"`, srv.URL),
			want: forge.ErrInvalidNextLink,
		},
		{
			name: "relative path rejected",
			link: `</repos/acme/app/actions/runs/10/jobs?page=2>; rel="next"`,
			want: forge.ErrInvalidNextLink,
		},
	}

	for _, tc := range badLinks {
		t.Run(tc.name, func(t *testing.T) {
			linkValue.Store(tc.link)
			_, err := adapter.ListRunJobs(ctx, "acme/app", 10)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got err=%v, want %v", err, tc.want)
			}
		})
	}

	// Infinite next link hitting MaxPages=3 -> forge.ErrPaginationLimit.
	linkValue.Store(fmt.Sprintf(`<%s/repos/acme/app/actions/runs/10/jobs?page=2>; rel="next"`, srv.URL))
	_, err := adapter.ListRunJobs(ctx, "acme/app", 10)
	if !errors.Is(err, forge.ErrPaginationLimit) {
		t.Fatalf("got err=%v, want forge.ErrPaginationLimit", err)
	}
}

func TestLinkNextRepositoriesIDPagination(t *testing.T) {
	ctx := context.Background()

	t.Run("accepts repositories numeric id across pages", func(t *testing.T) {
		var srvURL string
		var page2Path atomic.Value
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/acme/app/actions/runners":
				w.Header().Set("Link", fmt.Sprintf(`<%s/repositories/123456789/actions/runners?per_page=100&page=2>; rel="next"`, srvURL))
				_, _ = w.Write([]byte(`{"runners":[{"id":1,"name":"runner-1","status":"online","busy":false}]}`))
			case "/repositories/123456789/actions/runners":
				page2Path.Store(r.URL.Path)
				_, _ = w.Write([]byte(`{"runners":[{"id":2,"name":"runner-2","status":"online","busy":true}]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		srvURL = srv.URL

		adapter := NewGitHubAdapter(
			newStubTokens(map[string]string{"acme": "tok-acme"}),
			WithBaseURL(srv.URL),
		)
		runners, err := adapter.ListRunners(ctx, "acme/app")
		if err != nil {
			t.Fatalf("ListRunners failed: %v", err)
		}
		if len(runners) != 2 {
			t.Fatalf("got %d runners, want 2", len(runners))
		}
		if got, _ := page2Path.Load().(string); got != "/repositories/123456789/actions/runners" {
			t.Fatalf("page 2 path=%q, want /repositories/123456789/actions/runners", got)
		}
	})

	t.Run("accepts repositories numeric id with custom base path", func(t *testing.T) {
		var srvURL string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v3/repos/acme/app/actions/runners":
				w.Header().Set("Link", fmt.Sprintf(`<%s/api/v3/repositories/987654/actions/runners?per_page=100&page=2>; rel="next"`, srvURL))
				_, _ = w.Write([]byte(`{"runners":[{"id":1,"name":"runner-1","status":"online","busy":false}]}`))
			case "/api/v3/repositories/987654/actions/runners":
				_, _ = w.Write([]byte(`{"runners":[{"id":2,"name":"runner-2","status":"online","busy":false}]}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		srvURL = srv.URL

		adapter := NewGitHubAdapter(
			newStubTokens(map[string]string{"acme": "tok-acme"}),
			WithBaseURL(srv.URL+"/api/v3"),
		)
		runners, err := adapter.ListRunners(ctx, "acme/app")
		if err != nil {
			t.Fatalf("ListRunners with /api/v3 base path failed: %v", err)
		}
		if len(runners) != 2 {
			t.Fatalf("got %d runners, want 2", len(runners))
		}
	})

	t.Run("rejects invalid repositories next links", func(t *testing.T) {
		cases := []struct {
			name         string
			baseURL      string
			expectedPath string
			link         string
		}{
			{
				name:         "non-numeric repo id",
				baseURL:      "https://api.github.com",
				expectedPath: "/repos/acme/app/actions/runners",
				link:         `<https://api.github.com/repositories/abc/actions/runners?page=2>; rel="next"`,
			},
			{
				name:         "empty repo id",
				baseURL:      "https://api.github.com",
				expectedPath: "/repos/acme/app/actions/runners",
				link:         `<https://api.github.com/repositories//actions/runners?page=2>; rel="next"`,
			},
			{
				name:         "negative repo id",
				baseURL:      "https://api.github.com",
				expectedPath: "/repos/acme/app/actions/runners",
				link:         `<https://api.github.com/repositories/-123/actions/runners?page=2>; rel="next"`,
			},
			{
				name:         "mismatched suffix",
				baseURL:      "https://api.github.com",
				expectedPath: "/repos/acme/app/actions/runners",
				link:         `<https://api.github.com/repositories/123/actions/runs?page=2>; rel="next"`,
			},
			{
				name:         "path traversal literal",
				baseURL:      "https://api.github.com",
				expectedPath: "/repos/acme/app/actions/runners",
				link:         `<https://api.github.com/repositories/123/../repos/x/y?page=2>; rel="next"`,
			},
			{
				name:         "path traversal dotdot inside suffix",
				baseURL:      "https://api.github.com",
				expectedPath: "/repos/acme/app/actions/runners",
				link:         `<https://api.github.com/repositories/123/actions/../actions/runners?page=2>; rel="next"`,
			},
			{
				name:         "encoded path traversal",
				baseURL:      "https://api.github.com",
				expectedPath: "/repos/acme/app/actions/runners",
				link:         `<https://api.github.com/repositories/123/%2e%2e/repos/x/y?page=2>; rel="next"`,
			},
			{
				name:         "encoded slash smuggling",
				baseURL:      "https://api.github.com",
				expectedPath: "/repos/acme/app/actions/runners",
				link:         `<https://api.github.com/repositories/123/actions%2frunners?page=2>; rel="next"`,
			},
			{
				name:         "missing base prefix",
				baseURL:      "https://ghe.example.com/api/v3",
				expectedPath: "/api/v3/repos/acme/app/actions/runners",
				link:         `<https://ghe.example.com/repositories/123/actions/runners?page=2>; rel="next"`,
			},
			{
				name:         "mismatched base prefix",
				baseURL:      "https://ghe.example.com/api/v3",
				expectedPath: "/api/v3/repos/acme/app/actions/runners",
				link:         `<https://ghe.example.com/api/v4/repositories/123/actions/runners?page=2>; rel="next"`,
			},
			{
				name:         "different host",
				baseURL:      "https://api.github.com",
				expectedPath: "/repos/acme/app/actions/runners",
				link:         `<https://evil.example.com/repositories/123/actions/runners?page=2>; rel="next"`,
			},
			{
				name:         "different scheme",
				baseURL:      "https://api.github.com",
				expectedPath: "/repos/acme/app/actions/runners",
				link:         `<http://api.github.com/repositories/123/actions/runners?page=2>; rel="next"`,
			},
			{
				name:         "userinfo rejected",
				baseURL:      "https://api.github.com",
				expectedPath: "/repos/acme/app/actions/runners",
				link:         fmt.Sprintf(`<%s/repositories/123/actions/runners?page=2>; rel="next"`, "https://user@"+"api.github.com"),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				adapter := NewGitHubAdapter(
					newStubTokens(map[string]string{"acme": "tok-acme"}),
					WithBaseURL(tc.baseURL),
				)
				_, err := adapter.nextPageURL(tc.link, tc.expectedPath)
				if !errors.Is(err, forge.ErrInvalidNextLink) {
					t.Fatalf("got err=%v, want %v", err, forge.ErrInvalidNextLink)
				}
			})
		}
	})
}

func TestRedirectBlocked(t *testing.T) {
	var targetHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = w.Write([]byte(`{"private":true}`))
	}))
	defer targetSrv.Close()

	redirectSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, targetSrv.URL+"/repos/acme/app", http.StatusFound)
	}))
	defer redirectSrv.Close()

	adapter := NewGitHubAdapter(
		newStubTokens(map[string]string{"acme": "tok-acme"}),
		WithBaseURL(redirectSrv.URL),
	)
	err := adapter.CheckPrivate(context.Background(), "acme/app")
	if !errors.Is(err, forge.ErrRedirectBlocked) {
		t.Fatalf("got err=%v, want forge.ErrRedirectBlocked", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target received %d hits, want 0", targetHits.Load())
	}
}

func TestCircuitBreakerLifecycle(t *testing.T) {
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(start)

	var handlerMu sync.Mutex
	var handlerFunc func(w http.ResponseWriter, r *http.Request)
	var hitCount atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitCount.Add(1)
		handlerMu.Lock()
		fn := handlerFunc
		handlerMu.Unlock()
		fn(w, r)
	}))
	defer srv.Close()

	setHandler := func(fn func(w http.ResponseWriter, r *http.Request)) {
		handlerMu.Lock()
		handlerFunc = fn
		handlerMu.Unlock()
	}

	tokens := newStubTokens(map[string]string{
		"acme":  "tok-acme",
		"other": "tok-other",
	})
	adapter := NewGitHubAdapter(
		tokens,
		WithBaseURL(srv.URL),
		WithClock(clk.Now),
	)
	ctx := context.Background()

	// 1. 403 WITHOUT rate limit headers (plain permission denial) must NOT trip breaker.
	setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "4999")
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.WriteHeader(http.StatusForbidden)
	})
	if err := adapter.CheckPrivate(ctx, "acme/app"); err == nil || errors.Is(err, forge.ErrRateLimited) {
		t.Fatalf("plain 403 should fail without forge.ErrRateLimited, got: %v", err)
	}
	if rl := adapter.RateLimits()["acme"]; rl.Throttled {
		t.Fatalf("plain 403 should not throttle owner: %+v", rl)
	}

	// 2. 403 with Remaining=0 and Reset = start+20s -> pauseUntil = start+25s.
	resetTime := start.Add(20 * time.Second)
	setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Limit", "5000")
		w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", resetTime.Unix()))
		w.WriteHeader(http.StatusForbidden)
	})
	if err := adapter.CheckPrivate(ctx, "acme/app"); !errors.Is(err, forge.ErrRateLimited) {
		t.Fatalf("rate-limit 403 expected forge.ErrRateLimited, got: %v", err)
	}

	beforeShortCircuit := hitCount.Load()
	// Short-circuit while now < pauseUntil.
	clk.Advance(24 * time.Second)
	if err := adapter.CheckPrivate(ctx, "acme/app"); !errors.Is(err, forge.ErrRateLimited) {
		t.Fatalf("expected short-circuit forge.ErrRateLimited, got: %v", err)
	}
	if hitCount.Load() != beforeShortCircuit {
		t.Fatalf("expected 0 HTTP hits while open, got %d", hitCount.Load()-beforeShortCircuit)
	}

	// Other owner must NOT be affected.
	setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "4990")
		_, _ = w.Write([]byte(`{"private":true}`))
	})
	if err := adapter.CheckPrivate(ctx, "other/app"); err != nil {
		t.Fatalf("other owner should remain unthrottled, got: %v", err)
	}

	// 3. Reach pauseUntil -> HalfOpen probe fails with 429 Retry-After: 40 -> re-opens for 40s.
	clk.Advance(1 * time.Second) // now = start + 25s
	setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "40")
		w.WriteHeader(http.StatusTooManyRequests)
	})
	if err := adapter.CheckPrivate(ctx, "acme/app"); !errors.Is(err, forge.ErrRateLimited) {
		t.Fatalf("half-open 429 expected forge.ErrRateLimited, got: %v", err)
	}

	beforeProbe2 := hitCount.Load()
	clk.Advance(39 * time.Second)
	if err := adapter.CheckPrivate(ctx, "acme/app"); !errors.Is(err, forge.ErrRateLimited) {
		t.Fatalf("expected open short-circuit during Retry-After, got: %v", err)
	}
	if hitCount.Load() != beforeProbe2 {
		t.Fatalf("expected 0 hits during Retry-After pause")
	}

	// 4. Advance past 40s -> HalfOpen probe returns 200 -> Closed, Throttled=false.
	clk.Advance(1 * time.Second)
	setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "4995")
		w.Header().Set("X-RateLimit-Limit", "5000")
		_, _ = w.Write([]byte(`{"private":true}`))
	})
	if err := adapter.CheckPrivate(ctx, "acme/app"); err != nil {
		t.Fatalf("half-open recovery failed: %v", err)
	}
	rl := adapter.RateLimits()["acme"]
	if rl.Throttled || rl.Remaining == nil || *rl.Remaining != 4995 {
		t.Fatalf("unexpected rate limit state after recovery: %+v", rl)
	}

	// 5. Preemptive low remaining (<50) on 200 OK trips circuit breaker; Retry-After HTTP-date & 300s cap.
	setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "49")
		w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", clk.Now().Add(900*time.Second).Unix()))
		_, _ = w.Write([]byte(`{"private":true}`))
	})
	if err := adapter.CheckPrivate(ctx, "acme/app"); err != nil {
		t.Fatalf("expected 200 OK with low remaining to still succeed once: %v", err)
	}
	if !adapter.RateLimits()["acme"].Throttled {
		t.Fatal("expected Remaining=49 to trip circuit breaker")
	}
	// Verify capped at 300s (so 299s still blocked, 300s allowed).
	clk.Advance(299 * time.Second)
	if err := adapter.CheckPrivate(ctx, "acme/app"); !errors.Is(err, forge.ErrRateLimited) {
		t.Fatalf("expected capped pause at 299s, got: %v", err)
	}
	clk.Advance(1 * time.Second)
	setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "5000")
		_, _ = w.Write([]byte(`{"private":true}`))
	})
	if err := adapter.CheckPrivate(ctx, "acme/app"); err != nil {
		t.Fatalf("expected probe at 300s cap to succeed: %v", err)
	}

	// 6. Token change resets open circuit breaker immediately.
	setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", clk.Now().Add(120*time.Second).UTC().Format(http.TimeFormat))
		w.WriteHeader(http.StatusTooManyRequests)
	})
	if err := adapter.CheckPrivate(ctx, "acme/app"); !errors.Is(err, forge.ErrRateLimited) {
		t.Fatalf("expected 429 forge.ErrRateLimited, got: %v", err)
	}
	tokens.SetToken("acme", "tok-acme-rotated")
	setHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "5000")
		_, _ = w.Write([]byte(`{"private":true}`))
	})
	if err := adapter.CheckPrivate(ctx, "acme/app"); err != nil {
		t.Fatalf("expected token rotation to reset breaker, got: %v", err)
	}
}

func TestCreateJITConfigListRunnersAndDeleteRunner(t *testing.T) {
	var capturedBody struct {
		Name          string   `json:"name"`
		RunnerGroupID int      `json:"runner_group_id"`
		Labels        []string `json:"labels"`
		WorkFolder    string   `json:"work_folder"`
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/actions/runners/generate-jitconfig":
			if err := json.NewDecoder(r.Body).Decode(&capturedBody); err != nil {
				t.Fatalf("decode jitconfig body: %v", err)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"encoded_jit_config":"jit-encoded-payload-001"}`))

		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/app/actions/runners":
			_, _ = w.Write([]byte(`{
				"runners": [
					{"id": 11, "name": "host-app-aaaa1111", "status": "online", "busy": true, "labels": [{"name":"self-hosted"},{"name":"Linux"},{"name":"big"}]}
				]
			}`))

		case r.Method == http.MethodDelete && r.URL.Path == "/repos/acme/app/actions/runners/11":
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/acme/app/actions/runners/12":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/acme/app/actions/runners/13":
			w.WriteHeader(http.StatusUnprocessableEntity)
		case r.Method == http.MethodDelete && r.URL.Path == "/repos/acme/app/actions/runners/14":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	adapter := NewGitHubAdapter(newStubTokens(map[string]string{"acme": "tok-acme"}), WithBaseURL(srv.URL))
	ctx := context.Background()

	wantLabels := []string{"self-hosted", "Linux", "big", "CustomCase"}
	jit, err := adapter.CreateJITConfig(ctx, "acme/app", "host-app-aaaa1111", wantLabels)
	if err != nil {
		t.Fatalf("CreateJITConfig failed: %v", err)
	}
	if jit != "jit-encoded-payload-001" {
		t.Fatalf("jit = %q, want %q", jit, "jit-encoded-payload-001")
	}
	if capturedBody.Name != "host-app-aaaa1111" || capturedBody.RunnerGroupID != 1 || capturedBody.WorkFolder != "_work" {
		t.Fatalf("unexpected jitconfig request body: %+v", capturedBody)
	}
	if !slices.Equal(capturedBody.Labels, wantLabels) {
		t.Fatalf("jitconfig labels = %v, want verbatim %v", capturedBody.Labels, wantLabels)
	}

	runners, err := adapter.ListRunners(ctx, "acme/app")
	if err != nil {
		t.Fatalf("ListRunners failed: %v", err)
	}
	if len(runners) != 1 || runners[0].ID != 11 || !runners[0].Busy || !slices.Equal(runners[0].Labels, []string{"self-hosted", "Linux", "big"}) {
		t.Fatalf("unexpected runners: %+v", runners)
	}

	if res, err := adapter.DeleteRunner(ctx, "acme/app", 11); err != nil || res != forge.Deleted {
		t.Fatalf("DeleteRunner(11) = (%v, %v), want (%v, nil)", res, err, forge.Deleted)
	}
	if res, err := adapter.DeleteRunner(ctx, "acme/app", 12); err != nil || res != forge.NotFound {
		t.Fatalf("DeleteRunner(12) = (%v, %v), want (%v, nil)", res, err, forge.NotFound)
	}
	if res, err := adapter.DeleteRunner(ctx, "acme/app", 13); err != nil || res != forge.BusyConflict {
		t.Fatalf("DeleteRunner(13) = (%v, %v), want (%v, nil)", res, err, forge.BusyConflict)
	}
	if _, err := adapter.DeleteRunner(ctx, "acme/app", 14); !errors.Is(err, forge.ErrUnexpectedStatus) {
		t.Fatalf("DeleteRunner(14) err = %v, want forge.ErrUnexpectedStatus", err)
	}
}

func TestHalfOpenSingleProbeAndMinPauseClamp(t *testing.T) {
	start := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk := newFakeClock(start)

	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	var reqNum atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqNum.Add(1)
		if n == 1 {
			// Stale reset in the past: must still clamp pauseUntil to >= now + 1s.
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", fmt.Sprintf("%d", start.Add(-30*time.Second).Unix()))
			w.WriteHeader(http.StatusForbidden)
			return
		}
		// Probe request: block until second concurrent caller has been checked.
		close(probeStarted)
		<-releaseProbe
		w.Header().Set("X-RateLimit-Remaining", "5000")
		_, _ = w.Write([]byte(`{"private":true}`))
	}))
	defer srv.Close()

	adapter := NewGitHubAdapter(
		newStubTokens(map[string]string{"acme": "tok-acme"}),
		WithBaseURL(srv.URL),
		WithClock(clk.Now),
	)
	ctx := context.Background()

	if err := adapter.CheckPrivate(ctx, "acme/app"); !errors.Is(err, forge.ErrRateLimited) {
		t.Fatalf("expected forge.ErrRateLimited, got: %v", err)
	}

	// Verify 1s minimum pause clamp: at +500ms still short-circuited.
	clk.Advance(500 * time.Millisecond)
	if err := adapter.CheckPrivate(ctx, "acme/app"); !errors.Is(err, forge.ErrRateLimited) {
		t.Fatalf("expected short-circuit within min 1s pause, got: %v", err)
	}

	// Snapshot immutability check.
	snap := adapter.RateLimits()
	*snap["acme"].Remaining = 999
	if got := *adapter.RateLimits()["acme"].Remaining; got != 0 {
		t.Fatalf("RateLimits() mutation leaked into internal state: got %d, want 0", got)
	}

	// Advance to >= 1s: permit exactly ONE HalfOpen probe; concurrent call must short-circuit.
	clk.Advance(500 * time.Millisecond)
	probeErrCh := make(chan error, 1)
	go func() {
		probeErrCh <- adapter.CheckPrivate(ctx, "acme/app")
	}()

	<-probeStarted
	if err := adapter.CheckPrivate(ctx, "acme/app"); !errors.Is(err, forge.ErrRateLimited) {
		t.Fatalf("expected concurrent call during HalfOpen probe to get forge.ErrRateLimited, got: %v", err)
	}
	close(releaseProbe)

	if err := <-probeErrCh; err != nil {
		t.Fatalf("HalfOpen probe failed: %v", err)
	}
	if adapter.RateLimits()["acme"].Throttled {
		t.Fatal("expected Throttled=false after HalfOpen probe succeeded")
	}
}

func TestCrossPackageOwnerValidationAgreement(t *testing.T) {
	cases := []struct {
		owner   string
		wantOK  bool
		wantKey string
	}{
		{"a--b", true, "a--b"},
		{"-a", false, ""},
		{"a_b", false, ""},
		{"", false, ""},
		{"Acme", true, "acme"},
	}

	for _, tc := range cases {
		cfgOK := config.ValidOwner(tc.owner)
		authKey, authErr := auth.NormalizeOwner(tc.owner)
		authOK := authErr == nil
		_, _, forgeKey, forgeErr := parseRepo(tc.owner + "/r")
		forgeOK := forgeErr == nil

		if cfgOK != tc.wantOK || authOK != tc.wantOK || forgeOK != tc.wantOK {
			t.Fatalf("owner %q agreement mismatch: config=%v auth=%v(%v) forge=%v(%v), want %v",
				tc.owner, cfgOK, authOK, authErr, forgeOK, forgeErr, tc.wantOK)
		}
		if tc.wantOK {
			if authKey != tc.wantKey || forgeKey != tc.wantKey {
				t.Fatalf("owner %q key mismatch: auth=%q forge=%q, want %q",
					tc.owner, authKey, forgeKey, tc.wantKey)
			}
		} else {
			if !errors.Is(authErr, auth.ErrInvalidOwner) {
				t.Fatalf("auth.NormalizeOwner(%q) err = %v, want ErrInvalidOwner", tc.owner, authErr)
			}
			if !errors.Is(forgeErr, forge.ErrInvalidRepo) {
				t.Fatalf("parseRepo(%q) err = %v, want forge.ErrInvalidRepo", tc.owner+"/r", forgeErr)
			}
		}
	}
}

func TestCrossPackageOwnerRepoValidationAgreement(t *testing.T) {
	cases := []struct {
		full      string
		wantOK    bool
		wantOwner string
		wantRepo  string
		wantKey   string
	}{
		{"-a/r", false, "", "", ""},
		{"a_b/r", false, "", "", ""},
		{"a--b/r", true, "a--b", "r", "a--b"},
		{"a/b.", true, "a", "b.", "a"},
		{"a/..", false, "", "", ""},
		{"a/.git", true, "a", ".git", "a"},
		{"", false, "", "", ""},
		{"Acme/App", true, "Acme", "App", "acme"},
	}

	for _, tc := range cases {
		cfgOK := config.ValidOwnerRepo(tc.full)
		owner, repo, key, forgeErr := parseRepo(tc.full)
		forgeOK := forgeErr == nil

		if cfgOK != tc.wantOK || forgeOK != tc.wantOK {
			t.Fatalf("repo %q agreement mismatch: config=%v forge=%v(%v), want %v",
				tc.full, cfgOK, forgeOK, forgeErr, tc.wantOK)
		}
		if tc.wantOK {
			if owner != tc.wantOwner || repo != tc.wantRepo || key != tc.wantKey {
				t.Fatalf("parseRepo(%q) = (%q, %q, %q), want (%q, %q, %q)",
					tc.full, owner, repo, key, tc.wantOwner, tc.wantRepo, tc.wantKey)
			}
		} else if !errors.Is(forgeErr, forge.ErrInvalidRepo) {
			t.Fatalf("parseRepo(%q) err = %v, want forge.ErrInvalidRepo", tc.full, forgeErr)
		}
	}
}
