package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	// ErrRepoNotPrivate is returned when a repository is public or visibility cannot be confirmed.
	ErrRepoNotPrivate = errors.New("repository is not private")
	// ErrCircuitOpen is returned when an owner's rate-limit circuit breaker is open.
	ErrCircuitOpen = errors.New("owner rate-limit circuit breaker is open")
	linkNextRE     = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)
)

type repoPrivateCacheEntry struct {
	ETag    string
	Private bool
}

type jobsPageCacheEntry struct {
	ETag     string
	Jobs     []Job
	NextPage string
}

// GitHubAdapter implements Adapter against the GitHub REST API.
type GitHubAdapter struct {
	BaseURL    string
	HTTPClient *http.Client
	Tokens     TokenProvider
	Now        func() time.Time

	mu           sync.Mutex
	privateCache map[string]repoPrivateCacheEntry
	pageCache    map[string]jobsPageCacheEntry
	ownerState   map[string]*OwnerStatus
}

// NewGitHubAdapter constructs a GitHubAdapter with safe defaults.
func NewGitHubAdapter(baseURL string, tokens TokenProvider, client *http.Client) *GitHubAdapter {
	if baseURL == "" {
		baseURL = "https://api.github.com"
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	return &GitHubAdapter{
		BaseURL:      strings.TrimRight(baseURL, "/"),
		HTTPClient:   client,
		Tokens:       tokens,
		Now:          time.Now,
		privateCache: make(map[string]repoPrivateCacheEntry),
		pageCache:    make(map[string]jobsPageCacheEntry),
		ownerState:   make(map[string]*OwnerStatus),
	}
}

func (g *GitHubAdapter) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

func (g *GitHubAdapter) getToken(owner string) (string, error) {
	if g.Tokens == nil {
		return "", fmt.Errorf("token provider not configured for owner %s", owner)
	}
	tok, err := g.Tokens.TokenForOwner(owner)
	if err != nil {
		g.setAuthenticated(owner, false)
		return "", err
	}
	if strings.TrimSpace(tok) == "" {
		g.setAuthenticated(owner, false)
		return "", fmt.Errorf("empty PAT for owner %s", owner)
	}
	g.setAuthenticated(owner, true)
	return tok, nil
}

func (g *GitHubAdapter) setAuthenticated(owner string, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.ensureOwnerLocked(owner)
	st.Authenticated = ok
}

func (g *GitHubAdapter) ensureOwnerLocked(owner string) *OwnerStatus {
	st, ok := g.ownerState[owner]
	if !ok {
		st = &OwnerStatus{RateLimitRemaining: -1}
		g.ownerState[owner] = st
	}
	return st
}

func (g *GitHubAdapter) checkCircuit(owner string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.ensureOwnerLocked(owner)
	if st.CircuitOpenUntil != nil && g.now().Before(*st.CircuitOpenUntil) {
		return fmt.Errorf("%w: owner=%s until=%s", ErrCircuitOpen, owner, st.CircuitOpenUntil.UTC().Format(time.RFC3339))
	}
	return nil
}

func (g *GitHubAdapter) updateRateLimit(owner string, resp *http.Response) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.ensureOwnerLocked(owner)

	if remStr := resp.Header.Get("X-RateLimit-Remaining"); remStr != "" {
		if rem, err := strconv.Atoi(remStr); err == nil {
			st.RateLimitRemaining = rem
		}
	}
	if resetStr := resp.Header.Get("X-RateLimit-Reset"); resetStr != "" {
		if sec, err := strconv.ParseInt(resetStr, 10, 64); err == nil {
			t := time.Unix(sec, 0).UTC()
			st.RateLimitResetAt = &t
		}
	}

	if resp.StatusCode == http.StatusTooManyRequests ||
		(resp.StatusCode == http.StatusForbidden && st.RateLimitRemaining == 0) {
		until := g.now().Add(60 * time.Second)
		if ra := resp.Header.Get("Retry-After"); ra != "" {
			if sec, err := strconv.Atoi(ra); err == nil && sec > 0 {
				until = g.now().Add(time.Duration(sec) * time.Second)
			}
		} else if st.RateLimitResetAt != nil && st.RateLimitResetAt.After(g.now()) {
			until = *st.RateLimitResetAt
		}
		st.CircuitOpenUntil = &until
	}
}

// OwnerStatuses returns a snapshot copy of owner auth and rate-limit state.
func (g *GitHubAdapter) OwnerStatuses() map[string]OwnerStatus {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]OwnerStatus, len(g.ownerState))
	for k, v := range g.ownerState {
		cp := *v
		if cp.RateLimitRemaining < 0 {
			cp.RateLimitRemaining = 0
		}
		out[k] = cp
	}
	return out
}

func (g *GitHubAdapter) doRequest(ctx context.Context, owner, method, fullURL, etag string, body []byte) (*http.Response, error) {
	if err := g.checkCircuit(owner); err != nil {
		return nil, err
	}
	token, err := g.getToken(owner)
	if err != nil {
		return nil, err
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := g.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	g.updateRateLimit(owner, resp)
	return resp, nil
}

// CheckRepoPrivate verifies repo visibility via ETag-cached GET /repos/{owner}/{repo}.
// It fails closed on any error or non-private repository.
func (g *GitHubAdapter) CheckRepoPrivate(ctx context.Context, owner, repo string) (bool, error) {
	key := owner + "/" + repo
	g.mu.Lock()
	cached, hasCached := g.privateCache[key]
	g.mu.Unlock()

	endpoint := fmt.Sprintf("%s/repos/%s/%s", g.BaseURL, url.PathEscape(owner), url.PathEscape(repo))
	resp, err := g.doRequest(ctx, owner, http.MethodGet, endpoint, cached.ETag, nil)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && hasCached {
		if !cached.Private {
			return false, ErrRepoNotPrivate
		}
		return true, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("check repo private %s: status %d", key, resp.StatusCode)
	}

	var payload struct {
		Private bool `json:"private"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return false, fmt.Errorf("decode repo %s: %w", key, err)
	}

	g.mu.Lock()
	g.privateCache[key] = repoPrivateCacheEntry{
		ETag:    resp.Header.Get("ETag"),
		Private: payload.Private,
	}
	g.mu.Unlock()

	if !payload.Private {
		return false, ErrRepoNotPrivate
	}
	return true, nil
}

type workflowRun struct {
	ID         int64     `json:"id"`
	RunAttempt int       `json:"run_attempt"`
	CreatedAt  time.Time `json:"created_at"`
}

func (g *GitHubAdapter) listRunsByStatus(ctx context.Context, owner, repo, status string) ([]workflowRun, error) {
	endpoint := fmt.Sprintf(
		"%s/repos/%s/%s/actions/runs?status=%s&per_page=100",
		g.BaseURL, url.PathEscape(owner), url.PathEscape(repo), url.QueryEscape(status),
	)
	resp, err := g.doRequest(ctx, owner, http.MethodGet, endpoint, "", nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list %s runs for %s/%s: status %d", status, owner, repo, resp.StatusCode)
	}
	var payload struct {
		WorkflowRuns []workflowRun `json:"workflow_runs"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, err
	}
	return payload.WorkflowRuns, nil
}

// ListQueuedJobs polls queued and in-progress runs (sorted created_at ASC) and
// walks all job pages using a per-page exact-URL ETag cache.
func (g *GitHubAdapter) ListQueuedJobs(ctx context.Context, owner, repo string) ([]Job, error) {
	ok, err := g.CheckRepoPrivate(ctx, owner, repo)
	if err != nil || !ok {
		if err == nil {
			err = ErrRepoNotPrivate
		}
		return nil, err
	}

	seenRuns := make(map[int64]workflowRun)
	for _, status := range []string{"queued", "in_progress"} {
		runs, err := g.listRunsByStatus(ctx, owner, repo, status)
		if err != nil {
			return nil, err
		}
		for _, r := range runs {
			if r.RunAttempt < 1 {
				r.RunAttempt = 1
			}
			seenRuns[r.ID] = r
		}
	}

	sortedRuns := make([]workflowRun, 0, len(seenRuns))
	for _, r := range seenRuns {
		sortedRuns = append(sortedRuns, r)
	}
	sort.Slice(sortedRuns, func(i, j int) bool {
		if sortedRuns[i].CreatedAt.Equal(sortedRuns[j].CreatedAt) {
			return sortedRuns[i].ID < sortedRuns[j].ID
		}
		return sortedRuns[i].CreatedAt.Before(sortedRuns[j].CreatedAt)
	})

	repoSlug := owner + "/" + repo
	var queued []Job
	for _, run := range sortedRuns {
		pageURL := fmt.Sprintf(
			"%s/repos/%s/%s/actions/runs/%d/attempts/%d/jobs?per_page=100",
			g.BaseURL, url.PathEscape(owner), url.PathEscape(repo), run.ID, run.RunAttempt,
		)
		for pageURL != "" {
			jobs, nextPage, err := g.fetchJobsPage(ctx, owner, repoSlug, run.ID, run.RunAttempt, pageURL)
			if err != nil {
				return nil, err
			}
			for _, j := range jobs {
				if j.Status == "queued" {
					queued = append(queued, j)
				}
			}
			pageURL = nextPage
		}
	}
	return queued, nil
}

func (g *GitHubAdapter) fetchJobsPage(ctx context.Context, owner, repoSlug string, runID int64, attempt int, pageURL string) ([]Job, string, error) {
	g.mu.Lock()
	cached, hasCached := g.pageCache[pageURL]
	g.mu.Unlock()

	resp, err := g.doRequest(ctx, owner, http.MethodGet, pageURL, cached.ETag, nil)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified && hasCached {
		return cached.Jobs, cached.NextPage, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("fetch jobs page %s: status %d", pageURL, resp.StatusCode)
	}

	var payload struct {
		Jobs []struct {
			ID         int64     `json:"id"`
			Name       string    `json:"name"`
			Status     string    `json:"status"`
			Labels     []string  `json:"labels"`
			RunnerID   int64     `json:"runner_id"`
			RunnerName string    `json:"runner_name"`
			CreatedAt  time.Time `json:"created_at"`
		} `json:"jobs"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return nil, "", err
	}

	jobs := make([]Job, 0, len(payload.Jobs))
	for _, raw := range payload.Jobs {
		jobs = append(jobs, Job{
			ID:         raw.ID,
			RunID:      runID,
			RunAttempt: attempt,
			Repo:       repoSlug,
			Name:       raw.Name,
			Status:     raw.Status,
			Labels:     append([]string(nil), raw.Labels...),
			RunnerID:   raw.RunnerID,
			RunnerName: raw.RunnerName,
			CreatedAt:  raw.CreatedAt,
		})
	}

	nextPage := parseNextLink(resp.Header.Get("Link"))
	g.mu.Lock()
	g.pageCache[pageURL] = jobsPageCacheEntry{
		ETag:     resp.Header.Get("ETag"),
		Jobs:     jobs,
		NextPage: nextPage,
	}
	g.mu.Unlock()

	return jobs, nextPage, nil
}

func parseNextLink(header string) string {
	if header == "" {
		return ""
	}
	m := linkNextRE.FindStringSubmatch(header)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// GenerateJITConfig requests a JIT runner configuration preserving original job.labels.
func (g *GitHubAdapter) GenerateJITConfig(ctx context.Context, owner, repo, host, podUUID string, labels []string) (JITConfig, error) {
	runnerName := FormatRunnerName(host, repo, podUUID)
	reqBody := struct {
		Name          string   `json:"name"`
		RunnerGroupID int      `json:"runner_group_id"`
		Labels        []string `json:"labels"`
		WorkFolder    string   `json:"work_folder"`
	}{
		Name:          runnerName,
		RunnerGroupID: 1,
		Labels:        append([]string(nil), labels...),
		WorkFolder:    "_work",
	}
	raw, err := json.Marshal(reqBody)
	if err != nil {
		return JITConfig{}, err
	}

	endpoint := fmt.Sprintf(
		"%s/repos/%s/%s/actions/runners/generate-jitconfig",
		g.BaseURL, url.PathEscape(owner), url.PathEscape(repo),
	)
	resp, err := g.doRequest(ctx, owner, http.MethodPost, endpoint, "", raw)
	if err != nil {
		return JITConfig{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return JITConfig{}, fmt.Errorf("generate-jitconfig %s/%s: status %d", owner, repo, resp.StatusCode)
	}

	var parsed struct {
		Runner struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"runner"`
		EncodedJITConfig string `json:"encoded_jit_config"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&parsed); err != nil {
		return JITConfig{}, err
	}
	if parsed.Runner.ID == 0 || parsed.EncodedJITConfig == "" {
		return JITConfig{}, errors.New("generate-jitconfig returned incomplete payload")
	}
	name := parsed.Runner.Name
	if name == "" {
		name = runnerName
	}
	return JITConfig{
		RunnerID:         parsed.Runner.ID,
		RunnerName:       name,
		EncodedJITConfig: parsed.EncodedJITConfig,
	}, nil
}

// DeleteRunner removes an idle runner atomically; 422 maps to DeleteBusy.
func (g *GitHubAdapter) DeleteRunner(ctx context.Context, owner, repo string, runnerID int64) (DeleteOutcome, error) {
	endpoint := fmt.Sprintf(
		"%s/repos/%s/%s/actions/runners/%d",
		g.BaseURL, url.PathEscape(owner), url.PathEscape(repo), runnerID,
	)
	resp, err := g.doRequest(ctx, owner, http.MethodDelete, endpoint, "", nil)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusNoContent, http.StatusNotFound:
		return DeleteDeleted, nil
	case http.StatusUnprocessableEntity:
		return DeleteBusy, nil
	default:
		return 0, fmt.Errorf("delete runner %d on %s/%s: status %d", runnerID, owner, repo, resp.StatusCode)
	}
}

// GetAuthenticatedUser resolves the default PAT owner via GET /user.
func (g *GitHubAdapter) GetAuthenticatedUser(ctx context.Context, token string) (string, error) {
	if strings.TrimSpace(token) == "" {
		return "", errors.New("empty token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.BaseURL+"/user", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := g.HTTPClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET /user failed with status %d", resp.StatusCode)
	}
	var payload struct {
		Login string `json:"login"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err != nil {
		return "", err
	}
	if strings.TrimSpace(payload.Login) == "" {
		return "", errors.New("GET /user returned empty login")
	}
	return payload.Login, nil
}
