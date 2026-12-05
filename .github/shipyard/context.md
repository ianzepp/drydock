# DryDock Context

- **Runtime:** Single-binary Go (`CGO_ENABLED=0`) HTTP server + pure-Go SQLite (`modernc.org/sqlite`, WAL + foreign keys) + bare git repos on disk.
- **Primary client:** Shipyard (`shipyard api`, `reconciler`, `status-pick`, `workflow-scheduler`) expecting exact GitHub REST v3 JSON field names and HTTP status codes.
- **Critical security surfaces:**
  - `git` subprocess argument injection (always use `--` and validate refs/SHAs/paths strictly).
  - Path traversal on `<owner>/<repo>` and `/contents/<path>` endpoints.
  - Constant-time bearer token auth and zero secret logging.
  - SQLite concurrency / write serialization (no silent `SQLITE_BUSY` failures or race conditions).
