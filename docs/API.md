# HFDesk API

HFDesk exposes a local JSON API under `/api`; the web UI uses it directly. All endpoints are under `/api` and use JSON unless an endpoint says otherwise.

## Contents

- [Error format](#error-format)
- [Health](#health)
- [Runtime and logs](#runtime-and-logs)
- [Search](#search)
- [Analyze](#analyze)
- [Community](#community)
- [README](#readme)
- [Plan](#plan)
- [Download](#download)
- [Jobs](#jobs)
- [Settings](#settings)
- [Cache](#cache)
- [Mirror](#mirror)
- [History and disk](#history-and-disk)
- [WebSocket](#websocket)

## Error format

Errors use a legacy flat message plus a structured detail object:

```json
{
  "ok": false,
  "error": "Invalid request body",
  "details": "unexpected EOF",
  "error_detail": { "code": "bad_request", "message": "Invalid request body", "details": "unexpected EOF" }
}
```

| Status | Used for |
|---|---|
| `400` | Invalid parameters, repository names, selections, ranges, or request bodies. |
| `401` / `403` | Upstream authorization errors passed through by Community; `403` also covers gated repositories, runtime local-only checks, and WebSocket origin rejection. |
| `404` | Missing jobs, cache entries, log files, runtime host actions, or mirror targets. |
| `409` | Busy, stale, unsafe, or ineligible cache/mirror operations. |
| `500` | Local filesystem or server-side operation failure. |
| `502` | Community network failure, unexpected upstream status, or malformed upstream JSON. |
| `503` | Settings updates after the graceful-shutdown settings seal. |
| `207` | Partially completed cache deletion. |

## Health

```http
GET /api/health
```

```json
{"status":"ok","version":"1.3.0","time":"2026-10-19T00:00:00Z","endpoint":"https://huggingface.co"}
```

| Field | Meaning |
|---|---|
| `status` | `ok`. |
| `version` | Running build version. |
| `time` | Current server time. |
| `endpoint` | Effective Hugging Face endpoint. It defaults to `https://huggingface.co`, never ends with `/`, and preserves a configured path prefix. |

## Runtime and logs

```http
GET  /api/runtime
GET  /api/runtime/logs?after=<cursor>&level=<level>&limit=<n>
GET  /api/runtime/logs/stream?after=<cursor>&level=<level>
POST /api/runtime/open-logs
POST /api/runtime/open-ui
POST /api/runtime/install-service
```

Every runtime endpoint is local-only: the request is rejected with `403` unless the peer is a loopback address (`127.0.0.0/8` or `::1`), any `Origin` is absent or names a loopback address/`localhost`, and the `Host` host part is a loopback address or exactly `localhost`. A forwarded `X-Forwarded-For` is ignored. The `Host` match is exact; IPv6 literals may be bracketed with or without a port. Requests to these endpoints are logged at `debug`, not `info`.

`GET /api/runtime` returns:

| Field | Meaning |
|---|---|
| `version`, `status` | Build version and `ok`. |
| `url`, `address` | Browser-safe URL and effective bound address; empty before binding. |
| `activeJobs` | `{running, queued}` counts. |
| `runId` | Stable random identifier for this server process; changes on restart. |
| `logCursor`, `logFile` | Newest log sequence number and rotating log path; the path may be empty. |

`service` is the classified service view. `class` is `absent`, `present`, or `unknown`; `label` and `tone` describe the status line; `actions` carries one `{visible, enabled}` pair per `install`, `start`, `stop`, `update`, `delete`, and `open`. Hidden actions are never enabled. A transition greys lifecycle actions, a broken registration hides `start`, and `unknown` offers nothing. Raw `serviceState` values are `not-installed`, `running`, `stopped`, `starting`, `stopping`, `failed`, `broken`, `masked`, `masked-runtime`, or `unknown`; unreadable state is never reported as `not-installed`.

`serviceState` is kept for compatibility; new clients use `service`.

`GET /api/runtime/logs` returns `{records, cursor, truncated}`. Each record has `seq`, `time`, `level`, `component`, `message`, and `attrs`.

| Parameter | Meaning |
|---|---|
| `after` | Return records with a higher sequence number; default `0` returns the retained history. |
| `level` | Minimum severity: `debug`, `info`, `warn`, `error`; absent or `all` returns all. Unknown values return `400`. |
| `limit` | Page size; default `200`, maximum `1000`; larger values clamp. Invalid values return `400`. |

`cursor` is the last consumed sequence number. With a level filter it may name a filtered record; a page that consumed nothing keeps the client cursor. `truncated` is true when the requested window is no longer covered, or the cursor is ahead of the current run; the client must start over. A cursor exactly at the newest record is not truncated.

`GET /api/runtime/logs/stream` is an SSE stream (`Content-Type: text/event-stream`, `Cache-Control: no-cache`). It replays records after `after`, then sends live records. Events are `log` (a record payload), `dropped` (`{"dropped": N, "cursor": C}` when the client falls behind), and `gap` (`{"dropped": 0, "cursor": C}` when the window is gone or the cursor is ahead). The stream accepts `after` and `level`, but no `limit`: a request carrying `limit` returns `400`. Replay is bounded by the in-memory ring; the log file is never read. Keep-alive comments are sent while idle, and the stream ends when the client goes away.

| Endpoint | Behavior |
|---|---|
| `POST /api/runtime/open-logs` | Opens the active log file's folder; no path parameter. Returns `{ok, path}`, `404` when no log file is written, `500` when the OS fails. |
| `POST /api/runtime/open-ui` | Opens the running server URL in the default browser; no parameters. Returns `404` when not bound, `500` when the OS fails. |
| `POST /api/runtime/install-service` | Dispatches the host's service installation flow; no parameters. Returns `{ok}` as soon as the action is dispatched, `404` when the host has no install action. The host's single-action guard refuses a second installation. |

## Search

```http
GET /api/search?q=Qwen%20GGUF&sort=downloads&limit=40&filter=gguf
GET /api/search?datasets=true&q=fineweb
```

Searches Hugging Face models or datasets through the configured endpoint and proxy. `q`, `sort`, `limit`, and `filter` query the selected namespace; `datasets=true` selects the dataset namespace.

## Analyze

```http
GET /api/analyze/{owner}/{repo}?revision=main
GET /api/analyze/{owner}/{repo}?revision=main&type=model
GET /api/analyze/{owner}/{repo}?revision=main&type=dataset
GET /api/analyze/{owner}/{repo}?revision=main&dataset=true
GET /api/analyze/{owner}/{repo}?revision=main&dataset=false
GET /api/analyze/{owner}/{repo}?revision=main&analyzer=2
GET /api/analyze/{owner}/{repo}?revision=main&analyzer=2&artifacts=variant,format
```

Without `type` or `dataset`, analysis auto-detects the namespace (model first, then dataset). A name that exists as both returns HTTP 200 with a selection request:

```json
{"needsSelection": true, "repo": "owner/name", "message": "...", "options": ["model", "dataset"]}
```

`type` is the explicit selector and takes precedence over the legacy `dataset` parameter. `model` probes only the model namespace; `dataset` probes only the dataset namespace. Values are exact; an unknown, repeated, or case-mismatched value returns `400 Invalid repository type`. `type=model&dataset=true` is contradictory and returns `400`; `type=dataset&dataset=true` is consistent. When `type` is present, `dataset=false` does not override it. Without `type`, `dataset=true` forces dataset analysis, while `dataset=false`, other present values, and empty values keep auto-detection.

`analyzer` selects the GGUF analysis pipeline for model analysis: `1` (the default when the parameter is absent) keeps the existing analyzer, and `2` opts into the structural analyzer. Values are exact; an unknown, repeated, or case-mismatched value returns `400 Invalid analyzer`. It applies to GGUF model analysis only: dataset analysis ignores it and returns its usual result, and non-GGUF repositories return the same analysis for both values. With `analyzer=2`, an unrecognized quantization token keeps a structured label (for example `NVFP4` or `Q5_0_XL`) instead of an `Unknown` row, a quantization row's `files` list names one canonical representative path per unique shard, copies merge into one artifact only when every file in both sets carries an equal SHA256 (copies without a digest stay separate rows, as in Analyzer 1), single-file and split forms of one quantization are separate rows, and split shards in one directory group into one row. Analyzer 2 changes only structural GGUF analysis and does not add `variant` or `format` rows by default.

`artifacts` opts Analyzer 2 GGUF model analysis into non-quantization selectable rows. Accepted values are exact comma-separated lowercase tokens from `variant` and `format`: `variant`, `format`, `variant,format`, or `format,variant`; omit it for no extra rows. Values are validated on every request: an empty value or segment, unknown or duplicate token, case mismatch, or repeated `artifacts` parameter returns `400 Invalid artifacts` with the accepted values in the detail. A valid value is accepted but ignored for Analyzer 1, dataset analysis, and non-GGUF repositories. `artifacts=variant` adds LoRA/adapter and draft GGUFs as `variant` rows, `artifacts=format` adds weight-like non-GGUF files as `format` rows, and both values add both row categories.

When cross-directory SHA256-equal copies collapse into one Analyzer 2 row, `files` remains the canonical representative set (sorted repository-relative paths), and `alternate_files` lists every other complete candidate set as a sorted path slice in deterministic order. `alternate_files` is omitted when only one set exists or no digest merge occurred, is present on both `gguf.quantizations[]` and `selectable_items[]`, and is always absent from Analyzer 1 rows. Clients and cache checks may treat any complete set in `alternate_files` as present alongside `files`; parts and size count the canonical set once.

| Response field | Meaning |
|---|---|
| `repo`, `is_dataset`, `type` | Repository identity and selected namespace/format. |
| `files` | Repository file list. |
| `selectable_items` | Download choices; each row has `id`, `label`, `filter_value`, `recommended`, and `files`; Analyzer 2 mirror rows may also have `alternate_files`. Exact artifact rows use repository-relative paths. |
| `recommended_filters` | Exact recommended filters. |
| `recommended_download` | Ready-to-send `POST /api/download` body. |
| `analysis_warnings` | Optional bounded non-fatal diagnostics. |
| `quantized` | Optional quantization projection. |
| `gguf.hub_task` | Optional Hub task resolved for download routing: the declared `pipeline_tag` as-is, otherwise the first recognized task tag, lowercased. Omitted when no task is known. |
| `gguf.quantizations[]` | GGUF quantization rows; each has canonical `files` and, for collapsed mirrored copies, `alternate_files`. |
| `diffusers.components` | Diffusers component rows and their chosen weight files. |

`recommended_download` is a ready-to-send `POST /api/download` body. GGUF recommendations use exact `selectable_items[].files` paths with `exactMatch: true` (root-level paths prefixed `./`, nested paths unchanged). Dataset recommendations use the group's `filter_value` with `exactMatch: true`. Diffusers component rows with a chosen weight set use exact files; weightless components keep their folder filter. Other model recommendations keep their existing filter values and leave `exactMatch` unset.

Exactly one auto-recommendable non-MTP GGUF artifact is recommended: the first `Q4_K_M`/`UD_Q4_K_M` in analyzer order, otherwise the first quality>=4 artifact under 10 GiB. Under Analyzer 2, custom-runtime packings (including qualified `PTQ*`/`PQ*` chains) and labels without a strong quantization-family anchor are never auto-recommended; Analyzer 1 keeps its existing exact-name behavior for `PTQ1_0`/`PQ2_0`. Non-recommendable artifacts stay listed as explicit choices, and `recommended_download` is omitted when no artifact qualifies. When `availableRamBytes > 0`, the pick is restricted to auto-recommendable artifacts whose estimated RAM fits; the same rules run over fitting artifacts, then quality/size ordering, and the smallest-RAM auto-recommendable artifact is the fallback. Unset (`0`/absent) preserves the original recommendation.

An upstream `mmproj` companion has `upstream_repo` and upstream-relative `files`; it is omitted from `recommended_filters`/`recommended_download` and must be downloaded through its own `selectable_items[]` row. If every recommendation is upstream, `recommended_download` is omitted.

### EXL2/EXL3 branch variants

For model refs shaped like EXL bitrate branches (`4.00bpw`, `SC_6.00bpw_H6_V6`, `4_25`, `exl/4_25`), analysis exposes each branch as a selectable item. Visibility depends only on real branch refs, never main-tree content, and branch rows stay downloadable even when main carries a recognized payload. A recommended branch body is:

```json
{"repo": "owner/name", "revision": "4.00bpw", "branchVariant": true}
```

| Branch field | Meaning |
|---|---|
| `revision` | Branch to download. |
| `branch_variant` | Distinguishes the row from an ordinary revision-backed selection. |
| `method` | Best-effort EXL2/EXL3 discovery; omitted when no EXL evidence exists. |
| `bits_per_weight`, `head_bits` | Branch metadata when available. |
| `recommended` | Set only when main carries no recognized model payload. |

Branch-variant downloads never write the shared friendly view; their blobs and per-commit snapshots are isolated. An ordinary revision download of the same branch keeps ordinary revision behavior.

### Analysis warnings

`analysis_warnings` is omitted when empty; otherwise each entry has:

| Warning field | Meaning |
|---|---|
| `code` | `both_namespace_detection_degraded`: the post-analysis dataset-namespace existence probe failed, so HFDesk did not establish whether the same repository also exists as a dataset. Treat that second namespace as unknown, not absent. |
| `message` | Underlying failure text, including actionable timeout text. |
| `causes` | Stable reason codes: `probe_timeout`, `probe_unavailable`. |
| `retryable` | Repeating the same request may complete the optional work. |

Warnings never change the analysis result.

### Gated repositories

When Hugging Face reports `X-Error-Code: GatedRepo`, analysis returns `403` with the standard error body plus:

| Gated field | Meaning |
|---|---|
| `gated` | `true`. |
| `repo`, `repo_type` | Repository and `model`/`dataset` namespace. |
| `accept_url` | Repository page on the configured endpoint where access can be accepted or requested. |
| `has_token` | Whether a token is configured; the token itself is never returned. |

With a token, the guidance says the token lacks access. The backend probes `/api/{models|datasets}/{repo}/auth-check`; a mirror `404`, transient failure, network error, or non-gated answer falls back to normal tree/metadata analysis.

### Selection semantics

Model filtered selection keeps every non-LFS file as a companion, including tokenizer assets and files outside the selected directory; unmatched LFS files stay excluded and explicit excludes win. GGUF-only selection is the exception: it keeps matching GGUF/mmproj files and directly matched files such as a matching README, with no automatic config/tokenizer fallback. Positive evidence of another model payload selects ordinary mixed-format behavior.

Exact filters support `./model-Q4_0.gguf` for a root-level path; nested files use their full repository-relative path. Without `exactMatch: true`, filters keep legacy substring behavior. `filter_value` is a legacy token, not a unique artifact identity when labels collide.

Diffusers component rows with weights carry the best eligible weight set: complete shard families only, fp16 safetensors over default safetensors over `.bin`, plain naming over precision-marked twins, and lexicographic tie-breaks. Conversions never join. A component with no eligible set keeps weightless folder behavior. The same chosen set appears as `diffusers.components[].files`.

Dataset analysis groups conventional split paths/names and `data/<group>/` paths. Send a group's `filter_value` with `exactMatch: true` to `/api/plan` or `/api/download`; a recognized group label is a membership selector, not a literal path term. Literal files/directories remain selectable through explicit forms such as `./train.csv`, `train/`, `train.csv`, or an extension filter. Ambiguous files fail planning with `ambiguous_selection`: `POST /api/plan` returns `400`; a real download reports a failed job; `dryRun: true` returns the planning `400`. Excluding the ambiguous file resolves it. A README-only filter does not activate GGUF-only mode.

A dataset config row is emitted per detected config: `files` rolls up member files, `label` lists its splits (for example `cc100 (train+test)`), `size_human` is the rolled-up size, and `id`/`filter_value` are the directory selector (`cc100/` or `data/cc100/`). A mixed layout falls back to the bare `cc100/` selector. Exactly one config or split row is recommended: the unique config holding the train split, otherwise the `train` split.

Quantized models expose `quantized` for a repository with a root
`quantization_config.json` (including quantization-only repositories with no
root architecture config) or a nested `quantization_config` object in
`config.json`.

| Quantized field | Meaning |
|---|---|
| `method`, `method_description` | Literal quant method and its description. |
| `bits` | Declared width when uniform and exactly representable; otherwise `0`. It is model-wide only when `excluded_modules` is absent or empty. Fractional or out-of-range declarations stay in `metadata`, not rounded. |
| `bits_per_weight` | EXL2 effective precision, copied from the config; nominal `bits` is never presented as it. |
| `head_bits`, `expert_bits_min`, `expert_bits_max` | Declared head/expert widths. |
| `mixed_precision` | True only for observed conflicting widths; exclusions alone are not mixed. |
| `excluded_modules` | Modules excluded from quantization; when present, `bits` is not model-wide. |
| `backends` | Optional backend list; unknown methods keep their name with an empty `method_description` and no `backends`. |
| `metadata`, `config_partial` | Literal config metadata; an oversized-config cut carries `"__partial__": true`; `config_partial` is true when the config exceeded the 10 MiB bound and `bits` stays `0`. |

## Community

```http
GET /api/community/{owner}/{repo}
GET /api/community/{owner}/{repo}?dataset=true&page=0&type=all&status=all
GET /api/community/{owner}/{repo}?num=2
```

Proxies Hugging Face Discussions and Pull Requests read-only through the configured endpoint, proxy, and token. The token is added server-side. Both model and dataset repositories are supported, including gated/private ones when credentials allow.

| Parameter | Meaning |
|---|---|
| `dataset` | `true` selects the dataset API; case-insensitive, default `false`. |
| `num` | Return that thread instead of the list page; positive integer. |
| `page` | List page; non-negative, default `0`. |
| `type` | `all`, `discussion`, or `pull_request`; default `all`. |
| `status` | `all`, `open`, or `closed`; default `all`. |

`page`, `type`, and `status` apply only to list responses.

| List / discussion field | Meaning |
|---|---|
| `repo`, `is_dataset`, `page`, `count`, `start`, `has_more` | List identity and pagination; `has_more` is `start + len(discussions) < count`. |
| `discussions[]` | Rows with `num`, `title`, `author`, `status`, `is_pull_request`, `created_at`, `num_comments`, and `pinned`. |
| `author` | A missing/deleted upstream author becomes `"deleted"`. |
| `status` | PR status may be `draft`, `open`, `closed`, or `merged`. |

| Thread field | Meaning |
|---|---|
| `repo`, `is_dataset`, `num`, `title`, `author`, `status`, `is_pull_request`, `created_at` | Thread identity and state. |
| `events[]` | Ordered upstream events; each has `id`, `type`, `author`, `created_at`, plus the comment fields below. |
| `body_html`, `edited`, `hidden` | Sanitized comment content and flags. |
| `summary` | Human-readable summary for non-comment events. |

Comment HTML is rendered through the README Markdown/URL pipeline, sanitized, and stripped of `id`/`name` attributes. Upstream `400`, `401`, `403`, `404`, and `429` keep their status; network failures, other upstream statuses, and malformed JSON return `502`.

## README

```http
GET /api/readme/{owner}/{repo}?revision=main&dataset=false
```

Returns the repository README for a revision. `revision` defaults to `main`; `dataset=true` selects the dataset namespace.

| Field | Meaning |
|---|---|
| `repo`, `revision`, `path` | Repository, revision, and README path. |
| `markdown` | Raw Markdown, retained for compatibility. |
| `baseRawURL`, `baseBlobURL` | URL bases for images and relative links. |
| `html` | Sanitized, URL-rewritten README HTML. |

`html` is present on every success, even as an empty string when sanitization removed everything. The bundled client renders only `html` and treats a successful response without a string `html` as a contract error. `markdown`, `baseRawURL`, and `baseBlobURL` remain for compatibility; raw URL bases are for images/relative links.

| Attribute | Meaning |
|---|---|
| `data-hf-repo` | Classified internal repository link. |
| `data-hf-repo-type` | `model` or `dataset`. |
| `data-hf-repo-revision` | Revision for tree views. |

File and unsupported paths remain external and carry no `data-hf-repo*` attributes.

## Plan

```http
POST /api/plan
```

```json
{
  "repo": "owner/name",
  "revision": "main",
  "dataset": false,
  "filters": ["q4_k_m"],
  "excludes": [],
  "exactMatch": false,
  "strictFiles": false,
  "branchVariant": false,
  "appendFilterSubdir": false,
  "shardRanges": "1-100,120-185",
  "routeKey": "llm/gguf"
}
```

| Field | Meaning |
|---|---|
| `repo` | Required `owner/name`, or the colon shorthand below. |
| `revision` | Revision; defaults to `main`. |
| `dataset` | Legacy dataset selector; `true` forces dataset analysis. |
| `filters`, `excludes` | Selection and exclusion patterns. |
| `exactMatch` | Exact filter matching; no substring widening. |
| `strictFiles` | Treat filters as exact file paths. |
| `branchVariant` | Whole EXL2/EXL3 branch selected by revision. |
| `appendFilterSubdir` | On a real download, prefix flat/friendly destinations only for plan items with a non-empty `destinationSubdir` (the selected GGUF/LFS payload shapes the planner marks). Ordinary non-GGUF/non-LFS model files and dataset data rows keep repository-relative destinations. Plan paths and HF snapshot paths remain repository-relative. |
| `shardRanges` | Narrow selected shard families to ranges. |
| `routeKey` | Closed configured download-route key. |
| `localDir`, `localRepo` | Destination override and folder-name override where supported. |
| `dryRun` | Return the plan instead of admitting a job. |

`repo` is required and must be `owner/name`-shaped. `routeKey` is checked at different points: `/api/plan` checks it before the strict-file, branch-variant and shard-range gates, while a real `/api/download` resolves it inside job creation after those gates and the append-filter gate. A request that fails several gates can therefore report `Invalid routeKey` on `/api/plan` but another gate's error on `/api/download`; for example, an invalid `routeKey` plus a path-shaped filter with `appendFilterSubdir` answers `invalid_append_filter_subdir` on a real download.

| Case | Result |
|---|---|
| Missing repo | `400 Missing required field: repo`. |
| Malformed repo | `400 Invalid repo format` before Hub contact. |
| Colon shorthand plus explicit filters | `400 invalid_file_selection` before Hub contact. |
| Strict-mode colon shorthand | `400 invalid_file_selection` with a hint to put paths in `filters`; a failing shape reaches `Invalid repo format` first. |
| Malformed shard ranges | `400 invalid_shard_ranges`. |
| Invalid branch-variant request | `400` before Hub contact. |

The `owner/name:file` colon shorthand expands into `filters` when `strictFiles` is false and `filters` is empty; an empty file part leaves it unfiltered.

The response is repository-relative:

| Field | Meaning |
|---|---|
| `repo` | Requested repository. |
| `files` | Planned items `{path, size, lfs}` with repository-relative paths. |
| `totalSize`, `totalFiles` | Totals over the planned items. |
| `notices` | Optional deterministic, non-fatal diagnostics. |

Notices never change files, totals, or the download outcome; a real job reports the same sentences in `warnings`.

| Notice | Meaning |
|---|---|
| Split-precedence exclusion | A standard split was named and files that merely mention it were excluded; the notice names the split, directories, and at most five paths. |
| Ineffective shard range | The whole expression matched no shard file, or specific spans selected no shard index; at most five spans are named. |
| `filters_unmatched` | One or more patterns selected nothing while other filters kept the selection alive; names the unmatched patterns. A split-mention notice wins for the same pattern, so no pattern is reported twice. |

`filters` require a match: if no non-excluded path matches (or dataset membership selects data), the request returns `400 no_filter_match`. Retained companion/metadata files alone never make a filtered request succeed.

`appendFilterSubdir` affects a real download's flat or friendly-view destinations: eligible files land under `<winning-filter>/repository-relative-path`; ordinary files, dataset rows, and the HF snapshot path stay repository-relative, and `/api/plan` responses remain repository-relative on every surface. A path-shaped filter (`/`, `\`, `./`, trailing separator, `.`/`..`) with this flag returns `400 invalid_append_filter_subdir` before Hub contact. The flag participates in job identity; filter order is part of identity when the flag is true.

`shardRanges` narrows a filtered selection to comma-separated inclusive `N` or `N-M` spans of 1-based shard positions. It requires explicit filters or a shorthand-derived selection. Files named `<prefix>-NNNNN-of-MMMMM.<ext>` are grouped per family and indexed in written-number order; non-shard files are unaffected. A malformed expression, zero/negative index, reversed span, or ranges without a selection returns `400 invalid_shard_ranges` before Hub contact. Ranges only narrow; a selection with no remaining files returns `no_filter_match`. Diagnostics ride `notices` (whole expression narrowed nothing, or specific spans selected nothing; at most five spans named).

### Strict file selection

`strictFiles: true` treats each filter as one complete, exact-case repository-relative file path. Directories are expressed as member files; trailing `/` is non-canonical. `exactMatch` has no effect; there is no substring widening, basename aliasing, companion retention, GGUF inference, or dataset membership. Entries normalize `\` to `/`, strip a leading `./`, and collapse duplicates; no other trimming/case folding.

The selection is all-or-nothing. Before Hub contact, these return `400 invalid_file_selection` (after the repo check):

| Shape | Result |
|---|---|
| Empty `filters` | `invalid_file_selection`. |
| A strict colon shorthand | `invalid_file_selection` with a hint to send paths in `filters`; a failing shorthand shape hits `Invalid repo format` first. |
| A non-canonical entry | Empty, absolute, trailing `/`, `.`, `..`, or a spelling that does not clean to itself. |
| Two entries differing only by case | Refused because they are one file on case-insensitive filesystems. |
| `excludes` set | Refused: substring excludes contradict exactness. |
| `appendFilterSubdir: true` | Refused: selection paths are not destination directory names. |
| `branchVariant: true` | Refused: a branch variant requires an unfiltered request. |

A well-formed path absent at the revision returns `400 no_file_match` from plan/dry-run; a real download fails its job with the same error. The normalized selection is part of job identity; `exactMatch` does not split identity. Storage, verification, resume, and revision pinning are unchanged.

## Download

```http
POST /api/download
```

Uses the same request shape as `/api/plan`; starts or reuses a job. `revision` defaults to `main`; a real request with `dryRun: true` returns the planning response instead of admitting a job. Success returns the job snapshot; a duplicate active request returns `200` with `message: "Download already in progress"`. A new job is written to the jobs state file before it may start: if that write fails, the request returns `500` and no job is left behind. If a concurrent cancellation or newer transition supersedes the job while that write is in flight, the request acknowledges only the durable state: it returns `409` when its own transition was never persisted, and otherwise the durable job snapshot.

`branchVariant` selects one whole EXL2/EXL3 branch named by `revision`. It is model-only and must be unfiltered: `filters` and `excludes` must be empty; `appendFilterSubdir`, `localRepo`, and `dataset: true` return `400`. The revision must have the analyzer branch shape and be a valid completion-manifest path component (slash-separated, no empty/`.`/`..`, no backslash/control characters, components at most 255 bytes). A bitrate token must have digits touching `bpw`; the alternative form is a final `N_M` component. The Hub lookup must resolve a commit, or the job fails `branch variant "<revision>" requires a resolved commit from the Hub` before writing anything.

Branch variants are isolated: HF cache mode uses per-commit snapshots/blobs with no friendly view; local mode uses `<root>/.hfdesk-branch-variants/<owner>/<repo>/payload/<revision>/` and commit-scoped staging.

| Branch-variant rule | Meaning |
|---|---|
| Revision shape | Bitrate token with digits touching `bpw`, or a final `N_M` component. |
| Commit | The Hub lookup must resolve a commit before anything is written. |
| Reserved owner | `.hfdesk-branch-variants` is accepted but fails rather than writing app space. |
| Completion manifest | `.hfdesk-variants/<revision>/<commit>/hfd.yaml` (HF) or `.hfdesk-branch-variants/.../records/.../hfd.yaml` (local); `noManifest` does not suppress it. |
| Shared blob | A shared in-flight blob is waited for, then materialized. |
| Re-download | Local files are reused only on a matching content hash. |

A destination override must be valid for the storage mode and inside its root; invalid values return `400` before admission.

| Destination input | Behavior |
|---|---|
| `cacheDir`, global `localDir` | Server-controlled. |
| Per-request `localDir` | Accepted only where configuration supports it. |
| `routeKey` | Closed configured route; `localDir` wins when both are set. Unknown keys return `400` before Hub contact. |
| `dataset: true` | Ignores `routeKey` and follows normal `localDir`/HF-cache behavior. |
| Duplicate active request | Returns the existing job; different destinations are distinct. |

Strict selection, `appendFilterSubdir`, and `shardRanges` participate in identity; `filters` compare order-insensitively unless `appendFilterSubdir` is true. For `shardRanges`, segment order is inert and whitespace around the expression or its segments is trimmed; span spelling, multiplicity, and empty versus non-empty ranges are distinct.

## Jobs

```http
GET    /api/jobs
GET    /api/jobs/{id}
DELETE /api/jobs/{id}
POST   /api/jobs/{id}/pause
POST   /api/jobs/{id}/resume
POST   /api/jobs/{id}/retry
POST   /api/jobs/{id}/dismiss
```

| Job field | Meaning |
|---|---|
| `id`, `repo`, `revision`, `isDataset` | Identity. |
| `filters`, `excludes`, `strictFiles`, `exactMatch` | Frozen selection. |
| `outputDir`, `hubDir`, `localDir`, `localRepo`, `routeKey` | Frozen destination association. |
| `appendFilterSubdir`, `branchVariant`, `shardRanges` | Frozen request modifiers. |
| `status` | `queued`, `running`, `paused`, `completed`, `failed`, or `cancelled`. |
| `phase` | Running sub-state: `preparing`, `writing`, or `finalizing`. |
| `progress` | Aggregate `{totalFiles, completedFiles, totalBytes, downloadedBytes, bytesPerSecond, etaSeconds}`. |
| `files` | Per-file `{path, totalBytes, downloaded, status}`; status is `pending`, `active`, `preparing`, `writing`, `finalizing`, `complete`, `skipped`, or `error`. |
| `warnings`, `destinationWarning`, `error` | Non-fatal diagnostics, creation-time destination warning, and terminal error. |
| `createdAt`, `startedAt`, `endedAt` | Timestamps. |

| Endpoint | Success | Failure |
|---|---|---|
| `GET /api/jobs` | Durable job snapshots; a tentative admission is represented by its last durable state. | — |
| `GET /api/jobs/{id}` | One durable job snapshot. | `404` missing, including a job whose admission has no durable state yet. |
| `DELETE /api/jobs/{id}` | `{success, message}`. | `404` missing or completed. |
| `POST /api/jobs/{id}/pause` | `{success, message}`. | `404` missing or not running. |
| `POST /api/jobs/{id}/resume` | `{success, message}`. | `404` missing or not paused; `409` superseded by a newer transition; `500` state could not be persisted. |
| `POST /api/jobs/{id}/retry` | `{success, message}` ("Job restarted"). | `404` missing or not failed/cancelled; `409` superseded by a newer transition; `500` state could not be persisted. |
| `POST /api/jobs/{id}/dismiss` | `{success, message}`. | `409` active; `404` missing. |

Retry restarts a failed or cancelled job with the same ID and original parameters, reusing retained partial data.

A job or restart acknowledged by these endpoints is written to the jobs state file before it may start; when that write fails, `POST /api/download` answers `500` and resume/retry answer `500` after rolling their own reset back (unless a newer transition already superseded it), rather than starting an untracked transfer. If a newer transition (for example a cancellation) supersedes a restart whose write is still in flight, the older request resolves only its own transition without clearing or starting the newer state: it answers `409` when that transition was never written, otherwise it acknowledges the durable snapshot (never the newer tentative state). A duplicate `POST /api/download` waits for an in-flight admission to resolve before reporting the job. An existing state file that cannot be read at startup is preserved: later state writes fail instead of replacing it with an empty baseline.

`dismiss` removes terminal jobs from UI/state; running or queued jobs must be cancelled first. A job reporting `completed` means every requested file is present and reachable at its snapshot/friendly path. A file owned by another live writer is not a completed skip: the item waits bounded (up to five minutes), then downloads it or fails with an actionable error. A failed link creation fails the affected item in both transfer and skip paths. A disabled friendly view is not an error. Skipped same-SHA items are reconciled after all files finish.

Progress distinguishes preparation, transfer, finalizing, completion, skipped, error, and cancellation. `file_preparing` precedes local staging/preallocation; `file_finalizing` precedes the pre-publication proof. `status: writing` marks local work in flight; the job `phase` is `writing` when no file is still transferring from the network. `bytesPerSecond` and `etaSeconds` come from response-body bytes read this run, not committed/resumed bytes.

Job snapshots include `warnings`, a bounded array of at most 20 distinct non-fatal messages in first-arrival order. Warnings cover unpinned revisions, plan notices, ineffective ranges, unmatched filters, unusable resume without range support, and failed best-effort metadata writes. Repeated diagnostics do not consume the bound. `destinationWarning` is computed once at creation. Cache-mode jobs include `hubDir`; strict selections expose `filters` plus `strictFiles: true`; `outputDir` remains the app/friendly root in cache mode or the local root in flat mode. New jobs persist absolute physical paths. Legacy jobs without `hubDir` are resolved once from `outputDir` plus startup `HF_HUB_CACHE` or `outputDir/hub`, with a warning that the historical Hub path is unknown.

## Settings

```http
GET  /api/settings
POST /api/settings
```

Settings cover runtime paths, concurrency, verification, endpoint, proxy, cache/local storage, extra scan folders, and download routes.

| Field | Meaning |
|---|---|
| `connections`, `maxActive` | Connections per file and concurrent-download limit. |
| `multipartThreshold`, `maxSpeed` | Multipart threshold and optional speed cap. |
| `verify` | Post-download verification: `none`, `size` (default), `sha256`, `etag`. |
| `retries` | Non-progress retry budget per file/part request. |
| `stallTimeout` | Body-read watchdog duration; empty preserves, `0`/`0s` disables. |
| `endpoint` | Hugging Face endpoint. |
| `proxy` | `url`, `username`, `password`, `urlPassword`, `preserveURLPassword`, `resetCredentials`, `noProxy`, `noEnvProxy`, `insecureSkipVerify`; passwords are never returned, including URL-embedded userinfo passwords (shown as `REDACTED`). An empty `url` clears the whole proxy configuration; omitting `proxy` preserves it. |
| `proxyRevision` | Opaque proxy revision returned by GET, including when `proxy` is omitted. When supplied with a POST `proxy`, the update is conditional on this revision. |
| `token` | Display mask on GET; omission/null/`********…` preserves, nonempty string sets, empty clears. |
| `availableRamBytes` | Optional GGUF recommendation RAM budget; `0`/absent unset, negative `400`. |
| `cacheDir`, `configuredCacheDir`, `effectiveHubDir`, `hubDirSource` | Effective app/friendly root, raw preference, exact Hub root, and Hub derivation source. |
| `localDir`, `localScanDirs` | Flat download root and independent scan roots. |
| `downloadRoutes` | Closed route-key map to destination folders. |

Token handling: GET omits an unset token and otherwise returns a `********` mask; only tokens longer than four bytes include a last-four-byte suffix. POST with the token omitted, `null`, or any string beginning `********` preserves the active and stored credential; an explicit nonempty token sets both; `""` clears both. A runtime-only token is never implicitly persisted. If persistence fails, settings still apply in memory and the response says `Settings updated (warning: could not persist to config file)`. Saved files use `0600` on Unix and explicitly stored credentials remain plaintext; existing config symlinks and formats are retained.

Proxy updates merge supplied fields into the current proxy; omitting `password`
preserves it. For legacy clients, `url` is always literal: including the value
`REDACTED` stores that exact URL password. New clients that want to preserve a
masked URL password while editing the URL set `preserveURLPassword: true`.
`resetCredentials: true` resets the complete proxy configuration to its zero
defaults (including `noProxy`, `noEnvProxy`, and `insecureSkipVerify`), then
applies the supplied fields literally; it is intended for a Reset followed by
edits before Save. It does not prevent the same request from setting new proxy
values or credentials explicitly.
`urlPassword` explicitly replaces the password in URL userinfo and requires
URL userinfo; it supports every literal value, including `REDACTED`. The WebUI
uses the existing password input for this purpose when the URL contains userinfo;
otherwise it retains its separate proxy `password` behavior. GET omits `proxy`
when its URL is empty, but still supplies
`proxyRevision`. A client can send that revision with an authored `proxy` update:
if the proxy changed since GET (including only its hidden password), or the
server restarted, the entire POST is rejected with HTTP 409 and no settings
are applied. Reload settings before retrying. The revision is an opaque,
non-secret concurrency marker, not a credential or a hash of proxy data.
Omitting or sending `null` for `proxyRevision` retains the legacy unconditional
merge; it has no effect when `proxy` is omitted. A successful response may still
warn of a persistence failure as described above.

Verification modes:

| Mode | Behavior |
|---|---|
| `none` | No post-download content hash; HTTP/ranged validation still applies. |
| `size` | Exact expected size plus complete validated transfer coverage; no normal-path full-file SHA-256. |
| `sha256` | Full-file digest check, at most one read, before publication when a digest is known; mismatch discards staging and retries from zero. Without a digest, the HEAD-ETag fallback remains post-publication. |
| `etag` | Proves a known SHA-256 digest with the same pre-publication pass; non-LFS ETag-only files keep no post-check. |

Retry backoff defaults to 400 ms initial and 10 s maximum; the Settings API does not expose those. `429`/`503` `Retry-After`/`RateLimit` waits use the larger server/local delay, capped at five minutes. Retries include `429` and all `5xx`; other `4xx` are terminal for the file, while `401`, `403`, and `404` fail the job. Optional verification `HEAD` failures are ignored.

`stallTimeout` values such as `20s`/`2m` abort a no-byte body read and retry from the on-disk offset; invalid values return `400` and are not persisted. The obsolete age-based `StaleTimeout` is removed: ownership fencing, not record age, authorizes takeover.

Resume/resume-state details and ownership/publication tiers are in `pkg/hfdownloader/doc.go`. In API terms: completed cache blobs are placed with a no-replace primitive; cross-device fallback copies then renames under the held domain; a losing writer discards its staging pair. Only a v4 ranged record or a single-request `.part` with matching pinned identity resumes; unsupported/unfenced records are discarded or refused as unproven and preserved. `proof-pending` forces re-proof except in `none`. A route removes only staging artifacts it created. An unproven staging record (`ErrStagingOwnershipUnproven`) is preserved and refused.

`POST /api/settings` returns `503` once settings admission is sealed for a graceful desktop-to-service handover; updates admitted before the seal drain and persist. A plain shutdown does not seal admission.

```json
{"ok":false,"error":"Server is shutting down","details":"settings cannot be changed during shutdown","error_detail":{"code":"server_error","message":"Server is shutting down","details":"settings cannot be changed during shutdown"}}
```

| Storage field | Meaning |
|---|---|
| `cacheDir` (R) | Effective app/friendly root: `--cache-dir`, config preference, `HF_HOME`, then `~/.cache/huggingface`. |
| `configuredCacheDir` | Raw preference, always present; use it for editable fields instead of materializing the effective default. |
| `effectiveHubDir` (H) | Exact Hub root: nonempty `HF_HUB_CACHE`, otherwise `R/hub`. H may be outside R and have any basename. |
| `hubDirSource` | `HF_HUB_CACHE`, `cacheDir`, `HF_HOME`, or `default`. |
| `localDir` | Flat download root; real files under `<localDir>/<owner>/<model>`. |
| `localScanDirs` | Independent scan roots; they are not download destinations. |

Environment paths/defaults are captured at server startup. `POST cacheDir` explicitly writes R; empty clears, omission preserves. Effective metadata is output-only and ignored on POST. Service mode uses the instance-owned config file ahead of the registration's cache root. The reserved `.hfdesk-branch-variants` entry is never reported as a repository owner.

`downloadRoutes` is an opt-in map from a closed route key to a destination folder:

| Route key | Destination |
|---|---|
| `llm/gguf` | GGUF quantized LLMs; falls back to `llm`. |
| `llm/safetensors` | Transformers safetensors/bin LLMs, including GPTQ/AWQ detected via `quantize_config.json`; falls back to `llm`. |
| `llm` | Any other LLM (internal fallback key). |
| `diffusion` | Diffusion pipelines and LoRAs. |
| `audio` | Audio models. |
| `embedding` | Feature-extraction / embedding models. |

`/api/settings` ignores and drops unknown keys; `/api/download` returns `400` for an unknown key, except datasets ignore `routeKey`. Values are trimmed/cleaned on save; empty clears a key; saving creates no directory.

## Cache

```http
GET    /api/cache
GET    /api/cache/{owner}/{repo}
GET    /api/cache/{owner}/{repo}?branchVariant=true&revision=<branch>
GET    /api/cache-selection?repo={owner}/{repo}&type=model[&locationId={id}]
DELETE /api/cache-selection
POST   /api/cache/rebuild
DELETE /api/cache/{owner}/{repo}?type=model
```

### Versions at the selected destination

For analysis, add `?type=model&destination=selected` to the repository lookup.
An optional `routeKey` follows download routing, including parent fallback.
Omitting the key selects the server default. Datasets ignore it.
The response contains `files` with relative `name`, byte `size` and optional
`sha256`. Missing installations return an empty list. A branch variant lookup
with `destination=selected` also stays within that destination. Flat model
folders must contain a recognized weight or a recorded LFS download. Dataset
lookups enumerate the explicitly selected flat dataset folder because datasets
do not have a universal weight format. Nested configured roots are excluded.
For Hub-only files, the main or master ref selects the snapshot. If neither
ref exists, the first snapshot in directory-name order is used, matching the
legacy fallback. Files from different snapshots are not combined.

HFDesk uses the installed blob identity or a recorded local LFS version.
This identifies the downloaded version without reading the weights again.
It does not verify local integrity. A changed digest or known size makes
the complete artifact eligible for Update; when only the local digest is
missing, a matching Hub size counts as current instead. A missing shard
takes precedence and keeps Download available. Whole EXL variants compare
branch commits.

### Cache staging

Cache surfaces share one name-based staging classifier:

| Staging shape | Meaning |
|---|---|
| `tmp-*` | Single-request staging, including `.part`, `.part.meta`, `.lock`. |
| `<name>.incomplete` + `.meta` | Ranged transfer state and temp. |
| `<name>.lock` | Persistent metadata lock; never unlinked. |
| `<name>.part-NN`, `<name>.parts.json` | Obsolete pre-#140 family; never migrated. |
| Flat-mode partials | Flat download partials. |
| `<name>.tmp-*` | Cache-store copy temp. |

A published blob is a 64-hex SHA-256 name; other `blobs/` names are content, but a staging-shaped `blobs/` name is treated as staging by every surface and excluded from statistics/copy/verify/delete. Outside repository-root `blobs/`, such names are ordinary content. Detailed names and boundaries are in `pkg/hfdownloader/doc.go`.

`GET /api/cache` returns `cacheDir` (effective R), `effectiveHubDir`, `hubDirSource`, and repositories:

| Cache field | Meaning |
|---|---|
| `repo`, `source` | Repository identity and `HF cache`, `Friendly view`, or `Local` source. |
| `size`, `sizeHuman`, `fileCount` | Published content totals; staging-shaped names inside repository-root `blobs/` are excluded. |
| `downloaded` | Mtime-derived date over the counted set. |
| `downloadStatus` | `complete`, `filtered`, or `unknown`. |
| `path`, `friendlyPath` | Hub/local path and associated friendly view path. |
| `wholeFolderDeletable`, `wholeFolderDeleteReason` | Local whole-model eligibility and reason. |

Repositories from independent local scans count each published physical file once and do not count unresolvable links. A link-only member is display information, not authorization.

`GET /api/cache/{owner}/{repo}` honors `type=model|dataset`, returning only that type or `404`; invalid types return `400`. Without `type`, legacy model-first then dataset/local lookup applies. `quantizations` contains model quantization labels only; basename `mmproj` companions set `hasMMProj` and appear in `mmprojFiles`, not quantization labels. Local entries expose `wholeFolderDeletable` and optionally `wholeFolderDeleteReason`. Local entries also return `files[]`: the full folder enumeration, staging artifacts included, with `{name, size, sizeHuman, isLfs}`; it is omitted when empty. HF-cache detail lists the first snapshot directory when one exists (filename order, not commit time), otherwise all non-staging blobs.

`GET /api/cache-selection` is model-only and requires `type=model` (dataset returns `400`). It returns fresh groups across configured local locations and the selected HF location:

| Selection field | Meaning |
|---|---|
| `locations[]` | Locations with `id`, `source`, `path`, and optional `warning`. |
| `locations[].groups[]` | Groups with `id`, `label`, `kind`, optional `quant`, and optional `warning`. |
| `kind` | `llm` or `vision_encoder`; vision encoders have no `quant`, use `mmproj-` ids, and never merge with weight groups. |
| `locations[].groups[].members[]` | Exact member files with `path`, `size`, `versions`, `linkOnly`, and optional `message`. |
| `canDelete`, `deleteReason` | Capability/display only, not authorization. |

The `members[]` body for `DELETE /api/cache-selection` is copied from this response.

Group ids preserve exact case-sensitive paths; numbered splits vary only the part index.

`DELETE /api/cache-selection` takes `{repo, type, locationId, groupId, members}` where `members[]` is the exact confirmed composition:

| Member field | Meaning |
|---|---|
| `path` | Selected member path. |
| `versions` | Confirmed saved versions. |
| `size` | Confirmed size. |
| `linkOnly` | Whether only the link is represented. |

The server re-resolves the location/group and compares ids and exact members; request paths are not deletion authority. Success returns `{ok, repo, groupId, removed, remaining, message}`.

| Scope | Behavior |
|---|---|
| Local | Removes only the selected GGUF entries. A local symlink member is unlinked without its target. Unsupported identity-pin platforms return `409` before unlinking. |
| HF cache | Removes selected named snapshot entries across confirmed saved versions and only friendly entries provably resolving to them. Blob payloads are removed only when no other named snapshot or retained friendly entry references them; shared payloads are retained and listed in `retainedPayloads`. |

Deletion tombstones selected names in the repository manifest so rebuild/repair does not recreate them while a retained payload exists; a later download clears the tombstone. Manifest write failure reports the error but deletion proceeds and repair may recreate names. Refused deletions change nothing. Stale/unsafe selections and conflicting writers return `409`; a selected staging-shaped entry also returns `409`. Partial unlink results use `207` with `removed`, `remaining`, and `errors`. HF deletion takes cache-owned repository/friendly admission; local deletion takes flat-realm entry admission over exact members. Jobs are never cancelled. After a deletion that removed at least one entry (including a partial `207`), the empty parent chains of exactly the removed entries are pruned up to the model folder root (best effort, without changing the response): a friendly-view entry up to and including the friendly model directory, a local-root entry up to and including the model folder under its configured root. The HF structural layout (repository directory, `snapshots/`, `blobs/`, `refs/`, ref files and commit directories), retained content, configured roots and everything above the model root survive. A friendly-view model folder emptied down to this repository's app-owned `hfd.yaml` is removed together with the manifest (repair/rebuild for that model loses it); any other content keeps the folder. Detailed admission, pinning, and platform rules are in `pkg/hfdownloader/doc.go`.

The optional `source`/`path` body extends whole-model delete to local sources:

```json
{ "source": "Local", "path": "/models/owner/model" }
```

`source` must be exactly `Local` or `Friendly view`; `path` must accompany it. Missing fields, unknown sources, or dataset type/repositories return `400`.

| Source | Path requirement |
|---|---|
| `Local` | Must identity-match a configured scan/download root folder; a matching ineligible root returns `409`. |
| `Friendly view` | Must identity-match the server-derived friendly folder. |

Whole-folder deletion requires exactly one model key:

| Criterion | Meaning |
|---|---|
| Quant/shard/precision reduction | Strictly right-anchored and byte-aligned; interior occurrences never cut. |
| mmproj companions | Recognized by their basename shape and excluded from model keys. |
| Diffusers components | Pipeline membership by first directory component; mixed role bases refuse. |
| Eligible folder | Exactly one model key; multiple keys, companions only, or uncertain names return `409 Folder is not a single model`. |

Local deletion uses the established traversal/symlink/root checks, flat-tree admission, stale rechecks, and an `os.Root`-anchored final removal; success is `200 {"success": true, "message": ...}`, partial removal is `200 {"success": false, "errors": [...]}`. `Friendly view` removes the Hub pair plus friendly view when present, otherwise the friendly tree; `404` when neither exists.

`GET /api/cache/{owner}/{repo}?branchVariant=true&revision=<branch>` checks one branch revision. Optional `routeKey`/`localDir` select one destination; otherwise the default then every route is checked and the first complete variant returned. `type` must be `model` when present. Valid queries return `200` with `downloaded` false when absent/incomplete:

| Branch presence field | Meaning |
|---|---|
| `downloaded`, `downloadStatus` | Completion and `complete`/`missing`. |
| `storageMode` | `hf-cache` or `local`. |
| `destinationRoot` | In `hf-cache` mode, the repository cache directory under the Hub cache; branch-variant files are inside its `snapshots/<commit>/` directory. In `local` mode, the app-owned branch-variant payload directory. It is not the individual snapshot directory in HF-cache mode. |
| `commit`, `artifactPath` | Resolved commit and completion-record path. |
| `expectedFiles`, `files[]` | Expected count and recorded files with names/sizes. |

HF mode requires a matching `.hfdesk-variants/<revision>/<commit>/hfd.yaml` manifest and resolving snapshot entries of recorded sizes. Local mode reads the newest valid record under `.hfdesk-branch-variants/<owner>/<repo>/records/...` and checks its files against the payload directory; older records are not consulted.

`POST /api/cache/rebuild` regenerates friendly links and the rebuild script from the selected H/R association. Conventional `R/hub` scripts remain relocatable with their root; independent Hub scripts capture a quoted absolute H and regenerate when the association changes. Manifest `repo_path` is R-relative, or absolute when R/H are on different volumes. Rebuild does not rediscover ambient ENV.

`DELETE /api/cache/{owner}/{repo}` removes only the selected repository under H and its friendly view under R. It returns `409` while an active download or cache operation uses the repository or friendly view in any process, and fails closed with `500` when cache ownership cannot be established. Friendly-view removal failure returns `success: false` with `errors`. Shared H deletion can affect other clients.

## Mirror

```http
GET    /api/mirror/targets
POST   /api/mirror/targets
DELETE /api/mirror/targets/{name}
POST   /api/mirror/diff
POST   /api/mirror/push
POST   /api/mirror/pull
```

| Operation | Request body |
|---|---|
| `GET /api/mirror/targets` | No body; returns `{targets:[{name, path, description?, exists}], count}`. |
| `POST /api/mirror/targets` | `{name, path, description?}`; missing name/path or an unsafe name returns `400`. Returns `{success, message, target}`. |
| `DELETE /api/mirror/targets/{name}` | No body; `404` for an unknown target. Returns `{success, message}`. |
| `POST /api/mirror/diff` | `{target, repoFilter?}`. |
| `POST /api/mirror/push`, `POST /api/mirror/pull` | `{target, repoFilter?, dryRun?, verify?, deleteExtra?, force?}`. |

Target add body: `{name, path, description?}`; list returns configured targets; delete removes the target by name. Diff body: `{target, repoFilter?}`; the response retains `localPath` (R) and adds `effectiveHubDir`, `hubDirSource`, and differences `{repo, type, status, localSize?, remoteSize?, sizeHuman?}` where status is `missing`, `outdated`, or `extra`.

Push/pull body: `{target, repoFilter?, dryRun?, verify?, deleteExtra?, force?}`. Operations compare/sync selected H with the target root's `hub` child, regardless of local ENV; mapping, verification, and `deleteExtra` stay inside those Hub roots.

| Result field | Meaning |
|---|---|
| `success`, `dryRun`, `message` | Result state and report. |
| `copied`, `copiedSize`, `copiedSizeHuman` | Completed copies only. |
| `deleted`, `deletedSize`, `deletedSizeHuman` | Actual removals only. |
| `repos`, `errors` | Completed repository names and per-operation errors. |

A plain target gains a hidden `.hfdesk-control` admission directory. Staging artifacts are never copied/counted/verified. Published blobs verify by size, snapshot entries by link target; copy is non-atomic truncate/write checked by `io.Copy`, and explicit size comparison happens only in the opt-in `verify` pass. Each copy takes cache-owned entry admission; each `deleteExtra` removal takes tree admission. A live writer returns `success: false` with `errors[]` and leaves the destination intact. A destination repository vanishing between scan and deletion counts as deleted.

## History and disk

```http
GET  /api/history
GET  /api/diskfree?path=/path/to/cache
POST /api/diskfree
```

`GET /api/history` returns recorded completed/failed jobs:

| History field | Meaning |
|---|---|
| `repo`, `revision` | Repository identity. |
| `totalFiles`, `totalBytes` | File count and total size. |
| `startedAt`, `endedAt` | Start and end time. |
| `status` | `completed` or `failed`. |
| `outputDir` | Output directory. |

`GET /api/diskfree` defaults to global `localDir`, then selected H. An explicit `path` must match an allowed configured directory (H, R, captured default root, or a download route). A legacy request naming R is measured at H and returns H as `path`; when R is also a configured local/route destination, an explicit GET naming it keeps local-path meaning. Cache previews without a selector use H.

`POST /api/diskfree` previews a destination from optional `routeKey`, `localDir`, and `dataset` fields; `repo` is not required and other download fields are ignored. Resolution is explicit `localDir` > configured route (fine key, then parent) > global `localDir` > selected H. Datasets ignore `routeKey`; unknown model selectors return `400`. Explicit `localDir` is accepted independently of GET's allowlist. The response is `{path, free, total}` in bytes, plus `cacheDir`, `effectiveHubDir`, and `hubDirSource`; stat failures return `500`.

| Disk field | Meaning |
|---|---|
| `path`, `free`, `total` | Measured path and byte counts. |
| `cacheDir`, `effectiveHubDir`, `hubDirSource` | Storage metadata; in local mode these describe the inactive HF association. |

The check uses the nearest existing ancestor for a missing folder, creates no directories/jobs, and is advisory; each job's destination stays frozen at creation. Cache-mode preview `path` is the job's `hubDir`, not legacy `outputDir` (R).

## WebSocket

```http
GET /api/ws
```

The UI connects to the same host and port it was served from, deriving `ws://` or `wss://` from the page URL. The handshake is accepted with no `Origin` (native clients) or when the `Origin` host and port exactly match the request `Host`; anything else returns `403`. There is no origin allowlist. Behind a proxy, preserve `Host` and forward `Upgrade` and `Connection`.

Each server message is one JSON object. The server sends exactly two types:

| Type | Meaning |
|---|---|
| `init` | Once after upgrade: `data.jobs` is the current job list and `data.version` is a fixed string (`"1.0.1"`). |
| `job_update` | A job changed; `data` is the full job object. |

```json
{"type":"init","data":{"jobs":[],"version":"1.0.1"}}
```

```json
{"type":"job_update","data":{}}
```

Clients send no commands; incoming messages are read and discarded. This socket is server-to-client only.
