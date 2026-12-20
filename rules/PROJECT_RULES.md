# Project Rules

These rules are mandatory for all HFDesk development and documentation. They apply equally to maintainers, contributors, agents, and reviewers. Changes to these rules require explicit maintainer approval.

[Configuration Rules](CONFIGURATION_RULES.md) are additionally mandatory for configuration and settings interfaces. [UI Rules](UI_RULES.md) and [UI Component Rules](UI_COMPONENT_RULES.md) are additionally mandatory for all changes affecting the web interface. The contract map in [AGENTS.md](../AGENTS.md) and the [documentation map](../CONTRIBUTING.md#documentation-map) identify the authoritative file for each topic.

## Development

1. **PR-01 — Evidence first.** Base decisions on verified requirements, current source code, primary documentation, and test results. Distinguish facts from assumptions.
2. **PR-02 — Correctness by design.** Address the root cause at the appropriate architectural layer. Choose solutions that remain correct beyond the immediate case.
3. **PR-03 — Essential simplicity.** Prefer the simplest complete, maintainable solution. Every abstraction, dependency, component, and configuration option must serve a concrete purpose; the single Go binary with embedded static assets is the default shape.
4. **PR-04 — Single responsibility and ownership.** Keep each concern at its authoritative layer. Reuse existing mechanisms and remove unnecessary duplication; the server remains authoritative for validation.
5. **PR-05 — Preserve contracts.** Maintain intended behavior, compatibility, security, and data integrity. Make intentional contract changes explicit in the owning document (`docs/API.md`, `docs/SERVICE.md`, `docs/DOCKER.md`, or `pkg/hfdownloader/doc.go`).
6. **PR-06 — Verified results.** Validate changed behavior and affected contracts. Report material limitations and distinguish completed work from verified outcomes; never claim a check that was not run.

## Documentation

7. **PR-07 — Purpose and audience.** Every document serves a defined audience and purpose. Keep the product overview (`README.md`), operational guides, technical contracts, and contribution procedures separate.
8. **PR-08 — Current and accurate.** Describe supported behavior as it exists. Verify commands, configuration, defaults, examples, and technical claims against their authoritative sources.
9. **PR-09 — One source of truth.** Define each fact or contract in its authoritative location. Reference it elsewhere instead of duplicating detailed explanations.
10. **PR-10 — Clarity and relevance.** Use concise, direct language and logical structure. Retain information that helps readers understand, decide, or act. Explain material constraints and their consequences.
11. **PR-11 — Separate behavior from history.** Describe current functionality in documentation. Keep implementation history, superseded decisions, commit reports, and release changes in their appropriate records (`CHANGELOG.md`, `docs/releases/`, `plans/`).
12. **PR-12 — Continuous consistency.** Update affected documentation with the corresponding change. Remove obsolete and redundant material while preserving meaningful contracts and operational guidance.
