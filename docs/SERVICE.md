# HFDesk service mode

HFDesk can run as a background service managed by systemd (Linux), launchd (macOS), or the Windows Service Control Manager.

## Quick start

Linux and macOS:

```bash
hfdesk service install
hfdesk service start
hfdesk service status
```

Windows (run the terminal as Administrator):

```powershell
hfdesk service install --system
hfdesk service start --system
hfdesk service status --system
```

The service listens on `127.0.0.1:8080` by default.

## Commands

| Command | Purpose |
|---|---|
| `install` | Register or update the service. |
| `uninstall` | Remove the service registration. |
| `start` | Start the registered service. |
| `stop` | Stop the service and save its job state. |
| `restart` | Stop and start the service. |
| `status` | Show state, executable, bind address, paths, and effective cache root. |

Add `--user` or `--system` to select the scope. Linux and macOS default to `--user`; Windows supports `--system` only. Machine-wide operations require administrator/root privileges.

### Install options

| Option | Purpose |
|---|---|
| `--listen HOST:PORT` | Bind address; default `127.0.0.1:8080`. Use an explicit host. |
| `--config PATH` | Config file path. |
| `--state-dir DIR` | Jobs, history, and mirror-target directory. |
| `--log-dir DIR` | Log directory. |
| `--cache-dir DIR` | Hugging Face cache root. The Hub cache defaults to its `hub/` child. |
| `--hub-dir DIR` | Set the Hub cache directory separately. |
| `--local-dir DIR` | Flat download output directory. |
| `--service-user ACCOUNT` | Account for a machine-wide Linux/macOS service. Defaults to `hfdesk` on Linux and `_hfdesk` on macOS. |
| `--executable PATH` | Executable registered with the supervisor; defaults to the invoked binary. |

All path options require absolute paths. `--service-user` and `--executable` apply to `install`; `--listen` also applies to the internal `run` command.

Keep the executable and its parent directories writable only by trusted administrators or the account that manages the installation. On Linux and macOS, create the machine-wide service account before installing with `--system`.

## Scopes

| Platform | `--user` | `--system` |
|---|---|---|
| Linux | systemd user unit | systemd system unit |
| macOS | LaunchAgent | LaunchDaemon |
| Windows | — | Windows service running as `LocalService` |

## Where the state lives

Default data paths:

| Scope | Config | State (jobs/history) | Logs |
|---|---|---|---|
| Linux/macOS user | `<user config dir>/service/hfdesk.json` | `<user config dir>/service` | `<user config dir>/service/logs` |
| Linux/macOS system | `/etc/hfdesk/hfdesk.json` | `/var/lib/hfdesk` | `/var/log/hfdesk` |
| Windows system | `%ProgramData%\HFDesk\hfdesk.json` | `%ProgramData%\HFDesk` | `%ProgramData%\HFDesk\logs` |

The per-user config directory is `~/.config/HFDesk` on Linux and `~/Library/Application Support/HFDesk` on macOS. Windows uses `%AppData%\HFDesk`.

The default cache root is the user's Hugging Face cache for a user service and `<state dir>/cache` for a system service. The Hub cache defaults to `<cache root>/hub`. The instance config file can override its cache settings.

## Network exposure

Service mode binds to loopback by default. To listen on another address, specify it explicitly:

```bash
hfdesk service install --listen 0.0.0.0:8080
hfdesk service install --listen 192.0.2.10:8080
```

HFDesk has **no built-in HTTP authentication**. Anyone who can reach the service port can use its UI and API, including deleting cached files. For remote access, put an authenticating reverse proxy in front and firewall the backend port so clients cannot bypass the proxy. A browser on the same machine can still reach a loopback service.

## Credentials

The Hugging Face token and proxy credentials are stored in the service's config file. Set the token in the service UI or through `POST /api/settings`. Service mode reads its own config and ignores `HF_TOKEN`.

On Unix, the config file is created with mode `0600`.

## Native Xet helper

Native Xet downloads use the `hfdesk-xet` helper described in the
[README](../README.md#native-xet-downloads). A release binary with an embedded
payload extracts the verified helper into the private helper cache under the
per-user cache directory (`HFDesk/xet-helper`) and runs it from there, even when
`hfdesk-xet` is installed beside the executable. The account the service runs as
must therefore be able to create that cache and execute the extracted copy: for
the Windows service this is `LocalService`, not the desktop user, and for a
system service on Linux or macOS it is the service account (`hfdesk` on Linux,
`_hfdesk` on macOS). If extraction or helper startup fails, the service keeps
the HTTP download path. In a build without an embedded payload, `hfdesk-xet`
must sit next to the executable the service registration points to; one
installed beside a different copy is not found. No Xet credentials are stored in
the service registration or config: the short-lived CAS session is requested
from the Hub's auth route at transfer time with the configured Hugging Face
token.

## Logs

Logs are written to `hfdesk.log` in the instance log directory. Files rotate at 5 MiB and three previous generations are kept. On Linux, records are also available in the systemd journal.

The Windows service log is under `%ProgramData%\HFDesk\logs` and is available in the desktop app's Logs window.

## Lifecycle and status

First-install behavior differs by platform:

| Platform | `hfdesk service install` |
|---|---|
| Linux/systemd | Enables the service at boot; run `hfdesk service start` to start it now. |
| macOS/launchd | Registers and starts the service. |
| Windows CLI | Registers the service in the stopped state; run `hfdesk service start --system`. |
| Windows desktop app | **Install service…** registers, starts, and verifies the service. |

An update preserves the existing settings and running/stopped state. A running service restarts on the new executable; a stopped service stays stopped.

Status values include `running`, `stopped`, `starting`, `stopping`, `failed`, `broken`, `masked`, `masked-runtime`, `unknown`, and `not-installed`. A missing executable is reported as `broken`.

| Exit code | Meaning |
|---|---|
| `0` | Success. |
| `1` | Operation failed, service is unavailable, or status is unhealthy. |
| `2` | Invalid command-line arguments. |

A stop allows up to **25 seconds** for the HTTP server and job manager to shut down and save state. A timeout is reported as an error; check the service and job history before assuming the shutdown completed.

Uninstall removes the service registration. The config, models, cache, jobs, history, and logs remain on disk.

## Per-platform notes

### Linux (systemd)

| Scope | Unit |
|---|---|
| User | `~/.config/systemd/user/hfdesk.service` (or under `$XDG_CONFIG_HOME`) |
| System | `/etc/systemd/system/hfdesk.service` |

HFDesk manages the base unit file. Put local overrides in `hfdesk.service.d/*.conf`; an `ExecStart=` override conflicts with the registered executable and prevents an update.

For a masked unit, unmask it before starting:

```bash
# System unit:
systemctl unmask hfdesk.service
systemctl unmask --runtime hfdesk.service

# User unit:
systemctl --user unmask hfdesk.service
systemctl --user unmask --runtime hfdesk.service
```

To start a user service at boot without an interactive login, enable lingering for that account:

```bash
loginctl enable-linger USER
```

### macOS (launchd)

| Scope | Property list |
|---|---|
| User | `~/Library/LaunchAgents/com.hfdesk.hfdesk.plist` |
| System | `/Library/LaunchDaemons/com.hfdesk.hfdesk.plist` |

A first installation registers and starts the service. Subsequent installs preserve its `RunAtLoad` setting and current running/stopped state.

### Windows (Service Control Manager)

Windows supports machine-wide services only. Run service commands from an elevated terminal. The service runs as the built-in `LocalService` account.

The first CLI install registers the service but leaves it stopped; start it with `hfdesk service start --system`. The desktop app's **Install service…** action performs installation and startup together.

### The Windows desktop host

The desktop executable (`hfdesk-desktop*.exe`) provides the tray icon, Logs window, and service controls. Keep the matching console executable from the same release beside it; the console program runs as the Windows service.

The service has separate data under `%ProgramData%\HFDesk`. Its settings, jobs, history, and cache are separate from an interactive desktop run.

The Logs window requires the [Microsoft Edge WebView2 Evergreen runtime](https://developer.microsoft.com/microsoft-edge/webview2/).

## Upgrades

The service registration points to an absolute executable path. The simplest upgrade is to replace the binary at that path:

```bash
hfdesk service stop
# Replace the executable with the new release.
hfdesk service start
```

When the binary moves, run `install` from the new location to update the registration, or specify the new path:

```bash
/opt/hfdesk-new/hfdesk service install
# Or, from the currently installed binary:
hfdesk service install --executable /opt/hfdesk-new/hfdesk
```

Reinstalling preserves the existing bind address, config/state/log paths, cache settings, service account, and autostart choice unless you explicitly change an option. A running service restarts on the updated binary; a stopped service remains stopped.

Check the result with:

```bash
hfdesk service status
```

## See also

- [README](../README.md) — installation and general use.
- [API reference](API.md) — HTTP endpoints and settings.
- [Docker reference](DOCKER.md) — container deployment.
