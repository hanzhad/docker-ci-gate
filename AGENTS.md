# Agent Rules (hanzhad/docker-ci-gate)

- **Workflow:** Work on a feature branch, open a pull request with full context, and verify CI (`test`, `go-test`, and `scan`) passes before merge.
- **Commits:** Use Conventional Commits (`feat:`, `fix:`, `chore:`, `docs:`, `test:`).
- **Public safety:** Pass `python3 scripts/scan.py --tree .` and `python3 scripts/scan.py --history` on every change. Never commit tokens, credentials, personal emails, private repo references, compiled binaries, or host-specific home paths.
- **Go build:** Pin `go 1.25` in `go.mod` and build static Linux binaries with `CGO_ENABLED=0` outside the repository tree (for example `/tmp/ci-gate`).
- **Verification:** Run `go test -race ./...`, `python3 -m unittest discover -s tests -v`, `bash tests/test-ci-runner-*.sh`, and `python3 scripts/scan.py --tree .`.
- **GitHub Actions:** Pin every `uses:` reference in `.github/workflows/*.yml` to a 40-hex commit SHA.
