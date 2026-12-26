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
#   x11          1 to run xwayland-satellite for the app (waypipe --xwls)
#   backend      waypipe | native (run the app here, on this machine's own display)
#   move         ask | auto | never: what to do when the app is already open
#                elsewhere (see "move check" below)
#   confirmed    1 if the user said to move it here; force 1 to kill it if it
#                won't quit in time
#   display      for native: the WAYLAND_DISPLAY to show it on, if not inherited
#   resolve      1 to only report the app_id and icon (see "resolve" below);
#                known_stamp is the icon stamp tether has already
# and the functions app_env and quit_cmd, and puts the app's words (command
# and args, or just args) in "$@".
#
# Standard input is the channel to tether. A "stop" line asks the app to
# quit and waits for it as long as it takes (it may ask to save); EOF (the
# connection is gone, or tether is disconnecting) gives it quit_timeout
# seconds.
#
# Standard output carries key=value lines for tether: key=, pid=, app_exit=,
# moved=, moved_to=, found=, found_owner=, found_pids=. Exit status:
# ExitMissing (3) a tool is missing, ExitNotFound (4) the app isn't installed,
# ExitMoved (5) another machine took the app, ExitFound (6) the app is open
# elsewhere and wasn't moved (see found=), ExitBusy (7) it didn't quit there
# in time, otherwise the app's own status.
#
# Where the remote has user systemd, the app runs in its own scope unit, so
# processes that detach (Kate forks itself into the background) are still
# tracked: the app runs while the scope has processes, and stopping it
# signals the scope. Elsewhere it's tracked by waypipe's process group.

set -f

say() { printf '%s\n' "$*" 2>/dev/null; }
die() { code=$1; shift; printf 'tether-app: %s\n' "$*" >&2; exit "$code"; }
pause() { sleep 0.2 2>/dev/null || sleep 1; }

: "${XDG_RUNTIME_DIR:=/run/user/$(id -u)}"
[ -d "$XDG_RUNTIME_DIR" ] && [ -w "$XDG_RUNTIME_DIR" ] ||
	die 3 "no writable XDG_RUNTIME_DIR ($XDG_RUNTIME_DIR) on the remote; log in there once, or enable lingering (loginctl enable-linger)"
export XDG_RUNTIME_DIR

waypipe=
if [ "$backend" != native ]; then
	waypipe=$(find_tool waypipe) || die 3 "waypipe not found on the remote; install it there"
fi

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

# hex_groups says whether $1 is dash-separated hex groups with a digit
# somewhere (a Toolbox install ID: a UUID, or an older short hash).
hex_groups() {
	case $1 in '' | -* | *- | *--* | *[!0-9a-f-]*) return 1 ;; *[0-9]*) return 0 ;; esac
	return 1
}

# toolbox_entry prints the path of the Toolbox entry that replaced desktop
# file ID $1. Toolbox names its entries jetbrains-<product>-<install ID>,
# and the ID can change (a reinstall, an update): the one entry for the same
# product counts. With several (two installs of an IDE), it's ambiguous.
toolbox_entry() {
	case $1 in jetbrains-?*-*) ;; *) return 1 ;; esac
	prefix=${1#jetbrains-}
	# Strip hex-only groups from the end: what's left is the product.
	while :; do
		case $prefix in *-*) ;; *) break ;; esac
		case ${prefix##*-} in *[!0-9a-f]*) break ;; esac
		prefix=${prefix%-*}
	done
	hex_groups "${1#jetbrains-"$prefix"-}" || return 1
	prefix=jetbrains-$prefix
	dirs="${XDG_DATA_HOME:-$HOME/.local/share}:${XDG_DATA_DIRS:-/usr/local/share:/usr/share}"
	matches=
	old_ifs=$IFS
	IFS=:
	set +f
	for d in $dirs; do
		[ -n "$d" ] || continue
		for f in "$d/applications/$prefix"-*.desktop; do
			id=${f##*/}
			id=${id%.desktop}
			[ -f "$f" ] && hex_groups "${id#"$prefix"-}" && matches="$matches${matches:+ }$f"
		done
	done
	set -f
	IFS=$old_ifs
	case $matches in
	'') return 1 ;;
	*' '*) die 4 "$1.desktop not found on the remote, and there are several $prefix entries: ${matches}; set desktop_entry to one of them" ;;
	esac
	printf 'tether-app note: %s.desktop is gone; using %s, which replaced it\n' "$1" "$matches" >&2
	printf '%s\n' "$matches"
}

wmclass='' icon='' entry_file=''
case $kind in
command)
	command -v "$1" >/dev/null 2>&1 || die 4 "$1 not found on the remote"
	;;
flatpak)
	;;
desktop_entry)
	file=$(find_desktop "$target") || file=$(toolbox_entry "$target") || {
		[ $? = 4 ] && exit 4 # several: toolbox_entry said so
		die 4 "$target.desktop not found on the remote"
	}
	entry_file=$file
	parsed=$(awk "$desktop_awk" "$file") || die 4 "can't read $file"
	exec_words=
	while IFS= read -r line; do
		case $line in
		"exec "*) exec_words=${line#exec } ;;
		"wmclass "*) wmclass=${line#wmclass } ;;
		"icon "*) icon=${line#icon } ;;
		esac
	done <<EOF
$parsed
EOF
	[ -n "$exec_words" ] || die 4 "$file has no Exec line"
	eval "set -- $exec_words \"\$@\""
	;;
esac

# desktop_dirs prints the directories that hold .desktop files, in XDG order.
desktop_dirs() {
	old_ifs=$IFS
	IFS=:
	for d in ${XDG_DATA_HOME:-$HOME/.local/share} ${XDG_DATA_DIRS:-/usr/local/share:/usr/share} \
		"$HOME/.local/share/flatpak/exports/share" /var/lib/flatpak/exports/share; do
		[ -n "$d" ] && [ -d "$d/applications" ] && printf '%s\n' "$d/applications"
	done
	IFS=$old_ifs
}

# entry_for_command prints "<file>\t<StartupWMClass>\t<Icon>" for the
# .desktop file whose Exec runs command $1, preferring one that's shown in
# menus: how a command app finds its app_id and icon.
entry_for_command() {
	set +f
	files=
	for d in $(desktop_dirs); do
		for f in "$d"/*.desktop; do
			[ -f "$f" ] && files="$files$f
"
		done
	done
	set -f
	[ -n "$files" ] || return 1
	old_ifs=$IFS
	IFS='
'
	awk -v want="${1##*/}" '
function flush() {
	if (file == "" || base != want) return
	r = file "\t" wm "\t" ic
	if (!nd && vis == "") vis = r
	if (any == "") any = r
}
FNR == 1 { flush(); file = FILENAME; g = ""; base = ""; wm = ""; ic = ""; nd = 0; split("", seen) }
{ sub(/\r$/, "") }
/^[ \t]*\[/ { g = $0; gsub(/^[ \t]+|[ \t]+$/, "", g); next }
g != "[Desktop Entry]" { next }
{
	eq = index($0, "=")
	if (eq == 0) next
	k = substr($0, 1, eq - 1); sub(/[ \t]+$/, "", k)
	v = substr($0, eq + 1); sub(/^[ \t]+/, "", v)
	if (k in seen) next
	seen[k] = 1
	if (k == "Exec") { split(v, w, /[ \t]+/); b = w[1]; gsub(/"/, "", b); sub(/.*\//, "", b); base = b }
	else if (k == "StartupWMClass") wm = v
	else if (k == "Icon") ic = v
	else if ((k == "NoDisplay" || k == "Hidden") && v == "true") nd = 1
}
END { flush(); if (vis != "") print vis; else if (any != "") print any }
' $files 2>/dev/null
	IFS=$old_ifs
}

# pick_app_id prints the Wayland app_id of the app in desktop file ID $1,
# whose StartupWMClass is $2. Native Wayland apps (Qt, GTK) use their
# desktop file ID, which is reverse-DNS (org.kde.kate), whatever its
# StartupWMClass says (kate, the X11 class); otherwise StartupWMClass is the
# better guess (Toolbox's jetbrains-datagrip-a1b2 has jetbrains-datagrip).
pick_app_id() {
	case $1 in
	*.*.*) printf '%s\n' "$1" ;;
	*) printf '%s\n' "${2:-$1}" ;;
	esac
}

app_id_from=config
if [ -z "$key" ]; then
	case $kind in
	flatpak)
		key=$target app_id_from=flatpak
		if f=$(find_desktop "$target"); then
			entry_file=$f
			icon=$(awk "$desktop_awk" "$f" 2>/dev/null | sed -n 's/^icon //p' | sed -n 1p)
		fi
		;;
	desktop_entry) key=$(pick_app_id "$target" "$wmclass") app_id_from=desktop ;;
	*)
		key=${1##*/} app_id_from=binary
		tab=$(printf '\t')
		if found=$(entry_for_command "$1") && [ -n "$found" ]; then
			entry_file=${found%%"$tab"*}
			rest=${found#*"$tab"}
			wmclass=${rest%%"$tab"*}
			icon=${rest#*"$tab"}
			id=${entry_file##*/}
			key=$(pick_app_id "${id%.desktop}" "$wmclass") app_id_from=desktop
		fi
		;;
	esac
fi
app_id=$key
key=$(printf '%s' "$key" | tr -c 'A-Za-z0-9._-' _)
case $key in .* | '') key=_$key ;; esac
say "key=$key"

# --- resolve: what the app's local .desktop entry needs -------------------
#
# With resolve set, the script stops here, after reporting the app_id (the
# Wayland app_id the window will have, for StartupWMClass), where it came
# from, and its icon: the Icon= name, the file, a stamp that changes when the
# file does, and the file itself (base64, up to 1 MiB) unless the stamp is
# known_stamp, which tether already has.

# icon_file prints the file of icon $1: an absolute path as it is, or a name
# looked up in the hicolor theme, then breeze, then pixmaps, preferring an
# SVG to the largest PNG.
icon_file() {
	case $1 in
	'') return 1 ;;
	/*)
		[ -r "$1" ] && printf '%s\n' "$1"
		return
		;;
	esac
	set +f
	old_ifs=$IFS
	IFS=:
	dirs="${XDG_DATA_HOME:-$HOME/.local/share}:${XDG_DATA_DIRS:-/usr/local/share:/usr/share}"
	dirs="$dirs:$HOME/.local/share/flatpak/exports/share:/var/lib/flatpak/exports/share"
	best='' best_size=0
	for theme in hicolor breeze; do
		for d in $dirs; do
			t=$d/icons/$theme
			[ -n "$d" ] && [ -d "$t" ] || continue
			# hicolor puts sizes first (48x48/apps), breeze categories (apps/48).
			for p in "$t/scalable/apps/$1.svg" "$t"/apps/*/"$1".svg; do
				[ -r "$p" ] && { best=$p; break 3; }
			done
			for p in "$t"/*/apps/"$1".png; do
				[ -r "$p" ] || continue
				s=${p%/apps/*}
				s=${s##*/}
				s=${s%%[!0-9]*}
				[ "${s:-0}" -gt "$best_size" ] && best=$p best_size=$s
			done
		done
		[ -n "$best" ] && break
	done
	IFS=$old_ifs
	if [ -z "$best" ]; then
		for p in "/usr/share/pixmaps/$1.svg" "/usr/share/pixmaps/$1.png"; do
			[ -r "$p" ] && { best=$p; break; }
		done
	fi
	set -f
	[ -n "$best" ] && printf '%s\n' "$best"
}

resolve_icon() {
	say "icon_name=$icon"
	p=$(icon_file "$icon") && [ -n "$p" ] || return 0
	# The real path changes when a Nix package is updated, whose files all
	# have the same mtime.
	stamp="$(stat -L -c %Y "$p" 2>/dev/null || date -r "$p" +%s 2>/dev/null):$(readlink -f "$p" 2>/dev/null || printf '%s' "$p")"
	say "icon_path=$p"
	say "icon_stamp=$stamp"
	# "-": only the stamp is wanted.
	[ "$stamp" = "$known_stamp" ] || [ "$known_stamp" = - ] && return 0
	size=$(wc -c <"$p" 2>/dev/null) || return 0
	[ "$((size))" -le 1048576 ] || return 0
	say "icon_b64=$(base64 <"$p" | tr -d '\n')"
}

# app_id_alts prints the other app_ids the window may have, space-separated:
# toolkits differ (GTK 3 uses the program's name, gedit, where its desktop
# file is org.gnome.gedit), so tether matches them all.
app_id_alts() {
	[ "$app_id_from" = config ] && return 0
	alts=
	bin=
	case $kind in
	flatpak) ;;
	*) [ "${1##*/}" = flatpak ] || bin=${1##*/} ;;
	esac
	id=
	[ -n "$entry_file" ] && id=${entry_file##*/} && id=${id%.desktop}
	for c in "$id" "$wmclass" "$bin"; do
		[ -n "$c" ] && [ "$c" != "$app_id" ] || continue
		case " $alts " in *" $c "*) continue ;; esac
		alts="$alts $c"
	done
	printf '%s\n' "${alts# }"
}

# wltoolkit says whether the JetBrains IDE in directory $1 draws on Wayland:
# WLToolkit set in its product-info.json (where newer IDEs may default to
# it), its own VM options, Toolbox's beside it, or the user's custom ones.
wltoolkit() {
	ddn=$(sed -n 's/.*"dataDirectoryName"[ ]*:[ ]*"\([^"]*\)".*/\1/p' "$1/product-info.json" 2>/dev/null | sed -n 1p)
	files="$1/product-info.json
$1.vmoptions"
	set +f
	for f in "$1"/bin/*.vmoptions "$1"/bin/*/*.vmoptions; do
		files="$files
$f"
	done
	if [ -n "$ddn" ]; then
		for f in "${XDG_CONFIG_HOME:-$HOME/.config}/JetBrains/$ddn"/*.vmoptions; do
			files="$files
$f"
		done
	fi
	set -f
	while IFS= read -r f; do
		[ -r "$f" ] && grep -q 'awt\.toolkit\.name=WLToolkit' "$f" 2>/dev/null && return 0
	done <<EOF
$files
EOF
	return 1
}

# jetbrains_home prints the directory of the JetBrains IDE that command $1
# runs, if it's one: <home>/bin/<launcher>, with <home>/product-info.json.
jetbrains_home() {
	exe=$(command -v "$1" 2>/dev/null) && exe=$(readlink -f "$exe" 2>/dev/null) || return 1
	d=${exe%/*}
	[ "${d##*/}" = bin ] && [ -f "${d%/*}/product-info.json" ] && printf '%s\n' "${d%/*}"
}

if [ -n "$resolve" ]; then
	say "app_id=$app_id"
	say "app_id_alts=$(app_id_alts "$@")"
	say "app_id_from=$app_id_from"
	resolve_icon
	if [ "$kind" != flatpak ] && jb=$(jetbrains_home "$1") && [ -n "$jb" ]; then
		say "jetbrains=$jb"
		if wltoolkit "$jb"; then say "wayland=yes"; else say "wayland=no"; fi
	fi
	exit 0
fi

# An X11 app gets an X server: waypipe --xwls runs xwayland-satellite, which
# it looks for on PATH. Checked before the move check, so an app isn't taken
# from elsewhere for a launch that can't work.
if [ -n "$x11" ]; then
	xwls=$(find_tool xwayland-satellite) ||
		die 3 "xwayland-satellite not found on the remote; install it there, or drop x11 = true"
	PATH=${xwls%/*}:$PATH
	waypipe_args="$waypipe_args --xwls"
fi

# What the move check looks for among running processes: the command (as
# the desktop entry resolved it), or the Flatpak's app ID.
match_cmd=$1 fp_id=
if [ "$kind" = flatpak ]; then
	fp_id=$target match_cmd=
elif [ "${1##*/}" = flatpak ] && [ "$2" = run ]; then
	match_cmd=
	shift_n=0
	for a; do
		shift_n=$((shift_n + 1))
		[ "$shift_n" -le 2 ] && continue
		case $a in -*) ;; *) fp_id=$a; break ;; esac
	done
fi

# --- environment ---------------------------------------------------------

# Marks the app's processes as tether's, so the move check tells them from
# a copy opened by hand.
export TETHER_APP_KEY="$key"
wl_names=TETHER_APP_KEY
if [ "$backend" = native ]; then
	[ -n "$display" ] && export WAYLAND_DISPLAY="$display"
else
	unset DISPLAY WAYLAND_DISPLAY WAYLAND_SOCKET
	export QT_QPA_PLATFORM=wayland GDK_BACKEND=wayland MOZ_ENABLE_WAYLAND=1 \
		ELECTRON_OZONE_PLATFORM_HINT=wayland XDG_SESSION_TYPE=wayland
	wl_names="$wl_names QT_QPA_PLATFORM GDK_BACKEND MOZ_ENABLE_WAYLAND ELECTRON_OZONE_PLATFORM_HINT XDG_SESSION_TYPE"
	if [ "$portal" = none ]; then
		export GTK_USE_PORTAL=0 QT_QPA_PLATFORMTHEME=
		wl_names="$wl_names GTK_USE_PORTAL QT_QPA_PLATFORMTHEME"
	fi
fi
app_env
if { [ "$dbus" = session ] || [ "$backend" = native ]; } &&
	[ -z "$DBUS_SESSION_BUS_ADDRESS" ] && [ -S "$XDG_RUNTIME_DIR/bus" ]; then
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
	set -- "$flatpak" run --socket=wayland ${x11:+--socket=x11} "$@"
fi

# An isolated app gets a bus of its own. It's started inside waypipe, so
# services the bus starts (the portal) show their windows here too, and it's
# a daemon of its own rather than dbus-run-session, so an app that detaches
# keeps it.
bus_daemon=
if [ "$dbus" = isolated ] && [ "$backend" != native ]; then
	bus_daemon=$(find_tool dbus-daemon) || die 3 "dbus-daemon not found on the remote; install dbus there, or set dbus = \"session\""
	unset DBUS_SESSION_BUS_ADDRESS
fi

# --- instance files ------------------------------------------------------

inst=$XDG_RUNTIME_DIR/tether-apps
{ mkdir -p "$inst" && chmod 700 "$inst"; } || die 3 "can't create $inst"

# --- move check ----------------------------------------------------------
#
# The app has one instance: before starting it, look for one that's open
# already, and move it here (close it there) if move says so.
#   - In the registry, launched by tether from another machine (found=other),
#     or natively by tether on this machine (found=native): its launch script
#     gets SIGUSR1, quits it, and exits ExitMoved.
#   - A process of the app's that tether didn't start (found=native): it's
#     asked to quit the way its kind is.
#   - For a native launch, a copy that's open on this machine already
#     (found=here): nothing starts.
# Unless move is auto or the user confirmed, nothing is closed: the script
# reports what it found and exits ExitFound. A copy that doesn't quit within
# quit_timeout is left alone (ExitBusy) unless force is set.

entry_get() { sed -n "s/^$2=//p" "$1" 2>/dev/null | sed -n 1p; }
env_of() { tr '\0' '\n' 2>/dev/null <"/proc/$1/environ" | sed -n "s/^$2=//p" | sed -n 1p; }
alive() { for p; do kill -0 "$p" 2>/dev/null && return 0; done; return 1; }

# A registry entry is live while its launch script runs.
live_entry() {
	p=$(entry_get "$1" script_pid)
	[ -n "$p" ] && kill -0 "$p" 2>/dev/null
}

# in_session says whether process $1 is in this session. One whose
# environment can't be read (it just ended) isn't.
in_session() {
	[ "$(env_of "$1" XDG_RUNTIME_DIR)" = "$XDG_RUNTIME_DIR" ]
}

# base_name strips a path, and the dot and -wrapped that Nix wrappers add.
base_name() {
	b=${1##*/}
	b=${b#.}
	printf '%s\n' "${b%-wrapped}"
}

# user_procs prints "PID ARGS" for this user's processes: from ps, or from
# /proc where there's no ps (minimal systems, the Nix build sandbox). The
# /proc list has other users' processes too where they're readable; in_session
# leaves those out. Newlines in arguments become spaces, one line a process:
# this script itself runs as sh -c with all of its text as an argument, and
# each line of it would be taken for a process.
user_procs() {
	if command -v ps >/dev/null 2>&1; then
		ps -ww -u "$(id -u)" -o pid=,args= 2>/dev/null
		return
	fi
	set +f
	for d in /proc/[0-9]*; do
		a=$(tr '\0\n' '  ' 2>/dev/null <"$d/cmdline") || continue
		[ -n "$a" ] && printf '%s %s\n' "${d#/proc/}" "$a"
	done
	set -f
}

# ppid_of prints process $1's parent, from /proc (the command name in
# brackets may hold spaces, so fields count from after it).
ppid_of() {
	s=$(cat "/proc/$1/stat" 2>/dev/null) || return 0
	set -- ${s##*) }
	printf '%s\n' "$2"
}

# native_pids prints this user's processes that are the app, in this
# session (the same runtime directory, as the registry is).
native_pids() {
	if [ -n "$fp_id" ]; then
		fp=$(find_tool flatpak) || return 0
		"$fp" ps --columns=application,child-pid 2>/dev/null | while read -r a c; do
			[ "$a" = "$fp_id" ] && [ -n "$c" ] && in_session "$c" && echo "$c"
		done
		return 0
	fi
	[ -n "$match_cmd" ] || return 0
	name=$(base_name "$match_cmd")
	# A JetBrains IDE runs as java, with its home directory in the command.
	home=$(jetbrains_home "$match_cmd") || home=
	user_procs | while read -r p a0 a1 rest; do
		[ "$p" = "$$" ] && continue
		b=$(base_name "$a0")
		case $b in
		sh | bash | dash | zsh | busybox | python* | perl) b=$(base_name "$a1") ;;
		esac
		if [ "$b" = "$name" ]; then
			in_session "$p" && echo "$p"
		elif [ -n "$home" ]; then
			case " $a0 $a1 $rest " in *"$home/"*) in_session "$p" && echo "$p" ;; esac
		fi
	done
}

found='' found_owner='' found_pids='' found_entry=''

# consider_entry sets found= from registry entry $1, if it's live.
consider_entry() {
	live_entry "$1" || return 1
	found_entry=$1
	found_owner=$(entry_get "$1" owner)
	found_pids=$(entry_get "$1" app_pid)
	ours=
	[ "$(entry_get "$1" owner_id)" = "$owner_id" ] && ours=1
	if [ "$(entry_get "$1" backend)" = native ]; then
		# Open on this machine's own display: here, for a native launch
		# from the same tether; for anyone else, a copy open there.
		if [ -n "$ours" ] && [ "$backend" = native ]; then found=here; else found=native; fi
	elif [ -n "$ours" ] && [ "$backend" != native ]; then
		# Shown on this machine already, left over from an earlier
		# connection: taken back without asking.
		found=mine
	else
		found=other
	fi
}

check_running() {
	[ -f "$inst/$key" ] && consider_entry "$inst/$key" && return
	pids=
	for p in $(native_pids); do
		# One of tether's, under another key: that instance's entry counts.
		k=$(env_of "$p" TETHER_APP_KEY)
		if [ -n "$k" ] && [ -f "$inst/$k" ] && live_entry "$inst/$k"; then
			consider_entry "$inst/$k" && return
		fi
		pids="$pids $p"
	done
	if [ -n "$pids" ]; then
		found_pids=${pids# }
		if [ "$backend" = native ]; then found=here; else found=native; fi
	fi
}

# quit_found asks a copy that tether didn't start to quit, by its kind.
quit_found() {
	set -- $found_pids
	bus=$(env_of "$1" DBUS_SESSION_BUS_ADDRESS)
	[ -z "$bus" ] && [ -S "$XDG_RUNTIME_DIR/bus" ] && bus=unix:path=$XDG_RUNTIME_DIR/bus
	if [ "$has_quit" = 1 ]; then
		(
			[ -n "$bus" ] && export DBUS_SESSION_BUS_ADDRESS="$bus"
			quit_cmd
		) </dev/null >&2 &
		return
	fi
	case $key in
	org.kde.*)
		if [ -n "$bus" ] && q=$(find_tool qdbus6 || find_tool qdbus-qt6 || find_tool qdbus); then
			DBUS_SESSION_BUS_ADDRESS=$bus "$q" "$key" /MainApplication quit >/dev/null 2>&1 </dev/null && return
		fi
		;;
	esac
	kill -TERM "$@" 2>/dev/null
}

# take_over closes the copy found, waiting up to quit_timeout for it.
take_over() {
	wait_on=$found_pids
	if [ -n "$found_entry" ]; then
		sp=$(entry_get "$found_entry" script_pid)
		printf '%s\n' "$owner" >"$found_entry.$sp.moved_to"
		kill -USR1 "$sp" 2>/dev/null
		wait_on="$sp $found_pids"
	else
		quit_found
	fi
	n=$((quit_timeout * 5))
	while [ "$n" -gt 0 ] && alive $wait_on; do
		pause
		n=$((n - 1))
	done
	alive $wait_on || return 0
	[ -n "$force" ] || die 7 "$key didn't quit within ${quit_timeout}s; it may be asking to save there"
	if [ -n "$found_entry" ]; then
		u=$(entry_get "$found_entry" unit)
		[ -n "$u" ] && sdctl kill --signal=KILL "$u.scope" >/dev/null 2>&1
	fi
	kill -KILL $found_pids 2>/dev/null
	n=50
	while [ "$n" -gt 0 ] && alive $wait_on; do
		pause
		n=$((n - 1))
	done
	alive $wait_on && die 7 "$key is still running after being killed"
	return 0
}

if [ "$move" != never ]; then
	check_running
	case $found in
	'') ;;
	mine) take_over ;;
	*)
		if [ "$found" != here ] && { [ "$move" = auto ] || [ -n "$confirmed" ]; }; then
			take_over
		else
			say "found=$found"
			say "found_owner=$found_owner"
			say "found_pids=$found_pids"
			exit 6
		fi
		;;
	esac
fi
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
# the app, writes their PIDs and the bus address, records the app's exit
# status, which waypipe doesn't pass on, and stops the bus once the app is
# gone.
wrap='pidfile=$1 statusfile=$2 bus_daemon=$3 sd_run=$4 sd_ctl=$5 bus_unit=$6 scoped=$7; shift 7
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
# exits. waypipe and its X server (--xwls: xwayland-satellite, maybe
# Nix-wrapped, which runs Xwayland) do not count: they end with waypipe.
# Only builtins while looking, or they would count.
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
			case $c in waypipe | xwayland-satell | .xwayland-satel | Xwayland) ;; *) left=1; break ;; esac
		done <"$procs"
		[ -n "$left" ] || break
		sleep 0.2 2>/dev/null || sleep 1
	done
fi
# The app is gone, so its bus goes too: services the bus started (the portal)
# keep connections to the display open, and waypipe waits for those.
[ -z "$bus_pid" ] || kill -TERM "$bus_pid" 2>/dev/null
[ -z "$bus_unit" ] || "$sd_ctl" --user kill "$bus_unit.scope" </dev/null >/dev/null 2>&1
exit "$rc"'

setsid=$(find_tool setsid) || setsid=
inhibit_pid='' tail_pid='' watch_pid='' app_pid='' app_bus='' app_bus_pid=''

read_app() {
	[ -n "$app_pid" ] && return 0
	[ -f "$pidfile" ] || return 1
	{ IFS= read -r app_pid; IFS= read -r app_bus; IFS= read -r app_bus_pid; } <"$pidfile"
	[ -n "$app_pid" ]
}

# find_cg sets cg to the app's scope's cgroup, if it has a scope. It prints
# nothing, so it needs no redirection: a trap that ran during one would lose
# what it says to tether (moved=).
find_cg() {
	[ -n "$unit" ] || return 0
	[ -n "$cg" ] || cg=$(sdctl show --property=ControlGroup --value "$unit.scope" 2>/dev/null)
}

# scope_pids prints the PIDs in the app's scope, if it has one.
scope_pids() {
	find_cg
	[ -n "$cg" ] || return 0
	for d in /sys/fs/cgroup /sys/fs/cgroup/unified /sys/fs/cgroup/systemd; do
		[ -r "$d$cg/cgroup.procs" ] && { cat "$d$cg/cgroup.procs" 2>/dev/null; return 0; }
	done
}

# app_pids prints what's in the scope besides waypipe and its X server:
# the app, including processes that detached from it.
app_pids() {
	for p in $(scope_pids); do
		case $(cat "/proc/$p/comm" 2>/dev/null) in
		waypipe | xwayland-satell | .xwayland-satel | Xwayland) ;;
		*) echo "$p" ;;
		esac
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
	rm -f "$reg.$$" "$reg.$$.moved_to" "$pidfile" "$pidfile.tmp" "$statusfile" "$eof" "$log"
}

# flatpak_child prints the PID of the sandboxed app that flatpak run
# ($app_pid) started: SIGTERM to flatpak run itself doesn't reach it.
flatpak_child() {
	"$flatpak" ps --columns=pid,child-pid 2>/dev/null | while read -r p c; do
		[ "$p" = "$app_pid" ] && { echo "$c"; return; }
		pp=$(ppid_of "$p")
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
		# belong to a copy on the remote's own desktop. A native app is that
		# copy.
		if [ -n "$app_bus" ] && { [ "$dbus" = isolated ] || [ "$backend" = native ]; }; then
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
	if [ "$code" = 5 ]; then
		say "moved=1"
		[ -f "$reg.$$.moved_to" ] && say "moved_to=$(cat "$reg.$$.moved_to")"
	fi
	cleanup
	exit "$code"
}

# register writes the app's registry entry, for the move check.
register() {
	printf 'script_pid=%s\napp_pid=%s\nowner=%s\nowner_id=%s\nbackend=%s\nunit=%s\nstarted=%s\n' \
		"$$" "$app_pid" "$owner" "$owner_id" "$backend" "$unit" "$(date +%s)" >"$reg.$$" && mv -f "$reg.$$" "$reg"
}

# copy_output copies the app's output to the channel, and watches the
# channel for "stop" and EOF (see "run" below).
copy_output() {
	tail -n +1 -f "$log" >&2 2>/dev/null &
	tail_pid=$!
	${setsid:+"$setsid"} sh -c 'while IFS= read -r l; do [ "$l" = stop ] && kill -USR2 "$1"; done; : >"$2"; kill -HUP "$1"' \
		tether-app-watch $$ "$eof" <&3 >/dev/null 2>&1 &
	watch_pid=$!
	exec 3<&-
}

# --- native: run here ----------------------------------------------------
#
# An app on this machine's own display (tether's local host): no waypipe and
# no bus of its own. It's registered, so another machine can take it over,
# and tracked while this script runs. It doesn't depend on tether: when the
# channel goes, the script leaves it running. A "stop" line, or another
# machine taking it, quits it.

# native_end ends the script: leaving the app running, or with code 5 (moved)
# or patient (stop) set, quitting it first.
native_end() {
	trap '' HUP TERM INT USR1 USR2
	code=$1 patient=$2
	if [ -n "$code$patient" ] && app_running; then
		quit_app
		n=$((quit_timeout * 5))
		while app_running; do
			if [ -e "$eof" ]; then
				[ "$n" -gt 0 ] || break
				n=$((n - 1))
			fi
			pause
		done
	fi
	if [ "$code" = 5 ]; then
		say "moved=1"
		[ -f "$reg.$$.moved_to" ] && say "moved_to=$(cat "$reg.$$.moved_to")"
	fi
	cleanup
	exit "${code:-0}"
}

if [ "$backend" = native ]; then
	unit='' bus_unit=''
	if [ -n "$sd_run" ]; then
		unit=tether-native-$key-$$
		set -- "$sd_run" --user --scope --quiet --collect $sd_opts --unit="$unit" -- "$@"
	fi
	exec 3<&0
	${setsid:+"$setsid"} "$@" </dev/null >>"$log" 2>&1 &
	app_pid=$! app_bus=$DBUS_SESSION_BUS_ADDRESS
	trap '' PIPE
	trap 'native_end' HUP TERM INT
	trap 'native_end 5' USR1
	trap 'native_end "" patient' USR2
	copy_output
	register
	say "pid=$app_pid"
	find_cg
	wait "$app_pid"
	rc=$?
	while [ -n "$(app_pids)" ]; do
		pause
	done
	trap '' HUP TERM INT USR1 USR2
	say "app_exit=$rc"
	cleanup
	exit "$rc"
fi

# --- run -----------------------------------------------------------------

set -- sh -c "$wrap" tether-app-run "$pidfile" "$statusfile" "$bus_daemon" "$sd_run" "${sd_ctl:-}" "$bus_unit" "$unit" "$@"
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
trap 'shutdown 5 patient' USR1
trap 'shutdown "" patient' USR2

# The app's output goes to a file, not the channel, so the app doesn't die
# writing to a dead connection; copy_output copies it to the channel while
# it's up. A "stop" line from tether stops the app, waiting for it; closing
# the channel (the connection drops, or tether disconnects) stops it with
# the quit timeout.
copy_output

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
	register
	say "pid=$app_pid"
	find_cg # look the scope's cgroup up while it's there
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
