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

The two Windows files are the same program with the same configuration and
options: the console binary for terminals, scripts, and services, and the
desktop binary for everyday use. The desktop build is a GUI program and never
opens a console window. Keep the pair together — installing the Windows service
from the desktop app needs the console program of the same release in the same
folder.

A left click on the tray icon opens **Logs**, which shows server status, active
jobs, and live log records — or an honest failure state with actions when the
address does not answer. The tray menu offers **Open HFDesk**, **Logs**, a
**Service** submenu with the service state and **Install service…**, **Start
service**, **Stop service**, **Update service**, **Delete service**, and **Quit
HFDesk**.

**Install service…** asks first, then requests administrator rights. The service
is a second HFDesk with separate data under `%ProgramData%\HFDesk`, so the
desktop app's settings, jobs, and models are not shared. Full behavior is in
[docs/SERVICE.md](docs/SERVICE.md#the-windows-desktop-host).

**Tray companion.** With the service installed, the desktop app can sit in the
tray beside it without running its own server, and it comes back in that mode
after a service installation.

**Portability.** HFDesk stays portable: the only file it can download is the
missing paired console program, from its own official release, on request and
after checksum verification.

**Requirements.** The Logs window needs the
[Microsoft Edge WebView2 Evergreen runtime](https://developer.microsoft.com/microsoft-edge/webview2/);
when it is missing, HFDesk says so, and the server, tray icon, and web UI all
keep working. A second launch detects the running instance and opens its web UI
instead of starting another server.

The desktop app writes a rotating log to
`%LocalAppData%\HFDesk\logs\hfdesk.log`, shown live in the Logs window. Both
builds accept the logging options:

```bash
hfdesk --log-level debug
hfdesk --log-file /var/log/hfdesk.log
```

`--log-level` sets the minimum level (`debug`, `info`, `warn`, `error`;
default `info`); `--log-file` writes a rotating log file.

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
> deleting cached models. An interactive `hfdesk` listens on every interface
> by default; a service listens on loopback. Expose either one beyond your
> own machine only on a trusted network, or behind a proxy that authenticates.

See [docs/SERVICE.md](docs/SERVICE.md) for scopes, state paths, credentials,
logs, upgrades, and platform notes.

### Docker

Use this for a NAS or home server. One volume holds everything you need to
keep: settings, jobs, history and the cache all live under `/data`.

```bash
docker run --rm -p 8080:8080 \
  -v hfdesk-data:/data \
  ghcr.io/bashrusakh/hfdesk:latest
```

Run as your own user:

```bash
docker run --rm -p 8080:8080 \
  -e PUID=1026 -e PGID=100 -e UMASK=002 \
  -v "$PWD/hfdesk-data":/data \
  ghcr.io/bashrusakh/hfdesk:latest
```

`PUID` and `PGID` set the UID/GID the app runs as (default `1000`); `UMASK`
sets the file creation mask (default `022`).

For a non-root container, pass `--user` (Kubernetes: `runAsUser` /
`runAsGroup`, `allowPrivilegeEscalation: false`); the entrypoint execs the app
directly:

```bash
docker run --rm --user 568:568 --read-only --cap-drop=ALL \
  --security-opt=no-new-privileges -p 8080:8080 \
  -v hfdesk-data:/data \
  ghcr.io/bashrusakh/hfdesk:latest
```

`/data` must be writable by that UID/GID; non-root startup never repairs
permissions. The cache root inside the image is `/data/.cache/huggingface`, so
mount the volume at `/data` when you upgrade.

| Symptom | Fix |
|---|---|
| The bind directory appeared somewhere unexpected | `-v ./hfdesk-data:/data` is relative to where you run Docker, and a bare `-v hfdesk-data:/data` is a named volume. `"$PWD/hfdesk-data"` makes the path absolute but follows your working directory; use the intended absolute path. A remote daemon (`DOCKER_HOST` or a context) resolves the path on the daemon host. |
| Permission denied on the data directory | `sudo chown -R 1026:100 "$PWD/hfdesk-data"`, with your PUID/PGID and host source. For a `--user` run, use that UID/GID instead — the entrypoint ignores PUID/PGID then. With `docker-compose.yml`, use its `1000:1000` default and the directory next to the file. |

Full notes: [docs/DOCKER.md](docs/DOCKER.md).

### Reverse proxy

Use this when HFDesk sits behind nginx or Nginx Proxy Manager. The UI keeps jobs
live over `/api/ws`; after three consecutive failed attempts the connection
status shows `Live updates unavailable — reverse-proxy setup` (or `Offline` when
the health check fails) and retries every three seconds. Two rules:

- **Upgrade over HTTP/1.1.** The proxy's connection to HFDesk must be HTTP/1.1,
  with the hop-by-hop `Upgrade` and `Connection` headers forwarded.
- **Pass the browser's `Host` through.** For the `/api/ws` handshake, an empty
  `Origin` (native clients) or an exact host-and-port match with `Host` is
  allowed; anything else is `403`. The HTTP API uses a separate CORS policy,
  and there is no origin allowlist to configure.

Add the `map` in `http` and the `location` block in `server`:

```nginx
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}
```

```nginx
location / {
    proxy_pass http://127.0.0.1:8080;
    proxy_http_version 1.1;
    proxy_set_header Host $http_host;
    proxy_set_header Upgrade $http_upgrade;
    proxy_set_header Connection $connection_upgrade;
    proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
    proxy_set_header X-Forwarded-Proto $scheme;
}
```

`$http_host` is the raw `Host` header and keeps the browser's port; `$host` drops
it and the origin check then rejects the upgrade.

On Nginx Proxy Manager, enable **Websockets Support** on the proxy host. NPM
2.17.1 and later forward the browser's `Host`, including a non-standard port;
2.16 and earlier forward `$host`, so a public URL with a port needs 2.17.1 or
later.

Verify through the proxy. Replace the scheme and both host occurrences with the
public URL the browser uses — `http://` for an HTTP-only proxy, `https://`
behind TLS:

```bash
curl -i --http1.1 --max-time 3 \
  -H 'Connection: Upgrade' \
  -H 'Upgrade: websocket' \
  -H 'Sec-WebSocket-Version: 13' \
  -H 'Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==' \
  -H 'Origin: https://hfdesk.example.com' \
  https://hfdesk.example.com/api/ws
```

| Result | Meaning |
|---|---|
| `101` | Upgrade forwarded. curl keeps the socket open and ends with the expected `curl: (28)` timeout. |
| `400` | Upgrade headers were not forwarded, or `Sec-WebSocket-*` was stripped. |
| `403` | `Origin` and `Host` disagree, usually because `Host` was rewritten. |

Full notes: [docs/REVERSE-PROXY.md](docs/REVERSE-PROXY.md).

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
