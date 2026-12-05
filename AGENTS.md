# DryDock Agent Guide

DryDock is a self-hosted, single-binary **GitHub REST v3 + bare-git forge** built specifically for [Shipyard](https://github.com/ianzepp/shipyard) autonomous pipelines. Pointing `SHIPYARD_API_URL` at DryDock lets Shipyard run 100% privately with zero GitHub rate limits and zero changes to Shipyard orchestration scripts.

## Architecture & Tech Stack
- **Language:** Go (`go 1.24+`, standard library `net/http` with Go 1.22+ method/path routing).
- **Database:** Pure-Go SQLite (`modernc.org/sqlite`, `CGO_ENABLED=0`) in WAL mode with foreign keys enabled (`PRAGMA foreign_keys = ON`).
- **Git storage:** Bare git repositories on disk (`<data-dir>/repos/<owner>/<repo>.git`), operated via `git` subprocesses (`git init --bare`, `git merge-tree --write-tree`, `git commit-tree`, `git show`, `git diff`, `git http-backend`).
- **API contract:** Strict GitHub REST v3 JSON shapes for the ~22 endpoints Shipyard uses (issues, comments, labels, native `dependencies/blocked_by` & `blocking`, `sub_issues` & `parent`, `search/issues`, pulls, files, reviews, squash-merge pinned to `sha`, git refs, contents, collaborator permissions, check-runs, statuses, and workflow runs/dispatches/jobs/logs).
- **Execution loop:** Instead of interpreting GitHub Actions YAML, DryDock's internal event dispatcher reacts to label/PR/dispatch mutations in SQLite and invokes Shipyard scripts in bounded worker slots, recording check-runs and logs back in SQLite.

## Ground Rules
- **Verify locally before hand-in:**
  - `go vet ./...`
  - `go test -race ./...`
- **No CGO:** Keep the binary `CGO_ENABLED=0` clean (use `modernc.org/sqlite`, never C-backed SQLite drivers).
- **Security hygiene:**
  - Validate every `owner`, `repo`, `branch`, `ref`, `sha`, and file path against path traversal (`..`, leading `/`, NUL bytes, leading `-` option injection into `git` flags — always pass `--` before user-controlled refs/paths).
  - Never pass secrets on command lines or log bearer tokens.
  - Use constant-time comparison (`crypto/subtle.ConstantTimeCompare`) for bearer tokens.
- **No `.github/workflows/` edits:** GitHub App `workflows` permission is intentionally disabled; leave workflow YAML untouched.
- **Keep tests fast and isolated:** Use `t.TempDir()` for SQLite DBs and bare git repos; never rely on network access or global filesystem state.
