# HFDesk Service Mode

HFDesk can run as a supervised background service: the platform supervisor owns
the lifecycle — systemd on Linux, launchd on macOS, the Windows Service Control
Manager on Windows — and HFDesk stays a plain foreground process inside it:

- no self-daemonization, no PID file, no `nohup`, no shell wrapper, no Task Scheduler, no
  startup-folder shortcut;
- headless: no browser, no tray icon;
- the supervisor starts the instance at the boot of its scope when the registration says so, and
  restarts it when it fails.

Service mode is a separate command family: `hfdesk` without a `service` subcommand behaves
exactly as before. A service installation relocates no interactive install and changes nothing
about where an interactive run reads its config.

## Quick start

```bash
hfdesk service install          # per-user service on Linux/macOS
hfdesk service start            # start it now
hfdesk service status           # where it is registered and what it binds
```

The service listens on <http://127.0.0.1:8080> by default. The explicit `start` is safe when an installation is already running.

## Prerequisites

- A HFDesk binary at a stable, absolute path (see [Upgrades](#upgrades)). Keep the executable and every parent directory writable only by trusted administrators or the account that maintains the installation. A service account's read/execute access does not make an executable path safe if an untrusted account can replace the binary or one of its parent directories.
- Administrator rights for a machine-wide (`--system`) install/remove, `start`, `stop` and
  `restart`; `hfdesk service` never elevates itself.
- The machine-wide Linux/macOS service account, already created (`hfdesk` on Linux, `_hfdesk` on
  macOS) — HFDesk never creates one. User scope runs as the user; Windows always uses `LocalService`.
- A writable state root for the chosen scope (see
  [Where the state lives](#where-the-state-lives)).

The interactive CLI keeps its existing config precedence: a config file next to the
launch/executable directory first, then the per-user config directory.

## Command surface

| Command | Purpose |
|---|---|
| `hfdesk service install` | Registers or updates the service in place (see [Upgrades](#upgrades)). |
| `hfdesk service uninstall` | Removes the registration only. |
| `hfdesk service start` | Starts the registered service. |
| `hfdesk service stop` | Stops it gracefully. |
| `hfdesk service restart` | Stops and starts the registered service. |
| `hfdesk service status` | Reports scope, state, registration path, executable, bind address, runtime paths and the effective cache root. |
| `hfdesk service run` | Internal host mode the supervisor invokes; not for interactive use. |

`uninstall`, `start`, `stop`, `restart` and `status` take only the scope selector
(`--user`/`--system`); `service run` requires a complete, absolute path model, never opens a
browser, and ends only when the supervisor stops the instance.

**Install flags.**

| Flag | Meaning |
|---|---|
| `--user` | Per-user installation; the default on Linux and macOS. |
| `--system` | Machine-wide installation. Needs administrator rights. |
| `--listen HOST:PORT` | Bind address of the instance. Default `127.0.0.1:8080`. |
| `--config PATH` | Absolute path of the config file the instance owns. |
| `--state-dir DIR` | Absolute path of the state directory (jobs, history, mirror targets). |
| `--log-dir DIR` | Absolute path of the log directory. |
| `--cache-dir DIR` | Absolute path of the Hugging Face cache root. Without `--hub-dir`, the hub directory follows it: `<cache root>/hub`. |
| `--hub-dir DIR` | Absolute path of the hub cache directory; given explicitly, it separates the hub from the cache root on purpose. |
| `--local-dir DIR` | Absolute path of the flat output directory. |
| `--service-user ACCOUNT` | Account a machine-wide instance runs as on Linux and macOS. Default: `hfdesk` on Linux, `_hfdesk` on macOS. Rejected for the user scope and on Windows. |
| `--executable PATH` | Absolute path of the binary the registration points at. Default: the invoked binary. |

Path flags override the scope's default locations; every path must be absolute (relative is
rejected). `--service-user`/`--executable` belong to `install` alone; `--listen` also to `run`
mode (both bind the address). The cache root and hub directory are **one layout** — the cache
root holds the friendly views (`models/`, `datasets/`), the hub directory the blobs — so
`--cache-dir` alone moves the pair (registered hub becomes `<cache root>/hub`) and `--hub-dir`
separates the two like `HF_HOME`/`HF_HUB_CACHE`. Registered cache/output dirs are the instance's
**fallback**: the instance config file wins (a cache dir changed via `POST /api/settings` takes
effect at the next start), while the interactive CLI's `--cache-dir`/`--local-dir` flag still
wins over the config file. `--executable` must be an existing regular executable file; without
it the invoked path is registered — a symbolic link keeps its name, a bare shell name registers
the resolved running binary. `install` validates executable, bind address and absolute runtime
paths before writing anything; failures under [Upgrades](#upgrades).

## Scopes

| | `--user` | `--system` |
|---|---|---|
| Linux | systemd **user** unit (`systemctl --user`) | machine-wide systemd unit |
| macOS | per-user **LaunchAgent** | machine-wide **LaunchDaemon** |
| Windows | not available | machine-wide: the Windows Service Control Manager |

`--user` is the default on Linux and macOS. Windows registers machine-wide services only;
`--user` is rejected there rather than silently falling back to a machine-wide root. User and
system scopes default to separate state roots; both accept `--state-dir`, so choose distinct
custom roots.

## Where the state lives

| Scope | Config file | State root (jobs, history, mirror targets) | Log dir |
|---|---|---|---|
| user (Linux/macOS) | `<user config dir>/service/hfdesk.json` | `<user config dir>/service` | `<user config dir>/service/logs` |
| system (Linux/macOS) | `/etc/hfdesk/hfdesk.json` | `/var/lib/hfdesk` | `/var/log/hfdesk` |
| Windows (machine) | `%ProgramData%\HFDesk\hfdesk.json` | `%ProgramData%\HFDesk` | `%ProgramData%\HFDesk\logs` |

`<user config dir>` is the per-user HFDesk configuration directory, e.g. `~/.config/HFDesk` on
Linux, `~/Library/Application Support/HFDesk` on macOS. The state root holds the job list,
download history and mirror targets; the config file is the settings file and holds the
credentials.

The registration defaults to the scope's cache root — the user's Hugging Face cache (`HF_HOME`,
otherwise `~/.cache/huggingface`) for a user-scope instance; `<state dir>/cache`
(`/var/lib/hfdesk/cache` on Linux/macOS, `%ProgramData%\HFDesk\cache` on Windows) for a
machine-wide one — and the registered hub directory is its `hub` child unless given explicitly.
A `cache-dir` in the instance config file wins (hub following); without a config cache root the
registered hub directory is used, and without a registered hub directory the hub child of the
effective cache root. `status`/`uninstall` report the effective `Cache root`, not the registered
one.

## Network exposure

Service mode binds **loopback by default** (`127.0.0.1:8080`): a supervised instance has nobody
sitting in front of it. Reach it from another machine only by explicit request:

```bash
hfdesk service install --listen 0.0.0.0:8080       # every interface
hfdesk service install --listen 192.0.2.10:8080    # one interface
```

An empty host is rejected (it binds every interface); `install` and `status` make a non-loopback
bind visible.

HFDesk has no built-in authentication — no supported flag, config key, environment variable or
Settings API field enables one — it trusts anyone who can reach the listen address. Keep
loopback for local use; to expose it, put an authenticating proxy in front and make the instance
reachable only through it (a same-machine browser page may still reach a loopback service). The
[readiness probe](#upgrades) accepting a `401` with the `Basic realm="HFDesk"` challenge is
compatibility, not an auth mode.

## Credentials

Credentials (the Hugging Face token, the proxy password) never enter the registration, the
command line, or the unit/plist environment — a registration is readable by every user of the
machine, so it carries paths and the bind address only. They live in the service-owned config
file (`0600` on Unix); in service mode `HF_TOKEN` is deliberately ignored. Set the token via
the service web UI (`POST /api/settings`).

## Logs

Service mode writes its own log into the instance log directory: `hfdesk.log` plus rotated
`hfdesk.log.1`–`.3` (three generations kept), the same pipeline as interactive runs, so server
records land there too; the active file rotates before a write would exceed 5 MiB.

A missing log directory is created owner-only (`0700` on Unix) and the log file keeps the
owner-only mode (`0600` on Unix) of the shared log sink; modes of existing directories and files
are never changed. An unwritable log file does not stop the instance: it falls back to the
console sink, reports on standard error, keeps serving — the host's exit code unchanged.

On Windows the log is the one exception: at every start the instance adds interactive-user read
access to its log directory and active log file, but only while their access list is still
exactly its own restrictive list (SYSTEM, the administrators, the instance account). A
user-named directory, a changed descriptor and the state/config descriptors are never touched,
nothing is removed, and rotated generations keep the descriptor they carried as the active file.

Records also reach the supervisor's standard error — the systemd journal on Linux. On macOS the
property list sets **no** `StandardOutPath` and **no** `StandardErrorPath` (launchd does not
rotate the files it owns): the bounded `hfdesk.log` is the real log sink there.

## Lifecycle and status

| Command | Effect | A service that is not installed |
|---|---|---|
| `install` | Registers the service. A first installation enables it for the boot of the scope. | It creates the registration. |
| `uninstall` | Removes the **registration only**. | Clean success: the registration is already gone. |
| `start` | Starts the registered service. | **Error** that says the service is not installed. |
| `stop` | Stops the registered service. | Clean success: there is nothing running to stop. |
| `restart` | Stops and starts the registered service. | **Error** that says the service is not installed. |
| `status` | Reports scope, state, registration path, executable, bind address, runtime paths and the effective cache root. | Reports `not-installed` and exits with `1`. |

`status` states: `running`, `stopped`, `starting`, `stopping`, `failed`, `broken`, `masked`,
`masked-runtime`, `unknown`, `not-installed`. A missing executable reads `broken` — the instance
it started may still be running, the `Detail` says so. `masked` is persistent, `masked-runtime`
was placed with `systemctl mask --runtime`; neither starts until it is unmasked. For a machine-wide
(`--system`) unit, an administrator must unmask it; for a per-user (`--user`) unit, its owner can
unmask it without machine-wide administrator rights.

| Code | Meaning |
|---|---|
| `0` | The operation succeeded. |
| `1` | The operation failed: not installed, elevation missing, supervisor refused, or installation/removal failed. |
| `2` | The command line could not be understood: unknown or missing subcommand, unknown flag, mutually exclusive scope selectors, relative path, unusable `--executable` or unparsable `--listen`. |

`status` exits `0` for `running`, `stopped`, `masked`, `masked-runtime`, `starting`, `stopping`,
and `1` for `not-installed`, `broken`, `failed`, `unknown` — the code follows the **state**, not
the running fact: a `broken` registration exits `1` even when its instance still runs, because
the registration cannot start it again.

The commands are idempotent where the wanted state is already reached: `uninstall` on a missing
registration, `start` on a running service and `stop` on a stopped or missing one succeed;
`start` and `restart` need a registration and fail without one.

A stop requests a **graceful** shutdown: the HTTP server drains requests (up to 10 s), then the
job manager cancels and drains jobs and writes the job list back (up to 10 s again). The shared
supervisor budget is **25 s**. On Linux, systemd terminates an instance that is still running when
`TimeoutStopSec=25s` expires. On macOS, launchd waits within the budget, unloads the job even when
shutdown overruns, and reports the timeout rather than claiming an orderly stop. The Windows
service handler also uses a bounded wait and reports a stop that does not settle. Treat a timeout
as an unsuccessful shutdown; do not assume in-flight jobs were saved. A successful stop deletes
no user data — the next start reads the existing job list and history.

**Uninstall never deletes user data.** It removes the registration only — not the models, the
cache, the config file, the jobs, the history or the logs. Removing instance state is a
separate, deliberate action.

## Per-platform notes

### Linux (systemd)

| Scope | Unit file | Supervisor |
|---|---|---|
| `--user` | `~/.config/systemd/user/hfdesk.service`, or `$XDG_CONFIG_HOME/systemd/user/hfdesk.service` | `systemctl --user` |
| `--system` | `/etc/systemd/system/hfdesk.service` | `systemctl`, elevated |

The lifecycle commands drive the supervisor directly — equivalents: `systemctl --user start
hfdesk.service`, `stop`, `restart` (drop `--user` for system). The unit keeps the process in the
foreground (`Type=simple`), restarts it on failure, carries `TimeoutStopSec=25s`, holds no
access data.

**HFDesk owns the unit file.** Every installation regenerates it as a whole from the merged
registration, byte deterministically; administrator customizations belong in
`hfdesk.service.d/*.conf` drop-ins beside the unit. HFDesk never writes, moves or deletes a
drop-in and never creates the directory or the file; drop-ins survive an update as the effective
configuration. `ExecStart=` is the one exception: the command comes only from the install flags,
so a drop-in `ExecStart=` override refuses the installation and must be removed from that file.
An update also refuses a hand-edited base file, foreign or vendor fragments and masked units,
each refusal naming its cause and clearing step; `status` only describes what it finds and never
refuses.

HFDesk never writes `StateDirectory=`, `LogsDirectory=` or `RuntimeDirectory=`: those directives
may recursively re-own an existing model or cache tree.

A first systemd installation enables the unit for the boot of the scope but does **not** start it;
run `hfdesk service start` after installing. A repeat never runs `enable` (enabled stays
enabled, `--runtime` enablement stays runtime-only, disabled stays disabled). A masked unit is
never unmasked automatically. For a system unit, unmask as an administrator with
`systemctl unmask hfdesk.service` (or add `--runtime` for a runtime mask); for a user unit, use
`systemctl --user unmask hfdesk.service` (or `systemctl --user unmask --runtime hfdesk.service`).

**HFDesk never enables linger.** Booting without a login is an explicit decision:
`loginctl enable-linger <user>`.

### macOS (launchd)

| Scope | Property list |
|---|---|
| `--user` | `~/Library/LaunchAgents/com.hfdesk.hfdesk.plist` |
| `--system` | `/Library/LaunchDaemons/com.hfdesk.hfdesk.plist` |

Managed with `launchctl bootstrap`, `bootout` and `kickstart`. A first installation registers
the property list with `RunAtLoad` (the instance starts as soon as it is registered); a repeat
keeps the `RunAtLoad` value it finds, never starts a stopped instance, and restarts a running
one through the manager's own stop/start lifecycle. `ExitTimeOut` is 25 (launchd's 20 s default
equals the orderly path).

The property list holds the label, program arguments and instance environment — no credential.
HFDesk owns the file it writes: an update re-renders it from the merged registration, preserving
program arguments, working directory, service account and `RunAtLoad`. A key the HFDesk list
does not carry does not survive; a hand edit of the policy keys it does carry (`KeepAlive`,
`ProcessType`, `ExitTimeOut`) is rewritten; an unreadable list records no setting and is
repaired from the request.

A first installation clears the `launchctl disable` flag of the job it loads. A repeat never
**leaves** an administrator's `launchctl disable` cleared: the two loads that must load a
disabled job run `enable` only for that load and restore the flag in the same operation; an
unreadable `print-disabled` answer aborts instead of counting as "not disabled".

On macOS the restart report follows what launchd accepted; it does not run the readiness probe
of the other platforms.

### Windows (Service Control Manager)

The first `hfdesk service install --system` from the command line registers the service but
leaves it stopped; follow it with `hfdesk service start --system`. Reinstalling an existing
registration preserves its running/stopped state. This differs from the desktop app's
**Install service…** action, which uses a separate install-and-start flow and verifies readiness.

The SCM is used **directly through the Go API**, never `sc.exe` or PowerShell. Windows
registers machine-wide services only; command-line actions need an **elevated shell** —
`hfdesk service` never self-elevates or invokes UAC.

The instance always runs as the built-in `LocalService` account — least-privilege, deliberately
not `LocalSystem` — and that identity is **not configurable**: `--service-user` is rejected, and
a registration whose account was changed away from `LocalService` is refused before anything is
written or stopped, the error naming the command that restores the supported identity.

The service-owned state under `%ProgramData%\HFDesk` is ACL-restricted, with the single log
exception described in [Logs](#logs); the installation does not recursively re-ACL or re-own an
existing model or cache tree.

A new registration, and an existing one whose action list is proven empty, gets failure
recovery: three automatic restarts after 5 s, 30 s and 60 s, the failure count reset after a day
without a failure. A nonempty policy and its reset period, non-crash flag, recovery command and
reboot message are left unchanged; a failed read is not absence and causes no blind write. An
explicit stop reports zero and is not a recovery signal.

A registration keeps its start type and delayed-auto-start flag across an update; a running
service with a disabled start type is refused before it is stopped (Windows would not start it
again). While a desktop instance serves its address, `start`/`restart` refuse — and `install`
too when it would start or restart (a first registration, or a running one); an install over a
positively confirmed stopped registration only rewrites it and proceeds beside that desktop. The
guard covers one user and one Windows session; the remedy is to quit HFDesk from its
notification-area icon and repeat the command.

### The Windows desktop host

The desktop host (`hfdesk-desktop*.exe`) runs the same server interactively and is the only part
of HFDesk that offers the service from a user interface; a release ships it next to the console
host, neither replacing the other.

**Tray menu.** **Open HFDesk** (web UI in the default browser), **Logs**, the **Service**
submenu, a separator and **Quit HFDesk** (graceful shutdown). The submenu shows a status line —
`Service: not installed` / `stopped` / `starting` / `running` / `stopping` / `failed` (also the
word for a registration whose program is gone) — and one group of actions: a proven absence →
**Install service…** only; a proven registration → **Start service**, **Stop service**,
**Update service**, **Delete service**; a read that settled nothing shows no service section and
retries, quickly at first and then on the ordinary tick.

**Installing the service.** **Install service…** confirms (starts at boot, keeps running after
the window closes, owns a separate data directory) and needs the console program beside the
desktop program — same name, `hfdesk-desktop` prefix replaced by `hfdesk`. A missing pair is
reported with the missing file, its purpose and the expected folder, plus **Download and install
now**: that console program is fetched from the official release of this name — progress dialog
with **Cancel**, verified against that release's checksum before placing, nothing left on
cancellation or failure — and the service action continues through the usual confirmation and
administrator prompt. **Open the release page** is the manual route; an unofferable download
states why and offers **Try again**; a version-less local build falls back to `hfdesk.exe`, then
one release `hfdesk*.exe` in the folder (manual instructions only). The only file the desktop
app downloads is that missing paired console program.

Installable from any folder, a user profile included: the install grants the service account
read/execute on the program and the route to it before registering, refusing with the fix named
where the machine disallows it. The elevated helper installs, starts and verifies the service
(readiness — see [Upgrades](#upgrades)); a declined prompt or missing console program changes
nothing, leaving the desktop app running.

**Separate data.** The service keeps its own config file, jobs, history and cache under
`%ProgramData%\HFDesk`; the desktop app's settings, jobs and models are not migrated and do not
appear in the service.

**Startup detection.** A launch that finds a registration — and no desktop app of its own
already running — asks before anything serves: no server of its own, no published state, unless
one of the answers continues the launch (**Cancel** changes nothing).

- running (also broken with a running instance) → **Open HFDesk** / **Update service** / **Work as tray companion** / **Cancel**
- stopped (positively confirmed) → **Work in desktop mode** (default) / **Start service** / **Update service** / **Work as tray companion** / **Cancel**
- failed, or broken without a running instance → **Start service** / **Update service** / **Work as tray companion** / **Cancel**
- `starting`/`stopping` → the launch waits for the state to settle, then asks about the state it reached
- unreadable → no server, no state; it names `hfdesk service status` from an elevated shell and asks to start the desktop app again

**Work in desktop mode** starts this app's server only, never touches the registration. **Update
service** re-registers from the new program's folder (the [Upgrades](#upgrades) keep rules
apply): running keeps running on the new program, stopped stays stopped. A second launch opens
the running instance's web UI; one desktop instance per user and session.

**Handover.** The desktop app shuts its own server down gracefully and exits before the helper
starts the service, so the two never bind the same address; the installation is authorized only
for persistence that completed — a history write that fails or misses the handover budget blocks
both.

**Tray companion.** Runs without a server of its own — it binds no address — so it can run the
service actions itself, including starting the service; its menu is the tray menu with **Exit**
(closes only the companion) in place of **Quit HFDesk**.

**Logs window.** One window titled `HFDesk - Logs` covers desktop app and companion: the live
page of the server whose address answers (icon, version, facts strip, filterable log table) with
its **Service ▾** control carrying the tray's status line and actions — or, when it does not,
**Try again** and the service-log tail (at most 200 lines from the last 64 KiB) in the same
table, stating its reason for a missing, unreadable or empty file.

**WebView2 and desktop logs.** The **Logs** window needs the [WebView2 Evergreen
runtime](https://developer.microsoft.com/microsoft-edge/webview2/); when missing, HFDesk reports
it and the server, tray icon and web UI keep working. The desktop app writes a rotating log to
`%LocalAppData%\HFDesk\logs\hfdesk.log`, shown live in **Logs**; both builds accept
`--log-level` (`debug`, `info`, `warn`, `error`; default `info`) and `--log-file` — details in
[README](../README.md#windows-desktop-app).

## Upgrades

The registration points at an absolute executable path, so a release upgrade is a **binary
replacement in place**: stop the service, replace the binary at the registered path, start the
service again — no rewrite while the path stays. If the binary moves, `install` re-points the
existing registration; `status` reports a registration whose program is gone as `broken`.

An upgrade that installs the new release elsewhere is one command:

```bash
/opt/hfdesk-new/hfdesk service install
hfdesk service install --executable /opt/hfdesk-new/hfdesk
```

`install` updates an existing registration in place:

- **Kept settings** — everything the command does not name again: bind address, config file, state and log
  directory, cache root, hub directory, local output directory, machine-wide Linux/macOS service
  account. The program always comes from the invoked binary or `--executable` (`--cache-dir` without
  `--hub-dir` moves the hub along); the summary reports the effective registration, not the request.
- **Running state** — running/starting restarts on the new program; stopped, failed or never-started
  stays stopped (start stays explicit; the macOS first install is the exception, via `RunAtLoad`). A
  `broken` registration counts by its running instance: still running restarts, gone does not.
- **Autostart** — only a first install enables; a repeat install never undoes an administrator's
  enable/disable, `RunAtLoad`, start-type or delayed-auto decision (per-platform specifics above).
- **Regeneration and refusals** — Linux unit regenerated canonically, macOS property list re-rendered
  from the merged registration, Windows readable SCM settings written back with the new command line
  (a known health-version mismatch fails); refusal steps in [Per-platform notes](#per-platform-notes).
- **Verification** — the supervisor must confirm the restart and, where the platform uses a readiness
  probe, the effective listen address must pass it — the probe is a request to that address, on the
  machine, without a credential or redirects, expecting the HFDesk health document or a `401` with
  the `Basic realm="HFDesk"` challenge. Linux also checks the loaded state and command; Windows
  compares the running image when it can, else reports the running state only; macOS reports what
  launchd accepted.
- **Failure** — before the write a running instance is untouched; after it, the previous registration
  is restored where provable, an unconfirmable restore reported as unconfirmed (never a recovery),
  the attempt's failure-recovery settings staying in place. On Windows an unproven stop keeps the
  failed registration rather than one naming a different program than the one that runs.
- **Registered path** — the registered path is the **invoked** path: a symbolic link
  `/usr/local/bin/hfdesk` → `/opt/hfdesk-1.2.3/hfdesk` keeps its name and the next release replaces
  the file behind it; `install` warns about version-stamped or temporary paths, and `--executable`
  registers a different binary.

## See also

- [README](../README.md) — general project behavior
- [API](API.md) — HTTP endpoints (the settings API sets a service instance's token)
