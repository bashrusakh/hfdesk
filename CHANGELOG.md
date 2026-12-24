# Changelog

User-visible changes, newest first. Long-form notes live in
[`docs/releases`](docs/releases/README.md).

## [Unreleased]

## [1.3.3-beta.8] - 2026-12-24

Beta build of the upcoming `v1.3.3`; the artifacts are pre-release builds for testing and are not marked as the latest stable release.

Long-form notes: [docs/releases/1.3.3-beta.8.md](docs/releases/1.3.3-beta.8.md).

### Added

- Opt-in Analyzer 2 GGUF analysis (`?analyzer=2`): an unrecognized quantization token keeps a structured label instead of an `Unknown` row and duplicate mirror copies collapse into one row. The Model Details header gains an Analyzer 1/Analyzer 2 switch.
- Analyzer 2 extra rows are opt-in through `artifacts` (`variant` for LoRA/adapter and draft GGUFs, `format` for weight-like non-GGUF files, or `variant,format`/`format,variant` for both); plain `analyzer=2` adds neither, invalid values return `400 Invalid artifacts`, and valid values are ignored by Analyzer 1, dataset analysis, and non-GGUF repositories.
- Collapsed Analyzer 2 mirror copies expose every other complete candidate file set as sorted path slices in `alternate_files` on quantizations and selectable items, while `files` keeps the canonical representative set.
- Models: the detail header offers an unchecked **Adapters & formats** opt-in when Analyzer 2 is selected, and downloaded status recognizes complete cached mirror copies from `alternate_files` while downloads keep the canonical files (#316, #317).

### Changed

- Page-header action groups in the web UI now share one order and size: the committing action comes first, Refresh comes last, and a group uses one button size. Header actions wrap instead of clipping at narrow widths, the Preview dialog no longer leaves an empty action band, the revision picker no longer repeats its default action, and icon-only mirror target actions have accessible names.
- Action groups in the web UI stay beside their content on wide screens: the models detail header, community filter, files footer, job card actions and the cache, mirror and history page headers are start-aligned instead of pushed to the far edge.
- Settings: the recommended quant RAM budget offers 32/64/128/256 GiB presets with a 16 GiB stepper and a GiB unit; an empty value still means no budget.
- Settings: the max speed stepper buttons adjust by 20 Mbit/s, while typed precision is unchanged.
- The web UI is more keyboard- and screen-reader-accessible: buttons follow their form type (dialog actions in the footer with the primary action first), dialogs contain and restore focus, navigation and toggle groups expose their state, clickable cache/model/target rows work with Enter and Space, form fields have programmatic names, the sidebar and model-list resize handles are keyboard separators, and Save and the mirror actions are single-flight (#304).
- The download destination selector now preselects the configured route from the detected model type: a speech model opened from search prefills Audio instead of LLM, using the Hub `pipeline_tag` already reported by the search result (#275).

### Fixed

- Analyzer 2 GGUF analysis (`?analyzer=2`) is hardened (#312): a label without a strong quantization-family anchor is no longer auto-recommended, version, context-length and bit-width tokens (`v2`, `8k`, `4bit`) stay model identity instead of extending a quant chain, quality and description come only from the longest known prefix of a single-family chain, custom-runtime detection reads the complete artifact stem or the directory segments contributing to an accepted directory-derived chain or identity (`PQ2_0` in `model-PQ2_0-FAST-Q4_K_M.gguf` and `variants/PQ2_0-Q4_K_M/shard-00001-of-00002.gguf`, `PTQ1_0_FAST` in `variants/PTQ1_0_FAST/shard-00001-of-00002.gguf`), mirror copies collapse only with matching SHA256 digests, and a `draft/` or `lora/` directory no longer reclassifies ordinary quantizations.
- The History Refresh button now works: it was bound to a dead inline handler.
- For GGUF, GPTQ and AWQ models opened from search, Save to now prefers the configured Audio, Embedding or Diffusion folder when the Hub task identifies one (#275).
- GGUF download routing now recognizes audio and text-to-image Hub task tags, not only embedding ones, when a repository declares no `pipeline_tag`, so those models prefill their matching Audio or Diffusion folder (#275).
- Repository Details refreshes the file list after deleting a GGUF group and closes when the model is gone. Other copies remain available for explicit selection (#274).
- The Repository Details notice after deleting a GGUF group is a compact summary: a heading naming the artifact and outcome, one line of honest entry counts with the location source or the exception that matters, and all reference detail (repository, location, group, removed and remaining paths, errors, link and shared-payload notes) in a closed native disclosure. The notice is cleared when the user switches locations, so it never describes a deletion above another location's groups (#281).
- Download jobs acknowledged by the API are written to the jobs state file before they start, and an accepted resume/retry is persisted before it can run. A server restart or reboot therefore restores them instead of losing them. The write is flushed before it is acknowledged (file and parent directory on Unix, a write-through move on Windows), so a process kill or orderly reboot cannot lose it. On Unix an abrupt power loss is covered once the parent directory has been synced; when that sync is unsupported or fails after the rename, the replacement stands and is acknowledged, but its survival of a power loss is unconfirmed (a failure is logged as a warning). Windows guarantees only that the move reached disk. A failed state write is reported to the caller (`500`) rather than starting an untracked transfer. An existing but unreadable state file is preserved instead of being replaced by an empty baseline (#273).
- Deleting the last GGUF of a model through per-file/selected deletion now also removes the empty directories of the removed entries up to the friendly-view model folder or the local model folder under its configured root. An emptied friendly-view folder whose only remaining content is HFDesk's own `hfd.yaml` is removed with the manifest, so repair/rebuild for that model no longer has it; the HF cache layout (repository, `snapshots/`, `blobs/`, `refs/`, ref files, commit directories) is never pruned, and only real, empty directories are removed; retained content, symlinks and configured local roots survive (#274).
- Repository Details falls back to the Hub file size for a legacy local copy without a recorded digest: a matching size shows it as downloaded, a different size keeps the Update marker, and an incomparable size stays version unknown (#295).
- The download control in Repository Details now names its state instead of relying on color alone: an available update shows an amber ↻ **Update** control and a local copy with an unknown version shows a neutral dashed ? **Unverified** control, while a fresh download keeps its download icon. The file tree's update and version-unknown chips use the same amber and neutral treatments (#299).
## [1.3.2] - 2026-12-14

Long-form notes: [docs/releases/1.3.2.md](docs/releases/1.3.2.md).

### Changed

- Updated Markdown rendering for model READMEs and community comments to Goldmark v2.1.17, preserving GitHub-Flavored Markdown and HTML sanitization (#254, #260).
- Updated the Go toolchain to 1.27.5, golang.org/x/net to v0.65.0, golang.org/x/sys to v0.51.0, and the Docker runtime base to Alpine 3.25 (#247, #248, #252).
- Improved dependency maintenance and CI: Renovate automation, module tidiness checks, cached Docker builds, and release image smoke tests before publishing tags (#246, #250, #255, #256, #257, #260).

## [1.3.1] - 2026-12-05

Long-form notes: [docs/releases/1.3.1.md](docs/releases/1.3.1.md).

### Changed

- Stalled and truncated downloads retry from validated resume data when the revision and known size allow it; some transfers restart from zero. Retries avoid a stale pooled HTTP/2 connection where the transport supports a fresh connection; the default no-progress timeout is 20 seconds (#240).

### Fixed

- After three consecutive WebSocket failures, the UI reports **Live updates unavailable** when the health endpoint returns a successful HTTP response, or **Offline** when it fails or times out. These labels reflect the health check, not the cause of the WebSocket failure or proof that the server is stopped; missing upgrade headers produce a rate-limited, actionable server warning (#237, #238).
- Proxy settings can be cleared by saving an empty URL; the WebUI rejects stale edits using a proxy revision, while legacy requests without one retain merge behavior. Unrelated WebUI saves preserve the proxy after settings load; new proxies use the displayed environment-proxy setting and URL passwords remain redacted (#242, #244).

## [1.3.0] - 2026-11-25

Long-form notes: [docs/releases/1.3.0.md](docs/releases/1.3.0.md).

### Added

- `hfdesk service install`/`uninstall`/`start`/`stop`/`restart`/`status` manage a supervised service under systemd, launchd or the Windows SCM; the instance runs headless on its own config/state/log paths, binds loopback unless `--listen`, and `status` separates persistent/runtime masks with exit code 0 (#142).
- Second Windows download `hfdesk-desktop_windows_amd64_v1.3.0.exe`: the same server console-less, with tray icon, **Logs** window and one instance per user/session; missing WebView2 reported, server and web UI keep working (#141).
- Structured logging (`--log-file`, `--log-level`, rotating file sink); local-only runtime endpoints report version, address, job counts, run id and log records to the desktop windows (#141).
- One **Logs** window for desktop and companion: the known address's live page (icon, version, facts strip, filterable log table) while it answers, else the failed address, **Try again**, file actions and a 200-line/64 KiB tail; error reports name the launch's log file.
- One tray **Service** submenu whose line names a single state (`Service: not installed`…`failed`, no `installed`/`unknown` word), hidden while a read is unsettled and re-read after every action and every 30 seconds.
- The **Logs** header carries the same state and actions as one **Service ▾** control — state on the trigger, not repeated in the menu (Install/Start/Stop/Update/Delete service) — and the desktop window binds the same five actions; a plain browser shows a static chip unless the host itself can install.
- Service items follow the proven state: **Install service…** for a proven absence where the host can install; a missing program reads `failed` (update, no start); a crashed `failed` adds the start; transitions grey the lifecycle items; one action runs at a time.
- Confirmations: install names boot-start, persistence and separate data (removable-drive warning where relevant); updating a running service warns of stop/restart with downloads interrupted; stopped services update silently; handover asks once; delete stops a running service first, removes only the registration and keeps data, cache, config, history and logs.
- Windows tray companion beside the service: no server of its own, **Open HFDesk** for the service's address, the same **Logs** window, and **Exit**, which closes only the companion; a finished installation restarts the desktop as exactly that.
- Missing paired console program: download this release's copy (checksum-verified) or take the manual route; found under either spelling of its version; no offer for version-less builds or checksum-less releases; a refused download states why with **Try again** (#219).
- A service update report names the old program file left behind by a moved registration and offers its deletion; nothing is removed automatically.
- New and proven-empty-action-list Windows registrations get three recovery restarts with a one-day reset and non-crash recovery; custom action lists keep their flags.
- Whole-model **Delete** in Repository Details covers `Local` and `Friendly view` copies — complete folder or complete cache presence — and refuses a folder shared with other files (#63).
- Analysis: **Weight Format** rows for ONNX, TFLite, Flax and OpenVINO weights, `fp8`, `compressed-tensors` and `mlx` quantization methods, nested MLX configs, and a **Recommended quant RAM budget** that bounds the recommended GGUF artifact.
- **Dataset Configs**: one whole-config preset per config folder; a manual filter matching nothing reports `filters_unmatched` in the plan and a warning on the job.
- Plan/download accept shard ranges and exact-file lists, and Model Details gains a **Files** tab (directory tree, tri-state checkboxes, sizes, LFS badges) that downloads exactly the checked paths.
- EXL2/EXL3 bitrate branches are analyzed, recommended and downloadable as whole-branch variants, stored with per-commit snapshots and without writing the shared friendly view (#100).
- Optional per-type download folders: LLM/GGUF, LLM/Safetensors, LLM, Audio, Diffusion, Embedding (#62).
- The Hugging Face token resolves as `--token`, then `HF_TOKEN`, then the config file (#72).
- Docker `PUID`/`PGID`/`UMASK`: arbitrary numeric UID/GID via `--user` without a named user or `/etc/passwd` entry, privileges dropped after entrypoint setup, and non-root start on a read-only root filesystem with all capabilities dropped (#61, #71).
- Cache browser deletes a chosen location or GGUF group and reports partial-failure details (#111, #125).
- Windows binaries embed the HFDesk icon; Linux gets desktop integration (#54, #56).
- Stepper controls for numeric settings (#58).
- GGUF recognition adds PrismML `PTQ1_0`/`PQ2_0` ternary quantizations (PrismML llama.cpp fork required, never auto-recommended).
- Read-only **Community** tab for Discussions and Pull Requests (threads, sanitized comments, event summaries); repository links — roots included — open in Model Details with Back/Forward history (#135, #136).
- Gated repositories report a dedicated access state with token and agreement guidance instead of a partial analysis.

### Changed

- Plan validates the repository before the route key (as downloads do); plan paths stay repository-relative, `appendFilterSubdir` applies over HTTP, and a path-shaped filter with the flag is rejected at the boundary.
- Diffusers component rows download their exact recommended weight set — fp16 safetensors > default safetensors > pytorch bin, every shard of one family, no conversions — instead of pulling every conversion behind a folder filter.
- Dataset split membership has one precedence rule; ambiguous overlapping shapes are still refused.
- A download holds one destination ownership scope from the authoritative skip decision through publication and cancel cleanup, pinning every per-file URL to the resolved commit (#140).
- Staged multipart data is reused only under an identity pinned on both sides; unpinned planning is limited to proven branch-only endpoints (#140).
- Verification now also governs LFS files: `size` is the default with no normal-path reread; `sha256`/`etag` add one pre-publication hash pass (#140).
- Mirror, rebuild and cache mutations share the destination ownership admission used by downloads (#151).
- Metadata fetches are time-bounded per request; duplicate-download detection uses one shared identity comparison (#151).
- EXL branch discovery reads branch configs instead of guessing from the main tree; nested quantization configs are recognized (#100).
- README rendering and Hub link classification share one implementation (#135, #147).
- Remote tree paths must use canonical spelling instead of being normalized.
- Repository Details: sectioned, resizable card — two-line identity that opens the repository, **This copy** facts, compact GGUF rows, location choice in the heading, fixed whole-copy delete — size remembered per browser (#213).
- The selected-GGUF deletion confirmation names the quantization and shows a one-sentence scope, left-aligned facts and right-aligned file sizes; the whole-copy confirmation is unchanged (#207).
- Cancelling a download, or cleaning a paused job's leftover part files, in local-folder mode removes directories its removed partials leave completely empty, up to but never including the output root (#218).
- Hub errors keep their messages while using the HTTP status for namespace detection: 401/404 can fall back between model and dataset, 403 stays terminal, transport failures keep their diagnostics (#125).
- `GET /api/runtime` serves the classified service view as `service` (class, label, tone, per-action `visible`/`enabled`) beside the raw `serviceState` kept for existing clients.
- The UI version and the Docker image version come from the release tag instead of a hardcoded number (#64, #69).
- A service install merges with the existing registration, keeping settings and running state the command does not name: a running instance restarts on the new program, a stopped one stays stopped.
- Docker keeps all writable state — settings, jobs, history, HF cache, local models — under one `/data` root by default, with `HOME`, `XDG_CONFIG_HOME`, `HF_HOME` and the working directory following it (#61).

### Fixed

- GGUF quant selections stay matched-only when the selected quant token appears in README file names; dataset split filters use inferred membership and fail clearly on ambiguity (#124).
- Quantization metadata is read from Git-LFS-backed config files instead of pointer stubs, quantization-only repositories show their precision, and the panel distinguishes proven uniform, observed variation and unknown precision (#123).
- Analyzer metadata reads completely within the 10 MiB cap; completed leading quantization fields are recovered from oversized configs, unrecoverable overflow is reported (#105).
- Analysis and plan/download previews honor the configured proxy and report proxy construction failures instead of falling back to direct requests (#104).
- Stalled downloads recover with bounded transport waits: `429` and every `5xx` retried, non-retryable file responses fail without retrying, optional verification metadata failures stay non-fatal (#97).
- Exact `HF_HUB_CACHE` storage stays consistent across downloads, cache operations, mirror, rebuild, cleanup and disk previews; complete job destinations are frozen across restart (#76).
- Settings updates preserve active and stored credentials, keep redacted token values preserve-only, save config files owner-only and keep the previous file when persistence fails (#74).
- Destination and cache paths are contained at their join boundaries, remote hashes must be canonical SHA-256, size HEAD requests honor `Retry-After`, and a stall is an explicit stall error instead of `context canceled` (#117).
- Repository trees are listed recursively with `Link` pagination, bounded cancellable retries and a loud failure — no silent truncation past 1,000 entries per directory (#96).
- HF cache snapshot/friendly-view entries fall back from symlink to hardlink to copy, rebuild recreates missing snapshot entries from the download manifest, one notice per root names the fallback, and selected-GGUF deletion treats them like symlinks (#99).
- Selected-GGUF deletion stays durable across rebuild with recorded tombstones, reports a recording failure while the deletion proceeds, and restores quant status after cache deletion (#99, #59).
- Job state is persisted ordered and atomically (#80).
- Malformed repositories and the colon/filter shorthand are rejected consistently; an empty filtered scan fails with a no-match error.
- Cache-mode concurrency no longer collapses behind bootstrap locks; large deletions avoid file-descriptor exhaustion (#151).
- Flat-mode ownership keys are realm-relative, so shared mounts survive a common-prefix move (#151).
- A busy ownership scope can no longer leave a requested file missing while the download reports success (#140).
- Publication asserts a complete range layout and the exact payload length after flush; an unproven staging record is preserved and refused instead of published (#140).
- Cancelling during a digest proof releases the partial handle; shared staging requires the OS lock (#140).
- A macOS update no longer unloads an already scheduled launchd start; reinstalls keep `--flag=value` settings.
- Windows installs verify the registered image or reject unreadable registrations, accept execute-only programs, and keep cache paths, settings and autostart.
- Linux updates respect administrator drop-ins, runtime-only enablement and masked units; wrapper prefixes no longer confuse flag parsing.
- Updates restart a running instance on the new program, refuse disabled, removed or partial registrations, and verify readiness from the started instance.
- Desktop/service coordination uses one liveness model, publishes URLs safely, checks first-install readiness, and bounds the handover's wait for jobs-state saves and settings writes.
- Proxy failures no longer leak credentials into logs or API errors (#141).
- mmproj companions are deletable groups and share one artifact-role rule across picker, cache metadata and selection (#138).
- Analysis accepts an explicit model/dataset selector; the Hub link uses the effective endpoint (#135).
- Download warnings are retained in job state, with repo-wide resume warnings reported once.
- Local Cache dates ignore staging artifacts and interrupted-publication residue (#175).
- Excludes and path filters fold separators and case identically on every platform.
- A large download names a preparing phase while staging is created and preallocated, reports `writing` only while a write is in flight, and takes speed/ETA from network reads — no silent 0 B/s window, no phase held by a finished write (#209).
- Ranged downloads mark their staging payload sparse before sizing it, removing the Windows zero-fill window; filesystems without sparse support keep the previous behaviour (#212).
- The systemd D-Bus client no longer crashes when a socket deadline or close lands mid-message (godbus v5.2.4) (#215).
- README rendering uses a patched `golang.org/x/net` (GO-2026-6866, GO-2026-6860); the build toolchain is Go 1.26.11 (#216).
- Whole-folder deletion treats every recognized mmproj companion spelling as part of its model.
- A GGUF vision-encoder row is recommended only together with a recommended quantization.
- Model Details keeps Overview as the default tab for recognized repositories; only unrecognized ones open on Files.
- Community links to a repository root open it in Model Details instead of the browser.
- The page a running Windows service serves reports its own registration's state instead of `unknown`, and its install action stays unavailable.
- The `%ProgramData%` service log is readable from the Logs window: each start grants interactive users read access to the instance's own log directory and active log file, touching no other descriptor.
- Start/update/delete of a service that is not stopped switches the desktop app to the tray and performs the action instead of asking to quit HFDesk; deleting returns it to desktop mode, and updating a stopped service keeps the window open.
- A failed installation names the cause — start did not run, program ended too early, service did not come up in time, started service could not be verified — and a registration removed after a failed attempt no longer reads as never registered.
- Installation and service actions work while the Logs window or the web UI is open, without waiting for the open log view.
- A service action failing during the switch to the tray shows one error window with its cause instead of two.
- A first installation no longer reports its own fresh registration as changed before its first start.
- The service starts from any folder, a user profile included: the installation grants the service account access to its own program or refuses with instructions to move the pair.
- The log records state changes and actions instead of idle state readings.
- Installing from the desktop app no longer flashes a red error in the Logs window: the window closes before the app's own server stops, while a server that fails on its own still shows the error.
- The open Logs window follows the service: stops, failures and lost registrations redraw it, a missing program offers its update, and returning focus re-reads the state.

### Removed

- The unused invalid-repository sentinel, the obsolete stale-timeout settings and the staging-record heartbeat are gone (#140).
- The 20-file analysis preview and the non-selectable per-file download list are gone; the **Files** tab covers both.

### Compatibility

- Docker keeps writable state under `/data` by default: move an existing persisted volume there, or settings, jobs/history, the HF cache and local models are not persisted; existing files keep their ownership and `PUID`/`PGID` changes never recursively chown them (#61).
- The container creates no named user or group and takes no `UID`/`GID` build arguments; the identity is numeric via `PUID`/`PGID` or `--user`, entrypoint default `1000:1000` (#61, #71).
- Building from source requires Go 1.26 (`go.mod`); the release builds use Go 1.26.11.
- The default verification level is `size`, now also governing LFS files; a whole-file hash pass runs only with `sha256` or `etag` (#140).

## [1.3.0-beta.10] - 2026-11-25

Beta build of the upcoming `v1.3.0`; the artifacts are pre-release builds for testing and are not marked as the latest stable release.

Long-form notes: [docs/releases/1.3.0-beta.10.md](docs/releases/1.3.0-beta.10.md).

### Added

- The Windows desktop can work as a tray companion beside an installed service — without running its own server — and after an installation it restarts as exactly that.
- The service update report names the old program file left behind when the registration moved to another file and offers to delete it with one press; nothing is removed automatically.

### Changed

- The tray menu's state line names the state of the Windows service in words — `Service: not installed`, `Service: installed`, `Service: running`, `Service: starting`, `Service: stopping`, `Service: unknown`.
- The Logs window badge only says whether the service is installed — `Service: installed`, `Service: not installed`, `Service: unknown`.
- The service status in the tray and in the window follows every reading of the service, keeping both surfaces on the real state.
- The tray menu adds Start service, Stop service, Update service and Delete service, and deleting removes only the registration, keeping all data.
- Everything about the service now lives in one **Service** submenu with its status line at the top: the duplicate **Service…** item is gone, and **Install service…** shows only where there is nothing to install.
- One **Logs** window replaces the separate Runtime / Logs window in both desktop and tray-companion mode: the live log while the address answers, and an honest state with actions when it does not.
- The Logs window and the error windows open their log file with one action instead of showing its path as text.
- When the address does not answer, the Logs window also offers the step that fits the state — **Start service** for a registered service that does not run, **Install service…** when none is installed.
- The notice about the missing service program says in one short line which file is needed and where, and keeps its actions — the download and the manual route — visible side by side.
- Error reports now name the log file of the launch they belong to.
- Window texts are now short and plain: the facts of what happened, and a next step only where a failed action has to name one.
- Installing from a removable or network drive now warns that Windows may start the service before the drive is ready.
- The install confirmation is cut to the question and two short fact lines — the service starts at boot and keeps running, and its data is separate — with the removable-drive warning as its own line.

### Fixed

- The Logs page a browser loads from a running Windows service now reports `Service: installed` instead of `Service: unknown`: the page served by the instance reads the state of the registration the instance runs from, and its install action stays unavailable.
- The service log under `%ProgramData%` can be read from the Logs window again: at every start the instance grants interactive users read access to its own log directory and active log file, and touches no other descriptor.
- A start, a delete or an update of a service that is not stopped switches the app from desktop mode to the tray and performs instead of asking the user to quit HFDesk.
- Deleting the service in that switch returns the app to desktop mode.
- Updating a stopped service keeps the window open.
- The missing console program is found under either spelling of its version.
- A download of it that cannot be offered states the reason and offers **Try again** instead of a button that disappears.
- The log no longer records a state reading while nothing changes; it records state changes and actions.
- A failed service installation now says what actually went wrong — the start did not run, the program ended too early, the service did not come up in time, or the started service could not be verified — instead of a vague "could not confirm".
- A registration removed after a failed installation attempt no longer reads as if the service had never been registered.
- Installation and service actions now work while the Logs window or the web UI is open, without waiting for the open log view to end.
- A service action that fails during the switch to the tray now shows one error window with the cause instead of two in a row.
- A first installation no longer reports that the just-created registration changed before its first start when nothing else touched it: the check now compares only what the installation itself wrote.
- The service starts from any folder now, a user profile included: the installation gives the service account access to its own program, and refuses with instructions to move the pair instead of registering a service that cannot start.

## [1.3.0-beta.9] - 2026-11-19

Beta build of the upcoming `v1.3.0`; the artifacts are pre-release builds for testing and are not marked as the latest stable release.

Long-form notes: [docs/releases/1.3.0-beta.9.md](docs/releases/1.3.0-beta.9.md).

### Changed

- The Windows desktop host's missing console notice can download the paired console program and continue the service action (#219).
- The Windows desktop host shows the service registration state on both of its surfaces, with install-service actions sharing one guarded flow (#219).
- Cancelling a download (or cleaning a paused job's leftover part files) in local-folder mode now removes the directories its removed partials leave completely empty, up to the output root (#218).

## [1.3.0-beta.8] - 2026-11-18

Beta build of the upcoming `v1.3.0`; the artifacts are pre-release builds for testing and are not marked as the latest stable release.

Long-form notes: [docs/releases/1.3.0-beta.8.md](docs/releases/1.3.0-beta.8.md).

### Fixed

- The systemd D-Bus client no longer crashes when a socket deadline or close lands mid-message (godbus v5.2.4). (#215)
- README rendering uses a patched `golang.org/x/net` (GO-2026-6866, GO-2026-6860), and the build toolchain moves to Go 1.26.11. (#216)

## [1.3.0-beta.7] - 2026-11-18

Beta build of the upcoming `v1.3.0`; the artifacts are pre-release builds for testing and are not marked as the latest stable release.

Long-form notes: [docs/releases/1.3.0-beta.7.md](docs/releases/1.3.0-beta.7.md).

### Fixed

- Ranged downloads mark their staging payload sparse before sizing it, removing the disk-speed zero-fill window on Windows; filesystems without sparse support keep the previous behaviour. (#212)

### Changed

- Repository Details uses a two-line identity and **This copy** facts header, opens the repository from its title, keeps whole-copy deletion fixed above the footer with a target path, and moves location choice into the contents heading; dataset and shard counts appear once. (#213)

## [1.3.0-beta.6] - 2026-11-18

Beta build of the upcoming `v1.3.0`; the artifacts are pre-release builds for testing and are not marked as the latest stable release.

Long-form notes: [docs/releases/1.3.0-beta.6.md](docs/releases/1.3.0-beta.6.md).

### Fixed

- A download reports `writing` only while file creation/preallocation or a payload write is in flight, and its speed/ETA come from network reads; a completed write or a pure network stall does not hold that phase. (#209)

### Changed

- The selected GGUF group deletion confirmation names the quantization in its title and shows left-aligned facts, a one-sentence scope, and file rows with right-aligned sizes; the whole-copy confirmation is unchanged. (#207)

## [1.3.0-beta.5] - 2026-11-17

Beta release of the upcoming `v1.3.0`; the artifacts are pre-release builds for testing and are not marked as the latest stable release.

Long-form notes: [docs/releases/1.3.0-beta.5.md](docs/releases/1.3.0-beta.5.md).

### Changed

- Repository Details is a sectioned card: identity and provenance, a **This copy** panel, compact GGUF rows with facts, and a dedicated delete block replace the old stats row, per-row inventory disclosures, and footer delete.
- Repository Details can be resized from its bottom-right grip (the size is remembered per browser), while the delete confirmations keep their default dialog layout.
- CHANGELOG.md is now a one-line-per-change summary; long-form notes live in docs/releases/<version>.md (#203).

## [1.3.0-beta.4] - 2026-11-17

Beta release of the upcoming `v1.3.0`; the artifacts are pre-release builds for testing and are not marked as the latest stable release.

Long-form notes: [docs/releases/1.3.0-beta.4.md](docs/releases/1.3.0-beta.4.md).

### Added

- GGUF recognition adds PrismML `PTQ1_0`/`PQ2_0` ternary quantizations that require the PrismML fork and are never auto-recommended.

### Fixed

- Large ranged downloads now report a preparing phase instead of a silent 0 B/s window.
- Whole-folder deletion treats every recognized mmproj companion spelling as part of its model.
- A GGUF vision-encoder row is recommended only together with a recommended quantization.
- Model Details keeps Overview as the default tab for every recognized repository.
- Community links to a repository root now open it in Model Details instead of the browser.

## [1.3.0-beta.3] - 2026-11-17

Beta release of the upcoming `v1.3.0`; the artifacts are pre-release builds for testing and are not marked as the latest stable release.

Long-form notes: [docs/releases/1.3.0-beta.3.md](docs/releases/1.3.0-beta.3.md).

### Added

- Whole-model **Delete** now covers `Local` and `Friendly view` models, including their complete cache presence (#63).
- Analysis adds Weight Format rows for ONNX/TFLite/Flax/OpenVINO, more quantization methods, and a recommended-quant RAM budget.
- **Dataset Configs** presets download a whole config, and a manual filter that matches nothing now reports a notice.
- Plan and download accept batch shard ranges and exact-file selection, and Model Details adds a **Files** picker for individual paths.
- EXL2/EXL3 bitrate branches are analyzed, recommended and downloadable as whole-branch variants (#100).
- Service mode registers HFDesk with systemd, launchd or the Windows SCM and runs headless with its own runtime paths (#142).
- The Windows desktop build adds a tray app, Runtime/Logs window, structured logging options and local runtime/log endpoints (#141).
- The Windows desktop can install, update and start the service, with safer recovery defaults for new and existing registrations.
- Community browses Discussions and Pull Requests read-only, and repository links open in place with back/forward history (#135, #136).
- Gated repositories report a dedicated access state with token and agreement guidance instead of a partial analysis.

### Changed

- Repository validation now runs before route-key checks in plan requests, matching download requests.
- Filter-subdirectory downloads now apply over HTTP, while plan paths stay repository-relative and path filters are rejected.
- Diffusers component rows download exactly their recommended weight set, without conversions or extra variants.
- Dataset split membership has one precedence rule, with ambiguous overlapping shapes still refused.
- `hfdesk service status` reports persistent and runtime masks distinctly, both with exit code 0.
- Downloads hold one destination ownership scope and pin transfers to the resolved commit (#140).
- Staged multipart data is reused only under a proven identity, and unpinned planning is limited to proven branch-only endpoints (#140).
- Verification settings also govern LFS hashing, with size-only checks by default and no normal-path reread (#140).
- Mirror, rebuild and cache mutations now share the destination ownership admission used by downloads (#151).
- EXL branch discovery no longer depends on main-tree guesses, and nested quantization configs are recognized (#100).
- Metadata fetches are time-bounded per request, and duplicate-download detection uses one shared identity comparison (#151).
- README rendering and Hub link classification now have a single implementation (#135, #147).
- Remote tree paths must use canonical spelling instead of being normalized.

### Fixed

- Malformed repositories and colon/filter shorthand are rejected consistently, and empty filtered scans fail with a no-match error.
- Cache-mode concurrency no longer collapses behind bootstrap locks, and large deletions avoid file-descriptor exhaustion (#151).
- Flat-mode ownership keys are realm-relative, so shared mounts survive common-prefix moves (#151).
- A download no longer reports success while a busy ownership scope leaves a requested file missing (#140).
- Publication verifies range layout and payload length, while unproven staging records are preserved and cleanup stays under the destination scope (#140).
- Cancelling during a digest proof releases the partial handle, and shared staging requires the OS lock.
- A macOS update no longer unloads an already scheduled launchd start, and reinstalls keep `--flag=value` settings.
- Windows installs verify the registered image or reject unreadable registrations, accept execute-only programs, and keep cache paths, settings and autostart.
- Linux updates respect administrator drop-ins, runtime-only enablement and masked units, and wrapper prefixes no longer confuse flag parsing.
- Updates restart a running instance on the new program, refuse disabled, removed or partial registrations, and verify readiness from the started instance.
- Desktop and service coordination uses one liveness model, publishes URLs safely and checks first-install readiness.
- Service handover waits for jobs-state saves and settings writes under one bounded deadline.
- Proxy failures no longer leak credentials into logs or API errors (#141).
- mmproj companions are deletable groups and share one artifact-role rule across picker, cache metadata and selection (#138).
- Analysis accepts an explicit model/dataset selector, and the Hub link uses the effective endpoint (#135).
- Download warnings are retained in job state, with repo-wide resume warnings reported once.
- Local Cache dates ignore staging artifacts and interrupted-publication residue (#175).
- Excludes and path filters fold separators and case identically on every platform.

### Removed

- The unused invalid-repository sentinel, obsolete stale-timeout settings and staging-record heartbeat are gone (#140).
- Service installs now merge with an existing registration, keeping settings and running state the command does not name.

## [1.3.0-beta.1] - 2026-10-15

Beta release; see Beta limitations and compatibility below.

### Added

- Select a cache location and GGUF group for deletion in the cache UI; see partial-failure details when deletion is incomplete (#111, #125).
- Route downloads into optional per-type folders (LLM/GGUF, LLM/Safetensors, LLM, Audio, Diffusion, Embedding) via opt-in type routes (#62)
- `HF_TOKEN` environment variable support: the token is now resolved as `--token` flag, then `HF_TOKEN` env, then the config file token (#72)
- Docker: `PUID`/`PGID`/`UMASK` environment variables let NAS/homelab users run the container as their own UID/GID and control the file creation mask (#61)
- Docker: arbitrary-UID support — `docker run --user 568:568` and Kubernetes `securityContext.runAsUser`/`fsGroup` now work without the image user or an `/etc/passwd` entry (#61)
- Embed the HFDesk icon in Windows binaries and add Linux desktop integration (#54, #56)
- Add custom stepper controls for numeric settings (#58)

### Changed

- Correct misleading `HF_TOKEN` documentation in the library `Settings` docs to state that the hfdesk server reads the env var, while library callers pass the token explicitly (#72)
- Docker: by default, writable application state (settings, jobs, history, HF cache, local models) is consolidated under a single `/data` root, so one volume persists it; `HOME=/data`, `XDG_CONFIG_HOME=/data/.config`, `HF_HOME=/data/.cache/huggingface`, and `WORKDIR /data` (#61)
- Docker: the container starts as root only to apply PUID/PGID, then drops privileges; the app process runs non-root (default UID/GID 1000) unless `PUID=0`/`PGID=0` is set explicitly (#61)
- Docker: runtime UID/GID selection is numeric only and never modifies `/etc/passwd` or `/etc/group`, including account collisions; non-root startup supports a read-only root filesystem with all capabilities dropped and no-new-privileges when `/data` is writable (#71)
- Docker: the image no longer creates a named user/group or accepts `UID`/`GID` build arguments; the runtime identity is configured numerically via `PUID`/`PGID` (root drop) or `--user` (non-root), and the entrypoint's default identity remains `1000:1000`
- Upgrade `golang.org/x/net` to v0.55.0 to close reachable govulncheck findings in `x/net/html`; the minimum build toolchain is now Go 1.25 (#101)
- Preserve existing Hugging Face error messages while using actual HTTP status for namespace detection: HTTP 401/404 responses can trigger model/dataset fallback, HTTP 403 remains terminal, and transport failures retain their diagnostics even when their message contains status-like words (#125)

### Fixed

- Keep GGUF quant selections matched-only when README filenames contain the selected quant token, without treating README metadata as a second payload format; dataset split filters now use inferred file membership and fail clearly when relevant membership is ambiguous (#124).
- Read quantization metadata from Git-LFS-backed config files instead of silently losing it to pointer stubs, show quantization information for quantization-only repositories, and distinguish proven uniform precision, observed width variation, and unknown/incomplete precision in the quantized panel; also show `Not quantized: …` for excluded modules (#123).
- Analyze and plan/download previews honor the configured proxy and report proxy construction failures rather than falling back to direct planning requests (#104).
- Read analyzer metadata completely within the 10 MiB cap, recover completed leading quantization fields from oversized configs, and report unrecoverable overflow/read failures; root Transformers weights take precedence over ONNX exports while specialized model detection is preserved (#105).
- Recover stalled downloads and bound transport waits with deadlines; retry `429` and all `5xx`, fail non-retryable file responses without retrying, and keep optional verification metadata failures non-fatal (#97)
- Keep exact `HF_HUB_CACHE` storage consistent across downloads, cache operations, mirror, rebuild scripts, cleanup, and disk previews; freeze complete job destinations across restart and expose raw app-root/effective Hub metadata without persisting inherited defaults (#76)
- Preserve active and stored Hugging Face credentials during ordinary settings updates; persist token changes only for explicit set/clear requests, including concurrent updates and retries after persistence warnings (#74).
- Treat redacted token display values as preserve-only and avoid exposing complete short tokens in settings responses (#74).
- Save config files with owner-only Unix permissions and preserve the previous file when persistence fails (#74).
- Docker: the README example mounted the host cache to `/root/.cache/huggingface` while the image used `/home/hfdesk/.cache/huggingface`, so the Hugging Face cache was never persisted. Existing users must update their volume mount to `/data` (#61)
- Contain download destination and cache paths at their join boundaries, require canonical SHA-256 for remote hash values, honor `Retry-After` on size HEAD requests, and report stalled transfers as an explicit stall error instead of `context canceled` (#117)
- List repository trees recursively with `Link` pagination and bounded, context-cancellable retries, so repositories with more than 1,000 entries per directory are analyzed and planned completely instead of silently truncated; exceeding the request budget fails loudly rather than returning a truncated result, mirrors that ignore `recursive` or reject unknown query params keep working, and synchronous results have time to reach the client within the existing handler budget (#96)
- Place HF cache snapshot and friendly-view entries with a symlink to hardlink to copy fallback instead of skipping them where symlinks are unavailable (e.g. Windows without Developer Mode), so downloads always leave usable `snapshots/<commit>` entries and a friendly view; rebuild/`Sync` now recreates missing snapshot entries from the offline download manifest, one clear notice per root names the fallback in use, and selected-GGUF deletion handles hardlink/copy entries like their symlink counterparts (#99)
- Selected-GGUF deletion is durable across rebuild when tombstones are successfully recorded in the repository download manifest (`deleted`); if recording fails, the error is reported while deletion proceeds, so rebuild/repair may recreate those names. Recorded tombstones prevent recreation even when a retained payload (shared entry, retained alias, or failed blob unlink) keeps their content available; refused deletions record nothing (#99)
- Restore quant status after cache deletion (#59)
- Keep job-state persistence ordered and atomic (#80)
- Inject build version into Docker images and use the release tag as the artifact version source (#64, #69)

### Beta limitations and compatibility

- Docker now keeps writable application state under `/data` by default. Existing deployments should move their persisted volume to `/data` to retain settings, jobs/history, HF cache, and local models. Existing files in a mounted directory may retain their prior ownership; changing `PUID`/`PGID` does not recursively chown existing data (#61).
- Building from source requires Go 1.25 or newer (#101).
- Selected local deletion is specifically GGUF-group deletion, not general local-model or all-format deletion (issue #63 remains incomplete). The documented selected-delete platforms are Linux, Windows, and macOS; native Windows/macOS verification was unavailable. On Darwin, a process crash can leave a temporary private pin directory, and HFDesk does not automatically clean such orphans. Arbitrary external filesystem changes are not excluded atomically between final identity check and unlink.

## [1.2.2] - 2026-06-29

### Fixed

- Tighten README sanitizer allowlist to only allow safe HTML tags and attributes, fixing CodeQL alerts and preventing XSS via malformed README markdown (#52)
- Resolve README image assets through LFS URLs for gated/private repositories, fixing broken images in model cards for gated repos (#51)

### Changed

- Refine HFDesk icon and add Apple touch icons for better home screen/PWA experience (#53)

## [1.2.1] - 2026-06-27

### Fixed

- Delete stale `.part` files when a paused job is cancelled or dismissed, preventing disk leak from the pause → cancel and pause → dismiss sequences (#49)
- Scope partial-file cleanup to per-job in-flight files so a pause → cancel / pause → dismiss never touches a concurrent job's partials in the same repo (e.g. model + mmproj downloaded in parallel)

## [1.2.0] - 2026-06-26

### Added

- Download deduplication is now case-insensitive: files differing only by case are merged in the plan to prevent duplicate jobs (#46)
- Speed bar with live usage gauge on the Downloads tab: shows current transfer throughput and cap utilization (#43)
- Active Jobs page redesigned — Clean Monitor layout with Compact Strip for finished, paused, and cancelled jobs
- Speed presets: 5, 15, 25, 50 MB/s, and unlimited

### Fixed

- Preserve `DownloadedBytes` on job resume so progress does not drop back to zero after a pause, retry, or server restart (#42)
- Align speed bar with the combined redesign layout; fix pause freeze that stopped live speed updates
- Constrain speed bar max-width to prevent overflow on narrow viewports
- Match speed bar width to downloads section via shared `.jobs-page` container; fix overlap with app footer, white input background, and hidden spinner elements
- Speed bar now uses variable width matching the downloads section, removing the previous fixed max-width
- Delete stale `.part` files on explicit download cancel (#47)

### Security

- Fix CodeQL P0-P5 alerts across the codebase; path-safety hardening in `pkg/hfdownloader` (#45)

## [1.1.0] - 2026-06-26

### Added

- Download speed limit feature with configurable cap
- Inline speed cap display on Downloads tab

### Fixed

- Pre-existing concurrency bugs in Server.config and RateLimiter
- MTP (Multi-Token Prediction) variants are now treated as separate GGUF quantizations

### Changed

- Upgraded GitHub Actions to Node.js 24 compatible versions
- Updated workflow actions (checkout v7, upload-artifact v7)
- Added .graymatter to .gitignore

## [1.0.14] - 2026-06-18

### Fixed

- MTP (Multi-Token Prediction) companion GGUF files without a recognized quantization token are now filtered out of quantization lists. Files starting with `mtp-` (e.g. `mtp-gemma-4-26B-A4B-it.gguf`) are excluded unless they carry a proper quant label (e.g. `-BF16-MTP.gguf`), which still appear as selectable options.

## [1.0.13] - 2026-06-15

### Added

- Upstream mmproj discovery: when a GGUF repo has no local multimodal projector files, hfdesk now traverses the HF model card `base_model` chain (up to two hops) and checks the `{owner}/{name}-GGUF` sibling repo at each level. If found, the mmproj files are listed in the Vision Encoder section with a note showing the source repo (e.g. `Multimodal projector · upstream: unsloth/Qwen3.5-9B-GGUF`). The download button targets the upstream repo automatically.
- Model lineage tree in the GGUF Information panel. When a repo declares a `base_model` in its HF card, the provenance chain is shown as an indented tree (base model → finetune → quantized → this), matching the style of the HF model card. Built from the HF `/api/models` metadata; only shown when at least one ancestor is known.

### Changed

- Vision Encoder items now appear under a "Vision Encoder" section heading in the quantization list (previously fell back to the raw `vision_encoder` string).

### Fixed

- `isMMProjFile` now detects the mradermacher naming convention (`model.mmproj-f16.gguf`, `model.mmproj-Q8_0.gguf`) where the `mmproj` token is dot-separated rather than a leading prefix. Previously these files were misclassified as LLM quantizations (e.g. `F16`, `Q8_0`) and polluted the quant picker.
- Upstream mmproj downloads are now stored under the current model's folder instead of the upstream repo's own folder, so the on-disk cache layout matches the model selected in the UI. Previously a click on an upstream multimodal projector entry (one discovered on a base model's `-GGUF` sibling) saved the file under the upstream repo id and split the local layout between two owners.

## [1.0.12] - 2026-06-14

### Changed

- Pipeline tag text is no longer shown as a badge on model list rows; the full pipeline is still visible in the model detail panel. GGUF and local-cache badges are unchanged. This removes a source of visual noise and inconsistent truncation (e.g. "feature extracti" cut off at 16 characters).
- README links in the model description now underline on hover, making them easier to discover as interactive without adding visual weight at rest.
- Improved contrast of model detail tag chips (e.g. `pytorch`, `safetensors`) by raising the text color from muted to secondary.

### Fixed

- Multipart downloads discard stale part files when the file size, concurrency, or chunk layout changes, preventing silent corruption from incompatible resume data.

## [1.0.11] - 2026-06-12

### Changed

- Model detail panel now uses a single scroll instead of two nested scrolls (quantization list + README preview). Section headers stick to the top while scrolling. Contextual floating arrows appear: down-arrow at the bottom when scrolled to top, up-arrow at the top when scrolled down, both arrows visible in the middle.
- README screenshots were refreshed to match the current UI, including the model detail view with quantizations and the README description visible together.

## [1.0.10] - 2026-06-12

### Added

- Repository names in Active Jobs are now clickable and jump straight back to model analysis.

### Changed

- Redesigned the Settings page layout with proper scrolling, clearer section grouping, and a sticky save action.
- Refined the dark theme typography and text hierarchy, increased model row readability, and widened the analysis panel.

### Fixed

- Download deduplication is now filter-aware, so downloading a quant and its `mmproj` companion creates separate jobs instead of silently collapsing into one.
- Newly created queued jobs are broadcast to the UI immediately, so they appear in Active Jobs without waiting for a later state change.
- The refresh action now reloads the selected model reliably, and the Hugging Face Hub button lives in the model detail header.
- GGUF detection now recognizes more quant names correctly, handles `BF16` files properly, and filters out `*imatrix.gguf` companion files from quant lists.

## [1.0.9] - 2026-06-11

### Fixed

- Download speed reading is steadier: averaged over a longer window with EMA smoothing instead of a raw 4-second window.
- ETA no longer bounces by minutes: it is computed server-side from the whole-run average rate and displayed with coarse units (seconds only show under two minutes).
- The finalizing status now covers the per-file post-download work — part assembly, SHA-256 verification, and the cache store — which is where a large download actually spends its "stuck at 100%" time. Previously the status only appeared for the final manifest/friendly-view step and never appeared at all in local-folder mode.

## [1.0.8] - 2026-06-06

### Added

- Retry button on failed and cancelled downloads to restart them with their original settings.
- Full README renderer: server-side sanitized Markdown with GitHub-Flavored tables and code, relative image/link rewriting, an authenticated image proxy for gated repos, and lazy-loaded images.
- "Open on Hugging Face Hub" button in the model detail panel.
- Finalizing status on the job card while post-download processing (friendly view, manifest) runs, so a finished download no longer looks stuck at 100%.

### Changed

- Active Jobs now sorts by date added (newest first); completed downloads move to History automatically, while failed, cancelled, and paused jobs stay visible.
- Compact download rows and hide the redundant `main` revision label.
- Model analysis panel now shows the Description (README) below the quantizations list.
- Local cache page now defaults to the list view.
- Web UI version is read from the build automatically (no hardcoded number to edit each release).

### Fixed

- Pause button no longer goes missing after a download starts; it now appears when a queued job begins running.
- Quantization download buttons are disabled while that quant's download is active or queued, instead of letting it be started again.
- Download speed reading is smoothed so it no longer jumps around.
- `max-active` now limits concurrent download jobs: jobs above the limit queue and start as slots free, and lowering the limit re-queues the most-recently-started excess downloads so they auto-resume as slots free.
- Download speed now reflects current transfer throughput over a short window; resuming a partial download no longer shows an inflated speed from already-downloaded bytes.
- tools/reasoning capability badges now also show for cached models, detected from the repo name and tags.
- GGUF downloads now fetch only the selected quant's files (plus any mmproj companion) instead of also pulling the repo's config/tokenizer JSON, `README`, `.gitattributes`, and `fp16/` transformers metadata. Non-GGUF downloads (e.g. safetensors) still include their required config files.

## [1.0.7] - 2026-06-05

### Fixed

- GitHub Release descriptions now use the matching section from `CHANGELOG.md`.

## [1.0.6] - 2026-06-05

### Fixed

- Recognize APEX GGUF quantization profiles (`APEX_*`, `APEX_I_*`) instead of showing them as `Unknown`.
- Keep exact download matching working for hyphenated APEX profile filenames.

## [1.0.5] - 2026-06-05

### Removed

- Removed the obsolete multi-select download toolbar from analyzed model results.

## [1.0.4] - 2026-06-05

### Fixed

- Recognize `MXFP4_MOE` GGUF files instead of showing them as `Unknown`.
- Sort GGUF quantization choices from least-compressed/largest to most-compressed/smallest.

## [1.0.3] - 2026-06-05

### Fixed

- Release packaging now runs on pushed `v*` tags, so new binaries include the latest UI fixes.

## [1.0.2] - 2026-06-05

### Added

- Default download layout setting: choose HF cache layout or local `owner/model` folders for LM Studio-style storage.
- Extra local model folders in Settings for scan-only cache discovery.
- Local cache rows now show downloaded GGUF quantization types.
- Sticky `Download selected` action above selectable quantization lists.

### Fixed

- Removed the duplicate read-only HuggingFace cache directory field from Settings.
- Fixed Storage card overflow when Local files layout is selected.
- Preserved `UD_` quantization labels such as `UD_Q3_K_XL`.
- Improved model search clear button visibility and default model-list column width.

## [1.0.1] - 2026-06-04

### Fixed

- **Data race in WebSocket hub** (`internal/server/websocket.go`): `WSHub.Run()` was calling
  `delete(h.clients, client)` while holding an `RLock`. Since `ClientCount()` also acquires
  `RLock`, both could run concurrently, resulting in a concurrent map write + read (data race).
  Fixed by upgrading the broadcast case to a full write lock (`Lock`/`Unlock`).

- **OOM when mirroring large files** (`internal/server/mirror.go`): `copyFileForMirror` used
  `os.ReadFile` to read the entire source file into memory before writing it. For multi-GB model
  files this would exhaust RAM and crash the process. Replaced with streaming `io.Copy`.

- **Search ignores proxy config** (`internal/server/search.go`): `handleSearch` was creating a
  plain `&http.Client{}`, bypassing any proxy configured via `--proxy` or the settings API.
  Fixed by using `hfdownloader.BuildHTTPClient(s.config.Proxy)` so search requests honor the
  same proxy settings as downloads.
