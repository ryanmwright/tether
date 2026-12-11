package waypipe

import (
	"strings"
)

// DesktopEntry is what tether uses from a .desktop file's [Desktop Entry]
// group.
type DesktopEntry struct {
	Name           string
	Exec           []string // the command, field codes removed
	Icon           string
	StartupWMClass string

	Type                        string
	NoDisplay, Hidden, Terminal bool
	Flatpak                     string // X-Flatpak: the app ID of a Flatpak's exported entry
}

// ParseDesktopEntry reads a .desktop file, as desktop.awk does on the remote.
// Exec is split by the Desktop Entry spec's quoting rules, and field codes
// (%f, %U, ...) are removed.
func ParseDesktopEntry(content string) DesktopEntry {
	var e DesktopEntry
	group := ""
	seen := map[string]bool{}
	for line := range strings.Lines(content) {
		line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		if t := strings.TrimLeft(line, " \t"); strings.HasPrefix(t, "[") {
			group = strings.TrimRight(t, " \t")
			continue
		}
		if group != "[Desktop Entry]" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimRight(k, " \t"), strings.TrimLeft(v, " \t")
		if seen[k] {
			continue
		}
		seen[k] = true
		switch k {
		case "Name":
			e.Name = unescapeValue(v)
		case "Exec":
			e.Exec = splitExec(unescapeValue(v))
		case "Icon":
			e.Icon = v
		case "StartupWMClass":
			e.StartupWMClass = v
		case "Type":
			e.Type = v
		case "NoDisplay":
			e.NoDisplay = v == "true"
		case "Hidden":
			e.Hidden = v == "true"
		case "Terminal":
			e.Terminal = v == "true"
		case "X-Flatpak":
			e.Flatpak = v
		}
	}
	return e
}

// unescapeValue applies the escapes of a desktop file string value.
func unescapeValue(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' || i == len(s)-1 {
			b.WriteByte(c)
			continue
		}
		i++
		switch s[i] {
		case 's':
			b.WriteByte(' ')
		case 'n':
			b.WriteByte('\n')
		case 't':
			b.WriteByte('\t')
		case 'r':
			b.WriteByte('\r')
		case '\\':
			b.WriteByte('\\')
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// fieldCodes are the Exec field codes, current and deprecated.
const fieldCodes = "fFuUdDnNickvm"

func splitExec(s string) []string {
	var (
		args              []string
		w                 strings.Builder
		inq, have, quoted bool
	)
	flush := func() {
		if have {
			if a, ok := execWord(w.String(), quoted); ok {
				args = append(args, a)
			}
		}
		w.Reset()
		have, quoted = false, false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inq && c == '\\' && i < len(s)-1:
			i++
			w.WriteByte(s[i])
		case inq && c == '"':
			inq = false
		case inq:
			w.WriteByte(c)
		case c == '"':
			inq, have, quoted = true, true, true
		case c == ' ' || c == '\t' || c == '\n':
			flush()
		default:
			w.WriteByte(c)
			have = true
		}
	}
	flush()
	return args
}

// execWord removes field codes from an Exec argument. An unquoted argument
// that was only a field code goes away.
func execWord(w string, quoted bool) (string, bool) {
	if !quoted && len(w) == 2 && w[0] == '%' && strings.IndexByte(fieldCodes, w[1]) >= 0 {
		return "", false
	}
	var b strings.Builder
	for i := 0; i < len(w); i++ {
		if w[i] == '%' && i < len(w)-1 {
			switch n := w[i+1]; {
			case n == '%':
				b.WriteByte('%')
				i++
				continue
			case strings.IndexByte(fieldCodes, n) >= 0:
				i++
				continue
			}
		}
		b.WriteByte(w[i])
	}
	return b.String(), true
}
