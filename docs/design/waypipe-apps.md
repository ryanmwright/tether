# Design: remote Wayland apps over tether (waypipe)

> **Status: designed, not implemented.** Work through the tasks in "Work breakdown" (T0–T19; T17–T19 are optional) in dependency order. Start with the T0 spike.

## Context

Most work happens on a KDE Wayland laptop in the remote office. From home,
remote desktop (KRdp/RDP) is clunky: it's one window and doesn't feel native.
The goal is a seamless setup where individual remote apps show up as normal
windows on the home desktop, without installing much on the home PC.

How the pieces split up:

- **Work apps** (editor, IDE, file manager, browser profiles, etc.): run on the
  laptop and appear at home through **waypipe**, managed by tether over the
  per-host SSH connection it already keeps open.
- **Teams and Slack**: run **locally** at home as browser web apps or Flatpaks.
  They're cloud services, so nothing is lost, and calls use the home mic and
  camera. Screen sharing uses the home portal, which sees the waypipe windows
  because they're ordinary local Wayland windows. You can share one remote app
  window or the whole home screen.
- **Keeping the home PC clean**: the tether Nix package puts `waypipe` only on
  the daemon's PATH, not in the user profile. The laptop needs waypipe
  installed (there's a NixOS module option for that).

Remote apps include plain commands, **Flatpaks** and **JetBrains Toolbox
IDEs** (DataGrip, IntelliJ). The last two need special handling; see "Kinds of
apps".

Out of scope: a full remote desktop session (Sunshine/Moonlight, KRdp) and
running Teams/Slack remotely.

## How waypipe works, and how tether uses it

`waypipe ssh host app` is equivalent to:

1. Locally: `waypipe --socket L client`. This listens on Unix socket `L` and
   relays each connection to the local compositor (`$WAYLAND_DISPLAY`).
2. `ssh -R R:L host`, which forwards remote socket `R` to `L`.
3. Remotely: `waypipe --socket R server -- app`. This creates a Wayland
   display for `app` and streams it over `R`.

tether does the same three steps over its existing ControlMaster:

| Step | tether mechanism | Reused code |
|---|---|---|
| Local client | one long-lived `waypipe client` process per host session, socket `$XDG_RUNTIME_DIR/tether/waypipe-<host>.sock` | process supervision pattern from `internal/mount/run.go` (`Running` with `Done/Err/Stop`) |
| Socket forward | `-R <remote sock>:<local sock>` added on the master | `session.addForward` (`internal/daemon/session.go:523`), `forward.Spec`/`Endpoint{Socket}` (`internal/forward/spec.go`), remote-path resolution like `session.resolveGPG` (session.go:500) |
| Remote server + app | one long-lived ssh child per app via `m.Command(nil, remoteCommand(appScript, ...))` | `openssh.Master.Command` (`internal/openssh/master.go`), `remoteCommand`/`shellQuote` (currently duplicated in `mount/run.go` and `usbip/remote.go`; move to a shared helper) |

A single `waypipe client` handles many connections, so every app on a host
shares one local client process and one forward. Remote socket path:
`$XDG_RUNTIME_DIR/tether-waypipe-<localid>.sock`, where `<localid>` is a short
hash of the local machine ID. This keeps two home machines that connect to the
same laptop from colliding. The path is resolved by a small remote script, the
same way `resolveGPG` does it. `StreamLocalBindUnlink=yes` is already set on
the master.

### Remote launch script (`internal/waypipe/remote.go`)

The script is fed on stdin, like the mount script. It:

1. Finds waypipe with `command -v waypipe`, then the Nix profile dirs. If it's
   missing, exits with code 3, which tether reports as "waypipe not installed
   on remote".
2. Sets the app environment: `unset DISPLAY`, `QT_QPA_PLATFORM=wayland`,
   `GDK_BACKEND=wayland`, `MOZ_ENABLE_WAYLAND=1`,
   `ELECTRON_OZONE_PLATFORM_HINT=wayland`, `XDG_SESSION_TYPE=wayland`, plus the
   user's `env` from config. It also sources the login profile
   (`. /etc/profile; . ~/.profile` if present), because a non-interactive ssh
   session has a thin PATH. That matters on NixOS.
3. Runs `waypipe [args] --socket "$R" server -- [dbus-run-session --] app...`
   in the background and records its PID.
4. **Ties the remote process to the ssh channel.** It blocks reading stdin; on
   EOF (tether stopped the app, or the connection died) it sends SIGTERM to
   the waypipe process group, waits, then SIGKILL. This is the same idea as
   the local-to-remote mount script. Without it, remote apps could outlive the
   connection.
5. Exits with waypipe's exit code, so the daemon can tell a normal app exit
   from a crash.

### D-Bus single-instance problem

The laptop presumably has a live KDE session (screen locked). KDE apps such as
Kate and Dolphin register a unique D-Bus name. If one is already running on the
laptop's session bus, a new launch hands its arguments to the existing instance
on the laptop's screen and exits immediately. Firefox and Chromium profiles
have similar locks.

- Per-app setting `dbus = "isolated" | "session"`. The default is
  **`"isolated"`**, which wraps the app in `dbus-run-session` so it always
  opens a new window over waypipe.
- Tradeoff of `"isolated"`: the app can't reach the laptop's KWallet or secret
  service, and its desktop notifications go nowhere. Users can switch to
  `"session"` for each app if they need those.
- Documented gotcha: browsers should use a separate profile (`--profile` or
  `--user-data-dir`) when the laptop's browser is already running.

### Kinds of apps: plain commands, Flatpaks, JetBrains Toolbox IDEs

Each app sets exactly one of three ways to launch it. The remote script works
out the final command line when the app is launched, not when the config is
written, so updates on the laptop don't break the config.

| Field | Example | What the remote script runs |
|---|---|---|
| `command = [...]` | `["kate"]` | The command as given. |
| `flatpak = "<app-id>"` | `"org.gnome.Meld"` | `flatpak run --socket=wayland --env=K=V... <app-id> [args]`. tether passes the app's environment through `--env`, because the sandbox drops some variables. |
| `desktop_entry = "<id>"` | `"jetbrains-datagrip-<hash>"` | Looks up `<id>.desktop` in the remote `$XDG_DATA_HOME/applications` and then each `$XDG_DATA_DIRS/applications`, reads `Exec=`, removes the field codes (`%f %u %U ...`) and runs the result. |

`desktop_entry` is the right fit for **JetBrains Toolbox**. Toolbox keeps each
IDE's `.desktop` file up to date when it updates the IDE. Older Toolbox layouts
put the IDE in a path that changes with each version
(`ch-0/<build>/bin/datagrip.sh`), so a hard-coded `command` would break after
an update. `desktop_entry` also works for Flatpaks (their exported `.desktop`
files contain `flatpak run ...`), but the `flatpak` field is preferred because
it can add `--socket=wayland`.

**Flatpak details**

- **Wayland socket.** The waypipe server sets `WAYLAND_DISPLAY` to a socket in
  `$XDG_RUNTIME_DIR`. Flatpak passes that socket into the sandbox only if the
  app has the `wayland` socket permission. `--socket=wayland` adds that
  permission. Apps that only support X11 still won't draw; see "X11 apps"
  below.
- **Environment.** Electron and Chromium Flatpaks also need
  `ELECTRON_OZONE_PLATFORM_HINT=wayland` (already in the default environment)
  or `--ozone-platform=wayland` in their arguments.
- **Portals are a real problem.** Flatpak apps open file dialogs through
  xdg-desktop-portal. With `dbus = "session"`, the laptop's portal draws the
  dialog **on the laptop's own screen**, which you can't see from home. With
  `dbus = "isolated"`, the private bus may start a portal inside the waypipe
  session, so the dialog comes through waypipe. That only works if the portal
  is started directly by the private bus and not through systemd; this needs
  to be confirmed in T0. If it doesn't work, the fallback is a
  `portal = "none"` option. That sets `GTK_USE_PORTAL=0` and
  `QT_QPA_PLATFORMTHEME=` so apps use their own built-in dialogs. Some
  Flatpaks require the portal and won't work with this.
- The same portal issue affects some non-Flatpak apps (Firefox, newer GTK
  apps), so the `portal` setting applies to every kind of app.

**JetBrains IDE details** (DataGrip, IntelliJ and other IDEs on the IntelliJ
platform)

- **They use X11 by default.** The JetBrains Runtime has a native Wayland mode,
  turned on with `-Dawt.toolkit.name=WLToolkit`. JetBrains has been moving
  toward making it the default, but it may not be on the laptop's version.
  tether removes `DISPLAY`, so an IDE that doesn't use Wayland fails to start.
  Two options:
  1. *(Preferred)* Add `-Dawt.toolkit.name=WLToolkit` once per IDE on the
     laptop (Help → Edit Custom VM Options). This survives Toolbox updates.
     Doctor checks for it (below). Don't use `JAVA_TOOL_OPTIONS`: it applies
     to every JVM the IDE starts (Gradle, Maven, database drivers) and prints
     noise on their stderr.
  2. Set `x11 = true` on the app (task T15), which runs it on an X server
     tunneled through waypipe.
- **Single instance.** An IDE that's already running on the laptop holds a
  lock in its config directory. A second launch hands the project to the
  running copy, which is on the laptop's screen, and exits. D-Bus isolation
  doesn't help. Close the IDE on the laptop first, or leave it running only
  from tether.
- `desktop_entry` IDs from Toolbox contain a hash
  (`jetbrains-datagrip-<hash>`). `tether app import` (T13) lists the remote
  entries so you don't have to find the ID by hand. T13 moves earlier because
  of this; see the work breakdown.

**Detecting a quick hand-off (all kinds of apps).** Sometimes an app passes
its work to a copy already running on the laptop and exits. This happens with
a JetBrains lock, a KDE unique D-Bus name under `dbus = "session"`, or a
browser profile lock. When an app exits with status 0 within 3 seconds and
never connected to the waypipe socket, tether marks it `failed` with this
message: "exited immediately — probably handed off to an instance already
running on the remote; close it there or see Troubleshooting." The fake
waypipe in tests records whether the server connected, so this can be tested.

### X11 apps

waypipe only carries Wayland. Per-app setting `x11 = true` (T15) starts
`xwayland-satellite` on the remote inside the waypipe session and sets
`DISPLAY` for the app. That covers JetBrains IDEs without WLToolkit and
Flatpaks that only support X11. The remote then needs `xwayland-satellite`
installed, and doctor checks for it.

### Window identity

- Pass `--title-prefix "[<host display name>] "` by default (uses the host
  display name from 620114d), so remote windows are easy to tell apart.
- Remote windows keep their remote `app_id` (e.g. `org.kde.kate`). If the
  same app is also installed locally, the taskbar groups the remote and local
  windows together. That's acceptable.

### Taskbar icons

**Problem.** A waypipe window can show the generic Wayland icon in the
taskbar instead of the app's icon. waypipe passes the app's `app_id` through
unchanged. Plasma's task manager finds a window's icon by matching that
`app_id` to a **local** `.desktop` file, either by file name or by its
`StartupWMClass=`. The app is only installed on the laptop, so there's no
local match, and Plasma falls back to the generic Wayland icon. Keeping the
home PC clean makes this more likely, since apps aren't installed locally.

**Fix.** For every catalog app, tether writes a local `.desktop` entry that
matches the app's `app_id` and points at a local copy of the app's icon:

- **Matching entry.** Write
  `$XDG_DATA_HOME/applications/tether-<profile>-<name>.desktop` with:
  - `StartupWMClass=<app_id>`
  - `Icon=<cached icon path>`
  - `Name=<label> (<host>)`
  - `Exec=tether app run <profile>/<name>`
  - `NoDisplay=true` when `desktop = false`. The entry then still sets the
    taskbar icon but stays out of the launcher.

  This is the same file as the launcher entry (see "Launcher entries"); the
  icon matching is the part that's always needed. If an entry for the
  `app_id` is already installed locally, Plasma uses that one, and the icon is
  still correct.
- **Finding the `app_id`.** It's chosen when the launch is resolved, in this
  order:
  1. An explicit `app_id = "..."` on the app in config.
  2. For `desktop_entry` apps: the entry's `StartupWMClass=` if it has one,
     otherwise the desktop file ID. Toolbox writes `StartupWMClass` for its
     IDEs, e.g. `jetbrains-datagrip`.
  3. For `flatpak` apps: the Flatpak app ID.
  4. For `command` apps: look on the remote for a `.desktop` file whose
     `Exec` runs the same binary, and use its ID or `StartupWMClass`. Failing
     that, use the binary name (`kate`, which won't match `org.kde.kate`).
     Doctor warns when it fell back to the binary name and suggests setting
     `app_id`.
  - To find an `app_id` you don't know: start the app, then use Plasma's
    window rules → "Detect Window Properties" and read the
    "Desktop file name" or "Window class" field. This goes in the
    Troubleshooting docs.
- **Fetching the icon.** This happens the first time an app is launched (and
  in `app import`); after that the cached copy is reused.
  - The remote script resolves the entry's `Icon=` value:
    - An absolute path (Toolbox points at the IDE's `.svg`): used as is.
    - A Flatpak: the icon under
      `/var/lib/flatpak/exports/share/icons` or
      `~/.local/share/flatpak/exports/share/icons`.
    - A theme icon name: looked up in `hicolor` and then the current theme
      (`breeze`), preferring `scalable` and then the largest PNG.
  - The file is copied (base64 over `m.Run`, size-capped at 1 MiB) to
    `$XDG_DATA_HOME/tether/icons/<host>/<app_id>.<svg|png>`.
  - If the same icon name exists in a local theme, use the name instead of
    copying, so the icon matches the local theme.
  - An explicit `icon = ...` in config overrides all of this.
  - The cache is refreshed when the remote file's mtime changes, which
    happens when Toolbox updates an IDE. The remote script reports the mtime.
- **Ad-hoc launches** (`tether app run <host> -- cmd`) get the same handling,
  using the binary name as the lookup key. Their entry is written with
  `NoDisplay=true` and removed when the app exits.
- **Refreshing the taskbar.** Plasma's KSycoca watches
  `~/.local/share/applications`, but a window that opens before the database
  updates can keep the generic icon. So tether writes the entry and icon
  **before** it starts the app, and runs `kbuildsycoca6 --noincremental`
  (if present) the first time an entry is created.

### Local Wayland display

The daemon runs as a systemd user service and may not have `WAYLAND_DISPLAY`
set.

- The `app.run` RPC carries the caller's `WAYLAND_DISPLAY` (and
  `XDG_RUNTIME_DIR`).
- The daemon uses, in order: the value from the RPC, then its own environment,
  then the first `wayland-*` socket in `$XDG_RUNTIME_DIR`.
- The per-host client is bound to that display when it starts. If a later call
  names a different display, restart the client only when no apps are running.
  Otherwise return an error.
- The tray already deals with display environment for the clipboard
  (`internal/tray/tray.go:654`); reuse that logic.

### Performance defaults

`defaults.waypipe_args` (default `["--compress=lz4"]`). Documented options:

- `--compress=zstd=5` for a slow WAN.
- `--video=hw` (VAAPI) for video-heavy apps.
- `--no-gpu` if the remote GPU causes trouble.

Per-app `waypipe_args` are added after the defaults.

### Optional backend: xpra (X11 home machines; apps that survive disconnects and move between machines)

waypipe needs a Wayland compositor on the **home** machine. An X11 home
desktop (e.g. XFCE) doesn't have one. xpra is the X11 counterpart: it forwards
individual remote windows as real local windows. It's an optional second
backend, with everything else (config, `tether app` commands, launcher
entries, the kinds of apps, tray/TUI, doctor) shared with waypipe.

**Choosing the backend.** `backend = "auto" | "waypipe" | "xpra"`, set in
`defaults.backend` or per app. With `auto`, tether uses waypipe when the
caller's environment has `WAYLAND_DISPLAY` and xpra when it only has
`DISPLAY`. An explicit `xpra` also works on a Wayland home machine, where the
windows go through XWayland. That's useful for apps you want to survive a
connection drop, like an IDE in the middle of a session.

**How it works.** The laptop's KDE session isn't involved, just as with
waypipe.

```
Home (X11 or Wayland)                    Office laptop
xpra attach socket://L  ◄─ -L forward ─  xpra server (own Xvfb/Xdummy, display :N)
                                           └─ apps as X11 clients
```

- **One shared xpra session per laptop**, shared by every machine you
  connect from (see "Moving and mirroring apps"). The remote script runs:
  - `xpra start :N --bind=$XDG_RUNTIME_DIR/tether-xpra.sock --sharing=<mode> --daemon=yes --server-idle-timeout=<idle> ...`
    if no session is running, which it checks with `xpra info` on that socket.
  - `:N` is picked from free displays (100 and up) and recorded in
    `$XDG_RUNTIME_DIR/tether-xpra/display`.
- **Forward and client.** tether adds `-L <local sock>:<remote sock>` on the
  master (a forward in the opposite direction from waypipe's `-R`). It then
  runs `xpra attach socket://<local sock>` locally, with `DISPLAY` from the
  RPC, `--title="[<host>] @title@"`, and clipboard and notifications on.
- **Launching an app.** The remote script runs the app detached from the ssh
  channel, so it outlives a disconnect:
  - `setsid env DISPLAY=:N <x11 env> <app> &`
  - It writes the PID to `.../tether-xpra/apps/<id>.pid` and the log next to
    it.
  - **If the app is already running in the session** (its PID file points at a
    live process), it doesn't start a second copy. tether attaches to the
    session (taking it over if needed) and raises the existing window.
  - It sets the X11 environment: `QT_QPA_PLATFORM=xcb`, `GDK_BACKEND=x11`,
    `ELECTRON_OZONE_PLATFORM_HINT=x11`, and no `WAYLAND_DISPLAY`. Flatpaks get
    `--socket=x11`.
  - JetBrains IDEs run in their default X11 mode, so the WLToolkit setting
    and its doctor check don't apply.
  - `dbus` and `portal` handling, the kinds of apps and the quick hand-off
    detection stay the same. Hand-off detection uses "the PID exited within
    3 seconds without mapping a window", checked with `xpra info`.
- **Lifecycle differences from waypipe:**
  - When the connection drops, apps become **`detached`**, not `lost`. On
    reconnect, tether re-attaches the client and reads the PID files back
    into `appRT`, so the running apps show up again.
  - `tether app stop` kills the app's process group through the PID file.
  - When the last app in the session exits, from whichever machine, tether
    runs `xpra stop`.
    `--server-idle-timeout` (`defaults.xpra_idle_timeout`, default 24h)
    covers the case where tether never comes back.
  - `restart = "on-failure"` is rarely needed with xpra.
- **Moving and mirroring apps** (the main reason to use xpra even on a
  Wayland home machine):
  - **Modes.** `defaults.xpra_share = "takeover" | "mirror"`, with default
    `"takeover"`.
    - `takeover`: attaching from machine B moves every window in the session
      to B, with its state intact. Machine A's xpra client is disconnected.
      Nothing is lost and nothing restarts.
    - `mirror`: both machines show the same windows at once, and both can
      type. This is useful for showing a colleague something, but it's
      rarely the right default.
  - **Who has the session.** On every attach, tether writes
    `tether-xpra/attached_by` with the local hostname, local ID and time.
  - **No reconnect fights.** After a network blip, tether re-attaches on its
    own **only if `attached_by` still names this machine**. If another machine
    has taken over, this machine's apps change to the state
    **`elsewhere`** ("attached from <hostname>"), it sends a desktop
    notification ("office apps moved to <hostname>"), and it doesn't attach
    again until you ask it to.
  - **Taking over on purpose:**
    - `tether app attach <host>` (also a tray item, "Bring apps here", and a
      key in the TUI).
    - `tether app run` for an app that's already running in the session.
    - `tether app detach <host>` leaves everything running and clears
      `attached_by`.
  - **Single-instance apps stop being a problem.** Because tether launches
    every app into the one shared session, "DataGrip is already open
    somewhere" now means "DataGrip is in the session". Launching it again
    brings that window to you instead of handing off to a copy you can't see.
  - **Using the laptop itself.** When you're at the office, tether running on
    the laptop uses its built-in `local` host to attach to the same session
    directly (`xpra attach socket://$XDG_RUNTIME_DIR/tether-xpra.sock`, with
    no SSH). The windows then appear on the laptop's own screen. Launcher
    entries on the laptop (a profile on the `local` host with the same apps)
    make "open DataGrip" mean "open it in the shared session".
  - **The catch:** only apps started **inside the xpra session** can move. An
    app opened normally from the laptop's Plasma menu belongs to the laptop's
    KWin session, and xpra can't take its window. To be able to move an app
    later, always open it through tether, including at the office. The trade
    for that flexibility, even at the office, is xpra's limits: X11, no GPU
    acceleration, and weaker HiDPI.
  - Not planned: mirroring the laptop's whole real desktop. xpra's "shadow"
    mode can do that, but on a Wayland session it's experimental and works
    on the whole screen, not per window. That's remote desktop, which is out
    of scope.
- **Taskbar icons:** no extra work is needed. xpra forwards each window's icon
  and window class, so the taskbar fix from T16 is skipped for xpra apps.
  Launcher entries are still written.
- **Known limits:**
  - Apps that only support Wayland (mainly Plasma's own components) won't
    run.
  - No GPU acceleration by default.
  - Fractional HiDPI scaling is worse than with native Wayland.
  - xpra is a large dependency on both ends: Python and many libraries.

### Candidate backend: wprs (native Wayland persistent sessions)

wprs is an open-source Google project that aims to be "xpra for Wayland".
`wprsd` runs a persistent headless Wayland session on the laptop, and apps
connect to it as **native Wayland** apps. X11 apps work too, through XWayland
inside that session. The `wprsc` client on the home machine shows each
window as a real local window, and you can disconnect and re-attach later
with the apps still running.

- **Why it might matter:** it would give xpra's persistence and take-over
  without xpra's X11 limits (GPU acceleration, HiDPI, Wayland-only apps). It
  would also make the office case ("open DataGrip at the office through the
  shared session") nearly as good as opening it natively.
- **Not designed in detail yet.** It's a candidate, checked in the T0 spike.
  If the spike checks out, T19 adds it behind the same backend boundary, with
  the same shared-session rules as xpra: one session per laptop,
  `attached_by`, `elsewhere`, no reconnect fights, and "already running →
  attach and raise". `backend = "auto"` would then prefer wprs on Wayland
  home machines and xpra on X11 ones.
- **Unknowns** (from memory, not checked): how mature it is, whether a second
  client can take over an attached session (or only re-attach after a
  disconnect), mirroring (probably not), whether it's packaged in nixpkgs,
  and how it behaves with a JetBrains IDE in WLToolkit mode.

### Taking over an app that was opened directly on the laptop

The goal is RDP-like: DataGrip is open on the laptop from the office, you go
home, and you take control of **that** DataGrip instead of opening a new one.

**Why this is hard.** An app opened from the laptop's Plasma menu is a
client of KWin. No backend can pull a live window out of KWin: waypipe, xpra
and wprs can only carry apps that started inside their own session. RDP gets
around this by sharing the **whole** desktop. Streaming a single window out
of the live session (portal window capture plus input injection) was
considered and rejected:
- JetBrains menus and popups are separate windows, so they wouldn't be
  captured.
- The window's size is tied to the laptop's screen.
- Most importantly, the laptop is locked when you leave. The lock screen
  takes all input, so remote typing wouldn't reach the app.

tether offers two ways to cover this, and you pick per app:

1. **Live take-over: open the app in the shared session at the office too**
   (needs T17 xpra or T19 wprs).
   - On the laptop, tether runs with its built-in `local` host and a profile
     containing the same apps. The launcher entries it writes there start the
     app **inside the shared session** and show it on the laptop's screen.
   - When you get home, `tether app run office/datagrip` (or "Bring apps
     here") moves the same running DataGrip to your home machine, with
     unsaved edits, running queries and undo history intact. That's the RDP
     experience, per app.
   - The habit change: open those apps from tether's entries (e.g.
     "DataGrip (shared)"), not the Toolbox or Plasma ones. Toolbox owns
     `jetbrains-datagrip-<hash>.desktop` in the same directory and rewrites it
     on updates, so tether can't take over that file. Pin tether's entry
     instead.
   - With wprs, the office experience is native Wayland. With xpra, it's
     X11 without GPU acceleration.
2. **Graceful move: close it there, reopen it here** (T18; works with every
   backend, including plain waypipe, and with apps opened natively).
   - If `tether app run` finds the app already running in the laptop's own
     session, it **offers** to move it: "DataGrip is open on the laptop. Close
     it there and reopen here? Unsaved console results and running queries
     will be lost."
   - If you confirm, tether asks the app to quit cleanly, waits for it to
     exit (with a timeout and no force-kill unless you ask), then launches it
     through the backend. Apps that restore their session come back as they
     were: JetBrains reopens the project, tabs and consoles; Kate restores
     its session; Firefox restores its tabs.
   - **Finding the app:** the remote script matches running processes against
     the app's resolved command (the `Exec` target, Flatpak instance or
     JetBrains launcher). For JetBrains this matches the IDE's Java process,
     whose command line contains the IDE's home directory.
   - **Quitting cleanly**, per app kind:
     - KDE apps: `qdbus <name> /MainApplication quit` on the session bus.
     - Flatpaks: `flatpak kill` is a hard kill, so use SIGTERM to the
       instance's PID instead.
     - JetBrains: SIGTERM, which runs the IDE's shutdown hook (saves
       documents and settings). T0 confirms this.
     - Everything else: SIGTERM.
     - `quit = ["cmd", ...]` in config overrides this per app.
   - **What's lost:** in-memory state (query results, running queries and
     transactions, undo history). That's why it asks first, unless the app
     sets `move = "auto"`.
   - This also replaces the "quick hand-off" error for these apps. Instead of
     "it's open on the laptop, close it there", you get the offer to move it.

If neither fits (an app you only ever open natively and that doesn't restore
its state), the fallback is a full remote desktop session; see Follow-ups.

## Config schema (`internal/config/config.go`)

Apps hang off profiles, like mounts, USB devices and lent keys:

```toml
[defaults]
waypipe = "waypipe"               # optional local binary override
waypipe_args = ["--compress=lz4"]
backend = "auto"                  # optional (T17): "auto" | "waypipe" | "xpra"
xpra = "xpra"                     # optional (T17): local binary override
xpra_args = []                    # optional (T17)
xpra_idle_timeout = "24h"         # optional (T17)
xpra_share = "takeover"           # optional (T17): "takeover" | "mirror"

[[profiles.office.apps]]
name = "kate"                     # unique within profile; [a-z0-9-]
command = ["kate"]                # exactly one of: command | flatpak | desktop_entry
# flatpak = "org.gnome.Meld"
# desktop_entry = "jetbrains-datagrip-a1b2c3"
args = []                         # extra args (appended; used with flatpak/desktop_entry)
portal = "auto"                   # or "none" (use the app's own dialogs)
x11 = false                       # true: xwayland-satellite in the session (T15)
label = "Kate"                    # optional; launcher/tray label
icon = "org.kde.kate"             # optional; overrides the icon fetched from the remote
app_id = "org.kde.kate"           # optional; Wayland app_id for taskbar icon matching (normally detected)
autostart = false                 # launch when the profile comes up
desktop = true                    # generate a local launcher entry
dbus = "isolated"                 # or "session"
env = { KATE_FOO = "1" }
waypipe_args = ["--video=hw"]
restart = "never"                 # or "on-failure" (relaunch after a crash/reconnect)
# backend = "xpra"                # optional per-app override (T17; "wprs" with T19)
move = "ask"                      # T18: "ask" | "auto" | "never" when it's already open natively on the remote
# quit = ["qdbus", "org.kde.kate", "/MainApplication", "quit"]   # T18: optional clean-quit override
```

- New `App` type with `ID()` (`<profile>/<name>`) and `validate()`, called from
  `Config.Validate()`. Exactly one of `command`, `flatpak` or `desktop_entry`
  must be set, and `command` must not be empty. `dbus`, `restart` and `portal`
  must be valid enum values, and names must be unique within a profile.
- Tests: extend `TestParseFull` and `TestParseErrors` in `config_test.go`.

## Daemon design

New file `internal/daemon/apps.go`, following `mounts.go`, `usb.go` and
`authkeys.go`.

**Desired state, kept separate from running state.** Apps differ from mounts:
declaring an app in a profile does **not** start it unless `autostart` is set.
So:

- `want.apps` holds the app catalog for the host: profile apps merged in
  `Daemon.recompute()` through a new `profileApps`, plus ad-hoc launches.
- The session keeps `appRT` at runtime:
  - the local `waypipe client` (`*waypipe.Client`)
  - the forward spec, if one is installed
  - `running map[appID]*appProc`, holding the cmd, start time, log path,
    restart count and last error

**Lifecycle hooks in `session.run()`:**

- `syncApps` runs on each connected pass, next to `syncMounts` and the others:
  - Makes sure the client and forward exist whenever any app is running or
    about to start, and tears them down when none are left.
  - Starts `autostart` apps that aren't running yet.
  - Relaunches `restart="on-failure"` apps that died abnormally. It backs off
    and gives up after 3 failures in 1 minute.
  - Any failure arms `fwdRetry`, as the other sync functions do.
- New channel `s.appDied`, handled by `reapApps`, records the exit status and
  marks the app `exited` (status 0) or `failed`. The local client dying also
  goes through this path and marks every running app `failed`.
- Teardown must be added to all **three** existing paths:
  - `disconnect()`: close stdin on each app so the remote script kills the app,
    then cancel the forward and stop the client.
  - Deferred daemon shutdown: the same steps.
  - `<-doneC(m)` (connection lost): local cleanup only. Mark apps `lost`, stop
    the client and clear `appRT`. The remote script cleans up on EOF by itself.
    After reconnect, `syncApps` relaunches `on-failure` and `autostart` apps.
- Logs: app stderr goes to `$XDG_RUNTIME_DIR/tether/apps/<host>-<name>-<n>.log`.
  Keep the last N files per app.

**Launching on demand** happens through the session, not a temporary master,
because apps live as long as the session does. The RPC handler finds the
session, sends a launch request on a session channel, and waits for the reply
(started or error). This matches how mount and USB add requests reach the
session loop.

## RPC/API (`internal/api/api.go`)

- `MethodAppRun = "app.run"`
  - `AppRunParams{Host, Profile, App string; Command []string; Env map[string]string; WaylandDisplay, RuntimeDir string; Wait bool}`
  - Either `Profile/App` (a catalog entry) or `Host` plus `Command` (ad hoc).
  - Returns `AppRunResult{ID string}`.
- `MethodAppStop = "app.stop"`, taking `{ID}`.
- Status: `HostStatus.Apps []AppStatus{ID, Name, Profile, Command, State (available|starting|running|exited|failed|lost), Started, ExitCode, Err, LogPath}`, with `Name()` and `Detail()` like `AuthKeyStatus`.
- Bump `ProtocolVersion` from 8 to 9.
- Register the handlers in `daemon.Run` (daemon.go:166-190) and decode params
  with `decode[T]`.

## CLI (`cmd/tether/app.go`, registered in `newRootCmd`)

- `tether app run <profile>/<app>`: launch a catalog app. Brings the profile up
  first if it's down (same behavior as `tether up`).
- `tether app run <host> -- <cmd> [args...]`: ad-hoc launch.
  `--dbus=session|isolated`, `--env K=V`, `--waypipe-arg`.
- `tether app ls`: catalog and running apps.
- `tether app stop <id>`; `tether app logs <id> [-f]`.
- The CLI always sends its own `WAYLAND_DISPLAY`.
- `status.go` `printStatus`: add an "APPS" table.

## Launcher entries (desktop integration)

New package `internal/desktop`:

- For each catalog app in an **active** profile, write
  `$XDG_DATA_HOME/applications/tether-<profile>-<name>.desktop` with:
  - `Name=<label> (<host display name>)`
  - `Exec=tether app run <profile>/<name>`
  - `Icon=<icon>` and `StartupWMClass=<app_id>` (see "Taskbar icons")
  - `Categories=Network;RemoteAccess;`
  - `NoDisplay=true` unless `desktop = true`
- Remove the entry when the profile goes down. On daemon start, sweep
  `tether-*.desktop` files that no longer match anything.
- Run `update-desktop-database` / `kbuildsycoca6` if available. KDE picks up
  changes on its own, so this is optional.
- These files are the only thing written to the home PC outside tether's
  directories. Users can turn them off globally with
  `defaults.desktop_entries = false`, which also turns off the taskbar icon
  fix.

## TUI and tray

- **TUI** (`internal/tui/tui.go`):
  - New `rowApp` kind under each host, showing state, uptime and exit code.
  - Enter launches a catalog app; `x`/delete stops a running one.
  - Removing a profile app gives the "comes from profile X" message, as lent
    keys do.
  - The Add menu (`add.go`/`form.go`) gains a form for an ad-hoc app.
- **Tray** (`internal/tray/menu.go`):
  - "Apps" submenu under each host, with a clickable launch item per catalog
    app and a check mark when it's running.
  - Item IDs stay stable: `id+":app:"+name`.
  - `notify.go` `Changes`: notify when an app moves to `failed` or `lost`.
  - The tray process has the right `WAYLAND_DISPLAY`, so it passes it in the
    RPC.

## Doctor (`internal/daemon/doctor.go`)

Turn on a `useApps` flag when any profile defines apps.

- **Local checks** (`checkLocalApps`):
  - waypipe is found, with its version.
  - A Wayland display can be resolved and its socket exists.
  - The client starts: run `waypipe --version`, plus a quick
    `client` start and stop.
- **Remote checks** (`checkRemoteApps`, using a key=value script like
  `remoteMountScript`):
  - waypipe exists, and its version is compared with the local one. Warn when
    the major or minor version differs, because waypipe versions must be
    compatible.
  - `XDG_RUNTIME_DIR` exists and is writable.
  - `dbus-run-session` exists, if any app uses `isolated`.
  - Each catalog app can be launched:
    - `command`: `command[0]` resolves through `command -v`, after sourcing
      the login profile.
    - `flatpak`: `flatpak info <id>` succeeds. Warn if
      `flatpak info --show-permissions` shows no `wayland` socket and
      `x11 = false`. (tether adds the socket itself, but this flags apps that
      only support X11.)
    - `desktop_entry`: the `.desktop` file is found and its `Exec` command
      resolves.
  - For JetBrains apps (`Exec` path under `JetBrains/Toolbox`, or a
    `jetbrains-*` ID), when `x11 = false`, warn if the IDE's custom
    `*.vmoptions` under `~/.config/JetBrains/<Product><ver>/` doesn't contain
    `awt.toolkit.name=WLToolkit`. The fix hint explains both options.
  - `xwayland-satellite` exists, if any app sets `x11 = true`.
- Fixes reference the NixOS module option and the distro package names
  (Fedora/Debian/Arch: `waypipe`).

## Nix

- `nix/package.nix`: unchanged (static Go binary, no wrapper).
- `nix/hm-module.nix`: new option `programs.tether.waypipe.enable` (default
  `true`). It adds `${pkgs.waypipe}/bin` to the front of
  `programs.tether.service.path`, so the daemon finds waypipe without it being
  in `home.packages`. That keeps the home profile clean. It can optionally
  also add `pkgs.dbus` for consistency.
- `nix/nixos-remote.nix`: new option `tether.remote.waypipe.enable`. It
  installs `pkgs.waypipe` and `pkgs.dbus` in `environment.systemPackages`.
- `flake.nix` devShell: add `waypipe` for manual testing.

## Docs

- README: a new "## Remote apps (waypipe)" section with the usual subsections:
  "Setting up this machine", "Setting up a remote", "NixOS remotes".
- Add the new keys to the config reference table (~line 342) and the new
  commands to the CLI section (~line 1156).
- A "Teams, Slack and screen sharing" note that recommends running them
  locally and explains why.
- A "Troubleshooting" part covering: the single-instance D-Bus problem, browser
  profiles, X11-only apps not working, and the app closing when the connection
  drops.
- PLAN.md: a Phase 9 entry and a feature-mechanics subsection.

## Work breakdown (ready to execute)

Each task is one commit. **Deps** lists the tasks that must land first.
**Done** is the acceptance check. Tasks on the same line of the dependency
graph can run in parallel (e.g. in separate worktrees).

```
T0 ─┬─ T1 ─┬─ T3 ─ T4 ─ T5 ─┬─ T6 ─┬─ T16 ─┬─ T13
    │      │                │      │       └─ T9
    │      │                │      ├─ T10, T11, T12
    └─ T2 ─┘                ├─ T7  └─────────────── T14 (after all)
                            ├─ T8
                            ├─ T15 (if T0 says JetBrains needs X11)
                            ├─ T18 (graceful move; after T6)
                            └─ T17 (optional xpra backend; after T6, T7, T8)
                                 └─ T19 (wprs backend, if the T0 spike checks out)
```

**Keep a backend seam from the start.** T3 and T5 implement only waypipe, but
should put it behind a small internal interface: start/stop the client,
forward spec, launch script, and how a dropped connection is handled. Then
T17 adds a second implementation without changing the daemon's structure.
Don't add a `backend` config key until T17. T17 should keep the
shared-session logic (`attached_by`, `elsewhere`, take-over, "already
running → attach and raise") separate from the xpra-specific parts, so T19
can reuse it.

### Milestone A: groundwork

**T0. Spike: check the risky assumptions (no merge, notes only)**
- Manually test, home PC → laptop, with the real waypipe:
  - The manual 3-step flow (local `client` + `ssh -R` + remote `server`)
    works through the tether ControlMaster (`ssh -S <ctl> -R ...`).
  - Whether waypipe ≥0.10 can reconnect.
  - `dbus-run-session` behavior with Kate, Dolphin and Konsole while the
    laptop session is live.
  - That killing the ssh channel leaves orphans unless the stdin-EOF wrapper
    is used.
  - What the version mismatch error looks like.
  - A **Flatpak** app (with `--socket=wayland`) draws through waypipe. A file
    dialog appears at home under `dbus = "isolated"`. Under
    `dbus = "session"`, confirm that the dialog appears on the laptop's
    screen, as the design expects.
  - Whether `dbus-run-session` starts xdg-desktop-portal directly or through
    systemd. This decides whether `portal = "auto"` works.
  - **DataGrip/IntelliJ** from Toolbox: run it through `desktop_entry` with
    WLToolkit set in its custom VM options. Then try it without WLToolkit
    under `xwayland-satellite`. Record the Toolbox layout found on the
    laptop (`apps/<name>/` or `ch-0/<build>/`).
  - What happens when the IDE is already open on the laptop: confirm the
    quick hand-off exit.
  - **Graceful move (T18):** with DataGrip open natively on the laptop and an
    unsaved edit in a console, does SIGTERM save the edit and exit cleanly?
    Does a relaunch through waypipe reopen the same project and tabs? Also
    test the KDE apps' `/MainApplication quit` over D-Bus.
  - **wprs (T19 candidate):** is it in nixpkgs (or easy to build)? Does a
    DataGrip window (WLToolkit) work through `wprsd`/`wprsc`? Does a
    disconnect followed by a re-attach keep the window? Can a second machine
    take over while the first is still attached, and does mirroring work?
    How does it feel used locally on the laptop?
- **Done**: write the answers into the "Open questions" section of this doc,
  and adjust the defaults if needed.

**T1. Shared remote-shell helpers**
- Move the duplicated `remoteCommand`/`shellQuote` out of `internal/mount/run.go`
  and `internal/usbip/remote.go` into `internal/remotesh` (or put them in
  `openssh`), then switch both callers to it.
- **Deps**: none. **Done**: the existing mount and USB tests pass, with no
  change in behavior.

**T2. Config: `App` type and defaults**
- In `internal/config/config.go`: add `Profile.Apps []App`, `App` with
  `ID()`/`validate()`, and the `Defaults.Waypipe`, `WaypipeArgs` and
  `DesktopEntries` fields. Call the validation from `Config.Validate()`.
- **Deps**: none. **Done**: new cases in `TestParseFull` and
  `TestParseErrors` (empty command, bad enum, duplicate name) pass.

### Milestone B: core feature (usable from the CLI)

**T3. `internal/waypipe` package**
- `Client`: starts and stops the local `waypipe --socket L client` with an
  explicit `WAYLAND_DISPLAY`. Exposes `Done()`, `Err()` and `Stop()`, modeled
  on `mount.Running`.
- `ResolveRemoteSocketScript`: the remote script that picks the socket path.
- `AppScript(opts)`: builds the remote launch script (profile sourcing, env,
  dbus wrap, title prefix, stdin-EOF kill, exit code passthrough, exit code 3
  when waypipe is missing). It also handles:
  - The three launch kinds: `command`; `flatpak`, with `--socket=wayland` and
    `--env=` for each variable; and `desktop_entry`, which searches the
    `.desktop` dirs, parses `Exec=` and removes `%` field codes.
  - The `portal = "none"` environment.
  - Exit code 4 when a `desktop_entry` isn't found.
- Also write `desktop_entry` lookup and `Exec` parsing as a Go function, so
  doctor and `import` can use it on fetched file contents.
- `ResolveDisplay(rpcDisplay, runtimeDir)`: the display fallback chain.
- **Deps**: T1. **Done**: unit tests pass for:
  - the script text (quoting, env, dbus, args order, and each launch kind)
  - parsing `Exec` field codes, with fixtures taken from a real Toolbox
    `jetbrains-datagrip-*.desktop` file and a Flatpak `.desktop` export
  - the display resolution order
  - an integration test that runs the script under `sh` against fake
    `.desktop` dirs and a fake `flatpak`

**T4. Fake waypipe test helper**
- `internal/waypipetest`, modeled on `internal/kubetest`. The test binary
  re-execs as `waypipe`.
  - `client` mode listens on `--socket` and accepts connections.
  - `server` mode connects, writes its argv and env as JSON to a
    `$WAYPIPETEST_DIR` record file, then blocks until SIGTERM.
- Hook it into `TestMain` in `daemon/main_test.go`.
- **Deps**: T3. **Done**: a self-test of the helper passes.

**T5. Daemon runtime: `internal/daemon/apps.go`**
- Add `want.apps`, `profileApps` (merged in `recompute()`), `appRT`,
  `appProc`, `syncApps`, `reapApps` (on the `s.appDied` channel), the
  launch/stop request channel on the session, and `appStatuses`.
- Add teardown to all three places in `session.run()`: `disconnect()`, the
  deferred shutdown, and `<-doneC(m)`.
- Write per-app log files under `$XDG_RUNTIME_DIR/tether/apps/`.
- Add `HostStatus.Apps` through `session.status()`.
- **Deps**: T2, T3, T4.
- **Done**: `daemon/apps_integration_test.go` (`startWithSSH`) covers:
  - run → forward exists and the fake server connected
  - stop → no leftover remote process
  - `sshtest.Restart` → apps `lost` and the remote process gone
  - profile down → its apps stopped
  - a fake app that exits 0 right away without the server connecting →
    `failed` with the hand-off message

**T6. API, RPC handlers and CLI**
- `internal/api/api.go`: add `MethodAppRun` and `MethodAppStop`, the param,
  result and `AppStatus` types, and bump `ProtocolVersion` to 9.
- Register the handlers in `daemon.Run`.
- `cmd/tether/app.go`: `app run|ls|stop|logs`. The CLI sends its
  `WAYLAND_DISPLAY`. `run <profile>/<app>` brings the profile up if needed.
- Add the APPS table to `status.go`.
- **Deps**: T5. **Done**: the CLI runs against the integration harness; this
  is the first manual end-to-end with real Kate.

**T7. Doctor checks**
- `checkLocalApps` and `checkRemoteApps` (key=value script), wired in through
  a `useApps` flag in `handleDoctor`, with fix hints.
- **Deps**: T5 (uses the T3 scripts).
- **Done**: doctor tests cover waypipe missing on each side, version skew,
  and a missing app command.

**T8. Nix**
- `hm-module.nix`: `programs.tether.waypipe.enable` puts waypipe on the front
  of `service.path`.
- `nixos-remote.nix`: `tether.remote.waypipe.enable`.
- `flake.nix`: add waypipe to the devShell.
- **Deps**: T5. **Done**: `nix flake check` passes, and the daemon unit's
  PATH contains waypipe while `home.packages` doesn't.

### Milestone C: desktop integration

**T16. Taskbar icons: `internal/desktop` core** (part of the minimum slice)
- `internal/desktop`:
  - Write, remove and sweep entries (`tether-*.desktop`).
  - The icon cache under `$XDG_DATA_HOME/tether/icons/<host>/`.
  - The `kbuildsycoca6` refresh.
- In the remote script (T3), add `app_id` resolution in the order given in
  "Taskbar icons", and icon resolution that prints
  `app_id=`, `icon_path=`, `icon_mtime=` and `icon_b64=` lines.
- In `syncApps`/launch, write the `NoDisplay=true` entry and icon **before**
  starting the app. Ad-hoc entries are removed when the app exits.
- Doctor warns when the `app_id` fell back to the binary name.
- **Deps**: T6. **Done**:
  - Unit tests for entry contents, cache refresh on mtime change, and the
    sweep.
  - A script test for icon resolution: absolute path, hicolor scalable vs
    PNG, Flatpak exports.
  - Manually: Kate, a Flatpak and DataGrip show their own icons in the
    Plasma taskbar, not the Wayland icon.

**T9. Launcher entries**
- Builds on T16. Apps with `desktop = true` get a visible entry (no
  `NoDisplay`), and entries are written and removed as profiles go up and
  down. Respect `defaults.desktop_entries`.
- **Deps**: T16. **Done**: the entry shows up in the KDE launcher with the
  right icon and launches the app.

**T10. Tray**
- In `menu.go`, add an Apps submenu per host with stable IDs (`:app:`) and
  launch clicks that pass the display.
- In `notify.go`, notify on `failed` and `lost`.
- **Deps**: T6. **Done**: `TestBuild` and `TestChanges` extended and passing.

**T11. TUI**
- Add `rowApp` rows, Enter to launch and `x` to stop, the "comes from profile"
  message, and an ad-hoc app form in `add.go`/`form.go`.
- **Deps**: T6. **Done**: `tui_test.go` cases using `fakeClient`.

**T12. `autostart` and `restart="on-failure"`**
- Handle both in `syncApps`, with a backoff that gives up after 3 failures
  per minute.
- **Deps**: T5 (and T6 to try it out). **Done**: an integration test where
  `sshtest.Restart` relaunches an `on-failure` app and a `never` app stays
  `lost`.

### Milestone D: convenience and docs

**T13. `tether app import <host> [<desktop-id>]`**
- With no ID, list the remote's `.desktop` entries, including Flatpak exports
  and Toolbox `jetbrains-*` entries, marked by kind.
- With an ID, read the entry through `m.Run` and fetch its icon through the
  T16 cache. Print a TOML snippet (or append it with `--write`). The snippet
  uses `flatpak = ...` for Flatpak exports, `desktop_entry = ...` for Toolbox
  IDEs and `command = ...` otherwise, and includes the resolved `app_id`.
- **Deps**: T6, T16.
  **Done**: unit tests for listing and choosing the kind, and manual imports
  of Kate, a Flatpak and DataGrip.

**T15. X11 apps (`x11 = true`)**
- Change the remote script to start `xwayland-satellite :N` inside the
  waypipe session, wait for its socket, export `DISPLAY=:N` for the app, and
  kill the satellite when the app exits.
- Add the doctor check and a `tether.remote.waypipe.x11` option in the NixOS
  module that installs `xwayland-satellite`.
- **Deps**: T5 (T0 decides how urgent this is: if WLToolkit works well for
  JetBrains, it's optional).
- **Done**: a script unit test, and DataGrip launches without WLToolkit.

**T17. Optional xpra backend** (see "Optional backend: xpra")
- Config: `backend` (defaults and per app), `xpra`, `xpra_args`,
  `xpra_idle_timeout`, `xpra_share`.
- `internal/xpra`:
  - The client process (`xpra attach socket://...`).
  - A session script that starts or reuses `xpra start` with `--bind` and the
    display file.
  - A launch script that starts the app with `setsid` and a PID file, using
    the X11 environment.
  - Listing and stopping through PID files, and the "already running → attach
    and raise" check.
  - Reading and writing `attached_by`.
- In the daemon:
  - The backend implementation behind the seam: a `-L` socket forward, the
    `detached` state on connection loss, re-attaching and reading PID files
    on reconnect, and `xpra stop` when the last app exits.
  - `auto` picks waypipe when `WAYLAND_DISPLAY` is set and xpra when only
    `DISPLAY` is. The RPC also carries `DISPLAY`.
  - Take-over handling: when the xpra client exits because another client
    replaced it, or `attached_by` names another machine, set the state to
    `elsewhere`, send a notification, and suspend auto re-attach.
  - Support for the `local` host, so the laptop can attach to its own session
    without SSH.
- API and CLI: `app.attach` and `app.detach` methods, `tether app attach|detach
  <host>`, a tray "Bring apps here" item, and a TUI key.
- `AppStatus.State` gains `detached` and `elsewhere` (with the hostname that
  has the session). Bump `ProtocolVersion`.
- Doctor:
  - xpra is present locally and on the remote, with a version check (warn on
    a major version difference).
  - Xvfb or Xdummy is available on the remote.
  - The WLToolkit check is skipped for xpra apps.
- Nix:
  - `programs.tether.xpra.enable` (**default false**, since xpra is large)
    adds xpra to the daemon's PATH.
  - `tether.remote.xpra.enable` installs xpra on the remote.
- Tests: a fake `xpra` (same re-exec pattern as T4) for `start`, `info`,
  `attach` and `stop`. Integration tests:
  - Restart sshd → the app is `detached`, then `running` again after
    reconnect with the same PID.
  - Stopping the last app runs `xpra stop`.
  - Two daemons (two harness instances) on one sshd:
    - B attaching makes A `elsewhere`, and A doesn't re-attach after its own
      reconnect.
    - `app attach` on A takes the session back.
    - `app run` of an app that's already running doesn't start a second
      process.
  - `auto` picks the right backend based on the environment passed in.
- **Deps**: T6, T7, T8 (and T16, so its icon work is skipped correctly).
- **Done**:
  - From an XFCE/X11 machine, `tether app run office/kate` opens Kate with its
    own taskbar icon.
  - Pulling the network and reconnecting brings back the same Kate window
    with its state.
  - DataGrip runs without the WLToolkit setting.
  - Open DataGrip from home machine A and edit a file without saving. From
    machine B, run `tether app run office/datagrip`: the same window, with
    the unsaved edit, moves to B. A shows "attached from B" and stays put.
  - At the office, the laptop's own tether attaches locally and the same
    windows appear on the laptop screen.
  - In `mirror` mode, both machines show the window at the same time.

**T18. Graceful move of apps opened natively on the remote**
- A remote "find" script that matches running processes to the app's
  resolved command (including the JetBrains Java process and Flatpak
  instances) and reports PIDs.
- A per-kind clean-quit strategy, plus the `quit` override.
- In the daemon:
  - `app.run` checks for a native instance first. With `move = "ask"` it
    returns a "needs confirmation" result. The CLI prompts, the tray shows a
    dialog, and the TUI shows a confirm box.
  - When confirmed, it quits the app, waits with a timeout (no force-kill
    unless `--force`), then launches through the backend.
- Config: `move` and `quit`. API: a `Confirm` flag on `AppRunParams`, and a
  `NeedsConfirm` result with the PIDs found and the message.
- **Deps**: T6 (T16 for icons, optional).
- **Done**:
  - Integration test with a fake app process: ask → confirm → quit →
    relaunch; and a timeout with no force.
  - Manually: DataGrip open on the laptop moves home and reopens the same
    project and tabs.

**T19. wprs backend** (only if the T0 spike checks out)
- `internal/wprs` behind the backend boundary, reusing T17's shared-session
  logic. Add `backend = "wprs"`, and make `auto` prefer wprs on Wayland home
  machines. Add Nix options for the local client and the remote server,
  doctor checks, and a fake `wprsd`/`wprsc` for tests.
- **Deps**: T17.
- **Done**: the same checks as T17 (take-over between two home machines and
  from the laptop's local session, re-attach after a disconnect), with
  native Wayland windows.

**T14. Docs**
- README: the "Remote apps (waypipe)" section, config table rows, CLI
  section, the Teams/Slack/screen sharing note and troubleshooting.
- PLAN.md: the Phase 9 entry and a feature-mechanics subsection.
- **Deps**: all of the above. **Done**: the docs match the shipped flags and
  keys.

### Minimum useful slice

**T0 → T1 → T2 → T3 → T4 → T5 → T6 → T8 → T16 → T13** is enough for the
daily workflow: `tether app run office/kate` and `office/datagrip`, Flatpaks,
the right taskbar icons, and local Teams for screen sharing. T13 is included
so the Toolbox `desktop_entry` IDs are easy to find. Add T15 if T0 shows that
WLToolkit isn't good enough. The rest of Milestones C and D can wait. T17
(xpra) is needed for X11 home machines, for apps that survive a disconnect,
and for moving or mirroring apps between machines. T19 (wprs) adds the same
features with native Wayland windows. **T18 (graceful move) is the cheapest
way to "take over" an app you opened directly on the laptop**, and is a good
next step after the minimum slice.

## Verification

- **Unit tests**:
  - Config parsing and validation.
  - The output of the remote script builder: quoting, env, dbus wrapping, and
    title prefix.
  - Generating and sweeping desktop entries in a temp `XDG_DATA_HOME`.
  - Building the doctor script and parsing its output.
- **Fake waypipe**: add an `internal/waypipetest` helper modeled on
  `internal/kubetest`. The test binary re-execs as `waypipe`, hooked in from
  `TestMain` in `daemon/main_test.go`.
  - `client` mode listens on `--socket` and records connections.
  - `server` mode connects to `--socket`, writes its argv and env, then blocks
    until it's sent SIGTERM.
- **Integration tests** (`daemon/apps_integration_test.go`, using
  `sshtest`/`startWithSSH`):
  - `app.run` creates the forward, and the fake server connects back to the
    fake client.
  - `app.stop` kills the remote process (no leftover PID).
  - Restarting sshd via `sshtest.Restart` marks apps `lost`, and the remote
    process is gone. `on-failure` apps relaunch after reconnect.
  - Bringing a profile down stops its apps and removes its launcher entries.
- **TUI and tray**: extend `tui_test.go` (`fakeClient`) and `tray_test.go`
  (`TestBuild`, `TestChanges`).
- **Manual end-to-end** (home PC to the office laptop):
  - `tether doctor` passes.
  - `tether app run office/kate` opens a Kate window titled "[Office] …".
  - It shows up in the KDE launcher.
  - Each remote window shows its own app icon in the Plasma taskbar, not the
    generic Wayland icon. Check with no local install of the app.
  - In a local Teams web app, share the Kate window and confirm the other side
    sees it.
  - Pulling the network makes the app close cleanly with status `lost`. No
    orphaned waypipe or kate stays on the laptop (`pgrep -a waypipe`).
  - Launching Kate while Kate is open on the laptop's own session still opens
    a window at home (isolated D-Bus).
  - A Flatpak app opens at home, and its file-open dialog also appears at
    home.
  - DataGrip (Toolbox, `desktop_entry`) opens at home. After a Toolbox update
    of DataGrip, it still launches without any config change.
  - With DataGrip open on the laptop, launching it from home reports the
    hand-off message instead of failing silently.

## Open questions and risks (check first in Phase 1)

- **Reconnect**: check whether the current waypipe (Rust rewrite, ≥0.10) still
  supports reconnecting. If it does, using it would let apps survive a
  connection drop and would replace the `lost` state. If it doesn't, apps close
  when the connection drops, and `restart="on-failure"` is the fallback.
- **Version skew** between home and laptop waypipe: decide whether doctor
  should only warn, or whether `app.run` should refuse to launch.
- **Default `dbus = "isolated"`**: confirm it's the better default after
  testing Kate, Dolphin and Konsole against a live laptop session.
- **xpra (T17)**: check these before starting T17:
  - Whether `xpra start --bind=<path>` plus `xpra attach socket://` works
    through a forwarded Unix socket with the xpra versions in nixpkgs.
  - Whether `--server-idle-timeout` counts time with no client attached.
  - Which of Xvfb and Xdummy works on the laptop.
  - How a client that's been replaced finds out: its exit code or message, so
    tether can tell "taken over" from "network dropped".
  - Whether `--sharing` can be changed at runtime (`xpra control`). If not,
    switching between `takeover` and `mirror` means restarting the session,
    so the mode is fixed when the session starts.
  - Whether `xpra control` can raise a specific window, for the
    "already running → raise" behavior.
- **wprs (T19)**: see the spike items. The main questions are whether a second
  client can take over and how mature it is.
- **Graceful move (T18)**: whether each app kind really saves its state on a
  clean quit, especially JetBrains on SIGTERM.

## Follow-ups (not in scope)

- Forward desktop notifications from isolated apps
  (`org.freedesktop.Notifications` proxy).
- A full-desktop fallback: tether could manage a Sunshine/Moonlight (or KRdp)
  tunnel for the rare times the whole laptop screen is needed, for example
  an app opened natively that can't restore its state.
