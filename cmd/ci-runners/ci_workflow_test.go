package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type ciWorkflow struct {
	Jobs map[string]ciJob `yaml:"jobs"`
}

type ciJob struct {
	Env   map[string]string `yaml:"env"`
	Steps []ciStep          `yaml:"steps"`
}

type ciStep struct {
	Name string            `yaml:"name"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
}

var shaPinPattern = regexp.MustCompile(`^[^@\s]+@[0-9a-f]{40}$`)

func loadCIWorkflow(t *testing.T) ciWorkflow {
	t.Helper()
	path := filepath.Join("..", "..", ".github", "workflows", "ci.yml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var wf ciWorkflow
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	if len(wf.Jobs) == 0 {
		t.Fatalf("%s defines no jobs", path)
	}
	return wf
}

func TestCIWorkflowRequiredJobsAndSHAPins(t *testing.T) {
	wf := loadCIWorkflow(t)

	for _, jobName := range []string{"test", "go", "scan"} {
		if _, ok := wf.Jobs[jobName]; !ok {
			t.Errorf("missing required job %q in .github/workflows/ci.yml", jobName)
		}
	}

	usesCount := 0
	for jobName, job := range wf.Jobs {
		for idx, step := range job.Steps {
			uses := strings.TrimSpace(step.Uses)
			if uses == "" {
				continue
			}
			usesCount++
			if !shaPinPattern.MatchString(uses) {
				t.Errorf("job %q step %d (%s) uses %q without a 40-hex commit SHA pin", jobName, idx, step.Name, uses)
			}
		}
	}
	if usesCount == 0 {
		t.Fatal("expected at least one uses step in .github/workflows/ci.yml")
	}
}

func TestCIWorkflowTestsAndScan(t *testing.T) {
	wf := loadCIWorkflow(t)

	rawWorkflow, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "ci.yml"))
	if err != nil {
		t.Fatalf("read .github/workflows/ci.yml: %v", err)
	}
	for _, legacy := range []string{"ci-" + "gate", "CI_" + "GATE", "docker-ci-" + "gate"} {
		if strings.Contains(string(rawWorkflow), legacy) {
			t.Errorf(".github/workflows/ci.yml unexpectedly contains legacy reference %q", legacy)
		}
	}

	testJob, ok := wf.Jobs["test"]
	if !ok {
		t.Fatal("missing test job")
	}
	var testRuns []string
	for _, step := range testJob.Steps {
		if step.Run != "" {
			testRuns = append(testRuns, step.Run)
		}
	}
	joinedTest := strings.Join(testRuns, "\n")
	requiredTestCmds := []string{
		"python3 -m unittest discover -s tests -v",
		"bash tests/test-install-sh.sh",
		"bash tests/test-unlock-sh.sh",
	}
	for _, cmd := range requiredTestCmds {
		if !strings.Contains(joinedTest, cmd) {
			t.Errorf("test job does not contain %q", cmd)
		}
	}
	forbiddenTestRefs := []string{
		"test-ci-runner-images-blockers.sh",
		"test-ci-runner-cli-status.sh",
		"test-ci-runner-gate-scheduler.sh",
	}
	for _, ref := range forbiddenTestRefs {
		if strings.Contains(joinedTest, ref) {
			t.Errorf("test job must not reference legacy script %q", ref)
		}
	}

	scanJob, ok := wf.Jobs["scan"]
	if !ok {
		t.Fatal("missing scan job")
	}
	var scanRuns []string
	for _, step := range scanJob.Steps {
		if step.Run != "" {
			scanRuns = append(scanRuns, step.Run)
		}
	}
	joinedScan := strings.Join(scanRuns, "\n")
	for _, cmd := range []string{"scripts/scan.py --tree .", "scripts/scan.py --history"} {
		if !strings.Contains(joinedScan, cmd) {
			t.Errorf("scan job does not contain %q", cmd)
		}
	}
}

func TestLegacyBlockersScriptsRemoved(t *testing.T) {
	rel := filepath.Join("tests", "test-ci-runner-images-blockers.sh")
	_, err := os.Stat(filepath.Join("..", "..", rel))
	if !os.IsNotExist(err) {
		t.Errorf("expected legacy script %s to be removed, stat err = %v", rel, err)
	}
}

func TestCIWorkflowGoCrossOSVetAndBuilds(t *testing.T) {
	wf := loadCIWorkflow(t)

	goJob, ok := wf.Jobs["go"]
	if !ok {
		t.Fatal("missing go job")
	}

	type target struct {
		goos   string
		goarch string
	}

	var (
		hasRaceTest  bool
		hasHostVet   bool
		hasDarwinVet bool
		hasWinVet    bool
		builtTargets = map[target]bool{}
	)

	for _, step := range goJob.Steps {
		if step.Run == "" {
			continue
		}
		for _, cmdLine := range splitShellCommands(step.Run) {
			env, args := parseCommandEnvAndArgs(cmdLine, goJob.Env, step.Env)
			if len(args) < 2 || args[0] != "go" {
				continue
			}

			switch args[1] {
			case "test":
				if hasToken(args[2:], "-race") && hasToken(args[2:], "./...") {
					hasRaceTest = true
				}
			case "vet":
				if hasToken(args[2:], "./...") {
					switch env["GOOS"] {
					case "":
						hasHostVet = true
					case "darwin":
						hasDarwinVet = true
					case "windows":
						hasWinVet = true
					}
				}
			case "build":
				outPath, hasOut := findOutputFlag(args[2:])
				if hasOut {
					if !isOutsideRepoOutput(outPath) {
						t.Errorf("go build command %q writes output %q inside repository tree", cmdLine, outPath)
					}
				} else if !hasToken(args[2:], "./...") {
					t.Errorf("go build command %q must target ./... or pass -o outside repository tree", cmdLine)
				}
				if env["CGO_ENABLED"] == "0" && env["GOOS"] != "" && env["GOARCH"] != "" {
					builtTargets[target{goos: env["GOOS"], goarch: env["GOARCH"]}] = true
				}
			}
		}
	}

	if !hasRaceTest {
		t.Error("go job must run go test -race ./...")
	}
	if !hasHostVet {
		t.Error("go job must run go vet ./...")
	}
	if !hasDarwinVet {
		t.Error("go job must run GOOS=darwin go vet ./...")
	}
	if !hasWinVet {
		t.Error("go job must run GOOS=windows go vet ./...")
	}

	requiredBuilds := []target{
		{goos: "linux", goarch: "amd64"},
		{goos: "linux", goarch: "arm64"},
		{goos: "darwin", goarch: "arm64"},
		{goos: "windows", goarch: "amd64"},
	}
	for _, req := range requiredBuilds {
		if !builtTargets[req] {
			t.Errorf("go job must run CGO_ENABLED=0 GOOS=%s GOARCH=%s go build", req.goos, req.goarch)
		}
	}
}

func splitShellCommands(script string) []string {
	var out []string
	for _, rawLine := range strings.Split(script, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		for _, part := range strings.Split(line, "&&") {
			for _, stmt := range strings.Split(part, ";") {
				trimmed := strings.TrimSpace(stmt)
				if trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
	}
	return out
}

func parseCommandEnvAndArgs(cmdLine string, jobEnv, stepEnv map[string]string) (map[string]string, []string) {
	env := make(map[string]string, len(jobEnv)+len(stepEnv))
	for k, v := range jobEnv {
		env[k] = v
	}
	for k, v := range stepEnv {
		env[k] = v
	}
	fields := strings.Fields(cmdLine)
	idx := 0
	for idx < len(fields) {
		token := fields[idx]
		eq := strings.IndexByte(token, '=')
		if eq <= 0 || strings.HasPrefix(token, "-") {
			break
		}
		key := token[:eq]
		val := strings.Trim(token[eq+1:], `"'`)
		env[key] = val
		idx++
	}
	return env, fields[idx:]
}

func hasToken(args []string, want string) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func findOutputFlag(args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "-o" && i+1 < len(args) {
			return strings.Trim(args[i+1], `"'`), true
		}
		if strings.HasPrefix(arg, "-o=") {
			return strings.Trim(strings.TrimPrefix(arg, "-o="), `"'`), true
		}
	}
	return "", false
}

func isOutsideRepoOutput(outPath string) bool {
	safePrefixes := []string{
		"$RUNNER_TEMP",
		"${RUNNER_TEMP}",
		"${{ runner.temp }}",
		"/tmp/",
	}
	for _, prefix := range safePrefixes {
		if strings.HasPrefix(outPath, prefix) {
			return true
		}
	}
	return outPath == "/dev/null"
}
