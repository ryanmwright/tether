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
# Standard output carries key=value lines for tether: key=, pid=, app_exit=,
# moved=. Exit status: ExitMissing (3) a tool is missing, ExitNotFound (4)
# the app isn't installed, ExitMoved (5) another machine took the app,
# otherwise the app's own status.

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

drs=
if [ "$dbus" = isolated ]; then
	drs=$(find_tool dbus-run-session) || die 3 "dbus-run-session not found on the remote; install dbus there, or set dbus = \"session\""
	unset DBUS_SESSION_BUS_ADDRESS
fi

# --- instance files ------------------------------------------------------

inst=$XDG_RUNTIME_DIR/tether-apps
{ mkdir -p "$inst" && chmod 700 "$inst"; } || die 3 "can't create $inst"
reg=$inst/$key
pidfile=$inst/$key.$$.pid
statusfile=$inst/$key.$$.status
log=$inst/$key.$$.log
: >"$log"

# wrap runs inside waypipe (and dbus-run-session): it starts the app, writes
# its PID and bus, and records its exit status, which waypipe doesn't pass
# on.
wrap='pidfile=$1 statusfile=$2; shift 2
"$@" </dev/null &
pid=$!
printf "%s\n%s\n" "$pid" "$DBUS_SESSION_BUS_ADDRESS" >"$pidfile.tmp" && mv -f "$pidfile.tmp" "$pidfile"
trap "kill -TERM $pid 2>/dev/null" TERM HUP INT
while :; do wait "$pid"; rc=$?; kill -0 "$pid" 2>/dev/null || break; done
echo "$rc" >"$statusfile"
exit "$rc"'

setsid=$(find_tool setsid) || setsid=
inhibit_pid='' tail_pid='' watch_pid='' app_pid='' app_bus=''

cleanup() {
	pause # let tail copy the app's last lines
	for p in "$inhibit_pid" "$tail_pid" "$watch_pid"; do
		[ -n "$p" ] && { kill -TERM -"$p" 2>/dev/null || kill -TERM "$p" 2>/dev/null; }
	done
	if [ -f "$reg" ] && grep -qx "script_pid=$$" "$reg" 2>/dev/null; then
		rm -f "$reg"
	fi
	rm -f "$reg.$$" "$pidfile" "$pidfile.tmp" "$statusfile" "$log"
}

# group_alive says whether anything in waypipe's process group is left.
group_alive() {
	if [ -n "$setsid" ]; then kill -0 -"$wp" 2>/dev/null; else kill -0 "$wp" 2>/dev/null; fi
}

signal_group() {
	if [ -n "$setsid" ]; then kill "-$1" -"$wp" 2>/dev/null; else kill "-$1" "$wp" 2>/dev/null; fi
}

read_app() {
	[ -n "$app_pid" ] && return 0
	[ -f "$pidfile" ] || return 1
	{ IFS= read -r app_pid; IFS= read -r app_bus; } <"$pidfile"
	[ -n "$app_pid" ]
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
	kill -TERM "$app_pid" 2>/dev/null
}

# shutdown stops the app in two stages, so it can save its state while it
# still has a display: a clean quit, then waypipe.
shutdown() {
	trap '' HUP TERM INT USR1
	code=$1
	if read_app && kill -0 "$app_pid" 2>/dev/null; then
		quit_app
		n=$((quit_timeout * 5))
		while [ "$n" -gt 0 ] && kill -0 "$app_pid" 2>/dev/null; do
			pause
			n=$((n - 1))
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

set -- sh -c "$wrap" tether-app-run "$pidfile" "$statusfile" "$@"
[ -n "$drs" ] && set -- "$drs" -- "$@"
eval "set -- \"\$waypipe\" $waypipe_args --socket \"\$socket\" server -- \"\$@\""

exec 3<&0
${setsid:+"$setsid"} "$@" </dev/null >>"$log" 2>&1 &
wp=$!

# From here on the channel may go away under us: writes to it must not kill
# the script before it has stopped the app.
trap '' PIPE
trap 'shutdown' HUP TERM INT
trap 'shutdown 5' USR1

# The app's output goes to a file, not the channel, so the app doesn't die
# writing to a dead connection; this copies it to the channel while it's up.
tail -n +1 -f "$log" >&2 2>/dev/null &
tail_pid=$!

# Closing the channel (tether stops the app, or the connection drops) ends
# the app.
${setsid:+"$setsid"} sh -c 'cat >/dev/null; kill -HUP "$1"' tether-app-watch $$ <&3 >/dev/null 2>&1 &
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
fi

wait "$wp"
wp_rc=$?
trap '' HUP TERM INT USR1
signal_group TERM
code=$wp_rc
if [ -f "$statusfile" ]; then
	code=$(cat "$statusfile")
	say "app_exit=$code"
fi
cleanup
exit "$code"
