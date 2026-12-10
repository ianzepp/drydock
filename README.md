# DryDock

Self-hosted, single-binary **GitHub REST v3 + bare-git forge** purpose-built for [Shipyard](https://github.com/ianzepp/shipyard) autonomous pipelines.

Set `SHIPYARD_API_URL=http://127.0.0.1:7432` and `SHIPYARD_API_TOKEN=<token>` to run purely private repositories with zero GitHub rate limits, zero external SaaS dependencies, and zero changes to Shipyard orchestration scripts.

## Goals
- **Drop-in GitHub REST v3 compatibility** for Shipyard's ~22 endpoints (issues, comments, labels, `blocked_by`/`sub_issues` dependency graph, PRs, reviews, SHA-pinned squash merge, git refs/contents, check-runs, and workflow dispatches/runs/logs).
- **Single binary (`CGO_ENABLED=0`)**: Go `net/http` + pure-Go SQLite (`modernc.org/sqlite`) + bare git repositories.
- **Native Shipyard event dispatcher**: reacts directly to label, PR, and `workflow_dispatch` events in SQLite without needing a full GitHub Actions YAML interpreter.
- **GitHub-style web UI**: browse repositories, code, issues, pull requests, checks and workflow runs at the same paths GitHub uses, and comment, close, edit and label without leaving the browser.

## Web UI

The browser interface is served at GitHub's own paths, so every `html_url` the API returns opens the matching page. Swapping `github.com` for the DryDock host in a URL works too:

| Page | Path |
|---|---|
| Dashboard (repositories, `needs:human` escalations, recent activity) | `/` |
| Owner | `/{owner}` |
| Code browser and README | `/{owner}/{repo}`, `/{owner}/{repo}/tree/{ref}/{path}`, `/{owner}/{repo}/blob/{ref}/{path}` |
| Issues | `/{owner}/{repo}/issues`, `/{owner}/{repo}/issues/{n}`, `/{owner}/{repo}/issues/new` |
| Pull requests | `/{owner}/{repo}/pulls`, `/{owner}/{repo}/pull/{n}`, `.../pull/{n}/checks`, `.../pull/{n}/files` |
| Labels | `/{owner}/{repo}/labels` |
| Actions | `/{owner}/{repo}/actions`, `/{owner}/{repo}/actions/runs/{id}` |

Issue and pull request lists take GitHub's filter syntax: `is:open`, `is:closed`, `is:merged`, `label:"needs:human"`, `-label:x`, `no:label`, `author:login`, `assignee:login`, `no:assignee`, `sort:updated-desc`, plus free text. Old `/ui/...` links redirect to the new paths.

Bodies and comments render as GitHub-flavored Markdown with raw HTML removed, and `#123` links to the issue or pull request.

**Signing in.** The browser asks for credentials: enter any username and the API token as the password. Signed-in users can create issues, comment, close and reopen, edit titles, bodies and comments, apply labels, and manage repository labels. Each change goes through the same REST handlers Shipyard calls, so a label applied in the browser fires the same workflow as one applied by an agent. Forms carry a CSRF token and are refused from other origins.

With `--ui-no-auth`, browsers on `127.0.0.1` can read the UI without credentials. That access is read-only. Use **Sign in** in the header to make changes.

## Development
```bash
go vet ./...
go test -race ./...
go run ./cmd/drydock --version
```
