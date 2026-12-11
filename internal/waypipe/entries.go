package waypipe

import (
	"path"
	"slices"
	"strings"

	"github.com/ryanmwright/tether/internal/remotesh"
)

// entriesScript lists the remote's .desktop entries, for `tether app
// import`: for each desktop file ID (or only ID $1), the first file with
// it, in the directories the launch script looks in and in the same order,
// as "entry<TAB>ID<TAB>path", followed by the [Desktop Entry] keys tether
// reads, each as "<TAB>Key=Value".
const entriesScript = `only=$1
set -f
dirs="${XDG_DATA_HOME:-$HOME/.local/share}:${XDG_DATA_DIRS:-/usr/local/share:/usr/share}"
dirs="$dirs:$HOME/.local/share/flatpak/exports/share:/var/lib/flatpak/exports/share"
IFS=:
for d in $dirs; do
	[ -n "$d" ] && [ -d "$d/applications" ] || continue
	set +f
	for f in "$d"/applications/*.desktop; do
		[ -f "$f" ] && printf '%s\n' "$f"
	done
	set -f
done | awk -v only="$only" '
{
	f = $0; id = f; sub(/.*\//, "", id); sub(/\.desktop$/, "", id)
	if (id in seen || (only != "" && id != only)) next
	seen[id] = 1
	print "entry\t" id "\t" f
	g = ""
	while ((getline line < f) > 0) {
		sub(/\r$/, "", line)
		if (line ~ /^[ \t]*\[/) { g = line; gsub(/^[ \t]+|[ \t]+$/, "", g); continue }
		if (g != "[Desktop Entry]") continue
		if (line ~ /^(Name|Exec|Icon|StartupWMClass|Type|NoDisplay|Hidden|Terminal|X-Flatpak)[ \t]*=/) {
			gsub(/\t/, " ", line)
			print "\t" line
		}
	}
	close(f)
}'
`

// EntriesCommand lists the remote's .desktop entries (see ParseEntries);
// only entry id, if it's set.
func EntriesCommand(id string) string {
	return remotesh.Command("tether-entries", profileHeader+entriesScript, id)
}

// RemoteEntry is a .desktop entry on the remote.
type RemoteEntry struct {
	ID   string // the desktop file ID: the file's name without .desktop
	File string
	DesktopEntry
}

// ParseEntries reads EntriesCommand's output.
func ParseEntries(out string) []RemoteEntry {
	var (
		entries []RemoteEntry
		body    strings.Builder
	)
	flush := func() {
		if len(entries) > 0 {
			entries[len(entries)-1].DesktopEntry = ParseDesktopEntry(body.String())
		}
		body.Reset()
		body.WriteString("[Desktop Entry]\n")
	}
	for line := range strings.Lines(out) {
		line = strings.TrimSuffix(line, "\n")
		if kv, ok := strings.CutPrefix(line, "\t"); ok {
			if len(entries) > 0 {
				body.WriteString(kv)
				body.WriteByte('\n')
			}
			continue
		}
		rest, ok := strings.CutPrefix(line, "entry\t")
		if !ok {
			continue
		}
		id, file, ok := strings.Cut(rest, "\t")
		if !ok || id == "" {
			continue
		}
		flush()
		entries = append(entries, RemoteEntry{ID: id, File: file})
	}
	flush()
	return entries
}

// Launchable says whether the entry starts an app: an application with a
// command, not deleted (Hidden).
func (e RemoteEntry) Launchable() bool {
	return e.Type == "Application" && !e.Hidden && len(e.Exec) > 0
}

// Listed says whether a menu would show the entry: it's launchable, not
// NoDisplay, and not run in a terminal.
func (e RemoteEntry) Listed() bool { return e.Launchable() && !e.NoDisplay && !e.Terminal }

// FlatpakID is the app ID of the Flatpak the entry runs, if it runs one:
// X-Flatpak, which Flatpak's exported entries have, or else the app in its
// `flatpak run` command.
func (e RemoteEntry) FlatpakID() string {
	if e.Flatpak != "" {
		return e.Flatpak
	}
	if len(e.Exec) >= 2 && path.Base(e.Exec[0]) == "flatpak" && e.Exec[1] == "run" {
		for _, a := range e.Exec[2:] {
			if !strings.HasPrefix(a, "-") {
				return a
			}
		}
	}
	return ""
}

// JetBrains says whether the entry is a JetBrains IDE that Toolbox
// installed.
func (e RemoteEntry) JetBrains() bool {
	return strings.HasPrefix(e.ID, "jetbrains-") ||
		len(e.Exec) > 0 && strings.Contains(e.Exec[0], "/JetBrains/Toolbox/")
}

// Import is how an app config should run the entry's app: a Flatpak by its
// app ID; a Toolbox IDE by its entry, which Toolbox keeps up to date as the
// IDE's paths change; anything else by its command. A command in the Nix
// store goes by its name, as its path changes with each update: the caller
// should check that the name runs on the remote, and otherwise use the
// entry (KindDesktopEntry, ID).
func (e RemoteEntry) Import() (kind Kind, target string, argv []string) {
	if id := e.FlatpakID(); id != "" {
		return KindFlatpak, id, nil
	}
	if e.JetBrains() || len(e.Exec) == 0 {
		return KindDesktopEntry, e.ID, nil
	}
	argv = append([]string(nil), e.Exec...)
	if strings.HasPrefix(argv[0], "/nix/store/") {
		argv[0] = path.Base(argv[0])
	}
	// Kate and KWrite fork into the background unless they're told to
	// block: tracking them would then need user systemd's scopes (T0).
	switch path.Base(argv[0]) {
	case "kate", "kwrite":
		if !slices.Contains(argv, "-b") && !slices.Contains(argv, "--block") {
			argv = slices.Insert(argv, 1, "-b")
		}
	}
	return KindCommand, "", argv
}
