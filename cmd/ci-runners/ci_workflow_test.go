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

type releaseWorkflow struct {
	On          map[string]yaml.Node  `yaml:"on"`
	Permissions yaml.Node             `yaml:"permissions"`
	Jobs        map[string]releaseJob `yaml:"jobs"`
}

type releaseJob struct {
	Permissions yaml.Node         `yaml:"permissions"`
	Env         map[string]string `yaml:"env"`
	Strategy    releaseStrategy   `yaml:"strategy"`
	Steps       []releaseStep     `yaml:"steps"`
}

type releaseStrategy struct {
	FailFast *bool `yaml:"fail-fast"`
	Matrix   struct {
		Include []map[string]string `yaml:"include"`
	} `yaml:"matrix"`
}

type releaseStep struct {
	Name string            `yaml:"name"`
	If   string            `yaml:"if"`
	Uses string            `yaml:"uses"`
	With map[string]string `yaml:"with"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
}

func loadReleaseWorkflow(t *testing.T) (releaseWorkflow, string) {
	t.Helper()
	path := filepath.Join("..", "..", ".github", "workflows", "release.yml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var wf releaseWorkflow
	if err := yaml.Unmarshal(data, &wf); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	if len(wf.Jobs) == 0 {
		t.Fatalf("%s defines no jobs", path)
	}
	return wf, string(data)
}

func parsePermissionsMap(t *testing.T, scope string, node yaml.Node) map[string]string {
	t.Helper()
	if node.Kind == 0 {
		t.Fatalf("%s permissions must be set", scope)
	}
	if node.Kind == yaml.ScalarNode {
		t.Fatalf("%s permissions must be a least-privilege mapping, got scalar %q", scope, node.Value)
	}
	var perms map[string]string
	if err := node.Decode(&perms); err != nil {
		t.Fatalf("decode %s permissions: %v", scope, err)
	}
	return perms
}

func isStrictTagPushGuard(expr string) bool {
	return strings.Contains(expr, "github.event_name == 'push'") &&
		strings.Contains(expr, "startsWith(github.ref, 'refs/tags/v')")
}

func TestReleaseWorkflowTriggersPermissionsSHAPinsAndCleanNaming(t *testing.T) {
	wf, raw := loadReleaseWorkflow(t)

	for _, legacy := range []string{"ci-" + "gate", "CI_" + "GATE", "docker-ci-" + "gate", "ci-runner:v2"} {
		if strings.Contains(raw, legacy) {
			t.Errorf(".github/workflows/release.yml unexpectedly contains legacy reference %q", legacy)
		}
	}

	pushNode, hasPush := wf.On["push"]
	if !hasPush {
		t.Fatal("release.yml must trigger on push.tags")
	}
	var pushCfg struct {
		Tags []string `yaml:"tags"`
	}
	if err := pushNode.Decode(&pushCfg); err != nil {
		t.Fatalf("decode on.push: %v", err)
	}
	if !hasToken(pushCfg.Tags, "v*.*.*") {
		t.Errorf("on.push.tags = %v, want v*.*.*", pushCfg.Tags)
	}
	if _, hasDispatch := wf.On["workflow_dispatch"]; !hasDispatch {
		t.Error("release.yml must include workflow_dispatch trigger")
	}

	topPerms := parsePermissionsMap(t, "workflow", wf.Permissions)
	if topPerms["contents"] != "read" || len(topPerms) != 1 {
		t.Errorf("workflow permissions = %v, want {contents: read}", topPerms)
	}

	binJob, ok := wf.Jobs["binaries"]
	if !ok {
		t.Fatal("missing required job \"binaries\" in release.yml")
	}
	binPerms := parsePermissionsMap(t, "job binaries", binJob.Permissions)
	if binPerms["contents"] != "write" {
		t.Errorf("binaries job permissions[contents] = %q, want write", binPerms["contents"])
	}
	if pkg := binPerms["packages"]; pkg == "write" {
		t.Errorf("binaries job must not request packages: write")
	}

	imgJob, ok := wf.Jobs["images"]
	if !ok {
		t.Fatal("missing required job \"images\" in release.yml")
	}
	imgPerms := parsePermissionsMap(t, "job images", imgJob.Permissions)
	if imgPerms["contents"] != "read" || imgPerms["packages"] != "write" {
		t.Errorf("images job permissions = %v, want contents: read and packages: write", imgPerms)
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
		t.Fatal("expected at least one uses step in release.yml")
	}
}

func TestReleaseWorkflowBinariesAndChecksums(t *testing.T) {
	wf, _ := loadReleaseWorkflow(t)
	binJob, ok := wf.Jobs["binaries"]
	if !ok {
		t.Fatal("missing binaries job")
	}

	var runScripts []string
	var releaseStep *releaseStep
	for i := range binJob.Steps {
		step := &binJob.Steps[i]
		if step.Run != "" {
			runScripts = append(runScripts, step.Run)
			for _, cmdLine := range splitShellCommands(step.Run) {
				_, args := parseCommandEnvAndArgs(cmdLine, binJob.Env, step.Env)
				if len(args) >= 2 && args[0] == "go" && args[1] == "build" {
					outPath, hasOut := findOutputFlag(args[2:])
					if !hasOut || !isOutsideRepoOutput(outPath) {
						t.Errorf("release go build %q must pass -o outside repository tree", cmdLine)
					}
				}
			}
		}
		if strings.HasPrefix(step.Uses, "softprops/action-gh-release@") {
			releaseStep = step
		}
	}

	joinedRun := strings.Join(runScripts, "\n")
	requiredRunSnippets := []string{
		"CGO_ENABLED=0",
		"-trimpath",
		"-ldflags",
		"-s",
		"-w",
		"-X main.version=",
		"-X main.commit=",
		"GOOS=linux",
		"GOARCH=amd64",
		"GOARCH=arm64",
		"GOOS=darwin",
		"GOOS=windows",
		"ci-runners-linux-amd64",
		"ci-runners-linux-arm64",
		"ci-runners-darwin-arm64",
		"ci-runners-windows-arm64.exe",
		"sha256sum",
		"sha256sums.txt",
		"alpine:3.24",
	}
	for _, snippet := range requiredRunSnippets {
		if !strings.Contains(joinedRun, snippet) {
			t.Errorf("binaries job run scripts missing %q", snippet)
		}
	}

	if releaseStep == nil {
		t.Fatal("binaries job must publish via softprops/action-gh-release")
	}
	if !isStrictTagPushGuard(releaseStep.If) {
		t.Errorf("softprops/action-gh-release if = %q, must strictly guard on tag push", releaseStep.If)
	}
	if !strings.Contains(releaseStep.With["prerelease"], "contains(github.ref_name, '-')") {
		t.Errorf("softprops/action-gh-release prerelease = %q, want contains(github.ref_name, '-')", releaseStep.With["prerelease"])
	}
	files := releaseStep.With["files"]
	for _, wantFile := range []string{
		"ci-runners-linux-amd64",
		"ci-runners-linux-arm64",
		"ci-runners-darwin-arm64",
		"ci-runners-windows-arm64.exe",
		"sha256sums.txt",
	} {
		if !strings.Contains(files, wantFile) {
			t.Errorf("softprops/action-gh-release with.files missing %q (got %q)", wantFile, files)
		}
	}
}

func TestReleaseWorkflowGHCRImagesAndMetadata(t *testing.T) {
	wf, _ := loadReleaseWorkflow(t)
	imgJob, ok := wf.Jobs["images"]
	if !ok {
		t.Fatal("missing images job")
	}

	wantMatrix := map[string]string{
		"orchestrator": "images/ci-runners/Dockerfile",
		"egress":       "images/ci-egress/Dockerfile",
		"runner":       "images/ci-runner/Dockerfile",
	}
	gotMatrix := map[string]string{}
	for _, entry := range imgJob.Strategy.Matrix.Include {
		gotMatrix[entry["name"]] = entry["dockerfile"]
	}
	for name, wantDF := range wantMatrix {
		if gotMatrix[name] != wantDF {
			t.Errorf("images matrix[%q] = %q, want %q", name, gotMatrix[name], wantDF)
		}
	}

	var (
		hasQEMU       bool
		hasBuildx     bool
		loginStep     *releaseStep
		metaStep      *releaseStep
		buildPushStep *releaseStep
	)
	for i := range imgJob.Steps {
		step := &imgJob.Steps[i]
		switch {
		case strings.HasPrefix(step.Uses, "docker/setup-qemu-action@"):
			hasQEMU = true
		case strings.HasPrefix(step.Uses, "docker/setup-buildx-action@"):
			hasBuildx = true
		case strings.HasPrefix(step.Uses, "docker/login-action@"):
			loginStep = step
		case strings.HasPrefix(step.Uses, "docker/metadata-action@"):
			metaStep = step
		case strings.HasPrefix(step.Uses, "docker/build-push-action@"):
			buildPushStep = step
		}
	}

	if !hasQEMU || !hasBuildx {
		t.Fatalf("images job must configure qemu (%v) and buildx (%v)", hasQEMU, hasBuildx)
	}
	if loginStep == nil {
		t.Fatal("images job missing docker/login-action step")
	}
	if !isStrictTagPushGuard(loginStep.If) {
		t.Errorf("docker/login-action if = %q, must strictly guard on tag push", loginStep.If)
	}
	if loginStep.With["registry"] != "ghcr.io" {
		t.Errorf("docker/login-action registry = %q, want ghcr.io", loginStep.With["registry"])
	}

	if metaStep == nil {
		t.Fatal("images job missing docker/metadata-action step")
	}
	if !strings.Contains(metaStep.With["images"], "ghcr.io/hanzhad/self-hosted-ci-runners/") {
		t.Errorf("metadata-action images = %q, want ghcr.io/hanzhad/self-hosted-ci-runners/...", metaStep.With["images"])
	}
	if !strings.Contains(metaStep.With["flavor"], "latest=auto") {
		t.Errorf("metadata-action flavor = %q, want latest=auto", metaStep.With["flavor"])
	}
	tags := metaStep.With["tags"]
	for _, wantTag := range []string{
		"type=semver,pattern={{version}}",
		"type=semver,pattern=v{{version}}",
		"type=semver,pattern={{major}}.{{minor}},enable=${{ !contains(github.ref_name, '-') }}",
		"type=semver,pattern=v{{major}}.{{minor}},enable=${{ !contains(github.ref_name, '-') }}",
	} {
		if !strings.Contains(tags, wantTag) {
			t.Errorf("metadata-action tags missing %q (got %q)", wantTag, tags)
		}
	}
	wantLabel := "org.opencontainers.image.source=https://github.com/hanzhad/self-hosted-ci-runners"
	if !strings.Contains(metaStep.With["labels"], wantLabel) {
		t.Errorf("metadata-action labels = %q, want %q", metaStep.With["labels"], wantLabel)
	}

	if buildPushStep == nil {
		t.Fatal("images job missing docker/build-push-action step")
	}
	platforms := buildPushStep.With["platforms"]
	if !strings.Contains(platforms, "linux/amd64") || !strings.Contains(platforms, "linux/arm64") {
		t.Errorf("build-push-action platforms = %q, must include linux/amd64 and linux/arm64", platforms)
	}
	if !isStrictTagPushGuard(buildPushStep.With["push"]) {
		t.Errorf("build-push-action push = %q, must strictly guard on tag push", buildPushStep.With["push"])
	}
}
