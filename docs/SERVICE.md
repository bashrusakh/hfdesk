# HFDesk Service Mode

HFDesk can run as a supervised background service instead of an interactive
process. The platform supervisor owns the lifecycle — systemd on Linux, launchd
on macOS, the Windows Service Control Manager on Windows — and HFDesk stays a
plain foreground process inside it.

- HFDesk stays a foreground process: no self-daemonization, no PID file, no
  `nohup`, no shell wrapper, no Task Scheduler and no startup-folder shortcut.
- The service is headless: it never opens a browser and never shows a tray
  icon.
- The supervisor starts the instance at the boot of its scope when the
  registration is set to do so, and restarts it when it fails.

Service mode is a separate command family: `hfdesk` without a `service`
subcommand behaves exactly as before — same flags, same config precedence, same
browser launch. A service installation relocates no interactive install and
changes nothing about where an interactive run reads its config.

## Quick start

```bash
hfdesk service install          # per-user service on Linux/macOS
hfdesk service status           # where it is registered and what it binds
```

The dashboard is then served on <http://127.0.0.1:8080>.

## Prerequisites

- A HFDesk binary at a stable, absolute path (see [Upgrades](#upgrades)).
- The platform supervisor: systemd, launchd or the Windows Service Control
  Manager.
- Administrator rights for a machine-wide (`--system`) installation and
  removal, and for its `start`, `stop` and `restart`. The `hfdesk service`
  command never elevates itself.
- The service account of a machine-wide Linux or macOS installation, already
  created: `hfdesk` on Linux, `_hfdesk` on macOS. HFDesk is not a system
  provisioner and never creates an account. A user-scope installation runs as
  the user itself; Windows always uses `LocalService`.
- A writable state root for the chosen scope (see
  [Where the state lives](#where-the-state-lives)).

The interactive CLI keeps its existing config precedence: a config file next to
the launch/executable directory first, then the per-user config directory.

## Command surface

| Command | Purpose |
|---|---|
| `hfdesk service install` | Registers the service; updates an existing registration in place. |
| `hfdesk service uninstall` | Removes the registration only. |
| `hfdesk service start` | Starts the registered service. |
| `hfdesk service stop` | Stops it gracefully. |
| `hfdesk service restart` | Stops and starts the registered service. |
| `hfdesk service status` | Reports scope, state, registration path, executable, bind address, runtime paths and the effective cache root. |
| `hfdesk service run` | Internal host mode the supervisor invokes; not for interactive use. |

`uninstall`, `start`, `stop`, `restart` and `status` take the scope selector
only: `--user` or `--system`. `service run` requires a complete, absolute path
model, never opens a browser, and ends only when the supervisor stops the
instance.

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

Path flags override the default locations of the scope. Every path must be
absolute; a relative path is rejected instead of being resolved against the
working directory of the supervisor.

`--service-user` and `--executable` belong to `install` alone, because they
describe the registration that is written. `--listen` belongs to `install` and
to the internal `run` mode, because both bind the address. `--executable` must
name an existing regular executable file; without it the invoked path is used,
so a symbolic link keeps its name, while a bare name from the shell search path
registers the resolved path of the running binary.

The cache root and the hub directory are **one layout**: the cache root holds
the friendly views (`models/`, `datasets/`), the hub directory holds the blobs.
`--cache-dir` alone therefore moves the whole pair, and the registered hub
directory becomes `<cache root>/hub`. `--hub-dir` separates the two locations on
purpose, the same independence `HF_HOME` and `HF_HUB_CACHE` have.

A cache or output directory recorded in the registration is the **fallback** of
the instance: the config file the instance owns wins over it. Changing the
cache directory through the settings API (`POST /api/settings`) is honoured by
the next start, because the setting is written into the service config file. In
the interactive CLI, a `--cache-dir` or `--local-dir` flag still wins over the
config file.

`install` validates the executable, the bind address and the absolute runtime
paths before it writes anything. A failed installation restores the previous
registration when it can prove the failed instance stopped; otherwise it keeps
that registration and says so, so the registration and the process that runs
never describe different programs.

## Scopes

| | `--user` | `--system` |
|---|---|---|
| Linux | systemd **user** unit (`systemctl --user`) | machine-wide systemd unit |
| macOS | per-user **LaunchAgent** | machine-wide **LaunchDaemon** |
| Windows | not available | machine-wide: the Windows Service Control Manager |

`--user` is the default on Linux and macOS. Windows registers machine-wide
services only; `--user` is rejected there instead of silently falling back to a
machine-wide root. By default a user-scope and a system-scope instance have
separate state roots; both accept `--state-dir`, so choose distinct custom
roots.

## Where the state lives

| Scope | Config file | State root (jobs, history, mirror targets) | Log dir |
|---|---|---|---|
| user (Linux/macOS) | `<user config dir>/service/hfdesk.json` | `<user config dir>/service` | `<user config dir>/service/logs` |
| system (Linux/macOS) | `/etc/hfdesk/hfdesk.json` | `/var/lib/hfdesk` | `/var/log/hfdesk` |
| Windows (machine) | `%ProgramData%\HFDesk\hfdesk.json` | `%ProgramData%\HFDesk` | `%ProgramData%\HFDesk\logs` |

`<user config dir>` is the per-user HFDesk configuration directory, for example
`~/.config/HFDesk` on Linux and `~/Library/Application Support/HFDesk` on macOS.
The state root holds the job list, the download history and the mirror targets;
the config file is the settings file and holds the credentials.

By default the registration records the cache root of the scope: the user's
Hugging Face cache (`HF_HOME`, otherwise `~/.cache/huggingface`) for a
user-scope instance, and `<state dir>/cache` for a machine-wide one —
`/var/lib/hfdesk/cache` on Linux/macOS and `%ProgramData%\HFDesk\cache` on
Windows. The
registered hub directory is its `hub` child unless one was given explicitly.
When the instance's config file defines a `cache-dir`, that cache root wins and
the hub directory follows it. Without a cache root in the config file, the
registered hub directory is used; without a registered hub directory, the hub
child of the effective cache root. The `Cache root` line of `status` and
`uninstall` reports this effective value, not necessarily the registered one.

## Network exposure

Service mode binds **loopback by default** (`127.0.0.1:8080`), even though the
interactive server defaults to a wildcard address. A supervised instance has
nobody sitting in front of it, so it must not expose the dashboard by accident.

To reach the service from another machine, request the address explicitly:

```bash
hfdesk service install --listen 0.0.0.0:8080       # every interface
hfdesk service install --listen 192.0.2.10:8080    # one interface
```

An address with an empty host is rejected, because an empty host binds every
interface. `install` and `status` make a non-loopback bind visible, so an
exposed instance is never silent about it.

HFDesk has no configurable authentication: no supported flag, config key,
environment variable or Settings API field enables one. The dashboard trusts
anyone who can reach its listen address. Keep it on loopback for local use. To
expose it, put an authenticating proxy in front and make the instance reachable
only through that proxy — a proxy does not protect a port that clients can still
reach directly. A same-machine browser page may still reach a loopback service.
The readiness probe still accepts a `401` carrying the `Basic realm="HFDesk"`
challenge as a compatibility case; that is not a supported authentication mode.

## Credentials

The Hugging Face token and the proxy password are **never** written into the
supervisor registration, the process command line, or the environment of the
unit/plist. A registration is readable by every user of the machine, so it
carries paths and the bind address only.

The credentials live in the config file the service owns, which HFDesk writes
with owner-only permissions (`0600` on Unix). In service mode the instance
reads the token from that config file; the `HF_TOKEN` environment variable is
deliberately ignored, so a supervised instance cannot pick up a credential from
an inherited environment.

After `hfdesk service install`, set the token for the service through the
service's own web UI (`POST /api/settings`), which persists it into the
service-owned config file.

## Logs

Service mode writes its own log file into the log directory of the instance:

- `hfdesk.log` — the active log file
- `hfdesk.log.1`, `hfdesk.log.2`, `hfdesk.log.3` — the rotated generations

The instance uses the same logging pipeline as interactive runs, so server
records land in the log file as well. The active file is rotated before a write
would exceed 5 MiB, and three rotated generations are kept, so the on-disk size
stays bounded.

The instance creates a missing log directory owner-only (`0700` on Unix) and
the log file keeps the owner-only mode (`0600` on Unix) of the shared log sink.
It never changes the mode of an existing directory or file: the directory may
have existed before the installation, belong to someone else, and the instance
may only be able to write there. A log file that cannot be written does not stop
the instance: it falls
back to the console sink alone, reports the failure on standard error and keeps
serving; the failure never changes the exit code of the host.

On Windows the owner-only rule has one grant for exactly this log: at every
start the instance adds read access for interactive users to its log directory
and active log file, but only while their access list is still exactly the
instance's own restrictive list (SYSTEM, the administrators and the account of
the instance). A directory the user named, a descriptor somebody else changed,
and the state and config descriptors are never changed, and nothing is removed
from any list. Rotated generations keep the descriptor they carried as the
active file.

The records also reach the supervisor through the standard error of the
process: the systemd journal on Linux. On macOS the property list sets **no**
`StandardOutPath` and **no** `StandardErrorPath`: launchd does not rotate the
files it owns, so it discards them, and the bounded `hfdesk.log` in the instance
log directory is the real log sink there.

## Lifecycle and status

| Command | Effect | A service that is not installed |
|---|---|---|
| `install` | Registers the service; a first installation enables it for the boot of the scope. A repeat installation updates it in place and keeps the autostart state it finds. | It creates the registration. |
| `uninstall` | Removes the **registration only**. | Clean success: the registration is already gone. |
| `start` | Starts the registered service. | **Error** that says the service is not installed. |
| `stop` | Stops the registered service. | Clean success: there is nothing running to stop. |
| `restart` | Stops and starts the registered service. | **Error** that says the service is not installed. |
| `status` | Reports scope, state, registration path, executable, bind address, runtime paths and the effective cache root. | Reports `not-installed` and exits with `1`. |

`status` states are `running`, `stopped`, `starting`, `stopping`, `failed`,
`broken`, `masked`, `masked-runtime`, `unknown` and `not-installed`. A
registration whose executable is gone reads `broken`; the instance it started
can still be running, and the `Detail` says so. A masked systemd unit cannot
start until an administrator unmasks it: `masked` is persistent, `masked-runtime`
was placed with `systemctl mask --runtime`.

Every command ends with one of three exit codes:

| Code | Meaning |
|---|---|
| `0` | The operation succeeded. |
| `1` | The operation failed: not installed, elevation missing, supervisor refused, or installation/removal failed. |
| `2` | The command line could not be understood: unknown or missing subcommand, unknown flag, mutually exclusive scope selectors, relative path, unusable `--executable` or unparsable `--listen`. |

`status` exits `0` for `running`, `stopped`, `masked`, `masked-runtime`,
`starting` and `stopping`, and `1` for `not-installed`, `broken`, `failed` and
`unknown`. The code follows the **state**, not the running fact: a `broken`
registration exits `1` even when its instance still runs, because the
registration cannot start it again.

The commands are idempotent where the wanted state is already reached:
`uninstall` on a missing registration, `start` on a running service, and `stop`
on a stopped or missing one succeed. `start` and `restart` need a registration
and fail without one. `install` over an existing registration keeps the
settings the command does not name again, and an instance that is not running
is not started.

A stop is a **graceful** shutdown: the HTTP server drains running requests (up
to 10 s), then the job manager cancels and drains jobs and writes the job list
back (up to 10 s again). The shared budget is **25 s**, published as
`TimeoutStopSec=25s` on Linux, `ExitTimeOut` 25 on macOS and the bounded wait of
the Windows handler. The instance is never killed to make a stop succeed, and a
stop deletes nothing: the next start finds the job list and history again.

**Uninstall never deletes user data.** It removes the registration and nothing
else: not the models, the cache, the config file, the jobs, the history or the
logs. Removing instance state is a separate, deliberate action.

## Per-platform notes

### Linux (systemd)

| Scope | Unit file | Supervisor |
|---|---|---|
| `--user` | `~/.config/systemd/user/hfdesk.service`, or `$XDG_CONFIG_HOME/systemd/user/hfdesk.service` | `systemctl --user` |
| `--system` | `/etc/systemd/system/hfdesk.service` | `systemctl`, elevated |

The lifecycle commands drive the supervisor directly; the equivalent calls are
`systemctl --user start hfdesk.service`, `stop` and `restart` (drop `--user`
for the system scope). The unit keeps the process in the foreground
(`Type=simple`), restarts it on failure, carries `TimeoutStopSec=25s` and holds
no access data.

**HFDesk owns the unit file.** Every installation regenerates it as a whole
from the merged registration, byte deterministically. Administrator
customizations belong in `hfdesk.service.d/*.conf` drop-ins beside the unit;
HFDesk never writes, moves or deletes a drop-in and never creates the directory
or the file, and drop-ins survive an update as the effective configuration.
`ExecStart=` is the one exception: the command comes only from the install
flags, so an `ExecStart=` override in a drop-in refuses the installation and
must be removed from that file. An update also refuses a hand-edited base file, a foreign or vendor
fragment and a masked unit; each refusal reports its cause and the step that
clears it, if any, and systemd's loaded configuration is the authority.
`status` only describes what it finds and never refuses.

HFDesk never writes `StateDirectory=`, `LogsDirectory=` or
`RuntimeDirectory=` into its unit: those directives may recursively re-own an
existing model or cache tree, and ownership of user data is never changed
automatically. A drop-in that asks systemd to manage those directories takes
that risk outside what HFDesk can preserve or verify.

A first installation enables the unit for the boot of the scope; a repeat
installation never runs `enable`, so an enabled unit stays enabled, a
`--runtime` enablement stays runtime-only and a disabled one stays disabled. A
masked unit is never unmasked: the error names `systemctl unmask hfdesk.service`
or `systemctl unmask --runtime hfdesk.service`, with the scope prefix, as
appropriate.

**HFDesk never enables linger.** Booting without a login is an explicit
decision: `loginctl enable-linger <user>`.

### macOS (launchd)

| Scope | Property list |
|---|---|
| `--user` | `~/Library/LaunchAgents/com.hfdesk.hfdesk.plist` |
| `--system` | `/Library/LaunchDaemons/com.hfdesk.hfdesk.plist` |

The registration is managed with `launchctl bootstrap`, `bootout` and
`kickstart`. A first installation registers the property list with
`RunAtLoad`, so launchd starts the instance as soon as it is registered. A
repeat installation keeps the `RunAtLoad` value it finds, never starts an
instance that was stopped, and restarts a running one through the manager's own
stop/start lifecycle. `ExitTimeOut` is 25; launchd's 20 s default equals the
orderly path, so the property list carries the longer budget instead.

The property list holds the label, the program arguments and the environment of
the instance — no credential. HFDesk owns the file it writes: an update
re-renders it from the merged registration and preserves the program arguments,
the working directory, the service account and `RunAtLoad`. A key the HFDesk
property list does not carry — for example a hand-added
`StartCalendarInterval` — does not survive, and a hand edit of the policy keys
it does carry (`KeepAlive`, `ProcessType`, `ExitTimeOut`) is rewritten. An
unreadable property list records no setting and is repaired from the request.

A first installation clears the `launchctl disable` flag of the job it loads. A
repeat installation never **leaves** an administrator's `launchctl disable`
cleared: the two loads that must load a disabled job run `enable` only for that
load and restore the flag in the same operation. An unreadable `print-disabled`
answer aborts the operation instead of being read as "not disabled".

On macOS the restart report follows what launchd accepted and does not run the
readiness probe of the other platforms.

### Windows (Service Control Manager)

The Service Control Manager is used **directly through the Go API**, never
`sc.exe` and never PowerShell. Windows registers machine-wide services only.
Installing, removing, starting, stopping and restarting from the command line
needs an **elevated shell**; `hfdesk service` does not self-elevate and never
invokes UAC.

The instance always runs as the built-in `LocalService` account, a
least-privilege service account and deliberately not `LocalSystem`. The identity
is **not configurable**, and `--service-user` is rejected. A registration whose
account was changed away from `LocalService` by an administrator is refused
before anything is written or stopped; the error names the command that
restores the supported identity.

The service-owned state under `%ProgramData%\HFDesk` is ACL-restricted, with
the single log exception described in [Logs](#logs). The installation does not
recursively re-ACL or re-own an existing model or cache tree.

A new registration, and an existing one whose action list is proven empty, gets
failure recovery: three automatic restarts after 5 s, 30 s and 60 s, with the
failure count reset after a day without a failure. A nonempty policy and its
reset period, non-crash flag, recovery command and reboot message are left
unchanged; a failed read is not absence and causes no blind write. An explicit
stop reports zero and is not a recovery signal.

A registration keeps its start type and delayed-auto-start flag across an
update. A running service whose start type is disabled is refused before it is
stopped, because Windows would not start it again. While a desktop instance of
HFDesk serves its address, `start` and `restart` refuse, and so does `install`
when it would start or restart the service — a first registration, or one that
is running; an install over a positively confirmed stopped registration only
rewrites it and proceeds beside that desktop. The guard covers one user and one
Windows session; the remedy is to quit HFDesk from its notification-area icon
and repeat the command.

### The Windows desktop host

The desktop host (`hfdesk-desktop*.exe`) runs the same server interactively and
is the only part of HFDesk that offers the service from a user interface. It is
a program of its own: a release ships it next to the console host, and neither
replaces the other.

**Tray menu.** The menu opens with **Open HFDesk** (the web UI of the instance
in the default browser), **Logs** and the **Service** submenu; a separator and
**Quit HFDesk** (a graceful shutdown) close it. The submenu carries a status
line — `Service: not installed`, `Service: stopped`, `Service: starting`,
`Service: running`, `Service: stopping` or `Service: failed`, which is also the
word for a registration whose program is gone — and exactly one group of
actions. A proven absence shows **Install service…**
and nothing else that acts; a proven registration shows **Start service**,
**Stop service**, **Update service** and **Delete service**. A read that settled
nothing shows no service section at all and retries, quickly at first and then
on the ordinary tick.

**Installing the service.** **Install service…** asks for confirmation, names
that the service starts at boot and keeps running after the window closes, and
names the separate data directory it will own. It needs the console program in
the folder of the desktop program — the same name with the `hfdesk-desktop`
prefix replaced by `hfdesk` — and installs the service from that folder. A
desktop program whose name carries a version has no other candidate: a missing
pair is reported with the missing file, what the program is for, the expected
folder, and **Download and install now** to fetch exactly that console program
from the official release of this name.

The download runs behind a progress dialog with **Cancel**, verifies the file
against an authoritative checksum of that same release before placing it, and
leaves no file of its own on cancellation or failure. After a verified
download, the same service action continues through the usual confirmation and
administrator prompt. **Open the release page** is the manual route; when no
download can be offered, the notice states the reason and offers **Try again**.
A local build without a version falls back to `hfdesk.exe` next, then exactly
one `hfdesk*.exe` of a release in the folder, with manual instructions only.
The only file the desktop app downloads is that missing paired console program.

The service can be installed from any folder, including a user profile: the
service account needs read and execute access to the program, and the
installation grants exactly that on its own program and the route to it before
anything is registered. If the machine refuses that access, the installation
refuses before writing the registration and names the fix. Windows shows its
standard administrator prompt; the elevated helper installs the service, starts
it, verifies that the service is running and that its listen address answers
the readiness check — the health document, or a
`401` with the `Basic realm="HFDesk"` challenge — and reports the result. A
declined prompt or a missing console program changes nothing and leaves the
desktop app running.

**Separate data.** The service keeps its own config file, jobs, history and
cache under `%ProgramData%\HFDesk`. The settings, jobs and models of the
desktop app are **not** migrated and do not appear in the service.

**Startup detection.** A launch that finds a registration — and no desktop app
of its own already running — asks before anything serves: it starts no server
of its own and publishes no state unless one of the answers continues the
launch. **Work in desktop mode** is offered only for a positively confirmed
stopped service, where it is the default; **Work as tray companion** is offered
in every settled state; **Cancel** changes nothing.

| Registered state | Buttons |
|---|---|
| running (also a broken registration whose instance still runs) | **Open HFDesk** / **Update service** / **Work as tray companion** / **Cancel** |
| stopped | **Work in desktop mode** (default) / **Start service** / **Update service** / **Work as tray companion** / **Cancel** |
| failed, or broken without a running instance | **Start service** / **Update service** / **Work as tray companion** / **Cancel** |

A service that reports `starting` or `stopping` is not asked about: the launch
waits for the state to settle and then asks about the state it reached. A
registration that cannot be read is not a machine without one: the launch
starts no server, publishes no state, names `hfdesk service status` from an
elevated shell and asks the user to start the desktop app again.

**Work in desktop mode** starts this app's server, never starts the service and
never changes the registration. **Update service** re-registers from the folder
of the new desktop program and keeps the settings and the running state: a
running service keeps running on the new program, a stopped one stays stopped.

A second launch finds the running instance and opens its web UI instead of
starting another server. Only one desktop instance exists per user and session.

**Handover.** Once the helper is started, the desktop app stops its own server
through the graceful shutdown and exits; the helper starts the service only
after that process has exited, so the two never bind the same address. The
desktop authorizes the installation only for persistence that completed: a
final history write that fails or does not finish inside the handover budget
blocks the handover and the installation.

**Tray companion.** The companion runs without a server of its own — it binds
no address — so it can run the service actions itself, including starting the
service. Its menu is the tray menu above with **Exit** in place of
**Quit HFDesk**; **Exit** closes only the companion and leaves the service
running.

**Logs window.** One window titled `HFDesk - Logs` covers the desktop app and
the tray companion. While the address it knows answers, it shows the live page
of that server: icon and version, facts strip, and the instance log in a table
with level and search filters. Its **Service ▾** control carries the same
status line and actions as the tray. When the address does not answer, the same
frame keeps a **Try again** action and shows the tail of the service log — at
most 200 lines, read from at most the last 64 KiB — in the same table; a file
that does not exist, cannot be read or is empty states its reason.

**WebView2 and desktop logs.** The **Logs** window needs the Microsoft Edge
WebView2 Evergreen runtime; when it is missing, HFDesk reports the reason and
the server, tray icon and web UI keep working. The desktop app writes a
rotating log to `%LocalAppData%\HFDesk\logs\hfdesk.log`, shown live in
**Logs**. Both builds accept `--log-level` (`debug`, `info`, `warn`, `error`;
default `info`) and `--log-file`.

## Upgrades

The registration points at an absolute executable path, so an upgrade is a
**binary replacement in place**: stop the service, replace the binary at the
registered path, start the service again. The registration needs no rewrite
because the path did not change. If the binary *moves*, `install` re-points the
existing registration at the new program instead, and `status` reports a
registration whose program is gone as `broken`.

On every platform `install` updates an existing registration in place instead
of replacing it, so an upgrade that installs the new release elsewhere is one
command, run from the new binary or naming it explicitly:

```bash
/opt/hfdesk-new/hfdesk service install
hfdesk service install --executable /opt/hfdesk-new/hfdesk
```

**The settings are kept.** Every setting the command does not name again stays
as the instance runs with it: bind address, config file, state and log
directory, cache root, hub directory, local output directory and — on a
machine-wide Linux or macOS instance — the service account. The program always
comes from the invoked binary or `--executable`. A flag named again changes
that setting, and `--cache-dir` without `--hub-dir` moves the hub directory
with the cache root. The summary reports the effective registration, not the
request.

**The running state is kept.** A running or starting instance is stopped and
started again on the new program; a stopped, failed or never-started
registration is not started by `install`. Starting stays an explicit
`service start`; the one exception is a macOS first installation, where
`RunAtLoad` starts the instance it registers. A registration that is `broken`
follows the running fact: an instance the supervisor still runs is restarted on
the new program, one that is gone is not started.

**The autostart state is kept.** Only a first installation enables the
registration it writes; a repeat installation never runs `enable` on Linux, and
on macOS it keeps the property list's `RunAtLoad` value and never leaves an
administrator's `launchctl disable` cleared. On Windows the start type and the
delayed-auto-start flag are written back as they are.

**Per-platform details.** On Linux the unit is regenerated in its canonical
form from the merged registration: the program comes from the request and a
run option, working directory or service identity changes only when the
matching flag is named. A hand-edited base file, a drop-in-owned `ExecStart=`, a
foreign fragment or a masked unit refuses the update, and each refusal reports
the step that clears it, if any; administrator drop-ins survive.
On macOS the property list is re-rendered from the merged registration the same
way and the restart follows launchd without the readiness probe. On Windows the
readable SCM settings HFDesk does not own are written back with the new command
line, the account stays `LocalService`, a running service with a disabled start
type is refused before it is stopped, and a known health-version mismatch
fails.

**A running instance is verified after the restart.** The installation
requires the supervisor to confirm the restart and, where the platform uses a
readiness probe, the effective listen address to pass the readiness probe: the
HFDesk health document, or a `401` with the
`Basic realm="HFDesk"` challenge, asked directly on the machine without a
credential and without following redirects. Linux additionally checks the
loaded state and command and waits for readiness; Windows compares the running
image when it can and otherwise reports the running state without claiming
image identity; macOS reports the registration launchd accepted.

**A failure says what it restored.** A failure before the registration is
written leaves a running instance untouched. A failure after the write restores
the previous registration where the platform allows that to be proved; a
restore that cannot be confirmed is reported as unconfirmed, never as a
recovery. The failure recovery configured by the attempt is not part of that
restore and stays in place. On Windows, when the stop of the failed update
cannot be proved, the helper keeps the failed registration rather than leaving
a registration that names another program than the one that runs.

The registered path is the **invoked** path, so a stable name keeps its name: a
symbolic link `/usr/local/bin/hfdesk` pointing at `/opt/hfdesk-1.2.3/hfdesk` is
registered as `/usr/local/bin/hfdesk`, and the next release replaces the file
behind it. `install` warns when the registered path is version-stamped, when
its directory name is version-stamped, or when it lives in a temporary
directory, because such a path does not survive the next upgrade. When the
binary that is run is not the one that should be registered, name it with
`--executable`.

## See also

- [README](../README.md) — general project behavior
- [API](API.md) — HTTP endpoints, including the settings API used to set the
  token of a service instance
