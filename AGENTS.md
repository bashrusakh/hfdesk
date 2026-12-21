# HFDesk agent guide

This file is the short working guide for coding agents. It is not a replacement for the source code or the detailed contracts linked below. When a summary here conflicts with an implementation or canonical reference, investigate the discrepancy and update the right source of truth.

## Working rules

- Read and follow [PROJECT_RULES.md](rules/PROJECT_RULES.md) for all work (mandatory).
- Read and follow [UI_RULES.md](rules/UI_RULES.md) and [UI_COMPONENT_RULES.md](rules/UI_COMPONENT_RULES.md) for all changes affecting the web UI (mandatory).
- Read and follow [CONFIGURATION_RULES.md](rules/CONFIGURATION_RULES.md) for all configuration and settings interface work (mandatory).

## Read the relevant contract first

| Change area | Read first |
|---|---|
| Downloader, resume, verification, cache layout, cache ownership | `pkg/hfdownloader/doc.go` |
| HTTP endpoints, request/response fields, errors, WebSockets | `docs/API.md` |
| Service registration, lifecycle, scopes, security, upgrades | `docs/SERVICE.md` |
| Container paths, identity, mounts, permissions | `docs/DOCKER.md` |
| User-facing behavior and install steps | `README.md` |
| Commit and PR conventions | `CONTRIBUTING.md` |

The downloader package documentation is the canonical detailed contract for download and cache correctness. Do not duplicate its implementation-level rules here.

## Architecture map

- CLI entry point and command parsing: `cmd/hfdesk/`.
- HTTP server, API, jobs, persistence, and WebSockets: `internal/server/`.
- Platform-neutral runtime paths: `internal/runtimepaths/`.
- Service contracts and platform supervisors: `internal/service/`.
- Windows desktop host and service UI: `internal/desktop/` and `cmd/hfdesk-desktop/`.
- Embedded frontend assets: `internal/assets/static/`.
- Hub download planning, transfer, cache, and filesystem ownership: `pkg/hfdownloader/`.
- Repository analysis and recommendations: `pkg/smartdl/`.
- Release history: `CHANGELOG.md` and `docs/releases/`.
- Design records: `plans/`. A plan is not proof that its proposed behavior is implemented.

## Build and validation

```bash
gofmt -w <changed-go-files>
go test ./...
go test ./... -race
go build -o hfdesk ./cmd/hfdesk
go run ./cmd/hfdesk
```

Run focused tests while iterating, then the full suite for cross-package changes:

- Downloader/cache: `go test ./pkg/hfdownloader`
- Server/API/jobs: `go test ./internal/server`
- Analysis: `go test ./pkg/smartdl`
- Service: `go test ./internal/service`

Server UI regression tests run the JS harnesses under `internal/server/testdata` with `bun`; they are skipped when `bun` is unavailable.

For documentation-only changes, tests are normally unnecessary; validate links, anchors, commands, and claims against the implementation. For UI changes, perform a browser smoke test when feasible. Do not claim validation that was not performed.

## Invariants to preserve

### Jobs and server state

- `JobManager` owns live mutable job state. Return independent snapshots to API, persistence, and WebSocket consumers.
- Do not hold the job-manager lock while broadcasting or calling external listeners.
- Preserve scheduler order and `max-active` semantics. Keep generation checks that prevent stale goroutines from mutating a newer job run.
- A job is successful only when requested files are present and reachable at their promised destination paths. A failed transfer, verification, publication, or link step must not become a completed job.
- Persist job state atomically where practical; preserve pause, retry, cancellation, and resume semantics.

### Downloader, cache, and filesystem

- Read `pkg/hfdownloader/doc.go` before changing download or cache behavior. It defines the canonical rules for partial files, retries, verification, snapshots, friendly views, cache ownership, and destructive operations.
- Keep path resolution inside the configured cache/local roots. Treat repository paths, route keys, and user-supplied paths as untrusted input.
- Preserve symlink-safe behavior, ownership/admission coordination, and partial-failure reporting for delete, mirror, rebuild, and cache operations.
- Required Hub tree walks must fail loudly when incomplete. Do not turn a failed or partial fetch into an empty successful result. Optional enrichment may degrade only under its documented contract.

### API and frontend

- The server is authoritative for validation; frontend checks are convenience only.
- Update `docs/API.md` when endpoint behavior, fields, errors, or event payloads change.
- Never return full Hugging Face tokens or log passwords. Keep redaction behavior intact.
- Coalesce or throttle high-frequency WebSocket progress when necessary; do not broadcast mutable job pointers.
- Preserve the embedded static-asset architecture. Do not add a frontend build system for a small UI change without a concrete need.
- UI conventions live in `rules/UI_RULES.md` and `rules/UI_COMPONENT_RULES.md`. `internal/assets/static` is hand-written source embedded with `go:embed`; there is no build step or generated frontend bundle.

### Repository analysis

- `pkg/smartdl` classifies repository contents; it must not start downloads.
- Preserve the distinction between required tree data and optional enrichment. A required tree fetch that times out or fails must not produce a silently partial analysis.
- Keep warnings stable and actionable; update their API documentation and tests when their semantics change.

### Service and network security

- The platform supervisor owns service lifecycle. HFDesk remains a foreground process; do not add self-daemonization, PID files, shell wrappers, or a second lifecycle manager.
- Service mode is headless and binds loopback by default. A non-loopback bind is explicit.
- HFDesk has no built-in HTTP authentication. Do not imply that a reverse proxy protects a backend port that remains directly reachable.
- Credentials do not belong in service registrations, command lines, or supervisor environment blocks. They belong in the instance-owned configuration.
- Uninstall removes the service registration only; it must not delete user models, cache, config, jobs, history, or logs.
- Keep OS-specific supervisor behavior inside `internal/service`; shared service semantics belong in the platform-neutral layer.

## Regression prevention

- API route or field change: update `docs/API.md`, the embedded UI client that consumes it, and the API tests together.
- Downloader or cache behavior: read or update `pkg/hfdownloader/doc.go`, extend the cache tests, and verify real files on disk, not only the API response.
- Job state or persistence: check WebSocket consumers, pause/resume/retry, and atomic persistence.
- Service supervisor behavior: update `docs/SERVICE.md` and run the platform service tests.
- Container paths, mounts, or identity: update `docs/DOCKER.md` and exercise the Docker entrypoint smoke test.
- UI change: run HFDesk and browser-smoke-test the affected flow. An API change the UI consumes: update the embedded UI client and `docs/API.md` together, and keep the embedded static-asset architecture.
- CLI option: update `README.md` and the relevant docs.

## Change discipline

- Inspect neighboring code and tests before introducing a new pattern.
- Prefer the smallest correct change. Preserve unrelated user changes.
- Avoid new dependencies unless they are needed and justified.
- Add a regression test for a reproduced bug or changed contract whenever practical.
- Update the relevant reference documentation and changelog for user-visible behavior changes.
- `AGENTS.md` and `CONTRIBUTING.md` are guidance, not the tree. When structure, commands, architecture, tests, or contribution rules change, update the relevant Markdown in the same PR.
- Do not duplicate the canonical contracts (`docs/API.md`, `docs/SERVICE.md`, `docs/DOCKER.md`, `pkg/hfdownloader/doc.go`); link them, and change the owner document instead.
- Never commit tokens, passwords, private config, model/cache data, or generated binaries.
- Follow `CONTRIBUTING.md` for commit and PR titles, validation reports, and review expectations.
