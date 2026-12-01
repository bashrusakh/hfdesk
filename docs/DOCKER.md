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
`HF_HOME=/data/.cache/huggingface`. The layout therefore does not depend on a
named image user or an `/etc/passwd` entry.

## Identity

`PUID` and `PGID` choose the UID/GID the app runs as (default `1000`), and
`UMASK` sets the file creation mask (default `022`). The container starts as
root only so the entrypoint can apply that identity and drop with `su-exec`.
The image creates no user or group.

`/data` is mode `1777`, so any UID can create its own state. The root entrypoint
changes the ownership of `/data` itself only: the change is non-recursive and
symlink-safe, and it never descends into the tree. `/etc/passwd` and `/etc/group`
are never edited.

`--user` skips the privilege drop and execs the app directly; `/data` must be
writable by that UID/GID and HFDesk never repairs permissions. `--read-only`
together with `--cap-drop=ALL` works, and Kubernetes can use `runAsUser`/
`runAsGroup` with `allowPrivilegeEscalation: false`:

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
| `hfdesk-data` | Creates or reuses a named volume, not a host directory. |
| `../hfdesk-data` | Binds a parent directory; needs Engine 28.2 or later. |
| `"$PWD/hfdesk-data"` | Expands to an absolute path on the client. With a local daemon it works on every engine; the directory it binds is still the caller's working directory. With a remote daemon the path is resolved on the daemon host. |

`$PWD` is the shell's current directory. A service manager, cron job, or CI
runner that does not expand it, or that starts elsewhere, needs a literal
absolute path. `docker compose` is different again: it resolves a relative `./`
source against the directory of the compose file, not the caller's working
directory. With a remote daemon (`DOCKER_HOST` or another Docker context),
Docker resolves the path on the daemon host, not on the machine running the CLI.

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

A proxy in another container can instead reach HFDesk over a shared Docker network; do not
publish an unauthenticated backend to the public network just to make it reachable by a proxy.

## Upgrading

The cache root moved to `/data/.cache/huggingface`. Mount your volume at
`/data` (recommended), so settings, jobs, history, and the cache persist
together, or seed the volume from an old host cache. Copy the contents, not the
directory: if the destination already exists, `mv` would nest the old cache as
`huggingface/huggingface`.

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

The `VERSION` build-arg has the highest precedence: CI passes the release tag.
Without it, a local build reads the tracked `VERSION` file. The value `latest`
is a Docker tag alias, not a release version, so it is treated as unset. A
build with neither source fails instead of producing an unversioned binary.

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| Data is not persisted | The container has no volume at `/data`, or it uses a different named volume. | Mount one volume at `/data`. |
| Permission denied under `/data` | A bind-mounted directory is owned by another UID, or a `--user` run cannot write it. | For a `--user` run, `sudo chown -R <user-uid>:<user-gid> <host-source>`; otherwise use `<PUID>:<PGID>`. Non-root startup never repairs permissions. |
| The bind directory appeared somewhere unexpected | A `docker run` relative source is resolved from the caller's working directory, and a remote daemon resolves it on the daemon host. | Start Docker from the directory you mean, and use the intended absolute path instead of `$PWD`; compose resolves `./hfdesk-data` next to the compose file. |
| The old cache is ignored | The cache root is `/data/.cache/huggingface`. | Mount the volume at `/data`, or copy the host cache into `.cache/huggingface` as shown in [Upgrading](#upgrading). |
