# DryDock

Self-hosted, single-binary **GitHub REST v3 + bare-git forge** purpose-built for [Shipyard](https://github.com/ianzepp/shipyard) autonomous pipelines.

Set `SHIPYARD_API_URL=http://127.0.0.1:7432` and `SHIPYARD_API_TOKEN=<token>` to run purely private repositories with zero GitHub rate limits, zero external SaaS dependencies, and zero changes to Shipyard orchestration scripts.

## Goals
- **Drop-in GitHub REST v3 compatibility** for Shipyard's ~22 endpoints (issues, comments, labels, `blocked_by`/`sub_issues` dependency graph, PRs, reviews, SHA-pinned squash merge, git refs/contents, check-runs, and workflow dispatches/runs/logs).
- **Single binary (`CGO_ENABLED=0`)**: Go `net/http` + pure-Go SQLite (`modernc.org/sqlite`) + bare git repositories.
- **Native Shipyard event dispatcher**: reacts directly to label, PR, and `workflow_dispatch` events in SQLite without needing a full GitHub Actions YAML interpreter.
- **Minimal built-in web UI**: browse issues, PR diffs, reviews, check-runs, and `needs:human` escalations locally.

## Development
```bash
go vet ./...
go test -race ./...
go run ./cmd/drydock --version
```
