# Contributing to HFDesk

Thanks for helping improve HFDesk. Keep changes focused, preserve existing behavior unless a change is intentional, and include evidence for behavior changes.

## Development setup

HFDesk uses Go 1.26 or newer.

```bash
git clone https://github.com/bashrusakh/hfdesk
cd hfdesk
go run ./cmd/hfdesk
```

Useful checks:

```bash
gofmt -w <changed-go-files>
go test ./...
go test ./... -race
go build -o hfdesk ./cmd/hfdesk
```

Run the full test suite before opening a pull request. The race run is especially important when changing shared state, job scheduling, cancellation, or WebSocket delivery. For a focused change, run the relevant package tests during development:

| Area | Targeted tests |
|---|---|
| Downloader and cache | `go test ./pkg/hfdownloader` |
| HTTP API, jobs, persistence | `go test ./internal/server` |
| Repository analysis | `go test ./pkg/smartdl` |
| Service lifecycle | `go test ./internal/service` |

For UI changes, run HFDesk and exercise the affected flow in a browser. For downloads, test a representative repository and verify the resulting files and cache paths, not only the API response.

## CI and container builds

Linux, Windows and macOS Go checks run independently; the PR Docker entrypoint
build waits for all three platform checks. Development Windows artifacts are built
only on pushes changing binary inputs (or on manual dispatch).

Docker releases build and smoke-test AMD64 and ARM64 images on native runners
before promoting a multi-platform manifest from the two tested digests.
Platform-specific registry caches are shared for reading; only main or
version-tag builds write them. PR builds keep their Actions cache.

The `CI gate` includes applicable beta/RPM validation. Stable `vMAJOR.MINOR.PATCH`
release tags must point to main history; beta tags may point to a feature branch
whose release/CI contract matches the current main content. Do not tag an old workflow
revision. The tag release prepares and checks all artifacts before publication;
manual Docker publication is not supported. Only the highest published stable release in each
version series can advance its moving Docker alias; beta tags never update `latest`.
Retry the failed publication job using the original artifacts: published assets
and exact image tags are verified, never overwritten. The exact image is
published before the GitHub release; moving aliases advance afterwards.
Successful main pushes refresh a changed host Go compiler cache at most daily
per dependency/toolchain identity; warm PR caches are not refreshed just for code changes.

## Branches and commits

Use a focused branch for each change. Suggested prefixes are `feature/`, `fix/`, `chore/`, and `docs/`; they are conventions, not a required branch-protection rule.

Commit and pull-request titles use:

```text
<scope>: <imperative summary>
```

Examples:

```text
downloader: preserve partial files after retry
server: validate cache deletion ownership
ui: explain an unavailable model artifact
docs: clarify service installation
```

Use a concise scope such as `server`, `downloader`, `smartdl`, `ui`, `cmd`, `workflow`, `tests`, or `docs`. Keep the summary imperative and specific.

## Pull requests

A useful pull request includes:

- what changed and why;
- tests and manual checks actually performed;
- user-visible changes, migration needs, and possible regressions;
- screenshots or a short reproduction path for UI changes.

Do not state that a test passed unless it was run. Call out tests that could not be run and explain why. Follow the repository's [pull request template](.github/PULL_REQUEST_TEMPLATE.md).

## Documentation map

Keep the source of truth for each topic in one place:

| Topic | File |
|---|---|
| Install, quick start, user-facing overview | `README.md` |
| HTTP and WebSocket contracts | `docs/API.md` |
| Background service behavior | `docs/SERVICE.md` |
| Docker paths and permissions | `docs/DOCKER.md` |
| Downloader and cache correctness | `pkg/hfdownloader/doc.go` |
| User-visible release history | `CHANGELOG.md` and `docs/releases/` |

Update the relevant reference when a public API, CLI option, persistent format, or operational behavior changes. Keep the README as an overview; do not copy the full API or service contract into it.

## Repository hygiene and security

Never commit Hugging Face tokens, passwords, private configuration, downloaded models, cache contents, generated binaries, or local test data. Redact credentials from logs and fixtures. Avoid new dependencies unless they are necessary and justified.

The project is licensed under the [Apache License 2.0](LICENSE).
