# HFDesk

[![Release](https://github.com/bashrusakh/hfdesk/actions/workflows/release.yml/badge.svg)](https://github.com/bashrusakh/hfdesk/releases)
[![Go 1.26](https://img.shields.io/badge/Go-1.26-00ADD8?style=for-the-badge&logo=go&logoColor=white)](https://pkg.go.dev/github.com/bashrusakh/hfdesk)
[![License](https://img.shields.io/badge/license-Apache--2.0-22c55e?style=for-the-badge)](LICENSE)

**A self-hosted web dashboard for finding, analyzing, downloading, and managing Hugging Face models and datasets.**

HFDesk is a single Go binary with the web UI embedded. It runs locally, stores downloads on your own disks, and can also run in Docker or as a supervised service.

![HFDesk Models view: Hub search beside an open model card](docs/screenshots/hfdesk-models.png)

## Network exposure and security

HFDesk has **no built-in authentication**. Anyone who can reach its HTTP port can use the dashboard and API, including changing settings, starting downloads, and deleting cached files. Do not expose an unprotected instance to an untrusted network or the Internet.

The ordinary interactive command, `hfdesk`, listens on **`0.0.0.0:8080`** by default (all IPv4 interfaces). The browser opens `127.0.0.1:8080`, but that browser URL does **not** mean the server is bound to loopback. The interactive CLI's `--port` option changes only the port; it has no host-bind option. Restrict access with the host firewall or use one of the deployment modes below.

- **Docker:** publish the container port on host loopback, for example `127.0.0.1:8080:8080`. The shipped Compose file currently publishes `8080:8080` on all host interfaces; change it to `127.0.0.1:8080:8080` for local or same-host proxy access.
- **Background service:** the service binds to `127.0.0.1:8080` by default. Keep it there and put an authenticating reverse proxy in front when remote access is needed. If you change `--listen` to a non-loopback address, restrict direct access to the service port so the proxy cannot be bypassed.
- **Local browser caveat:** a web page opened on the same machine may still be able to reach a loopback service. A reverse proxy's login is not authentication built into HFDesk.

See [Service mode](docs/SERVICE.md#network-exposure) and [Docker](docs/DOCKER.md) before publishing a port.

## Install

Download a prebuilt binary for Linux, macOS, or Windows from the [Releases](https://github.com/bashrusakh/hfdesk/releases) page, either as a raw binary or as a per-platform archive (`hfdesk-<os>-<arch>-<tag>.tar.gz` on Linux and macOS, `.zip` on Windows) that also carries the platform's Xet helper where one exists and an install note. Releases include SHA-256 checksums in `checksums.txt`; verify the downloaded asset before running it.

The minimum Go version required to build from source is declared in [go.mod](go.mod). To install the CLI with Go:

```bash
go install github.com/bashrusakh/hfdesk/cmd/hfdesk@latest
```

Windows releases include two programs:

| Download | Intended use |
|---|---|
| `hfdesk_windows_amd64_<version>.exe` | Terminal, scripts, and service management. |
| `hfdesk-desktop_windows_amd64_<version>.exe` | Desktop use with a tray icon and Logs window. |

## Start

Run the binary:

```bash
hfdesk
```

HFDesk opens the dashboard at <http://127.0.0.1:8080>. Remember that the interactive server still listens on all IPv4 interfaces unless the host firewall restricts it.

| Option | Purpose |
|---|---|
| `--port 9090` | Change the HTTP port. It does not change the bind address. |
| `--no-open` | Do not open the browser automatically. |
| `--token hf_xxx` | Set a Hugging Face token for this run. |
| `--cache-dir /mnt/ssd/huggingface` | Choose the cache root. |
| `--local-dir /mnt/models` | Write real `owner/model` folders instead of the Hub cache layout. |
| `--stall-timeout 30s` | Set the no-progress timeout for a response body. |
| `--log-level debug`, `--log-file /var/log/hfdesk.log` | Set log verbosity and an optional rotating log file. |

## Docker

The official image is `ghcr.io/bashrusakh/hfdesk:latest`. One volume under `/data` persists settings, jobs, history, and the Hugging Face cache.

For local access or a reverse proxy running on the same host, bind the published port to loopback:

```bash
docker run --rm -p 127.0.0.1:8080:8080 \
  -v hfdesk-data:/data \
  ghcr.io/bashrusakh/hfdesk:latest
```

The image supports `PUID` and `PGID` (default `1000`) and `UMASK` (default `022`). The repository's Compose example is [docker-compose.yml](docker-compose.yml); its current port mapping publishes on all host interfaces, so change it to `127.0.0.1:8080:8080` before using it for local-only access. Read the [Docker reference](docs/DOCKER.md) for storage, permissions, upgrades, and Compose details.

## What it does

### Find and inspect

Search Hugging Face models and datasets, inspect repository files and README content, and browse discussions and pull requests. Analysis identifies GGUF quantizations, groups shards, estimates size and RAM, and can recommend an artifact. EXL2/EXL3 branches are treated as whole downloadable variants.

![Model analysis with GGUF quantization rows, sizes, RAM estimates, and a recommended pick](docs/screenshots/hfdesk-analysis.png)

### Download and resume

Parallel connections, resumable partial files, retries, verification, speed limits, and a queue for concurrent jobs. Each job reports its stage, progress, speed, and ETA; pause, cancel, and retry are available where the job state allows them.

![Active Jobs with a running download, speed limit, progress, and pause and cancel actions](docs/screenshots/hfdesk-jobs.png)

### Native Xet downloads

For Xet-backed files, HFDesk can reconstruct the download through the optional `hfdesk-xet` helper, a local sidecar built on the official hf-xet Rust stack. An installed helper must be a platform-matched executable named `hfdesk-xet` (`hfdesk-xet.exe` on Windows) in the directory of the running HFDesk executable; HFDesk does not search `PATH`.

Releases deliver the helper in three forms:

| Form | What you get |
|---|---|
| Raw binaries | `hfdesk_<os>_<arch>_<tag>[.exe]`, plus a separate `hfdesk-xet_<os>_<arch>_<tag>[.exe]` where the platform has a helper. |
| Archive bundle | `hfdesk-<os>-<arch>-<tag>.tar.gz` (Linux, macOS) or `.zip` (Windows) with the platform's binaries, a README/install note, and the helper where the platform has one. |
| Single binary | The `hfdesk` binary embeds the helper for its platform; on first use HFDesk extracts it to a private content-addressed directory under `HFDesk/xet-helper` in the per-user cache, verifies it by SHA-256, and runs it from there. |

Helper builds exist for Linux amd64, macOS arm64, and Windows amd64, so only those release binaries embed a payload; macOS amd64 and Linux arm64 releases have no helper and stay HTTP-only. After placing a downloaded Unix helper beside `hfdesk` as `hfdesk-xet`, mark it executable (`chmod +x hfdesk-xet`); `hfdesk-xet.exe` on Windows needs no such step. An embedded helper always wins: HFDesk runs its verified extracted copy and never launches an adjacent installed helper, which is used only by builds that embed none. The Linux RPM installs the Linux helper next to `hfdesk`, and the Docker image stays HTTP-only. When the helper is absent or incompatible, or the endpoint serves no Xet metadata, the download continues over HTTP, so Xet support is never required, and no Python, pip, Git or git-xet installation is involved. File payloads are written directly to the download's staging file and never cross the helper's IPC channel.

Native Xet is opt-in: the Native Xet downloads setting (`xetEnabled` in the API, `xet-enabled` in the config file) must be enabled, and an `hfdesk-xet` helper must be installed. While a speed limit is active, HFDesk keeps new transfers on HTTP, because the speed limit does not bound the helper's transfer; an already-running Xet transfer is not interrupted. The transport works in whole units: resume continues from a durable unit boundary, and progress is reported from durable checkpoints, not network reads, so there is no byte-level speed or ETA. The Xet cache directory (`HF_XET_CACHE`, then `HF_HOME`, then `XDG_CACHE_HOME`; `~/.cache/huggingface/xet` by default) is hf-xet's own working directory, separate from the Hugging Face model cache HFDesk manages. hf-xet keeps no on-disk chunk cache for downloads (upstream disabled it), so it retains no downloaded chunks and does not warm a later or resumed download; resume state lives in HFDesk's staging record.

### Manage local storage

Browse the Hugging Face cache, friendly `models/` and `datasets/` views, and additional model folders. Inspect sizes, rebuild friendly links, and remove a repository or selected quantization while shared cache blobs remain protected.

![Local Cache with storage totals, search, filters, and per-repository sizes](docs/screenshots/hfdesk-cache.png)

### Mirror and history

Compare local storage with a NAS, USB drive, or another directory; push or pull missing files and opt into verification or stricter sync options. Completed and failed jobs remain in History with their revision, size, result, and destination.

![Mirror targets and sync controls for a NAS, USB drive, or another machine](docs/screenshots/hfdesk-mirror.png)

![Download history with repository, status, file count, size, time, and output directory](docs/screenshots/hfdesk-history.png)

## Configure

**Configuration file.** HFDesk searches for `hfdesk.json`, `hfdesk.yaml`, or `hfdesk.yml` in the current working directory, then beside the executable, then in the per-user configuration directory. The default per-user locations are:

| Platform | Default directory |
|---|---|
| Linux | `~/.config/HFDesk` (or `$XDG_CONFIG_HOME/HFDesk`) |
| macOS | `~/Library/Application Support/HFDesk` |
| Windows | `%AppData%\HFDesk` |

Settings saved from the UI are written to the configuration file selected for that run.
To remove a configured proxy, clear its URL in Settings and save, or use Reset
defaults and save. Saving unrelated settings leaves the proxy unchanged.
If another tab changes the proxy before you save a proxy edit, the save is
rejected; reload Settings and reapply your changes.

**Hugging Face token.** The precedence is `--token`, then `HF_TOKEN`, then the config file:

```bash
HF_TOKEN=hf_xxx hfdesk
```

A supervised service uses its own configuration file and deliberately ignores `HF_TOKEN`.

**Cache and output paths.** `--cache-dir` selects the cache/friendly-view root; otherwise HFDesk uses `HF_HOME`, then the standard Hugging Face cache location. The Hub cache normally lives under `<cache root>/hub`; a non-empty `HF_HUB_CACHE` selects that Hub directory directly. `--local-dir` writes ordinary `owner/model` folders instead of the cache layout. Settings also supports per-type destination folders for GGUF, Safetensors/LLM, Audio, Diffusion, and Embedding downloads.

Example configuration:

```json
{
  "token": "hf_xxx",
  "cache-dir": "/mnt/ssd/huggingface",
  "connections": 8,
  "max-active": 3,
  "multipart-threshold": "32MiB",
  "verify": "size",
  "retries": 4,
  "endpoint": "https://huggingface.co",
  "proxy": {
    "url": "socks5://proxy.internal:1080",
    "username": "user",
    "password": "pass",
    "no_proxy": "localhost,127.0.0.1"
  }
}
```

Configuration may contain credentials in plaintext. On Unix, HFDesk creates its configuration file with owner-only permissions (`0600`); protect existing files and backups as well.

![Settings with storage layout, local folders, type folders, and transfer controls](docs/screenshots/hfdesk-settings.png)

## Windows desktop app

The desktop build is intended for everyday Windows use; the console build is used for
terminals, scripts, and service commands. Keep the two executables from the **same release**
beside each other when using the desktop app's service installation flow.

The Windows release binaries embed the Windows amd64 Xet helper and run its
verified extracted copy from the private helper cache, even when `hfdesk-xet.exe`
is installed beside the running executable; an adjacent helper is used only by
builds without an embedded payload. If the embedded helper cannot be extracted
or started, downloads keep the HTTP path. For a build without a payload, install
`hfdesk-xet.exe` next to `hfdesk-desktop.exe` for desktop downloads and next to
`hfdesk.exe` for the Windows service.

The desktop app lives in the system tray. A left click opens the **Logs** window; the tray
menu includes **Open HFDesk**, **Install service…**, service actions, and **Quit HFDesk**.
The Logs window requires the
[Microsoft Edge WebView2 Evergreen runtime](https://developer.microsoft.com/microsoft-edge/webview2/).
Without it, HFDesk reports the missing runtime while the server, tray icon, and web UI keep
working. See [the Windows desktop host reference](docs/SERVICE.md#the-windows-desktop-host).

## Run as a service

HFDesk can run under systemd (Linux), launchd (macOS), or the Windows Service Control Manager, with a separate config, state, and log directory.

```bash
hfdesk service install
hfdesk service start
hfdesk service status
```

The service binds to loopback (`127.0.0.1:8080`) by default. Use `--listen` only when installing the service; for remote access, follow the security guidance above and block direct access to the backend port.

See [Service mode](docs/SERVICE.md) for scopes, paths, lifecycle semantics, credentials, logs, upgrades, and the Windows desktop host.

## Reverse proxy

When a reverse proxy fronts HFDesk, add authentication at the proxy and block direct access to the backend port. The WebSocket endpoint `/api/ws` requires the browser's `Origin` to match the forwarded `Host` (including port). Use HTTP/1.1 and forward `Upgrade` and `Connection`; preserve the browser's `Host` header.

## Build and test

Requires Go 1.26 or newer:

```bash
git clone https://github.com/bashrusakh/hfdesk
cd hfdesk
go build -o hfdesk ./cmd/hfdesk
./hfdesk
```

Run the test suite:

```bash
go test ./...
go test ./... -race
```

The Windows desktop build has additional GUI resources and is separate from the console binary; see the [service reference](docs/SERVICE.md#the-windows-desktop-host) for its desktop-host behavior.

## Documentation

- [API reference](docs/API.md) — local HTTP and WebSocket API.
- [Service reference](docs/SERVICE.md) — service installation, lifecycle, scopes, and platform-specific behavior.
- [Docker reference](docs/DOCKER.md) — container paths, permissions, Compose, and upgrades.
- [Downloader contract](pkg/hfdownloader/doc.go) — canonical downloader, resume, verification, and cache-correctness rules.
- [Changelog](CHANGELOG.md) and [long-form release notes](docs/releases/README.md).
- [Contributing](CONTRIBUTING.md) and [agent guidance](AGENTS.md).

## Credits

HFDesk is a fork of [bodaay/HuggingFaceModelDownloader](https://github.com/bodaay/HuggingFaceModelDownloader). Original copyright and license notices are retained. Licensed under the [Apache License 2.0](LICENSE).
