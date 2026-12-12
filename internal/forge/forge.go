package forge

import (
	"context"
	"strings"
	"time"
)

// Job represents a workflow job reported by a forge.
type Job struct {
	ID         int64
	RunID      int64
	RunAttempt int
	Repo       string
	Name       string
	Status     string
	Labels     []string
	RunnerID   int64
	RunnerName string
	CreatedAt  time.Time
}

// JITConfig holds the registration output from GitHub generate-jitconfig.
type JITConfig struct {
	RunnerID         int64
	RunnerName       string
	EncodedJITConfig string
}

// DeleteOutcome classifies the result of DELETE .../actions/runners/{id}.
type DeleteOutcome int

const (
	DeleteDeleted DeleteOutcome = iota
	DeleteBusy
)

// OwnerStatus summarizes authentication and rate-limit state for one PAT owner.
type OwnerStatus struct {
	Authenticated      bool       `json:"authenticated"`
	RateLimitRemaining int        `json:"rate_limit_remaining"`
	RateLimitResetAt   *time.Time `json:"rate_limit_reset_at,omitempty"`
	CircuitOpenUntil   *time.Time `json:"circuit_open_until,omitempty"`
}

// TokenProvider returns the RAM-only PAT for an owner on demand.
type TokenProvider interface {
	TokenForOwner(owner string) (string, error)
}

// Adapter abstracts forge operations for the scheduler and daemon.
type Adapter interface {
	CheckRepoPrivate(ctx context.Context, owner, repo string) (bool, error)
	ListQueuedJobs(ctx context.Context, owner, repo string) ([]Job, error)
	GenerateJITConfig(ctx context.Context, owner, repo, host, podUUID string, labels []string) (JITConfig, error)
	DeleteRunner(ctx context.Context, owner, repo string, runnerID int64) (DeleteOutcome, error)
	GetAuthenticatedUser(ctx context.Context, token string) (string, error)
	OwnerStatuses() map[string]OwnerStatus
}

// FormatRunnerName builds "<host>-<repo>-<uuid>" with length <= 64 by truncating
// the "<host>-<repo>" prefix before appending "-<uuid>".
func FormatRunnerName(host, repo, podUUID string) string {
	const maxLen = 64
	clean := func(s string) string {
		var b strings.Builder
		for _, r := range s {
			switch {
			case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_':
				b.WriteRune(r)
			default:
				b.WriteByte('-')
			}
		}
		return strings.Trim(b.String(), "-")
	}

	h := clean(host)
	if h == "" {
		h = "node"
	}
	r := clean(repo)
	if r == "" {
		r = "repo"
	}
	u := clean(podUUID)
	if len(u) > 36 {
		u = u[:36]
	}
	if u == "" {
		u = "pod"
	}

	prefix := h + "-" + r
	maxPrefix := maxLen - 1 - len(u)
	if maxPrefix < 1 {
		if len(u) > maxLen {
			return u[:maxLen]
		}
		return u
	}
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-_")
		if prefix == "" {
			prefix = "r"
		}
	}
	return prefix + "-" + u
}
