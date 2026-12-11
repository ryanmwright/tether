# Reads a .desktop file and prints what the remote launch script needs from
# its [Desktop Entry] group, one key per line:
#
#   exec <the Exec words, each quoted for sh, field codes removed>
#   wmclass <StartupWMClass>
#   icon <Icon>
#
# ParseDesktopEntry in desktop.go does the same in Go; tests keep them in
# step. Written for POSIX awk (busybox, mawk and gawk).

function sq(s) {
	gsub(/\047/, "\047\\\047\047", s)
	return "\047" s "\047"
}

# unescape applies the escapes of a desktop file string value.
function unescape(s,    out, i, c, n) {
	out = ""
	for (i = 1; i <= length(s); i++) {
		c = substr(s, i, 1)
		if (c == "\\" && i < length(s)) {
			n = substr(s, ++i, 1)
			if (n == "s") c = " "
			else if (n == "n") c = "\n"
			else if (n == "t") c = "\t"
			else if (n == "r") c = "\r"
			else if (n == "\\") c = "\\"
			else c = "\\" n
		}
		out = out c
	}
	return out
}

# word is one Exec argument quoted for sh, or "" if it was only a field
# code. Field codes inside a word are removed; %% is a literal %.
function word(w, quoted) {
	if (!quoted && w ~ /^%[fFuUdDnNickvm]$/)
		return ""
	gsub(/%%/, "\001", w)
	gsub(/%[fFuUdDnNickvm]/, "", w)
	gsub(/\001/, "%", w)
	return " " sq(w)
}

# words splits an Exec value into arguments by the spec's quoting rules.
function words(s,    out, w, inq, have, quoted, i, c) {
	out = ""; w = ""; inq = 0; have = 0; quoted = 0
	for (i = 1; i <= length(s); i++) {
		c = substr(s, i, 1)
		if (inq) {
			if (c == "\\" && i < length(s)) { w = w substr(s, ++i, 1); continue }
			if (c == "\"") { inq = 0; continue }
			w = w c
			continue
		}
		if (c == "\"") { inq = 1; have = 1; quoted = 1; continue }
		if (c == " " || c == "\t" || c == "\n") {
			if (have) out = out word(w, quoted)
			w = ""; have = 0; quoted = 0
			continue
		}
		w = w c; have = 1
	}
	if (have) out = out word(w, quoted)
	return substr(out, 2)
}

{ sub(/\r$/, "") }
/^[ \t]*\[/ { group = $0; sub(/^[ \t]*/, "", group); sub(/[ \t]*$/, "", group); next }
group != "[Desktop Entry]" { next }
{
	eq = index($0, "=")
	if (eq == 0) next
	k = substr($0, 1, eq - 1); sub(/[ \t]*$/, "", k)
	v = substr($0, eq + 1); sub(/^[ \t]*/, "", v)
	if (k in seen) next
	seen[k] = 1
	if (k == "Exec") print "exec " words(unescape(v))
	else if (k == "StartupWMClass") print "wmclass " v
	else if (k == "Icon") print "icon " v
}
