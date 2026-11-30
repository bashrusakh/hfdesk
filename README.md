# HFDesk

[![Release](https://github.com/bashrusakh/hfdesk/actions/workflows/release.yml/badge.svg)](https://github.com/bashrusakh/hfdesk/releases)
[![Go 1.26](https://img.shields.io/badge/Go-1.26-00ADD8?style=for-the-badge&logo=go&logoColor=white)](https://pkg.go.dev/github.com/bashrusakh/hfdesk)
[![License](https://img.shields.io/badge/license-Apache--2.0-22c55e?style=for-the-badge)](LICENSE)

**A local web dashboard for finding, analyzing, downloading, and managing
Hugging Face models and datasets.**

One static binary with the UI built in. Start it, and the dashboard opens in
your browser; everything it downloads stays on your machine.

![HFDesk Models view: Hub search beside an open model card](docs/screenshots/hfdesk-models.png)

*Search the Hub on the left, read a repository in place on the right.*

## Install

**Download a release.** Prebuilt Linux, macOS, and Windows binaries are on the
[Releases](https://github.com/bashrusakh/hfdesk/releases) page, alongside a
Linux RPM. Every release ships a `checksums.txt` with SHA-256 sums, and file
names carry the release tag (`hfdesk_linux_amd64_v1.3.0`,
`hfdesk_darwin_arm64_v1.3.0`).

**Install with Go.** Go 1.26 or newer is required (see [`go.mod`](go.mod)):

```bash
go install github.com/bashrusakh/hfdesk/cmd/hfdesk@latest
```

**Use Docker.** The official image is `ghcr.io/bashrusakh/hfdesk:latest` — see
[Docker](#docker).

Windows has two builds; pick the one that fits (details in
[Windows desktop app](#windows-desktop-app)):

| Download | Use it for |
|---|---|
| `hfdesk_windows_amd64_v1.3.0.exe` | a terminal, a script, a service |
| `hfdesk-desktop_windows_amd64_v1.3.0.exe` | everyday desktop use |

Start it:

```bash
hfdesk
```

HFDesk opens the dashboard at [http://127.0.0.1:8080](http://127.0.0.1:8080)
automatically. Common options:

| Option | What it does |
|---|---|
| `--port 9090` | Serve on another port. |
| `--no-open` | Do not open the browser automatically. |
| `--token hf_xxx` | Pass a Hugging Face token. |
| `--cache-dir /mnt/ssd/huggingface` | Choose the cache root. |
| `--local-dir /mnt/models` | Write real `owner/model` folders instead of the cache layout. |
| `--log-level`, `--log-file` | Set log verbosity or write a rotating log file. |

## A quick tour

Three habits run through the app: look before you download, never lose a
finished byte, and keep the layout you already have.

### Find and inspect

Search models and datasets on the Hub, sort by downloads or filter by type,
and open a repository without leaving the dashboard. The repository's README
renders in place, the **Files** tab shows the exact tree with tri-state
selection, and **Community** lists discussions and pull requests.

The analysis inspects the repository and gives you GGUF quantization rows with
size, RAM estimate, and quality, plus a recommended pick. Sharded GGUF files are
grouped into one choice, and EXL2/EXL3 bitrate branches download whole. Storage
chips above the model list show free space before you commit to a download.

![Model analysis with GGUF quantization rows, sizes, RAM estimates, and a recommended pick](docs/screenshots/hfdesk-analysis.png)

*Every quantization in one table, with the recommended row marked.*

### Download and resume

Downloads run with parallel connections per file and resumable partials;
transient failures retry. Each job shows its stage, progress, speed, and ETA,
and you can pause, cancel, or retry it. The concurrent-download limit caps how
many jobs run at once and queues the rest in order.

![Active Jobs with a running download, speed limit, progress, and pause and cancel actions](docs/screenshots/hfdesk-jobs.png)

*Live jobs, with transfer state and controls in one place.*

### Keep the cache in order

Browse the standard Hugging Face cache, the friendly `models/` and `datasets/`
views, and extra model folders such as `D:\Models` from LM Studio. See sizes
and file counts, filter the list, rebuild friendly links, and delete a whole
model — or remove one quantization while the blobs other entries still use
stay in place.

![Local Cache with storage totals, search, filters, and per-repository sizes](docs/screenshots/hfdesk-cache.png)

*One browser for the Hub cache, friendly views, and added model folders.*

### Mirror to another drive

Point HFDesk at a NAS, a USB drive, or another machine. Compare both sides,
push only what is missing, pull files back, or opt into verify, force, and
delete-extra for a sync.

![Mirror targets and sync controls for a NAS, USB drive, or another machine](docs/screenshots/hfdesk-mirror.png)

*Compare, push, pull, and opt into the stricter sync checks.*

### Review what happened

Every completed or failed job lands in History with its repository, revision,
file count, size, when it finished, result, and output directory.

![Download history with repository, status, file count, size, time, and output directory](docs/screenshots/hfdesk-history.png)

*A record of completed and failed downloads.*

## Configure

**Config file.** HFDesk looks for `hfdesk.json`, `hfdesk.yaml`, or `hfdesk.yml`
in the directory you start it from, then in the binary's directory, then in your
per-user config directory. On Linux that directory is `$XDG_CONFIG_HOME/HFDesk`
(default `~/.config/HFDesk`); on macOS it is
`~/Library/Application Support/HFDesk`, and on Windows `%AppData%\HFDesk`. If no
file exists, the per-user `hfdesk.json` is used. HFDesk writes settings saved in
the UI to the file in use and updates an existing file in place.

**Token.** HFDesk resolves the Hugging Face token as `--token`, then `HF_TOKEN`,
then the config file:

```bash
HF_TOKEN=hf_xxx hfdesk
```

A supervised service reads the token from its own config file and ignores
`HF_TOKEN`.

**Cache and local files.** `--cache-dir` sets the root for the friendly
`models/` and `datasets/` folders, falling back to `HF_HOME`, then
`~/.cache/huggingface`. The Hub cache lives in `<cache root>/hub`; a non-empty
`HF_HUB_CACHE` selects that exact directory instead:

```bash
HF_HUB_CACHE=/mnt/shared-hf-store hfdesk --cache-dir /mnt/friendly-views
```

`--local-dir` writes real `owner/model` folders instead of the cache layout.
You can also send downloads to a folder per model type under **Type folders**
in Settings — **GGUF models**, **Safetensors / LLM**, **Audio**, **Diffusion**,
and **Embedding**.

A config file with the common settings:

```json
{
  "token": "hf_xxx",
  "cache-dir": "/mnt/ssd/huggingface",
  "connections": 8,
  "max-active": 3,
  "multipart-threshold": "32MiB",
  "verify": "size",
  "retries": 4,
  "endpoint": "https://huggingface.co"
}
```

**Proxy.** Add a proxy block:

```json
{
  "proxy": {
    "url": "socks5://proxy.internal:1080",
    "username": "user",
    "password": "pass",
    "no_proxy": "localhost,127.0.0.1"
  }
}
```

> [!WARNING]
> Saved configuration can contain credentials in plaintext. On Unix the file is
> created owner-only (`0600`).

![Settings with storage layout, local folders, type folders, and transfer controls](docs/screenshots/hfdesk-settings.png)

*Settings cover the cache layout, type folders, transfer limits, and verification.*

The storage fields the API reports are described in
[docs/API.md](docs/API.md#settings).

## Run it your way

### Windows desktop app

Windows ships a console binary for terminals, scripts and services, and a
desktop app for everyday use. Pick one in [Install](#install); the desktop app
needs the console program of the same release beside it to install the service.

The desktop app lives in the tray. A left click opens **Logs** — server status,
active jobs and live records, with actions when the server does not answer —
and the menu offers **Open HFDesk**, **Install service…** (it asks first, then
requests administrator rights), the service actions, and **Quit HFDesk**.

The Logs window needs the [Microsoft Edge WebView2 Evergreen runtime](https://developer.microsoft.com/microsoft-edge/webview2/).
Without it HFDesk says so, and the server, tray icon and web UI keep working.
Details: [docs/SERVICE.md](docs/SERVICE.md#the-windows-desktop-host).

### As a background service

HFDesk can run headless under systemd, launchd, or the Windows Service Control
Manager:

```bash
hfdesk service install
hfdesk service status
```

A service installation binds loopback by default (`127.0.0.1:8080`).

```bash
hfdesk service install --listen 0.0.0.0:8080
```

> [!WARNING]
> The dashboard has no authentication: no supported flag, config key or
> setting enables one. Anyone who can reach the port can use it, including
> deleting cached models. A web page open in a browser on the same machine may
> also be able to send such requests to a loopback service, so loopback binding
> does not fully protect cached models. An interactive `hfdesk` listens on every
> interface by default; a service listens on loopback. Expose either one beyond
> your own machine only on a trusted network, or behind an authenticating proxy,
> with the instance reachable only through that proxy.

See [docs/SERVICE.md](docs/SERVICE.md) for scopes, state paths, credentials,
logs, upgrades, and platform notes.

### Docker

Use this for a NAS or home server. Settings, jobs, history and the cache live
under `/data`, so one volume keeps all of it:

```bash
docker run --rm -p 8080:8080 \
  -v hfdesk-data:/data \
  ghcr.io/bashrusakh/hfdesk:latest
```

The container publishes on every interface, and the dashboard has no
authentication; read [the exposure warning](#as-a-background-service) before
exposing it.

To own the files, run as your user. `PUID` and `PGID` set the UID/GID (default
`1000`); `UMASK` sets the file creation mask (default `022`):

```bash
docker run --rm -p 8080:8080 \
  -e PUID=1026 -e PGID=100 -e UMASK=002 \
  -v "$PWD/hfdesk-data":/data \
  ghcr.io/bashrusakh/hfdesk:latest
```

For a non-root container, pass `--user`; `/data` must be writable by that
UID/GID. Bind paths, upgrades and troubleshooting: [docs/DOCKER.md](docs/DOCKER.md).

### Reverse proxy

Use this when HFDesk sits behind a proxy or TLS terminator. The dashboard keeps
jobs live over `/api/ws`: the proxy must speak HTTP/1.1, forward `Upgrade` and
`Connection`, and pass the browser's `Host` through unchanged.

HFDesk accepts the handshake only when the browser's `Origin` matches `Host`,
host and port; a rewritten `Host` gets `403`; the connection status then shows
`Live updates unavailable — reverse-proxy setup` when the health check succeeds,
or `Offline` when it fails. The HTTP API is separate.

An nginx example (the `map` goes in `http`, the `location` in `server`):

```nginx
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

server {
    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $http_host;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
    }
}
```

Details and verification: [docs/REVERSE-PROXY.md](docs/REVERSE-PROXY.md).

## Build from source

Requires Go 1.26 (see [`go.mod`](go.mod)):

```bash
git clone https://github.com/bashrusakh/hfdesk
cd hfdesk
go build -o hfdesk ./cmd/hfdesk
./hfdesk
```

Run the tests:

```bash
go test ./...
go test ./... -race
```

<details>
<summary>Windows desktop build</summary>

The desktop build uses the GUI subsystem and an embedded resource for the icon
and application manifest:

```bash
go install github.com/akavel/rsrc@v0.10.2
go run ./cmd/hfdesk/genico.go
rsrc -ico cmd/hfdesk/hfdesk.ico -manifest cmd/hfdesk-desktop/hfdesk.manifest -o cmd/hfdesk-desktop/resource_windows_amd64.syso
go build -ldflags "-H=windowsgui" -o hfdesk-desktop.exe ./cmd/hfdesk-desktop
```

Cross-compile the desktop build from another operating system:

```bash
GOOS=windows go build -ldflags "-H=windowsgui" -o hfdesk-desktop.exe ./cmd/hfdesk-desktop
```

A build without the flag or the resource still works, but opens a console
window, and the app explains how to rebuild it correctly.

</details>

## Documentation

- [docs/API.md](docs/API.md) — the local JSON API reference
- [docs/SERVICE.md](docs/SERVICE.md) — service mode reference
- [docs/DOCKER.md](docs/DOCKER.md) — Docker reference
- [docs/REVERSE-PROXY.md](docs/REVERSE-PROXY.md) — reverse proxy reference
- [pkg/hfdownloader/doc.go](pkg/hfdownloader/doc.go) — downloader and cache
  correctness contract
- [CHANGELOG.md](CHANGELOG.md) — release history, with long-form notes in
  [docs/releases](docs/releases/README.md)
- [CONTRIBUTING.md](CONTRIBUTING.md) — commit and pull request conventions

## Credits

HFDesk is a fork of
[bodaay/HuggingFaceModelDownloader](https://github.com/bodaay/HuggingFaceModelDownloader).
Original copyright and license notices are retained. Licensed under the
[Apache License 2.0](LICENSE).
