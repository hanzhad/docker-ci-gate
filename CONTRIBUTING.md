# Contributing

- Write a failing test first, then make it pass.
- Scope each pull request to one behavior so reviewers can inspect and revert changes cleanly.
- Run the full test suite and public-safety scan before pushing:

  ```bash
  go test -race ./...
  go vet ./...
  bash tests/test-install-sh.sh
  bash tests/test-unlock-sh.sh
  python3 -m unittest discover -s tests -v
  python3 scripts/scan.py --tree .
  python3 scripts/scan.py --history
  ```

- Pass `--deny-file` or set `SCAN_DENY_FILE` when keeping a local deny list of private terms.
- Use a GitHub no-reply email address for commits.
