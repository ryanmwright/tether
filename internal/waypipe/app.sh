# Remote app launcher: runs one app under `waypipe server` on the remote,
# tied to the ssh channel it was started on.
#
# AppCommand prepends a prelude that sets:
#   kind         command | flatpak | desktop_entry
#   target       the Flatpak app ID or desktop file ID
#   key          the instance registry key (the app_id), or empty to work it out
#   socket       the remote end of the forward to this machine's waypipe client
#   owner        this machine's hostname; owner_id its machine ID
#   dbus         isolated | session
#   portal       auto | none
#   quit_timeout seconds the app gets to quit cleanly
#   has_quit     1 if quit_cmd is the app's own quit command
#   env_names    the names app_env exports, for flatpak --env
#   desktop_awk  the program in desktop.awk
#   waypipe_args the waypipe options, quoted for eval
# and the functions app_env and quit_cmd, and puts the app's words (command
# and args, or just args) in "$@".
#
# Standard input is the channel to tether. A "stop" line asks the app to
# quit and waits for it as long as it takes (it may ask to save); EOF (the
# connection is gone, or tether is disconnecting) gives it quit_timeout
# seconds.
#
# Standard output carries key=value lines for tether: key=, pid=, app_exit=,
# moved=. Exit status: ExitMissing (3) a tool is missing, ExitNotFound (4)
# the app isn't installed, ExitMoved (5) another machine took the app,
# otherwise the app's own status.
#
# Where the remote has user systemd, the app runs in its own scope unit, so
# processes that detach (Kate forks itself into the background) are still
# tracked: the app runs while the scope has processes, and stopping it
# signals the scope. Elsewhere it's tracked by waypipe's process group.

set -f

say() { printf '%s\n' "$*" 2>/dev/null; }
die() { code=$1; shift; printf 'tether-app: %s\n' "$*" >&2; exit "$code"; }
pause() { sleep 0.2 2>/dev/null || sleep 1; }

# find_tool prints the path of a program, looking in the Nix profiles too:
# a non-interactive ssh session can have a thin PATH.
find_tool() {
	command -v "$1" 2>/dev/null && return 0
	for d in "$HOME/.nix-profile/bin" "/etc/profiles/per-user/$(id -un)/bin" \
		/run/current-system/sw/bin /nix/var/nix/profiles/default/bin /usr/local/bin /usr/bin /bin; do
		[ -x "$d/$1" ] && { printf '%s\n' "$d/$1"; return 0; }
	done
	return 1
}

: "${XDG_RUNTIME_DIR:=/run/user/$(id -u)}"
[ -d "$XDG_RUNTIME_DIR" ] && [ -w "$XDG_RUNTIME_DIR" ] ||
	die 3 "no writable XDG_RUNTIME_DIR ($XDG_RUNTIME_DIR) on the remote; log in there once, or enable lingering (loginctl enable-linger)"
export XDG_RUNTIME_DIR

waypipe=$(find_tool waypipe) || die 3 "waypipe not found on the remote; install it there"

# User systemd, if it's reachable (through $XDG_RUNTIME_DIR/systemd).
sd_opts=
if sd_run=$(find_tool systemd-run) && sd_ctl=$(find_tool systemctl) &&
	sd_ver=$("$sd_ctl" --user show --property=Version --value 2>/dev/null </dev/null) && [ -n "$sd_ver" ]; then
	# systemd-run expands $VARS (and turns $$ into $) in the command from
	# 254 on, which would mangle the shell code it runs.
	sd_ver=${sd_ver%%[!0-9]*}
	[ "${sd_ver:-0}" -ge 254 ] && sd_opts=--expand-environment=no
else
	sd_run=
fi
sdctl() { "$sd_ctl" --user "$@" </dev/null; }

# --- what to run ---------------------------------------------------------

# find_desktop prints the path of desktop file ID $1.
find_desktop() {
	dirs="${XDG_DATA_HOME:-$HOME/.local/share}:${XDG_DATA_DIRS:-/usr/local/share:/usr/share}"
	dirs="$dirs:$HOME/.local/share/flatpak/exports/share:/var/lib/flatpak/exports/share"
	old_ifs=$IFS
	IFS=:
	for d in $dirs; do
		if [ -n "$d" ] && [ -f "$d/applications/$1.desktop" ]; then
			IFS=$old_ifs
			printf '%s\n' "$d/applications/$1.desktop"
			return 0
		fi
	done
	IFS=$old_ifs
	return 1
}

wmclass=
case $kind in
command)
	command -v "$1" >/dev/null 2>&1 || die 4 "$1 not found on the remote"
	;;
flatpak)
	;;
desktop_entry)
	file=$(find_desktop "$target") || die 4 "$target.desktop not found on the remote"
	parsed=$(awk "$desktop_awk" "$file") || die 4 "can't read $file"
	exec_words=
	while IFS= read -r line; do
		case $line in
		"exec "*) exec_words=${line#exec } ;;
		"wmclass "*) wmclass=${line#wmclass } ;;
		esac
	done <<EOF
$parsed
EOF
	[ -n "$exec_words" ] || die 4 "$file has no Exec line"
	eval "set -- $exec_words \"\$@\""
	;;
esac

if [ -z "$key" ]; then
	case $kind in
	flatpak) key=$target ;;
	desktop_entry) key=${wmclass:-$target} ;;
	*) key=${1##*/} ;;
	esac
fi
key=$(printf '%s' "$key" | tr -c 'A-Za-z0-9._-' _)
case $key in .* | '') key=_$key ;; esac
say "key=$key"

# --- environment ---------------------------------------------------------

unset DISPLAY WAYLAND_DISPLAY WAYLAND_SOCKET
export QT_QPA_PLATFORM=wayland GDK_BACKEND=wayland MOZ_ENABLE_WAYLAND=1 \
	ELECTRON_OZONE_PLATFORM_HINT=wayland XDG_SESSION_TYPE=wayland
wl_names="QT_QPA_PLATFORM GDK_BACKEND MOZ_ENABLE_WAYLAND ELECTRON_OZONE_PLATFORM_HINT XDG_SESSION_TYPE"
if [ "$portal" = none ]; then
	export GTK_USE_PORTAL=0 QT_QPA_PLATFORMTHEME=
	wl_names="$wl_names GTK_USE_PORTAL QT_QPA_PLATFORMTHEME"
fi
app_env
if [ "$dbus" = session ] && [ -z "$DBUS_SESSION_BUS_ADDRESS" ] && [ -S "$XDG_RUNTIME_DIR/bus" ]; then
	export DBUS_SESSION_BUS_ADDRESS="unix:path=$XDG_RUNTIME_DIR/bus"
fi

# Flatpaks: add the Wayland socket and pass the environment in, since the
# sandbox drops some of it. Also for desktop entries that run flatpak.
is_flatpak=
if [ "$kind" = flatpak ]; then
	flatpak=$(find_tool flatpak) || die 3 "flatpak not found on the remote"
	"$flatpak" info "$target" >/dev/null 2>&1 || die 4 "Flatpak $target isn't installed on the remote"
	set -- "$target" "$@"
	is_flatpak=1
elif [ "${1##*/}" = flatpak ] && [ "$2" = run ]; then
	flatpak=$1
	shift 2
	is_flatpak=1
fi
if [ -n "$is_flatpak" ]; then
	for n in $env_names $wl_names; do
		eval "v=\${$n}"
		set -- "--env=$n=$v" "$@"
	done
	set -- "$flatpak" run --socket=wayland "$@"
fi

# An isolated app gets a bus of its own. It's started inside waypipe, so
# services the bus starts (the portal) show their windows here too, and it's
# a daemon of its own rather than dbus-run-session, so an app that detaches
# keeps it.
bus_daemon=
if [ "$dbus" = isolated ]; then
	bus_daemon=$(find_tool dbus-daemon) || die 3 "dbus-daemon not found on the remote; install dbus there, or set dbus = \"session\""
	unset DBUS_SESSION_BUS_ADDRESS
fi

# --- instance files ------------------------------------------------------

inst=$XDG_RUNTIME_DIR/tether-apps
{ mkdir -p "$inst" && chmod 700 "$inst"; } || die 3 "can't create $inst"
reg=$inst/$key
pidfile=$inst/$key.$$.pid
statusfile=$inst/$key.$$.status
eof=$inst/$key.$$.eof
log=$inst/$key.$$.log
: >"$log"

# The scope units: the app's, and its bus's. The bus has its own, so the
# services it starts don't count as the app still running.
unit='' bus_unit='' cg=''
if [ -n "$sd_run" ]; then
	unit=tether-app-$key-$$
	[ -n "$bus_daemon" ] && bus_unit=$unit-bus
fi

# wrap runs inside waypipe: it starts the app's bus if it's isolated, then
# the app, writes their PIDs and the bus address, and records the app's exit
# status, which waypipe doesn't pass on.
wrap='pidfile=$1 statusfile=$2 bus_daemon=$3 sd_run=$4 bus_unit=$5 scoped=$6; shift 6
start_bus() {
	if [ -n "$bus_unit" ]; then
		"$sd_run" --user --scope --quiet --collect --unit="$bus_unit" -- \
			"$bus_daemon" --session --fork --print-address=1 --print-pid=1
	else
		"$bus_daemon" --session --fork --print-address=1 --print-pid=1
	fi </dev/null
}
bus_pid=
if [ -n "$bus_daemon" ]; then
	bus=$(start_bus) || { echo "tether-app: could not start dbus-daemon" >&2; echo 3 >"$statusfile"; exit 3; }
	DBUS_SESSION_BUS_ADDRESS=$(printf "%s\n" "$bus" | sed -n 1p)
	bus_pid=$(printf "%s\n" "$bus" | sed -n 2p)
	export DBUS_SESSION_BUS_ADDRESS
fi
"$@" </dev/null &
pid=$!
printf "%s\n%s\n%s\n" "$pid" "$DBUS_SESSION_BUS_ADDRESS" "$bus_pid" >"$pidfile.tmp" && mv -f "$pidfile.tmp" "$pidfile"
trap "kill -TERM $pid 2>/dev/null" TERM HUP INT
while :; do wait "$pid"; rc=$?; kill -0 "$pid" 2>/dev/null || break; done
echo "$rc" >"$statusfile"
# In a scope, an app that detached (Kate forks into the background) is
# still there: stay while it is, since waypipe ends its display when this
# exits. Only builtins while looking, or they would count.
if [ -n "$scoped" ]; then
	procs=
	cg=$(sed -n "s/^0:://p" /proc/self/cgroup)
	for d in /sys/fs/cgroup /sys/fs/cgroup/unified; do
		[ -n "$cg" ] && [ -r "$d$cg/cgroup.procs" ] && { procs=$d$cg/cgroup.procs; break; }
	done
	while [ -n "$procs" ] && [ -r "$procs" ]; do
		left=
		while IFS= read -r p; do
			[ "$p" = "$$" ] && continue
			c=
			[ -r "/proc/$p/comm" ] && IFS= read -r c <"/proc/$p/comm"
			[ "$c" = waypipe ] || { left=1; break; }
		done <"$procs"
		[ -n "$left" ] || break
		sleep 0.2 2>/dev/null || sleep 1
	done
fi
exit "$rc"'

setsid=$(find_tool setsid) || setsid=
inhibit_pid='' tail_pid='' watch_pid='' app_pid='' app_bus='' app_bus_pid=''

read_app() {
	[ -n "$app_pid" ] && return 0
	[ -f "$pidfile" ] || return 1
	{ IFS= read -r app_pid; IFS= read -r app_bus; IFS= read -r app_bus_pid; } <"$pidfile"
	[ -n "$app_pid" ]
}

# scope_pids prints the PIDs in the app's scope, if it has one.
scope_pids() {
	[ -n "$unit" ] || return 0
	[ -n "$cg" ] || cg=$(sdctl show --property=ControlGroup --value "$unit.scope" 2>/dev/null)
	[ -n "$cg" ] || return 0
	for d in /sys/fs/cgroup /sys/fs/cgroup/unified /sys/fs/cgroup/systemd; do
		[ -r "$d$cg/cgroup.procs" ] && { cat "$d$cg/cgroup.procs" 2>/dev/null; return 0; }
	done
}

# app_pids prints what's in the scope besides waypipe: the app, including
# processes that detached from it.
app_pids() {
	for p in $(scope_pids); do
		[ "$(cat "/proc/$p/comm" 2>/dev/null)" = waypipe ] || echo "$p"
	done
}

# app_running says whether the app is up: its process, or what's left of it
# in its scope.
app_running() {
	kill -0 "$app_pid" 2>/dev/null && return 0
	[ -n "$(app_pids)" ]
}

# group_alive says whether anything of waypipe's and the app's is left.
group_alive() {
	if [ -n "$setsid" ]; then kill -0 -"$wp" 2>/dev/null; else kill -0 "$wp" 2>/dev/null; fi && return 0
	[ -n "$(scope_pids)" ]
}

signal_group() {
	if [ -n "$setsid" ]; then kill "-$1" -"$wp" 2>/dev/null; else kill "-$1" "$wp" 2>/dev/null; fi
	[ -z "$unit" ] || sdctl kill --signal="$1" "$unit.scope" >/dev/null 2>&1
}

stop_bus() {
	read_app
	[ -z "$app_bus_pid" ] || kill -TERM "$app_bus_pid" 2>/dev/null
	[ -z "$bus_unit" ] || sdctl kill "$bus_unit.scope" >/dev/null 2>&1
}

cleanup() {
	pause # let tail copy the app's last lines
	for p in "$inhibit_pid" "$tail_pid" "$watch_pid"; do
		[ -n "$p" ] && { kill -TERM -"$p" 2>/dev/null || kill -TERM "$p" 2>/dev/null; }
	done
	stop_bus
	if [ -f "$reg" ] && grep -qx "script_pid=$$" "$reg" 2>/dev/null; then
		rm -f "$reg"
	fi
	rm -f "$reg.$$" "$pidfile" "$pidfile.tmp" "$statusfile" "$eof" "$log"
}

# flatpak_child prints the PID of the sandboxed app that flatpak run
# ($app_pid) started: SIGTERM to flatpak run itself doesn't reach it.
flatpak_child() {
	"$flatpak" ps --columns=pid,child-pid 2>/dev/null | while read -r p c; do
		[ "$p" = "$app_pid" ] && { echo "$c"; return; }
		pp=$(ps -o ppid= -p "$p" 2>/dev/null | tr -d ' ')
		[ "$pp" = "$app_pid" ] && { echo "$c"; return; }
	done
}

# quit_app asks the app to quit cleanly, by its kind.
quit_app() {
	if [ "$has_quit" = 1 ]; then
		(
			[ -n "$app_bus" ] && export DBUS_SESSION_BUS_ADDRESS="$app_bus"
			quit_cmd
		) </dev/null >&2 &
		return
	fi
	case $key in
	org.kde.*)
		# Only on the app's private bus: on the session bus the name may
		# belong to a copy on the remote's own desktop.
		if [ "$dbus" = isolated ] && [ -n "$app_bus" ]; then
			q=$(find_tool qdbus6 || find_tool qdbus-qt6 || find_tool qdbus) &&
				DBUS_SESSION_BUS_ADDRESS=$app_bus "$q" "$key" /MainApplication quit >/dev/null 2>&1 </dev/null &&
				return
		fi
		;;
	esac
	if [ -n "$is_flatpak" ]; then
		c=$(flatpak_child)
		[ -n "$c" ] && kill -TERM "$c" 2>/dev/null && return
	fi
	kill -TERM "$app_pid" 2>/dev/null && return
	# The app detached: ask what's left of it.
	for p in $(app_pids); do kill -TERM "$p" 2>/dev/null; done
}

# shutdown stops the app in two stages, so it can save its state while it
# still has a display: a clean quit, then waypipe. With patient set (tether
# asked to stop the app), the quit takes as long as the app needs, until the
# connection goes; otherwise it gets quit_timeout seconds.
shutdown() {
	trap '' HUP TERM INT USR1 USR2
	code=$1 patient=$2
	if read_app && app_running; then
		quit_app
		n=$((quit_timeout * 5))
		while app_running; do
			if [ -z "$patient" ] || [ -e "$eof" ]; then
				[ "$n" -gt 0 ] || break
				n=$((n - 1))
			fi
			pause
		done
	fi
	signal_group TERM
	n=15
	while [ "$n" -gt 0 ] && group_alive; do
		pause
		n=$((n - 1))
	done
	signal_group KILL
	wait "$wp" 2>/dev/null
	if [ -z "$code" ]; then
		code=0
		[ -f "$statusfile" ] && code=$(cat "$statusfile")
	fi
	[ "$code" = 5 ] && say "moved=1"
	cleanup
	exit "$code"
}

# --- run -----------------------------------------------------------------

set -- sh -c "$wrap" tether-app-run "$pidfile" "$statusfile" "$bus_daemon" "$sd_run" "$bus_unit" "$unit" "$@"
eval "set -- \"\$waypipe\" $waypipe_args --socket \"\$socket\" server -- \"\$@\""
if [ -n "$unit" ]; then
	set -- "$sd_run" --user --scope --quiet --collect $sd_opts --unit="$unit" -- "$@"
fi

exec 3<&0
${setsid:+"$setsid"} "$@" </dev/null >>"$log" 2>&1 &
wp=$!

# From here on the channel may go away under us: writes to it must not kill
# the script before it has stopped the app.
trap '' PIPE
trap 'shutdown' HUP TERM INT
trap 'shutdown 5' USR1
trap 'shutdown "" patient' USR2

# The app's output goes to a file, not the channel, so the app doesn't die
# writing to a dead connection; this copies it to the channel while it's up.
tail -n +1 -f "$log" >&2 2>/dev/null &
tail_pid=$!

# A "stop" line from tether stops the app, waiting for it; closing the
# channel (the connection drops, or tether disconnects) stops it with the
# quit timeout.
${setsid:+"$setsid"} sh -c 'while IFS= read -r l; do [ "$l" = stop ] && kill -USR2 "$1"; done; : >"$2"; kill -HUP "$1"' \
	tether-app-watch $$ "$eof" <&3 >/dev/null 2>&1 &
watch_pid=$!
exec 3<&-

if inhibit=$(find_tool systemd-inhibit); then
	${setsid:+"$setsid"} "$inhibit" --what=sleep:idle --who=tether --why="Showing $key on $owner" --mode=block \
		sleep 2147483647 </dev/null >/dev/null 2>&1 &
	inhibit_pid=$!
fi

n=50
while [ "$n" -gt 0 ] && ! read_app && kill -0 "$wp" 2>/dev/null; do
	pause
	n=$((n - 1))
done
if [ -n "$app_pid" ]; then
	started=$(date +%s)
	printf 'script_pid=%s\napp_pid=%s\nowner=%s\nowner_id=%s\nbackend=waypipe\nstarted=%s\n' \
		"$$" "$app_pid" "$owner" "$owner_id" "$started" >"$reg.$$" && mv -f "$reg.$$" "$reg"
	say "pid=$app_pid"
	scope_pids >/dev/null # look the scope's cgroup up while it's there
fi

wait "$wp"
wp_rc=$?
# An app that detached from waypipe is still in its scope.
while [ -n "$(app_pids)" ]; do
	pause
done
trap '' HUP TERM INT USR1 USR2
signal_group TERM
code=$wp_rc
if [ -f "$statusfile" ]; then
	code=$(cat "$statusfile")
	say "app_exit=$code"
fi
cleanup
exit "$code"
