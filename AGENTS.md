# Agent Rules (hanzhad/docker-ci-gate)

- **Workflow:** Work on a feature branch, open a pull request with full context, and ensure CI (`test`, `go`, and `scan`) passes before merging.
- **Commits:** Use Conventional Commits (`feat:`, `fix:`, `chore:`, `docs:`, `test:`, `refactor:`).
- **Go 1.25 conventions:** Build v2 packages under `github.com/hanzhad/docker-ci-gate` with Go `1.25`. Prefer the Go standard library; use `gopkg.in/yaml.v3` for `config.yaml` parsing.
- **Go verification:** Run `go test -race ./...` and `go vet ./...`. Build static `CGO_ENABLED=0` Linux (`ci-gate`) and Windows (`ci-gate.exe`) binaries outside the repository tree or in `.gitignore`-listed paths, and verify `ci-gate --version` inside `alpine:3.24`.
- **Legacy v1 regression:** Keep v1 tests passing (`python3 -m unittest discover -s tests -v` and `bash tests/test-ci-runner-*.sh`).
- **GitHub Actions:** Pin every `uses:` action in `.github/workflows/` to a full 40-hex commit SHA.
- **Public safety (`scripts/scan.py`):** Pass `python3 scripts/scan.py --tree .` and `python3 scripts/scan.py --history`. Never commit compiled binaries, credentials, personal emails, non-generic home paths, or external repository `#` references.
