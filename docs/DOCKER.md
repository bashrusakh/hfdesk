# Docker

The [README](../README.md#docker) has the short version; this page is the full
reference.

The dashboard has no built-in authentication; read [Network exposure and security](../README.md#network-exposure-and-security) before publishing its port.

## What lives under `/data`

The image keeps its default writable paths under one root, so a single volume
covers the default layout:

| Path | What it holds |
|---|---|
| `/data/.config/HFDesk` | Settings, jobs, history, and mirror targets. |
| `/data/.cache/huggingface` | The cache root: the Hub cache under `hub/`, with friendly views in `models/` and `datasets/`. |
| Wherever `--local-dir` points | Local model files, written only when you pass `--local-dir`. |

The image sets `HOME=/data`, `XDG_CONFIG_HOME=/data/.config`, and
`HF_HOME=/data/.cache/huggingface`.

## Native Xet helper

The shipped image runs HTTP-only: it contains the `hfdesk` binary but not the
optional `hfdesk-xet` helper, and it is built from source without an embedded
helper payload. That is a supported headless configuration, because HFDesk
falls back to HTTP downloads when no usable helper is available; the Xet path
is described in the [README](../README.md#native-xet-downloads).

If you build an image that includes the helper, place the platform-matched
executable next to the `hfdesk` binary (in this image, `/usr/local/bin/`).
HFDesk prefers that installed helper and never searches `PATH`; a binary built
with an embedded payload extracts the helper into the user cache under `/data`
when no installed helper is found. The helper's Xet cache root is separate
from the Hub model cache; hf-xet derives it from `HF_XET_CACHE`, then
`HF_HOME`, then `XDG_CACHE_HOME`, so with the image's `HF_HOME` it stays under
the `/data` volume, and `HF_XET_CACHE` can point it at another writable path.
hf-xet keeps no on-disk chunk cache for downloads, so the directory retains no
reusable downloaded chunks.

## Identity

`PUID` and `PGID` select the app's UID/GID (default `1000`); `UMASK`
sets the creation mask (default `022`). The entrypoint starts as root to set
ownership of `/data` itself, then drops privileges with `su-exec`. The volume
root is mode `1777`; existing files below it keep their ownership.

With Docker's `--user UID:GID`, HFDesk runs directly as that identity. Ensure
it can write to the mounted `/data` directory before starting the container.
A read-only root filesystem with all capabilities dropped is supported, as is
Kubernetes `runAsUser`/`runAsGroup` with `allowPrivilegeEscalation: false`:

```bash
docker run --rm --user 568:568 --read-only --cap-drop=ALL \
  --security-opt=no-new-privileges -p 127.0.0.1:8080:8080 \
  -v hfdesk-data:/data \
  ghcr.io/bashrusakh/hfdesk:latest
```
## Bind-mount paths

Docker Engine 23 and later resolve a relative host path in `docker run -v`
against the caller's working directory, and the path must start with `.`. Older
engines require an absolute path. So `-v ./hfdesk-data:/data` and
`-v .:/data` are bind mounts, while `-v hfdesk-data:/data` is a named volume.
Parent-relative sources such as `-v ../hfdesk-data:/data` require Docker Engine
28.2 or later.

| Source | What it does |
|---|---|
| `./hfdesk-data` | Binds a directory below the caller's working directory. |
| `.` | Binds the caller's working directory itself. |
| `hfdesk-data` | Creates or reuses a Docker named volume. |
| `../hfdesk-data` | Binds a parent directory; needs Engine 28.2 or later. |
| `"$PWD/hfdesk-data"` | Expands to an absolute path on the client. With a local daemon it works on every engine; the directory it binds is still the caller's working directory. With a remote daemon the path is resolved on the daemon host. |

`$PWD` is the shell's current directory. For service managers, cron, and CI,
use a literal absolute path because their working directory may differ.
`docker compose` resolves relative `./` sources beside the compose file.
With a remote daemon (`DOCKER_HOST` or another Docker context), Docker resolves
the path on the daemon host.

## Compose

The repository ships [`docker-compose.yml`](../docker-compose.yml). It mounts `./hfdesk-data:/data` next
to the compose file and sets `PUID`/`PGID` to `1000:1000`. Its current port mapping,
`8080:8080`, publishes on **all host interfaces**. Because HFDesk has no built-in
authentication, change the mapping to loopback before starting it for local access or a
same-host reverse proxy:

```yaml
ports:
  - "127.0.0.1:8080:8080"
```

Then start it:

```bash
docker compose up -d
```

For a proxy in another container, use a shared Docker network and keep the backend port
unpublished on public host interfaces.

## Upgrading

The cache root is `/data/.cache/huggingface`. Mount the volume at `/data` so
settings, jobs, history, and the cache persist together. To migrate an existing
cache, copy its contents into that directory; moving the cache directory itself
would create an extra `huggingface/huggingface` level.

```bash
mkdir -p /path/to/your/data/.cache/huggingface
cp -a ~/.cache/huggingface/. /path/to/your/data/.cache/huggingface/
```

If an existing bind-mounted data directory was written by a different UID, fix
ownership once. Use the UID/GID the container actually runs as: `PUID`/`PGID`
for a normal start, or the `--user` UID/GID when you pass `--user` (the
entrypoint ignores `PUID`/`PGID` then). Replace the UID/GID and the path with
your values:

```bash
sudo chown -R <uid>:<gid> /path/to/your/hfdesk-data
```

With `docker-compose.yml`, use the `PUID`/`PGID` set there (shipped default
`1000:1000`) and the `hfdesk-data` directory next to the compose file instead.

## Building the image

```bash
docker build -t hfdesk .
```

Version precedence is the `VERSION` build argument (used by release CI), then
the tracked `VERSION` file. The Docker tag `latest` is an alias, not a version.
A build without either version source fails.

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| Data is not persisted | The container has no volume at `/data`, or it uses a different named volume. | Mount one volume at `/data`. |
| Permission denied under `/data` | The selected container UID/GID cannot write to the bind mount. | Grant access to `<PUID>:<PGID>`, or to the UID/GID passed with `--user`. |
| The bind directory appeared somewhere unexpected | A `docker run` relative source is resolved from the caller's working directory, and a remote daemon resolves it on the daemon host. | Start Docker from the directory you mean, and use the intended absolute path instead of `$PWD`; compose resolves `./hfdesk-data` next to the compose file. |
| The old cache is ignored | The cache root is `/data/.cache/huggingface`. | Mount the volume at `/data`, or copy the host cache into `.cache/huggingface` as shown in [Upgrading](#upgrading). |
