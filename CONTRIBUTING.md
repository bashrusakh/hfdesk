# Contributing to HFDesk

Thanks for helping improve HFDesk. Keep changes focused, preserve existing behavior unless a change is intentional, and include evidence for behavior changes.

## Project context

Repository: `bashrusakh/hfdesk` (Go module `github.com/bashrusakh/hfdesk`) - default branch: `main`.

HFDesk is a self-hosted web dashboard for finding, analyzing, downloading, and managing Hugging Face models and datasets, shipped as a single Go binary with the web UI embedded.

Follow [rules/PROJECT_RULES.md](rules/PROJECT_RULES.md) for all contributions, [rules/UI_RULES.md](rules/UI_RULES.md) and [rules/UI_COMPONENT_RULES.md](rules/UI_COMPONENT_RULES.md) for changes affecting the web UI, and [rules/CONFIGURATION_RULES.md](rules/CONFIGURATION_RULES.md) for configuration and settings interface changes. Compliance is mandatory.

## Development setup

HFDesk builds with the Go version declared in [`go.mod`](go.mod) (currently 1.27.5); CI reads the version from that file.

```bash
git clone https://github.com/bashrusakh/hfdesk
cd hfdesk
go run ./cmd/hfdesk
```

Useful checks:

```bash
gofmt -w <changed-go-files>
go vet ./...
go test ./...
go test ./... -race
go build ./...
go build -o hfdesk ./cmd/hfdesk
```

Run the full test suite before opening a pull request. The race run is especially important when changing shared state, job scheduling, cancellation, or WebSocket delivery. For a focused change, run the relevant package tests during development:

| Area | Targeted tests |
|---|---|
| Downloader and cache | `go test ./pkg/hfdownloader` |
| HTTP API, jobs, persistence | `go test ./internal/server` |
| Repository analysis | `go test ./pkg/smartdl` |
| Service lifecycle | `go test ./internal/service` |

Server UI regression harnesses in `internal/server/testdata` run with `bun` and are skipped when `bun` is unavailable.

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

## Branch model

`main` is the protected default branch. Current protection requires the `Go checks` status check and an up-to-date branch before merging, requires resolved review conversations and a linear history, and blocks force-pushes and branch deletion. There is no required approving review, and administrator enforcement is off.

The repository enables squash, merge and rebase merges, but the required linear history means a merge commit cannot land on `main`: use squash or rebase. Merged branches are not deleted automatically. Prefer squash for a focused change unless the history is deliberately kept.

## Workflow

```bash
git switch main
git pull --ff-only
git switch -c docs/short-description
# edit, validate, commit
git push -u origin docs/short-description
gh pr create --fill
# after the required checks pass:
gh pr merge --squash
```

Merge only after the required checks pass. Branch prefixes are a loose convention, not an enforced rule: `feature/` new functionality, `fix/` bug fix, `chore/` tooling, dependencies, CI, or refactor without behavior change, `docs/` documentation only.

## Commit messages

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

Use a concise scope such as `server`, `downloader`, `smartdl`, `ui`, `cmd`, `workflow`, `tests`, or `docs`. Keep the summary imperative and specific. Write in English only, keep the scope lowercase, end the summary without a trailing period, and keep one logical change per commit.

## Pull requests

Open pull requests against `main` and follow the repository's [pull request template](.github/PULL_REQUEST_TEMPLATE.md). PR titles follow the same `<scope>: <imperative summary>` convention as commit messages.

A useful pull request includes:

- what changed and why;
- tests and manual checks actually performed;
- user-visible changes, migration needs, and possible regressions;
- screenshots or a short reproduction path for UI changes, as required by [UI rules](rules/UI_RULES.md);

Do not state that a test passed unless it was run. Call out tests that could not be run and explain why. Do not mark a pull request ready for review while checks are unknown, pending, or failing. When an AI assistant contributed, add a co-author trailer such as `Co-Authored-By: opencode` when appropriate.

## Before submitting

- Check `git status` and review the full diff; include only intended files.
- Run the narrowest relevant checks from repository evidence: the affected package tests, `go vet`, or a browser smoke test for UI changes.
- If a check cannot run, report the exact command and the exact error instead of omitting it.

## Code style

- Keep changes focused; prefer clear, simple code over clever code; avoid unrelated refactors.
- Do not silently change behavior outside the task scope; reuse existing project style and architecture.
- Do not introduce new dependencies, frameworks, tooling, generated files, or large artifacts unless the change explicitly requires it.
- Do not commit secrets, tokens, credentials, local-only config, logs, cache files, benchmark outputs, or generated runtime artifacts unless explicitly required.

### Go

- Run `gofmt` and `go vet ./...`.
- Handle errors and wrap them with context (`fmt.Errorf("...: %w", err)`) instead of discarding them.
- Keep changes small and focused, and reuse existing package patterns.
- Add a dependency only when it is needed and justified.

### Documentation

- Keep documentation short and accurate, and link the canonical contract instead of copying it.

## UI conventions

The UI is plain HTML/CSS/JS embedded in the binary. All UI requirements, including component, accessibility, and acceptance rules, live in [rules/UI_RULES.md](rules/UI_RULES.md) and [rules/UI_COMPONENT_RULES.md](rules/UI_COMPONENT_RULES.md); configuration and settings interfaces also follow [rules/CONFIGURATION_RULES.md](rules/CONFIGURATION_RULES.md). The embedded-asset architecture is described in `internal/assets/embed.go` and [AGENTS.md](AGENTS.md).

## Triage labels

Labels are triage metadata, not a correctness determination or merge approval. Apply exactly one type label when opening an issue or pull request, subject to available labels:

- `bug` - something is broken or behaves incorrectly.
- `enhancement` - new functionality or a feature request.
- `documentation` - documentation-only change or doc issue.
- `question` - a usage or support question.
- `refactor` - internal change with no behavior change.
- `ci` - CI, build, or tooling change.

Automation-managed labels (do not apply by hand): `needs-info` and `duplicate`. `confirmed` is human/verification-owned: only maintainers or authorized triagers apply it, after reproduction or validation. `priority-*` and `codex-*` labels (such as `codex-review` and `codex-fixing`) are maintainer-owned, as are `approved-for-fix` and `ready-for-human-review`.

[.github/triage-policy.md](.github/triage-policy.md) governs the automation, and [.github/labels.yml](.github/labels.yml) lists the label set.

## Issues

Before opening an issue:

- Search existing issues and verify the problem against the current code or release first.
- Describe facts; if a root cause is only suspected, label it as a hypothesis instead of stating it as fact.
- Include reproduction steps, expected and actual behavior, your environment (OS, HFDesk version, install mode), and the relevant logs or evidence.

## Documentation map

Keep one source of truth per topic, and cross-link it instead of copying it:

| Topic | File |
|---|---|
| Install, quick start, user-facing overview | `README.md` |
| HTTP and WebSocket contracts | `docs/API.md` |
| Background service behavior | `docs/SERVICE.md` |
| Docker paths and permissions | `docs/DOCKER.md` |
| Downloader and cache correctness | `pkg/hfdownloader/doc.go` |
| Agent working guide and invariants | `AGENTS.md` |
| Project-wide development and documentation rules | [rules/PROJECT_RULES.md](rules/PROJECT_RULES.md) |
| UI rules and UI component standard | [rules/UI_RULES.md](rules/UI_RULES.md), [rules/UI_COMPONENT_RULES.md](rules/UI_COMPONENT_RULES.md) |
| Configuration and settings rules | [rules/CONFIGURATION_RULES.md](rules/CONFIGURATION_RULES.md) |
| Triage labels, PR flow and contribution rules | `CONTRIBUTING.md` |
| User-visible release history | `CHANGELOG.md` and `docs/releases/` |

Update the relevant reference when a public API, CLI option, persistent format, or operational behavior changes. Keep the README as an overview; do not copy the full API or service contract into it, and do not duplicate a canonical contract in another file.

## Documentation maintenance

Project structure changes over time: `AGENTS.md` and `CONTRIBUTING.md` are guidance, not a replacement for checking the actual tree. When structure, commands, architecture, test flow, contribution rules, release flow, or entry points change, update the relevant Markdown file in the same PR; keep updates small and do not duplicate the canonical contract.

## Releases

Release notes must be meaningful and derived from actual changes:

- Before publishing, review the commits, merged PRs, and linked issues since the previous tag; long-form notes live in `docs/releases/` and the summary in `CHANGELOG.md`.
- Do not invent features, fixes, impact, or breaking changes. Call out user-visible, breaking, migration, compatibility, security, and data-format changes when relevant.
- Auto-generated release notes are a draft: review and complete them before publishing.
- Before marking release work as done, verify the GitHub Release page has the correct tag, title, body, and assets.

## Repository hygiene and security

Never commit Hugging Face tokens, passwords, private configuration, downloaded models, cache contents, generated binaries, or local test data. Redact credentials from logs and fixtures. Avoid new dependencies unless they are necessary and justified.

## License and attribution

HFDesk is licensed under the [Apache License 2.0](LICENSE).

When you add files derived from upstream sources:

- Keep the upstream copyright header at the top of the file.
- Append your modification line below it; do not replace the original header.
- For new original files, add your own copyright and license header.
