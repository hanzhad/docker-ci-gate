package auth

import (
	"os"
	"strings"
	"time"
)

// BuildLimaUnlockArgs builds limactl shell arguments without placing secrets on the command line.
func BuildLimaUnlockArgs(instance, binary, normOwner string, wait bool, timeout time.Duration, githubBaseURL string) []string {
	inst := strings.TrimSpace(instance)
	if inst == "" {
		inst = strings.TrimSpace(os.Getenv("CI_RUNNERS_LIMA_INSTANCE"))
	}
	if inst == "" {
		inst = "ci-runners"
	}

	bin := strings.TrimSpace(binary)
	if bin == "" {
		bin = "ci-runners"
	}

	args := []string{"shell", inst, "--", bin, "unlock", "--stdin"}
	if owner := strings.TrimSpace(normOwner); owner != "" {
		args = append(args, "--owner", owner)
	}
	if wait {
		args = append(args, "--wait")
	}
	if timeout > 0 {
		args = append(args, "--timeout", timeout.String())
	}
	if ghURL := strings.TrimSpace(githubBaseURL); ghURL != "" {
		args = append(args, "--github-url", ghURL)
	}
	return args
}
