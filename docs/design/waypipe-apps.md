# Design: remote Wayland apps over tether (waypipe)

> **Status: done, apart from the optional tasks.** T1–T16 and T18 are done, and T0 is partly done (see "T0 results"). T17, T19 and T20 are optional and not started. The "Findings from implementation" sections list where the code differs from this design. The rest of T0 (Flatpak, JetBrains, lid switch, `filtered`, wprs) needs real hardware or accounts.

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
   in the background and records its PID. It also writes the app's entry in
   the instance registry (see "Roaming") and removes it on exit. While any app
   runs, the script tries to hold a sleep and idle inhibitor on the laptop
   (`systemd-inhibit --what=sleep:idle`), so the laptop doesn't suspend under
   a remote session. This only works from an SSH session if the laptop
   allows it through polkit, which is opt-in (see "T0 results").
4. **Ties the remote process to the ssh channel.** It blocks reading stdin; on
   EOF (tether stopped the app, or the connection died) it shuts the app down
   in two stages, so the app can save its state while it still has a display:
   1. Ask the **app** to quit cleanly, using the per-kind strategy from
      "Quitting cleanly" (or the app's `quit` override), and wait up to
      `quit_timeout` (default 10s) for it to exit.
   2. Then send SIGTERM to the waypipe process group, wait, then SIGKILL.

   Signalling the whole group at once would take the display away while the
   app is still saving. After a connection drop the app can no longer draw,
   but it can still write its session files, which is what makes "relaunch
   after reconnect" restore the previous state. This is the same idea as the
   local-to-remote mount script. Without the tie, remote apps could outlive
   the connection.
5. Exits with waypipe's exit code, so the daemon can tell a normal app exit
   from a crash. Exit code 5 means "quit because another machine moved the
   app" (see "Roaming"), which the daemon reports as `elsewhere`.

### D-Bus single-instance problem

The laptop presumably has a live KDE session (screen locked). KDE apps such as
Kate and Dolphin register a unique D-Bus name. If one is already running on the
laptop's session bus, a new launch hands its arguments to the existing instance
on the laptop's screen and exits immediately. Firefox and Chromium profiles
have similar locks.

- Per-app setting `dbus = "isolated" | "session"`. The provisional default is
  **`"isolated"`**, which wraps the app in `dbus-run-session` so it always
  opens a new window over waypipe.
- Tradeoffs of `"isolated"`:
  - The app can't reach the laptop's KWallet or secret service, so stored
    credentials (DataGrip database passwords, git credentials) are missing at
    home. Its desktop notifications go nowhere.
  - It lets a second copy start next to one that's already running on the
    laptop. Two copies share the same session files, recent-file lists and
    profile locks, which works against "the same app with the same state".
- Tradeoff of `"session"`: portal dialogs, wallet prompts and notifications
  are drawn on the laptop's locked screen.
- **The move check runs before every launch, in every D-Bus mode** (see
  "Roaming"). With one instance at a time, the hand-off that `isolated` works
  around mostly can't happen, so `isolated` is no longer needed for that
  reason. `move = "never"` keeps the old behavior for apps where a second
  copy is wanted (Konsole, Dolphin).
- **Candidate third mode, `dbus = "filtered"`** (checked in T0): run the app
  behind `xdg-dbus-proxy` on the laptop's real session bus. The proxy allows
  the secret service and KWallet and hides the portals and the app's own
  unique name. That would give stored credentials without dialogs landing on
  the laptop's screen. The risk is that some apps refuse to start when they
  can't register their name. The default (`isolated`, `filtered` or
  `session`) is decided after T0.
- Documented gotcha: browsers should use a separate profile (`--profile` or
  `--user-data-dir`) when the laptop's browser is already running, unless
  the browser is moved (see "Roaming").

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
- `--video=h264,hw` (VAAPI) for video-heavy apps. A bare `--video=hw` doesn't pick a codec (T3).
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

- **Why it might matter:** it would give xpra's persistence without X11, so
  Wayland-only apps work and JetBrains IDEs can run in WLToolkit mode.
- **Limits, from the wprs README (checked 2026-12-11):**
  - No hardware rendering or dmabuf support. Apps are software-rendered, as
    with xpra.
  - Only the core and xdg-shell protocols are implemented. Expect gaps in
    fractional scaling, server-side decorations and input methods.
  - The wire protocol is unstable, so `wprsc` and `wprsd` must be the same
    version on both machines.
  - `wprsd` pauses frame callbacks while no client is attached.
  - The README doesn't say whether a second client can take over a session
    that's already attached.

  So the office case ("open DataGrip at the office through the shared
  session") is **not** close to opening it natively.
- **Not designed in detail yet.** It's a candidate, checked in the T0 spike.
  If the spike checks out, T19 adds it behind the same backend boundary, with
  the same shared-session rules as xpra: one session per laptop,
  `attached_by`, `elsewhere`, no reconnect fights, and "already running →
  attach and raise". `backend = "auto"` would then prefer wprs on Wayland
  home machines and xpra on X11 ones.
- **Unknowns** (not checked): whether a second client can take over an
  attached session (or only re-attach after a disconnect), mirroring
  (probably not), whether it's packaged in nixpkgs, and how it behaves with a
  JetBrains IDE in WLToolkit mode.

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

tether offers two ways to cover this, and you pick per app. **Graceful move
is the default path**: the app runs natively on the laptop and through
waypipe at home, at full quality in both places. Live take-over is opt-in,
for the few apps whose in-memory state matters.

#### Roaming: one instance, moved between machines (graceful move, T18)

The rule is that an app has **one running instance**, and launching it
anywhere moves it there: close it where it is, reopen it here. Apps that
restore their session come back as they were: JetBrains reopens the project,
tabs and consoles; Kate restores its session; Firefox restores its tabs. This
works with every backend, including plain waypipe, and with apps opened
natively. It works in both directions: laptop → home, home → laptop, and
between two home machines.

- **Instance registry.** Every instance tether launches is recorded on the
  laptop in `$XDG_RUNTIME_DIR/tether-apps/<key>`:
  - `<key>` is the app's resolved `app_id` (see "Taskbar icons"), not
    `<profile>/<name>`, because two machines can name the same app
    differently in their configs.
  - The entry holds the app PID, the launch script's PID, the owner (the
    connecting machine's hostname and local ID), the backend and the start
    time.
  - The launch script writes the entry and removes it on exit. An entry whose
    PID is dead is ignored and removed.
- **Move check.** Before every launch, in every D-Bus mode, the remote script
  looks for the app in three places:
  1. *In the registry, owned by this machine*: it's already running here.
     tether reports that and starts nothing.
  2. *In the registry, owned by another machine*: it's displayed somewhere
     else through tether.
  3. *Not in the registry, but a matching process exists*: it was opened
     natively on the laptop.
- **Finding a native instance:** the remote script matches running processes
  against the app's resolved command (the `Exec` target, Flatpak instance or
  JetBrains launcher). For JetBrains this matches the IDE's Java process,
  whose command line contains the IDE's home directory.
- **Offering the move.** In cases 2 and 3, `tether app run` **offers** to
  move the app: "DataGrip is open on the laptop. Close it there and reopen
  here? Unsaved console results and running queries will be lost." With
  `move = "auto"` it doesn't ask. With `move = "never"` it skips the check
  and launches a second copy.
- **Carrying out the move.** If you confirm, tether asks the app to quit
  cleanly, waits for it to exit (with a timeout and no force-kill unless you
  ask), then launches it here.
  - Case 3 (native): the quit strategy below is applied to the process.
  - Case 2 (another machine): the script sends SIGUSR1 to the owner's launch
    script. That script quits its app cleanly, as it does on EOF, and exits
    with code 5.
- **Quitting cleanly**, per app kind. The launch script uses the same
  strategy on EOF (see "Remote launch script"):
  - KDE apps: `qdbus <name> /MainApplication quit` on the bus the app is on.
  - Flatpaks: `flatpak kill` is a hard kill, so use SIGTERM to the
    instance's PID instead.
  - JetBrains: SIGTERM, which runs the IDE's shutdown hook (saves documents
    and settings). T0 confirms this.
  - Everything else: SIGTERM.
  - `quit = ["cmd", ...]` in config overrides this per app.
- **The machine that lost the app** sees exit code 5 and marks the app
  **`elsewhere`** ("moved to <hostname>"), not `failed`, and sends a desktop
  notification. `restart = "on-failure"` and `autostart` **don't** relaunch
  an app in the `elsewhere` state. Without that rule, two machines would
  take the app from each other in a loop. The state clears the next time you
  launch the app on that machine.
- **Back at the laptop.** tether runs on the laptop too, with a profile on
  its built-in `local` host that lists the same apps.
  - Apps on the `local` host launch **natively**: no waypipe, no D-Bus
    wrapper, detached from tether so they outlive the daemon. They aren't
    written to the registry, so from then on they count as native instances.
  - They go through the same move check. Opening "DataGrip" from tether's
    launcher entry on the laptop closes the copy displayed at home and opens
    it on the laptop's screen.
  - The habit change: on the laptop, open roaming apps from tether's entries,
    not the Toolbox or Plasma ones. Toolbox owns
    `jetbrains-datagrip-<hash>.desktop` in the same directory and rewrites it
    on updates, so tether can't take over that file. Pin tether's entry
    instead. If you forget, the native launch hands off to the copy at home;
    running tether's entry afterwards fixes it.
  - **Prompt on unlock** (optional, T20): when the laptop's session unlocks,
    the laptop's tether checks the registry. If apps are displayed on another
    machine, it shows a notification with a "Bring back" action.
    `move = "auto"` apps come back without asking.
- **What's lost:** in-memory state (query results, running queries and
  transactions, undo history). That's why it asks first, unless the app sets
  `move = "auto"`.
- This also replaces the "quick hand-off" error for these apps. Instead of
  "it's open on the laptop, close it there", you get the offer to move it.
  Hand-off detection stays as a safety net for `move = "never"` apps.

#### Live take-over: open the app in the shared session at the office too

Opt-in per app (`backend = "xpra"` or `"wprs"`; needs T17 or T19).

- On the laptop, the app's `local` entry starts it **inside the shared
  session** and shows it on the laptop's screen through a local attach.
- When you get home, `tether app run office/datagrip` (or "Bring apps here")
  moves the same running DataGrip to your home machine, with unsaved edits,
  running queries and undo history intact. That's the RDP experience, per
  app.
- **The cost is paid every day at the office**, on the machine you use most:
  the app is software-rendered there too, through X11 with weaker HiDPI
  (xpra) or through a compositor with only the core protocols (wprs). Use
  this for apps where losing in-memory state is worse than that, such as
  DataGrip with long-running queries. Leave everything else on graceful
  move.
- The same habit change applies: open the app from tether's entry (e.g.
  "DataGrip (shared)").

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
dbus = "isolated"                 # or "session" ("filtered" if T0 confirms it; default decided after T0)
env = { KATE_FOO = "1" }
waypipe_args = ["--video=hw"]
restart = "never"                 # or "on-failure" (relaunch after a crash/reconnect)
# backend = "xpra"                # optional per-app override (T17; "wprs" with T19)
move = "ask"                      # T18: "ask" | "auto" | "never" when it's already open natively or on another machine
# quit = ["qdbus", "org.kde.kate", "/MainApplication", "quit"]   # optional clean-quit override (used on stop and on move)
quit_timeout = "10s"              # how long a clean quit may take before waypipe is stopped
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
  - Never starts or relaunches an app in the `elsewhere` state (exit code 5,
    moved to another machine). Only an explicit `app.run` clears it.
  - Any failure arms `fwdRetry`, as the other sync functions do.
- New channel `s.appDied`, handled by `reapApps`, records the exit status and
  marks the app `exited` (status 0), `elsewhere` (status 5) or `failed`. The local client dying also
  goes through this path and marks every running app `failed`.
- Teardown must be added to all **three** existing paths:
  - `disconnect()`: close stdin on each app so the remote script kills the app,
    then cancel the forward and stop the client.
  - Deferred daemon shutdown: the same steps.
  - `<-doneC(m)` (connection lost): local cleanup only. Mark apps `lost`, stop
    the client and clear `appRT`. The remote script cleans up on EOF by itself
    (clean quit first, so the app saves its session).
    After reconnect, `syncApps` relaunches `on-failure` and `autostart` apps.
- Logs: app stderr goes to `$XDG_RUNTIME_DIR/tether/apps/<host>-<name>-<n>.log`.
  Keep the last N files per app.

**Apps on the `local` host** (T18) don't use a backend. The session launches
them natively and detached, after the move check, and doesn't track them in
`appRT`. Their status comes from the process match the move check uses.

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
- Status: `HostStatus.Apps []AppStatus{ID, Name, Profile, Command, State (available|starting|running|exited|failed|lost|elsewhere), Started, ExitCode, Err, LogPath}`, with `Name()` and `Detail()` like `AuthKeyStatus`.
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

- For each catalog app in **any** profile, up or down (decided in T9;
  the profile comes up when the entry is clicked, and pins on the taskbar
  keep working), write
  `$XDG_DATA_HOME/applications/tether-<profile>-<name>.desktop` with:
  - `Name=<label> (<host display name>)`, or `<label> (here)` on the
    `local` host
  - `Exec=tether app run --notify <profile>/<name>`
  - `Icon=<icon>` and `StartupWMClass=<app_id>` (see "Taskbar icons")
  - `Categories=Network;RemoteAccess;`
  - `NoDisplay=true` when `desktop = false` (the default is shown)
- Remove the entry when the app leaves the config. Every config load
  sweeps `tether-*.desktop` files that no longer match anything.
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
  Optional `tether.remote.waypipe.keepAwake` (default `false`) adds a
  polkit rule that lets the user hold sleep and idle inhibitors from an SSH
  session, so the laptop stays awake while remote apps run (see "T0
  results").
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
                            ├─ T18 (graceful move, both directions; after T6) ─ T20 (optional unlock prompt)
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
  - **Clean quit on EOF:** with an unsaved Kate document and a DataGrip
    console open through waypipe, kill the ssh channel. Does the two-stage
    shutdown (quit the app, then stop waypipe) let each app save its session
    even though its display is gone? Does the relaunch restore it?
  - **Move between machines:** signal a waypipe-launched DataGrip to quit from
    a second login, then start it natively. Does it reopen the same project
    and tabs?
  - **`dbus = "filtered"`:** run Kate, DataGrip and a Flatpak behind
    `xdg-dbus-proxy` on the real session bus, with only the secret service
    and KWallet allowed. Do they start? Do stored credentials work? Do file
    dialogs stay at home?
  - **Qt reconnect (30 minutes, speculative):** Qt 6.6+ apps can survive
    losing their compositor when `QT_WAYLAND_RECONNECT=1` is set. Does a Qt
    app under waypipe survive a waypipe server restart on the same socket? If
    so, KDE apps could survive a connection drop on plain waypipe.
  - **Sleep:** does `systemd-inhibit --what=sleep:idle` keep the laptop awake
    with the lid closed, or does logind's lid switch setting also need
    changing?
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
  `ID()`/`validate()` (including `quit` and `quit_timeout`, which T3 uses),
  and the `Defaults.Waypipe`, `WaypipeArgs` and `DesktopEntries` fields. Call the validation from `Config.Validate()`.
- **Deps**: none. **Done**: new cases in `TestParseFull` and
  `TestParseErrors` (empty command, bad enum, duplicate name) pass.

### Milestone B: core feature (usable from the CLI)

**T3. `internal/waypipe` package**
- `Client`: starts and stops the local `waypipe --socket L client` with an
  explicit `WAYLAND_DISPLAY`. Exposes `Done()`, `Err()` and `Stop()`, modeled
  on `mount.Running`.
- `ResolveRemoteSocketScript`: the remote script that picks the socket path.
- `AppScript(opts)`: builds the remote launch script (profile sourcing, env,
  dbus wrap, title prefix, stdin-EOF shutdown, exit code passthrough, exit
  code 3 when waypipe is missing). It also handles:
  - The two-stage shutdown on EOF: the per-kind clean quit (or the `quit`
    override) with `quit_timeout`, then SIGTERM/SIGKILL to waypipe.
  - The instance registry entry (`$XDG_RUNTIME_DIR/tether-apps/<key>`),
    written at start and removed on exit, and the SIGUSR1 trap that quits
    the app cleanly and exits with code 5.
  - The sleep and idle inhibitor.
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
  - under `sh` with a fake app: EOF quits the app before waypipe gets
    SIGTERM; SIGUSR1 gives exit code 5; the registry entry is written and
    removed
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
  - the launch script exits with code 5 → `elsewhere`, and neither
    `autostart` nor `on-failure` relaunches it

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
- Also warn when the remote would suspend on lid close despite the inhibitor
  (logind `HandleLidSwitch`), if T0 shows that matters.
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

**T9. Launcher entries** (done; see "Findings from implementation (T9)")
- Builds on T16. Apps with `desktop = true` get a visible entry (no
  `NoDisplay`). Entries exist for every app in the config, its profile up
  or not (changed in T9: they were to follow profiles up and down).
  Respect `defaults.desktop_entries`.
- **Deps**: T16. **Done**: the entry shows up in the KDE launcher with the
  right icon and launches the app.

**T10. Tray** (done; see "Findings from implementation (T10)")
- In `menu.go`, add an Apps submenu per host with stable IDs (`:app:`) and
  launch clicks that pass the display.
- In `notify.go`, notify on `failed` and `lost`.
- **Deps**: T6. **Done**: `TestBuild` and `TestChanges` extended and passing.

**T11. TUI** (done; see "Findings from implementation (T11)")
- Add `rowApp` rows, Enter to launch and `x` to stop, the "comes from profile"
  message, and an ad-hoc app form in `add.go`/`form.go`.
- **Deps**: T6. **Done**: `tui_test.go` cases using `fakeClient`.

**T12. `autostart` and `restart="on-failure"`** (done; see "Findings from implementation (T12)")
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

**T15. X11 apps (`x11 = true`)** (done; see "Findings from implementation (T15)")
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

**T18. Graceful move between machines** (see "Roaming"; part of the minimum slice)
- A remote move-check script that reports which of the three cases applies:
  running under this machine (registry), running under another machine
  (registry, with the owner's hostname), or running natively (a process that
  matches the app's resolved command, including the JetBrains Java process
  and Flatpak instances). It reports the PIDs.
- Carrying out the move: the T3 clean-quit strategy for a native instance,
  or SIGUSR1 to the owner's launch script for an instance on another machine.
- In the daemon:
  - `app.run` runs the move check first, in every D-Bus mode. With
    `move = "ask"` it returns a "needs confirmation" result. The CLI prompts,
    the tray shows a dialog, and the TUI shows a confirm box.
  - When confirmed, it quits the app, waits with a timeout (no force-kill
    unless `--force`), then launches.
  - Apps on the `local` host launch natively and detached, after the same
    check. Check how the `local` host runs commands today (it was built for
    kubectl) and reuse that.
  - The machine that lost the app shows `elsewhere` with the new owner's
    hostname, and sends a notification (`notify.go`).
- Launcher entries for `local` apps use `Name=<label>` with no host suffix.
- Config: `move`. API: a `Confirm` flag on `AppRunParams`, and a
  `NeedsConfirm` result with where the app is running, the PIDs found and
  the message.
- **Deps**: T6 (T16 for icons, optional).
- **Done**:
  - Integration tests with a fake app process:
    - native instance: ask → confirm → quit → relaunch; and a timeout with no
      force
    - two daemons on one sshd: B runs an app that A has; A's app becomes
      `elsewhere` and isn't relaunched, even with `restart = "on-failure"`
    - a `local` launch takes the app from a remote daemon and starts it
      without waypipe
    - `move = "never"` starts a second copy
  - Manually: DataGrip open on the laptop moves home and reopens the same
    project and tabs. Opening it from tether's entry on the laptop moves it
    back.

**T20. Prompt on unlock** (optional)
- On the laptop, watch the logind session's `Unlock` signal. When it fires
  and the registry lists apps owned by another machine, show a notification
  with a "Bring back" action. `move = "auto"` apps move back without asking.
- **Deps**: T18. **Done**: a unit test with a fake logind signal, and a
  manual check after unlocking the laptop.

**T19. wprs backend** (only if the T0 spike checks out)
- `internal/wprs` behind the backend boundary, reusing T17's shared-session
  logic. Add `backend = "wprs"`, and make `auto` prefer wprs on Wayland home
  machines. Add Nix options for the local client and the remote server,
  doctor checks, and a fake `wprsd`/`wprsc` for tests.
- **Deps**: T17.
- **Done**: the same checks as T17 (take-over between two home machines and
  from the laptop's local session, re-attach after a disconnect), with
  native Wayland windows.

**T14. Docs** (done; see "Findings from implementation (T14)")
- README: the "Remote apps (waypipe)" section, config table rows, CLI
  section, the Teams/Slack/screen sharing note and troubleshooting.
- PLAN.md: the Phase 9 entry and a feature-mechanics subsection.
- **Deps**: all of the above. **Done**: the docs match the shipped flags and
  keys.

### Minimum useful slice

**T0 → T1 → T2 → T3 → T4 → T5 → T6 → T8 → T18 → T16 → T13** is enough for
the daily workflow: `tether app run office/kate` and `office/datagrip`,
Flatpaks, moving an app between the laptop and home in both directions, the
right taskbar icons, and local Teams for screen sharing. T18 comes before the
icon work because roaming is a core goal and icons are cosmetic. T13 is
included so the Toolbox `desktop_entry` IDs are easy to find. Add T15 if T0
shows that WLToolkit isn't good enough. The rest of Milestones C and D can
wait.

T17 (xpra) is needed for X11 home machines and for live take-over, where an
app keeps its in-memory state across a disconnect or a move. T19 (wprs) adds
the same with Wayland windows, if the T0 spike shows it's worth it. Both
make the app software-rendered at the office too, so they're for the few
apps that need it.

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
  - Pulling the network with an unsaved Kate document: after reconnect and
    relaunch, Kate restores the session.
  - With `move = "never"`, launching Kate while Kate is open on the laptop's
    own session still opens a second window at home.
  - Laptop → home: with DataGrip open natively on the laptop,
    `tether app run office/datagrip` at home offers the move, and DataGrip
    reopens at home with the same project and tabs.
  - Home → laptop: with the home machine still connected, opening DataGrip
    from tether's entry on the laptop closes it at home cleanly and opens it
    natively. Home shows `elsewhere` and doesn't relaunch it.
  - The laptop doesn't suspend while a remote app is running.
  - A Flatpak app opens at home, and its file-open dialog also appears at
    home.
  - DataGrip (Toolbox, `desktop_entry`) opens at home. After a Toolbox update
    of DataGrip, it still launches without any config change.
  - With DataGrip open on the laptop and `move = "never"`, launching it from
    home reports the hand-off message instead of failing silently.

## Findings from implementation (T3, waypipe 0.11, 2026-12-11)

Checked against the real waypipe 0.11.0 while building `internal/waypipe`.
These replace the design above where they disagree.

- **waypipe doesn't pass on the app's exit status.** `waypipe server`
  exits 0 even when its app exits 7. The launch script therefore runs the
  app under a small wrapper inside waypipe (and inside `dbus-run-session`)
  that records the app's PID, its bus address and its exit status in files
  beside the registry entry. The script exits with the app's status.
- **The server connects to the client only when the app opens a Wayland
  connection**, and runs the app even when nothing listens on the socket.
  The quick hand-off check can't rely on "the server never connected"
  seen from the script; T5 has to decide it from the local client's side
  (or by time and exit status alone).
- **The script reports to tether on stdout**, in `key=value` lines:
  `key=` (the registry key it settled on), `pid=` (the app's remote PID,
  printed after the registry entry is written), `app_exit=`, `moved=1`.
  The app's own output goes to a file in `$XDG_RUNTIME_DIR/tether-apps/`
  and is copied to the channel with `tail -f`. That way the app doesn't
  die of SIGPIPE writing to a dropped connection while it saves its
  state.
- **Exit codes are broader than planned**: 3 means *any* required tool is
  missing on the remote (waypipe, flatpak, dbus-run-session, a writable
  `XDG_RUNTIME_DIR`), and 4 means the app isn't installed (command,
  desktop entry or Flatpak). The last stderr line says which. 5 is
  unchanged.
- **The script is passed as the command's argument (`sh -c`), not on
  stdin**, because stdin has to stay the channel whose EOF stops the app.
- **waypipe options:**
  - `--title-prefix` applies on the client side, which fits one client
    per host: put the host prefix on the client.
  - `--video` takes a codec plus modifiers (`--video=h264,hw`). A bare
    `--video=hw` doesn't choose a codec. Fix the "Performance defaults"
    docs in T14.
  - `--xwls` runs `xwayland-satellite` for the app and sets `DISPLAY`, so
    T15 is mostly passing that flag and a doctor check.
- **Login profile:** the script sources `/etc/profile` and `~/.profile`,
  skipping a file that `sh -n` rejects (a bash-only `~/.profile` would
  otherwise end the script), then puts the session's own `PATH` first.

## Findings from implementation (T5, 2026-12-11)

The daemon runtime (`internal/daemon/apps.go`) and the launch script
changes that T0 decided on. Checked in the Plasma VM with real Kate 26.04
and waypipe 0.11, and with the fakes in tests.

**Scopes (the T0 decision, as built)**

- Each app runs in a `systemd-run --user --scope` unit,
  `tether-app-<key>-<pid>`. Its private bus runs in a second scope,
  `…-bus`. Services that the private bus starts (the portals,
  at-spi) live in the bus scope, so they don't count as the app still
  running.
- systemd is found through `$XDG_RUNTIME_DIR/systemd` only;
  `DBUS_SESSION_BUS_ADDRESS` doesn't help `systemctl --user`. Where it
  isn't reachable, the script falls back to process-group tracking (as
  in the tests over sshtest).
- **waypipe ends an app's display when its direct child exits.** A
  daemonizing app races with that: Kate's parent exits at once, waypipe
  then shuts down, and the detached Kate died before connecting (T0
  saw it win the race once). So the wrapper inside waypipe stays alive
  while anything but waypipe is left in the app's scope. With that,
  plain `kate` (no `-b`) works end to end. `app import` adding `-b` is
  only needed where there's no user systemd.
- **`systemd-run` ≥ 254 expands `$VARS` in the command and turns `$$`
  into `$`**, which mangled the shell code it runs. The script passes
  `--expand-environment=no` when the version has it.
- Under `isolated`, the script starts `dbus-daemon --session --fork`
  (inside waypipe, so the portal gets waypipe's display) instead of
  `dbus-run-session`, in both modes, and stops it when the app ends.

**Stopping**

- The script's stdin takes a `stop` line (`waypipe.StopLine`): the app
  is asked to quit and gets as long as it needs. EOF gives it
  `quit_timeout`. EOF after `stop` starts the timeout then. Checked
  with Kate: its "save or discard?" prompt shows at home and waits past
  the 10s timeout; Save writes the file and everything on the remote
  ends (app, waypipe, bus, portals, scopes, registry).
- The daemon sends `stop` for an explicit stop, and for an app that is
  no longer offered while its host stays connected (another profile
  keeps the host up, or the app was removed from the config). It closes
  stdin when the connection is about to go (the host goes down, or the
  daemon stops). It then waits up to the longest `quit_timeout` plus 5s
  before it takes the display away. A dropped connection marks apps
  `lost`, and the script cleans up on the remote by itself.
- New state **`stopping`** (asked to quit, maybe prompting).

**Daemon behavior**

- One waypipe client and forward per host, started with the first app
  and stopped with the last. The client gets
  `--title-prefix "[<display name>] "`. `defaults.waypipe_args` go to
  the server only. The client stays on the display of the first launch.
  A launch that names another display is refused while apps run there.
- **Hand-off detection is by time and status**: exit 0 within 3s of
  the app starting (the script's `pid=` line), and not asked to stop.
  `runApp` waits out those 3s, so the caller gets the hand-off error
  instead of a silent success. An app the user closes within 3s is
  reported as a hand-off too.
- `restart = "on-failure"` relaunches after a crash (a nonzero status
  other than 3 and 4) or a lost connection. It gives up after 3 failures
  in a minute. A missing tool (3), a missing app (4), a hand-off and
  `elsewhere` (5) are never relaunched.
- `autostart` launches once per connection while the profile is
  active. A launch that fails before the script runs (no Wayland
  display yet) is retried on the forward retry interval.
- When a connection drops, an app's ssh channel can end (status 255)
  just before the master is seen to die. The daemon waits up to 2s for
  the master and records `lost`, not `failed`, so on-failure doesn't
  relaunch into the dead connection.
- Ad-hoc launches are `<host>:<command name>`, with `-2`, `-3` … when one
  is already running. A launch on a host that's down brings it up; a
  catalog launch brings its profile up.
- Logs: `$XDG_RUNTIME_DIR/tether/apps/<host>-<profile>-<name>-<n>.log`
  (ad hoc: `<host>-<name>-<n>.log`), with the last 5 runs kept.
- `Daemon.runApp`/`stopApp` were reached without RPC in T5; T6 put
  them behind `app.run`/`app.stop`, and the tests now go through RPC.

## Findings from implementation (T6, 2026-12-11)

The RPC methods and the CLI. Checked in the Plasma VM: `tether app run
office/kate` brought the profile up and opened "[Office] Welcome — Kate"
at home (about 3.5s, most of it the hand-off window). An ad-hoc
`tether app run laptop -- kate --new` ran next to it, and `tether app stop`
on both left nothing on the laptop.

- **API**: `AppRunParams` has no `Wait` (`app.run` always waits until the
  app runs remotely, or for the hand-off window, as `runApp` does). It
  gains `DBus` and `WaypipeArgs` for ad-hoc launches. One `AppResult{ID,
  Host, Generation}` answers both `app.run` and `app.stop`. Unknown
  profiles, apps, hosts and IDs return `CodeNotFound`. A request that
  names both or neither of a profile app and a host command returns
  `CodeInvalidParams`. `ProtocolVersion` is 9.
- **`app.stop` returns once the app has been asked to quit**, not when
  it's gone: it may wait on a save prompt. The CLI says "asked to quit".
  `app ls` shows `stopping` until the app is gone.
- **CLI**: `tether app run PROFILE/APP` or `tether app run HOST [--]
  COMMAND...`. Flags go before HOST, and everything after HOST is the
  command (non-interspersed flags), so a command's own flags don't need
  `--`. `--dbus`, `--env` and `--waypipe-arg` are only for ad-hoc
  commands. A profile's app takes its settings from the config, so `app run`
  refuses those flags for it. The CLI sends its `WAYLAND_DISPLAY` and
  `XDG_RUNTIME_DIR`.
- `tether app logs ID [-f]` reads the latest run's log file directly
  (the CLI runs on the daemon's machine), and `-f` follows it. It doesn't
  move on to a newer run's file.
- `tether app ls` and the APPS table in `tether status` show ID, host,
  source (profile or `ad-hoc`), state and `AppStatus.Detail()`.

## Findings from implementation (T8, 2026-12-11)

- **Home Manager**: `programs.tether.waypipe.enable` (default on) and
  `waypipe.package`. waypipe's `bin` goes in front of
  `service.path` when the daemon unit's PATH is assembled, not by
  changing the `service.path` default, so a custom `service.path` still
  gets it. It isn't added to `home.packages` or the tray's PATH. `dbus`
  isn't added here: only the remote runs `dbus-daemon`.
- **NixOS remote**: `tether.remote.waypipe.enable` installs waypipe and
  `dbus`. Keeping the machine awake is
  `tether.remote.waypipe.keepAwake.enable` plus `keepAwake.users` (an
  assertion requires at least one user), not a bare bool, because the
  polkit rule has to name who may block sleep and idle. It works without
  `waypipe.enable` too.
- Checked in the Plasma VM with the rendered rule dropped into
  `/etc/polkit-1/rules.d`: from `laptop`'s SSH session,
  `systemd-inhibit --what=sleep:idle` was refused before the rule and held
  the lock with it. Whether that holds with the lid closed under PowerDevil
  still needs real hardware.
- `nix flake check` gains `checks.<system>.modules`
  (`nix/module-checks.nix`): it evaluates the NixOS module for real and
  the Home Manager module against stand-ins for the few Home Manager
  options it sets (the flake has no Home Manager input). It checks the
  daemon's PATH, `home.packages`, the packages, the polkit rule and the
  assertion.

## Findings from implementation (T18, 2026-12-11)

Graceful move, in both directions. Checked in the Plasma VM with real Kate:
the laptop user ran its own tether with Kate in a profile on its `local`
host, showing on a headless KWin (`kwin_wayland --virtual`). From home,
`tether app run office/kate` asked first, and with `--yes` the laptop's
Kate quit over D-Bus and opened at home in about 4s. The laptop showed
`elsewhere — moved to plasma`. `tether app run --yes here/kate` on the
laptop then took it back the same way, with no waypipe left over.
DataGrip wasn't tried (it needs a JetBrains account).

**The move check is part of the launch script**, not a separate script.
That's one round trip and one place where the registry key is worked out
(desktop entry `StartupWMClass`, Flatpak ID, `app_id`).

- New exits: **6** (`waypipe.ExitFound`): the app is open elsewhere and
  nothing was started; **7** (`ExitBusy`): it didn't quit there in time.
  New output lines: `found=here|other|native`, `found_owner=`,
  `found_pids=` and, from the machine that lost the app, `moved_to=`.
- **Every process tether launches gets `TETHER_APP_KEY=<key>`** (also passed
  into Flatpaks). The native scan skips processes that carry it while their
  registry entry is live. A process carrying another key with a live entry
  counts as that entry, so an ad-hoc `kate` and a profile's
  `org.kde.kate` still find each other.
- **Native scan**: `ps -ww -u $uid -o pid=,args=`. The first word's base
  name (with the leading `.` and `-wrapped` of Nix wrappers stripped)
  matches the command's. For an interpreter (`sh`, `bash`, `python*`, …)
  the second word is checked instead. For JetBrains, a command whose real
  path is `<home>/bin/x` with `<home>/product-info.json` also matches any
  process with `<home>/` in its arguments. Flatpaks use `flatpak ps`
  (`application`, `child-pid`). Only processes with the same
  `XDG_RUNTIME_DIR` count, like the registry, so another login's copy
  doesn't.
- Registry entries gain `backend=` (`waypipe` or `native`) and `unit=`
  (the scope, so `--force` can kill all of it). The taking machine
  writes `<entry>.<script_pid>.moved_to` with its hostname before sending
  SIGUSR1.
- Which case applies: a `waypipe` entry from another machine is `other`;
  any `native` entry is `native` (it's on that machine's own screen, even
  when the IDs match, as they did in the one-VM test); a `waypipe` entry
  with this machine's own ID is a leftover, taken back without asking; for
  a native launch, its own `native` entry or an unregistered copy is
  `here` (already open, nothing starts).

**Carrying out the move**

- **Moves are patient.** SIGUSR1 now asks the app to quit and waits as
  long as it takes, like `stop`, instead of using the quit timeout and then
  closing the display. The taking machine waits up to *its own*
  `quit_timeout`. If the app hasn't quit by then (e.g. Kate showing
  "save?" on the other machine), the launch fails with exit 7 and the old
  copy keeps waiting. `--force` (`AppRunParams.Force`) kills it instead:
  the entry's scope, or the PIDs found.
- An unregistered native copy is quit as the T3 strategy says: `quit`, or
  `qdbus <key> /MainApplication quit` on the bus from the process's own
  environment for `org.kde.*`, or SIGTERM to the PIDs found (the
  sandboxed child for a Flatpak).
- **Launches nobody asked for don't take the app.** Autostart and
  on-failure relaunches run the check as `ask` without confirming. An app
  found elsewhere is marked `elsewhere` ("open on <machine>") and isn't
  retried. That prevents two machines taking it back and forth.
- **Ad-hoc launches don't check** (`move = "never"`). Running a command by
  hand runs it.

**The `local` host**

- Apps on it run through the same script, with `backend = native`: no
  waypipe and no private bus. It runs on the caller's display (sent as a
  full socket path) and the session bus. Where user systemd is reachable
  the app runs in its own scope, `tether-native-<key>-<pid>`. That takes it
  out of `tether.service`'s cgroup, so restarting tether doesn't kill it.
- The script stays running and registers the app (so others find it and
  can move it cleanly by SIGUSR1). The daemon tracks it like any other
  app, so `app ls` shows it running. **Losing the channel (tether stops or
  restarts) leaves the app running**; `stop` quits it. After a tether
  restart, the app still running counts as a copy tether didn't start, so
  running it again says it's already open. Status comes from the tracking
  script, not from repeated process matching, as the design had it.
- The built-in `local` host is now offered when a profile uses it, not
  only when kubectl is installed. Profiles on a local host may have apps.

**API, CLI and tray**

- `AppRunParams` gains `Confirm` and `Force`. When moving needs the user's
  say, `app.run` returns no error and `AppResult.Confirm` holds
  `AppConfirm{Where, Owner, PIDs, Message}`. The app shows `elsewhere`
  until it's moved. `ProtocolVersion` is 10.
- `tether app run` asks `[y/N]` when stdin is a terminal. Otherwise it
  prints the question and fails, pointing to `--yes`. `--force` is the
  kill.
- The tray notifies when an app turns `elsewhere` ("Kate: moved to
  office-laptop"), through its existing notice path. The daemon itself
  sends nothing.

**Not done here**

- Launcher entries for `local` apps: done in T9, as `<label> (here)`.
- The TUI confirm box and the tray's question: T10/T11, which
  don't exist yet. Both get `AppResult.Confirm`. (Launcher entries ask
  through a notification since T9.)
- DataGrip by hand, and a Flatpak move (Flatpak isn't in the VM).

## Findings from implementation (T16, 2026-12-11)

Checked in the Plasma VM (Plasma 6, waypipe 0.11), with apps installed for
the `laptop` user only.

**Many apps don't need the fix.** Qt 6 and GTK 4 apps send their own window
icon (the `xdg-toplevel-icon-v1` protocol), and waypipe 0.11 passes it
through. KCalc, GNOME Calculator and GNOME Clocks showed their icons in the
taskbar with no local entry, including Clocks, which Plasma had never seen
before. **GTK 3 apps don't send one:** gedit showed the generic Wayland
"W" icon without an entry, and its own icon with one. Java (JetBrains) and
Electron apps probably behave like GTK 3; not checked. Plasma does match
hidden (`NoDisplay=true`) entries.

**The app_id depends on the toolkit**, so one `StartupWMClass` isn't
enough:

- Qt 6 and GTK 4 use the desktop file ID (`org.kde.kate`), even when the
  file's `StartupWMClass` says otherwise (Kate's says `kate`, its X11
  class).
- GTK 3 uses the program's name (`gedit`, not `org.gnome.gedit`).
- Toolbox's IDEs (`jetbrains-datagrip-a1b2.desktop`) need their
  `StartupWMClass` (`jetbrains-datagrip`).

So the main app_id is the desktop file ID when it's reverse-DNS, otherwise
`StartupWMClass`, otherwise the ID. The other candidates (ID,
`StartupWMClass`, program name) each get a hidden **alias entry**,
`<entry>--<alias>.desktop`, with the same name, icon and `Exec`. An
`app_id` set in the config is used alone. For a `command` app, the remote
looks for a `.desktop` file whose `Exec` runs the same program (preferring
one that isn't `NoDisplay`). The launch script's registry key follows the
main app_id, so `command = ["kate"]` is now `org.kde.kate` there. That
also makes Kate's D-Bus quit work without `app_id`.

**How it's built**

- The launch script got a resolve mode (`waypipe.App.Resolve`): it stops
  after working out the app and reports `app_id=`, `app_id_alts=`,
  `app_id_from=` (`config`, `desktop`, `flatpak` or `binary`), and the
  icon: `icon_name=`, `icon_path=`, `icon_stamp=` and `icon_b64=`. The
  daemon runs it before each launch (one extra round trip), writes the
  entry and icon, then launches with the key it got.
- **The icon stamp is `<mtime>:<real path>`, not the mtime**: every file
  in the Nix store has mtime 1, but an update changes its path. The file
  is sent only when the stamp differs from the cached one (and is at most
  1 MiB). The icon lookup goes through hicolor, then breeze, in the XDG
  data dirs and Flatpak exports, then `/usr/share/pixmaps`. An SVG beats the
  largest PNG, and both hicolor's `48x48/apps` and breeze's `apps/48`
  layouts are covered.
- The cache is `$XDG_DATA_HOME/tether/icons/<host>/<profile>_<name>.svg|png`
  with a `.stamp` beside it. It's keyed by app, not app_id, because the
  daemon needs the stamp before it knows the app_id. If a local theme has
  an icon of the same name, the entry uses the name (KCalc got Breeze's
  `accessories-calculator`); otherwise the cached file. `icon` in the
  config overrides both.
- Entries: `tether-<profile>-<name>.desktop`, and
  `tether-adhoc-<host>-<name>.desktop` for ad-hoc launches, removed when
  the app ends. `Exec` runs `tether` by name if it's on PATH (so upgrades
  don't break it), else the daemon binary's path. All entries are
  `NoDisplay` for now; T9 makes the launcher ones visible. Apps on the
  `local` host get none, since they're installed locally (T9 changes
  that: see its findings).
- Every config load sweeps `tether-*.desktop` entries for apps no longer
  in any profile and for ad-hoc apps not running. With
  `defaults.desktop_entries = false` it sweeps them all and writes none.
- `kbuildsycoca6 --noincremental` runs when an entry is new.
- **Doctor** gets an `apps` section per app on the host, using the
  resolve mode over the doctor's connection: fail when the app or a tool is
  missing on the remote, warn when the app_id is a guess from the
  program's name (with how to find the real one), ok with the app_id and
  icon. This is part of T7.

Not checked: a Flatpak and DataGrip (neither is in the VM).

## Findings from implementation (T13, 2026-12-11)

`tether app import HOST [ENTRY]`, through a new `app.import` RPC
(`ProtocolVersion` 11). Checked in the Plasma VM against the `laptop`
user: the list showed its 24 menu entries, and Kate, KCalc, gedit and the
NixOS manual imported as `command` apps with the right app_ids. The gedit
written with `--write` ran and used the icon cached at import. A Flatpak
and DataGrip weren't tried (neither is in the VM). Unit tests cover both
with fixture entries.

- **Listing** goes through the directories the launch script uses, in the
  same order: the data home, `XDG_DATA_DIRS`, then the Flatpak exports.
  Only the first file for each ID counts, and `Hidden=true` deletes the
  entry. Only top-level `*.desktop` files count, because `find_desktop`
  doesn't look in subdirectories (`kde4/foo.desktop`). By default the list
  shows what a menu would: `Type=Application`, not `NoDisplay`, not
  `Terminal`. `--all` adds the rest, marked `(hidden)`. A small awk
  script dumps the keys tether reads, and Go parses them with the same
  `ParseDesktopEntry` used elsewhere, so all the rules are in Go.
- **Choosing the kind**: `flatpak` when the entry has `X-Flatpak=` or its
  `Exec` is `flatpak run … <id>`. `desktop_entry` for Toolbox IDEs (a
  `jetbrains-*` ID, or `Exec` under `/JetBrains/Toolbox/`). Otherwise
  `command`, taken from `Exec` without field codes. A `/nix/store/…`
  program is written by its name, since the path changes with each
  update. Kate and KWrite get `-b` if their entry lacks it (KWrite's
  has none), so they don't fork into the background where only user systemd
  can track them (the T0 decision).
  With an ENTRY, the daemon runs the launch script's resolve mode
  on the result, exactly as a launch would. If a `command` isn't found
  there (exit 4), it switches to `desktop_entry`.
- **The snippet doesn't set `app_id`.** Since T16, a configured `app_id`
  is used alone, which would drop the alias entries GTK 3 apps need
  (gedit's window is `gedit`, not `org.gnome.gedit`). So the snippet only
  notes the detected app_id and aliases in a comment. A guess from the
  program's name gets a comment on how to find the real one. Toolbox IDEs
  get a comment about `WLToolkit`.
- **Name and profile.** The name comes from the ID: the last part of a
  reverse-DNS ID, the product of a Toolbox ID with its hash removed
  (`jetbrains-datagrip-a1b2` → `datagrip`), otherwise the ID, reduced to
  `[a-z0-9-]`. `--name` overrides it, and a name the profile already
  has is refused. The profile is `--profile`, or the only profile on
  HOST. If there's none, a new profile named after HOST is written with
  the app.
- **`--write` appends** to the config file and leaves everything else as
  it was, comments included. It first checks that the whole file still
  parses, and if not, leaves it unchanged. It writes through a symlink to
  the target. When the config comes from home-manager (a Nix store path),
  it says to add the app to `programs.tether.settings` instead, and prints
  the snippet. Then it reloads the daemon.
- **The icon is cached at import** under the app's profile and name, so
  the first launch doesn't fetch it again. It's cached even without
  `--write`. A copy for an app that's never added stays until the icons
  are cleared; nothing sweeps the icon cache yet. Apps on a `local` host
  get no icon, since they don't need entries.

## Findings from implementation (T7, 2026-12-11)

Checked in the Plasma VM with a scratch daemon (home: `kraal`, remote:
`laptop`). Every check was `ok`, and `sleep` said the laptop sleeps as
it's set to, because there's no polkit rule. That matches T0. Not
checked by hand: the `inhibit_ok` case (it needs the polkit rule) and the
WLToolkit check against a real IDE.

- **The app checks only run when the host has apps**: a profile's, or
  one launched by hand that's still listed. A host without apps shows
  none of them.
- **Local** (section `local`):
  - `waypipe`: `defaults.waypipe` on the daemon's PATH, with its
    `--version` line.
  - `wayland display`: the display the apps would show on. `tether
    doctor` and the TUI now send their own `WAYLAND_DISPLAY` and
    `XDG_RUNTIME_DIR` in `DoctorParams`, as `app.run` does. This is
    resolved the same way as for a launch.
  - `waypipe client`: a client is started on a scratch socket and
    stopped again.
- **Remote** (section `remote`), from one key=value script
  (`waypipe.DoctorCommand`). It shares `find_tool` with the launch script,
  which is now defined in Go and prepended to both:
  - `remote waypipe`: fails when it's missing. **Version skew only
    warns** (open question answered): warn when major.minor differs, and
    don't refuse to launch, since waypipe may still work and the warning
    says why it might not.
  - `runtime dir`: `XDG_RUNTIME_DIR` exists and is writable; the fix is
    `loginctl enable-linger`.
  - `dbus-daemon`: required when any app uses `dbus = "isolated"` (since
    T5, the private bus is a `dbus-daemon` in the scope, not
    `dbus-run-session`); otherwise skipped.
  - `user systemd`: warns when it can't be reached, because without it
    an app that detaches isn't tracked (T0, T5).
  - `sleep`: always `ok`, saying whether the remote stays awake while
    apps show. Keeping it awake is opt-in (T0), so neither answer is a
    problem. The script holds an inhibitor for a moment
    (`systemd-inhibit --no-ask-password … true`) to find out.
- **Apps** (section `apps`, from T16): each app's resolve. For a
  JetBrains IDE (a launcher at `<home>/bin/…` with
  `<home>/product-info.json`), the resolve mode now reports
  `jetbrains=<home>` and `wayland=yes|no`. It looks for
  `awt.toolkit.name=WLToolkit` in `product-info.json` (in case newer
  IDEs make it the default), `bin/*.vmoptions`, Toolbox's
  `<home>.vmoptions` and the user's
  `~/.config/JetBrains/<dataDirectoryName>/*.vmoptions`. With `no`, the
  check `<app> on Wayland` warns. That warning will be skipped for
  `x11 = true` once T15 exists. Apps on a `local` host are now checked
  too, run natively, without the app_id guess warning (they're
  installed locally).
- **Not done**: the lid switch (`HandleLidSwitch`). T0 couldn't say
  whether it matters without hardware. `xwayland-satellite` comes with
  T15.

## Findings from implementation (T9, 2026-12-11)

Checked in the Plasma VM: with the `office` profile down, Kate, KCalc,
Calculator, Clocks and Text Editor showed in the launcher as
"… (Office)". Clicking "Text Editor (Office)" brought the profile up,
opened gedit, and the taskbar showed gedit's own icon. With Kate open on
the laptop, clicking "kate (Office)" showed the move question as a
notification. "Move it here" moved Kate home, and dismissing it left Kate
on the laptop.

**Entries exist whether the profile is up or not** (the user's call). The
design had them follow profiles up and down, but `tether app run` brings
a profile up anyway, and an entry that comes and goes breaks a taskbar
pin. `desktop = false` hides an app's entry (a remote app keeps it
hidden, for its taskbar icon), and `defaults.desktop_entries = false`
turns them all off, as before.

- **Two steps.** Every config load writes each app's entry from what's
  known here: name, `Exec`, `NoDisplay`, and the app_id, aliases and
  icon from the entry as last written (`desktop.Dirs.Read`), or the icon
  cache, or `app_id`/`icon` from the config. An app never seen before
  starts with no `StartupWMClass` and maybe no icon (Kate and Clocks in
  the VM, until the first connection). Then **each connection** resolves
  every app on the host once, in the background, and fills them in.
  That's one round trip per app (about 0.2s each in the VM), and it also
  picks up a changed icon after an update. A launch still resolves its
  own app first, as in T16.
- The entries the host can tell about are only refreshed when it's
  connected for some reason; nothing connects just for that.
- **Two machines with the same app** get separate entries ("Kate (dev1)",
  "Kate (dev2)"), and window titles say which is which. But both claim
  `StartupWMClass=org.kde.kate`, so the taskbar groups their windows
  together and names the group after one of them. Telling them apart
  there would mean changing the app_id on the way through, which waypipe
  can't do. Two profiles on one host with the same app need a `label`
  to tell their entries apart.

**Local apps** get an entry too, shown by default (the user's call), named
`<label> (here)`. Its icon is the local theme's (or the file the
resolve found). It has no `StartupWMClass`, so the app's own entry keeps
the taskbar match. Clicking it goes through tether, which can take the app
back from another machine. With `desktop = false` it gets no entry.

**Asking from a launcher.** A launcher has no terminal, so `tether app run`
would just fail when the app is open elsewhere. Entries now run
`tether app run --notify …`. With `--notify` the move question is a
notification with a "Move it here" button (waits up to 2 minutes; clicking
the notification itself or dismissing it is no), and a failure is a
notification too ("Couldn't run office/kate"). Saying no reports nothing.
This is `tray.Notifier.Ask`. Without a notification service it falls back
to the old behaviour.

**Not checked**: a Flatpak and DataGrip (neither is in the VM), a desktop
other than Plasma.

## Findings from implementation (T14, 2026-12-11)

- README: a "Remote apps (waypipe)" section (kinds of apps, one copy per
  app and the `local` host, connection drops, launcher entries and icons,
  D-Bus and file dialogs, setting up both sides, Teams/Slack, performance,
  troubleshooting), the `[[profiles.NAME.apps]]` and `defaults` rows in the
  config reference, and the apps parts of the TUI, tray, CLI and paths
  sections. Every config key and `tether app` flag in the code is in it.
  The example `doctor` output is from the Plasma VM.
- The README says `--video=h264,hw`, not `--video=hw` (T3), and so does
  "Performance defaults" above now.
- PLAN.md: Phase 9 marked done, with T17, T19 and T20 listed as not
  built; feature mechanics "6. Remote apps"; the decisions table, the
  architecture sketch and the project layout.

## Findings from implementation (T15, 2026-12-11)

Checked in the Plasma VM: KCalc with `QT_QPA_PLATFORM=xcb` and
`x11 = true` opened at home as "[Office] KCalc", drawing through X11
(`DISPLAY=:1`, Xwayland running on the laptop). Closing it from its
window and `tether app stop` both left nothing on the laptop.

- **It's waypipe's `--xwls`** (see T3): waypipe binds an X display, sets
  `DISPLAY` for the app, and starts `xwayland-satellite` from `PATH` on the
  first X connection. The script finds the satellite with `find_tool` (the
  Nix profile too), puts its directory first on `PATH`, and adds `--xwls`.
  A missing satellite is exit 3 with a message saying so. That check runs
  after the resolve mode (resolving the app for its icon doesn't need the
  satellite) and before the move check (a launch that can't work doesn't
  take the app from elsewhere). A Flatpak also gets `--socket=x11`. Apps on
  the `local` host ignore `x11`.
- **The satellite and Xwayland run in the app's scope**, under waypipe,
  and end with it. The wrapper's "anything left in the scope" wait and
  `app_pids` skip them by `comm`: `xwayland-satell`, `.xwayland-satel`
  (nixpkgs wraps it with `makeBinaryWrapper`) and `Xwayland`. Without
  that, the launch would never end.
- `tether app run --x11 HOST -- CMD` (`AppRunParams.X11`) does the same for
  an ad-hoc command. The TUI form has no field for it.
- Doctor: `xwayland-satellite` is checked on the remote when an app sets
  `x11` (fail, with the NixOS option and package names as the fix), and
  skipped otherwise. A JetBrains IDE with `x11 = true` gets no "on
  Wayland" warning, and the warning's fix mentions `x11 = true`.
- NixOS: `tether.remote.waypipe.x11` installs `xwayland-satellite`
  (nixpkgs' build already puts Xwayland on its `PATH`). It works without
  `waypipe.enable`, like `keepAwake`.
- DataGrip without WLToolkit isn't checked (no JetBrains account in the
  VM).

**A T5 bug found here: an app closed from its own window never ended.**
With `dbus = "isolated"` (the default), the private bus starts
`xdg-desktop-portal-gtk`, which connects to the app's display, and waypipe
0.11 doesn't exit while a connection is open. The script only stopped the
bus after waypipe exited, so tether kept showing the app as `running` and
the laptop kept its scopes. T5 only checked stops made through tether, which
stop the bus first. Now the wrapper inside waypipe stops the bus (its
`dbus-daemon` and the bus scope) as soon as the app is gone. The fake
waypipe in the script tests now waits for the bus the same way, so the
script tests catch a regression.

Also: an app tether stops that has no clean quit (KCalc doesn't own
`org.kde.kcalc` on D-Bus) ends with SIGTERM, and showed as "exited with
status 143". A stop that ends with 143 now counts as a clean exit.

## Findings from implementation (T10, 2026-12-11)

- **Apps submenu** under each host that has apps (`host:<name>:apps`,
  items `host:<name>:apps:<app ID>`). Each line has a state mark like the
  rest of the menu (● running, ◌ starting or quitting, ○ not running,
  ✕ failed or lost, ◑ elsewhere) and `AppStatus.Detail()`, not a check
  mark. A profile's app that isn't running starts with a click. A running
  one opens a submenu with **Quit** (`app.stop`), so a stray click doesn't
  close an IDE. A quitting app and an ad-hoc app that ended can't be
  clicked (an ad-hoc launch's env and flags aren't in the status). The
  submenu shows what the status has: apps of active profiles, and ad-hoc
  ones. Inactive profiles' apps are in the launcher (T9).
- **Launching** is a local action: the tray sends its own
  `WAYLAND_DISPLAY` and `XDG_RUNTIME_DIR`. When the app is open elsewhere
  it asks with `tray.AskMove` (the notification `app run --notify` uses,
  now shared), or a kdialog/zenity yes/no without a notification service.
- **Notices**: a *running* app turning `failed` (with a "Run again" button
  for a profile's app). A launch that fails isn't noticed here: whoever
  launched it reports it already, so the tray's own clicks would say it
  twice. Apps turning `lost` make **one** notice per host ("Dev Box:
  connection lost, Kate, Meld closed"), sent at once, unlike the host's
  own connection notice, which waits out a grace period, because the
  windows vanish at once.
- Not checked by hand in the Plasma VM; `TestBuildApps` and `TestChanges`
  cover it.

## Findings from implementation (T11, 2026-12-11)

- **App rows** (`rowApp`) come after each host's lent keys: `app <label>`,
  the app state in the state column (dot: ● running, ◌ starting or
  quitting, ✕ failed or lost, ◐ elsewhere, ○ otherwise), the profile or
  `ad-hoc`, and `Detail()`. The detail line shows the error, or the
  command and the log path (`tether app logs` follows it). Like the tray,
  the rows show apps of active profiles and ad-hoc ones.
- **Enter** runs a profile's app that isn't running, on the TUI's own
  `WAYLAND_DISPLAY`. On a running app it only says that `x` quits it, so
  Enter never closes an app. An ad-hoc app that ended isn't run again from
  its row (its env and flags aren't in the status); the Add menu does that.
- **`x`** asks a running app to quit (`app.stop`). On a profile's app
  that isn't running it says the app comes from the profile, as with
  lent keys.
- **The confirm box** (`modeConfirm`) shows `AppResult.Confirm`'s message:
  `y` moves it here, `f` moves it and kills it there if it doesn't quit in
  time (`--force`), `n`/esc leaves it.
- **Add menu**: "Run an app on HOST, its windows here" (`w`), a form with
  the command (split like a shell would, without expansion), the D-Bus
  mode (private or the host's session) and optional `KEY=VALUE`
  environment. Not offered on the `local` host, where ad-hoc apps aren't
  allowed. No field for `--waypipe-arg`; the CLI has it.
- Not checked by hand in the Plasma VM; `apps_test.go` covers it with
  `fakeClient`.

## Findings from implementation (T12, 2026-12-11)

Both were built in T5 (`syncApps`; see "Findings from implementation (T5)").
T12 added the integration test: `TestAppConnectionLost` runs an
`on-failure` app, a `never` app and an `autostart` app, drops the
connection with `sshtest`, and checks after `Restart` that the first and
third run again and the `never` app stays `lost`.

- **Apps from one binary count as one app in the move check**, which goes
  by command name (T18). Two catalog apps with the same command, even with
  different `app_id`s, take each other over: launching one moves the other
  (`elsewhere`). That is what makes an ad-hoc `kate` and a profile's Kate
  find each other, so it stays; the test gives each app its own fake binary
  (`waypipetest.Fake.App`).

## Findings from deployment (2026-12-12)

- **The launch script found other copies of an app only with `ps`.** The
  Nix package build runs the tests in a sandbox without procps, so the move
  check found nothing there, the script started the app instead of
  reporting the copy, and three move tests timed out (`home-manager switch`
  failed). Remotes without procps (minimal systems, some containers) would
  have had the same silent gap. `user_procs` now reads `/proc` when there's
  no `ps`. The script runs with globbing off, so that loop turns it on for
  itself. `flatpak_child` reads the parent PID from `/proc/PID/stat`
  instead of `ps`. The dev shell tests the `ps` path and the package build
  the `/proc` one.
- **dash isn't in the build sandbox**, so there the script tests run only
  under bash and busybox.
- **A Nix waypipe on a non-NixOS remote can't use the GPU.** On Fedora,
  waypipe from Nix failed with "Failed to create Vulkan instance: Unable to
  find a Vulkan driver" as soon as DataGrip asked for GPU buffers, and the
  IDE died with "Failed to initialize graphics environment" (status 3).
  Fedora's own waypipe (with `mesa-vulkan-drivers`) on both machines works.
  So does `--no-gpu`. tether finds `~/.nix-profile/bin/waypipe` before
  `/usr/bin/waypipe`, so a leftover Nix copy has to be removed. Not handled
  automatically yet; a doctor warning is a candidate.
- **Toolbox entry IDs carry an install ID**
  (`jetbrains-datagrip-1870d65a-b1bd-4b27-87e8-fa86b9e24c81`), which may change
  on a reinstall or update. When the configured entry is gone, the script now
  uses the one `jetbrains-<product>-<hex ID>` entry left for the same
  product, and notes that in the app's log. With several, it fails and names
  them. The registry key comes from `StartupWMClass`, so it doesn't change.
- **The JetBrains Wayland check gives false warnings.** Doctor warned that
  DataGrip (2026, JBR 25) draws with X11, but it loaded `WLToolkit` with
  none of the files the check reads mentioning it. Newer IDEs pick Wayland
  themselves. To fix once it's known what those IDEs declare.
- **Over the internet, apps are slow.** DataGrip loads and works, but
  sluggishly, on a 4096×1728 home screen. See the knobs in the README's
  Performance section.
- **xpra by hand wasn't better over the same link** (xpra 7.0, Fedora 45 on
  both machines, DataGrip in X11 mode). It needed `xorg-x11-server-Xvfb` on
  the laptop. Speed was "so-so", and Java tooltips flashed white before
  showing. So xpra's encoding doesn't justify T17 for speed. T17 stays
  optional, only for what waypipe can't do: apps that survive a dropped
  connection, and moves that keep unsaved state.

## T0 results (partial, 2026-12-11)

Run in a NixOS VM with Plasma 6 (Kate 26.04, Qt 6.11, waypipe 0.11).
User `kraal` played home, with a live Plasma Wayland session. User
`laptop` (lingering, its own systemd session bus, no desktop) played the
laptop, reached over SSH on localhost. tether's real launch script ran
over a ControlMaster with a `-R` socket forward, as the daemon will run
it. Not covered: Flatpak (not installed in the VM), JetBrains (needs an
account), the lid switch (needs hardware), `dbus = "filtered"`, and wprs.

- **The basic flow works.** ControlMaster, then `-O forward -R` of the
  socket, then the launch script: Kate's window shows at home as
  `[laptop] … — Kate`, input works both ways, and the registry entry is
  written and removed.
- **The stale socket must be removed before forwarding again.** After a
  dropped connection the old remote socket stays, and `-O forward -R`
  fails ("remote port forwarding failed for listen path").
  `StreamLocalBindUnlink` only covers this when it's set in the remote's
  *sshd* config. `SocketScript` removing it first is required, not
  optional.
- **Some apps daemonize, which breaks process tracking.** Kate (and
  KWrite) call `daemon()`: the launched process exits 0 at once, and a
  child that has called `setsid()` carries on. So:
  - the launch script reports `app_exit=0` straight away;
  - the end-of-run group kill misses the app (it left the group), or
    kills it before it maps a window;
  - `dbus-run-session` exits with its direct child and takes the
    private bus away from the app;
  - waypipe's main process exits too, while a `server-conn` child keeps
    the window alive. The window ends up outside anything tether
    tracks.

  `kate -b` stops Kate daemonizing. Apps that detach need either
  per-app knowledge (Kate/KWrite: add `-b`, e.g. from `app import`), or
  tracking by something that follows detached children, such as a
  `systemd-run --user --scope` unit (cgroup) per app.

  **Decision (for T5):** run each app in its own `systemd-run --user
  --scope` unit and track it by the scope: "still running" means the
  scope has processes, and stopping signals the scope. Under `isolated`,
  start a `dbus-daemon` inside the scope in place of `dbus-run-session`,
  so a detached app keeps its bus. Where the remote has no user systemd,
  fall back to the current process-group tracking. `tether app import`
  adds `-b` for Kate/KWrite either way.
- **Under `dbus = "session"` a hand-off can be silent.** With a Kate
  already on the laptop's session bus, `kate -b file` hands the file to
  it (drawn on the laptop's screen) and then *blocks* until it's closed,
  so tether sees a running app with no window. The 3-second hand-off
  check can't catch this. Under `isolated` there's no hand-off.
- **Portals start on the private bus.** Under `isolated`,
  `xdg-desktop-portal` is D-Bus-activated by the private bus, not via
  systemd, so it gets waypipe's display. Kate's File › Open came up at
  home (Qt's own dialog: the remote session has no KDE platform theme).
  `portal = "auto"` works for this case.
- **A clean quit can prompt.** `qdbus org.kde.kate /MainApplication quit`
  makes Kate ask "save or discard?" for modified documents, at home. If
  nobody answers within `quit_timeout`, waypipe is stopped and the
  edits are lost. An explicit `tether app stop` should therefore wait
  for the app as long as it takes, like closing its window, and use the
  timeout only when the connection is gone. **Decision (for T5):** do
  that.
- **Default `dbus` mode. Decision:** `isolated`, given the silent
  hand-off under `session` described above.
- **A dropped connection loses unsaved work in Qt apps.** Kate aborted
  (KCrash) within 2s of the connection dying, and its swap file for the
  modified document was empty, so nothing was recoverable. The
  "clean quit on EOF saves state" idea doesn't hold for Qt apps on
  plain waypipe.
- **`QT_WAYLAND_RECONNECT=1` doesn't help on plain waypipe.** Kate tries
  to reconnect at once. waypipe's display socket accepts, but its new
  `server-conn` can't reach the forward while the link is down, so the
  connection breaks again and Kate crashes. Surviving a drop would need
  something on the remote to hold the app's Wayland connection open and
  re-link it later. That's what waypipe's removed reconnect feature did,
  and it belongs with T17/T19 or the follow-ups.
- **No orphans after a drop.** Within 2s of killing the ControlMaster,
  the launch script, waypipe, the app and the registry entry were all
  gone on the remote (for an app that doesn't daemonize).
- **The sleep inhibitor needs setup on the remote.** Run from an SSH
  session, `systemd-inhibit --what=sleep:idle` is refused by polkit
  ("requires interactive authentication"), because only the active seat
  session is allowed by default. PowerDevil (Plasma 6) doesn't implement
  `org.freedesktop.PowerManagement.Inhibit` ("no slot matched"). Plan: a
  polkit rule allowing `org.freedesktop.login1.inhibit-block-sleep` and
  `inhibit-block-idle` for the user, shipped by the NixOS module and
  checked by doctor. Whether that also covers the lid switch under
  PowerDevil still needs real hardware.

  **Decision: keeping the laptop awake is opt-in.** With the rule in
  place, any remote app left open (including one forgotten on a home
  machine) would keep the laptop from sleeping, which isn't always
  wanted. So the NixOS option for the polkit rule
  (`tether.remote.waypipe.keepAwake`) defaults to off. Without the rule,
  the script's `systemd-inhibit` call fails harmlessly and the laptop
  sleeps as configured. Doctor reports which applies rather than
  warning.

## Open questions and risks (check first in Phase 1)

- **Reconnect** (answered 2026-12-11): the Rust rewrite of waypipe (≥0.10)
  dropped reconnect support; only the legacy `waypipe-c` build keeps it. So
  on waypipe, apps close when the connection drops. The clean quit on EOF
  plus `restart="on-failure"` brings them back through their own session
  restore. Keeping in-memory state across a drop needs T17 or T19, or the Qt
  reconnect idea in T0 for Qt apps.
- **Version skew** between home and laptop waypipe (answered in T7): doctor
  warns when major.minor differs; `app.run` doesn't refuse.
- **Default `dbus` mode** (answered in T0): `isolated`, because under
  `session` a hand-off to a copy already on the laptop can be silent. Still
  to check on real machines: whether apps on a private bus lose stored
  credentials (keyring logins for Teams/Slack); `dbus = "session"` on that
  app is the fallback.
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
  client can take over, and whether software rendering and the missing
  protocols are acceptable for daily use at the office.
- **Graceful move (T18)**: whether each app kind really saves its state on a
  clean quit, especially JetBrains on SIGTERM, and whether it still does
  after its display has gone (the connection-drop case).
- **Laptop sleep**: whether the inhibitor is enough with the lid closed.

## Follow-ups (not in scope)

- **Keeping unsaved work across a dropped connection** (T0: Qt apps abort
  as soon as their Wayland connection breaks, and `QT_WAYLAND_RECONNECT`
  doesn't help on plain waypipe). Options, roughly cheapest first:
  - Try `waypipe-c`, the legacy C build that still has reconnect
    support: whether nixpkgs packages it, whether `--reconnect` holds up
    through a ControlMaster forward, and whether it can coexist with
    0.11 on the same machines. Untested.
  - App-level saving: document turning down Kate's swap-file sync
    interval, and check how JetBrains IDEs fare (they save on losing
    focus by default, which may already cover them).
  - Move the apps that matter to a backend that survives a disconnect:
    xpra (T17) or wprs (T19), at the cost of software rendering.
  - A relay of tether's own on the remote that holds each app's Wayland
    connection through an outage and re-links it to a new `waypipe
    server` connection when home comes back. This is substantial work,
    roughly what waypipe's removed reconnect feature did.

- Forward desktop notifications from isolated apps
  (`org.freedesktop.Notifications` proxy).
- A full-desktop fallback: tether could manage a Sunshine/Moonlight (or KRdp)
  tunnel for the rare times the whole laptop screen is needed, for example
  an app opened natively that can't restore its state.
