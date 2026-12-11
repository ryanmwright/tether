package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/ryanmwright/tether/internal/api"
	"github.com/ryanmwright/tether/internal/config"
)

func newAppImportCmd(g *globalFlags) *cobra.Command {
	var profile, name string
	var write, all bool
	cmd := &cobra.Command{
		Use:   "import HOST [ENTRY]",
		Short: "List the apps installed on a host, or add one to a profile",
		Long: "With only HOST, list the apps installed there: their .desktop entries, and\n" +
			"how tether would run each (a command, a Flatpak, or a JetBrains Toolbox IDE by\n" +
			"its entry, which Toolbox keeps up to date).\n\n" +
			"With ENTRY (an ID from that list), print the config for the app, with the\n" +
			"app_id its windows will have, and fetch its icon; --write adds it to the\n" +
			"config file and reloads it. It goes in the profile on HOST (--profile if\n" +
			"there are several; a new profile named after HOST if there's none).",
		Args: cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			out := cmd.OutOrStdout()
			host := args[0]
			if len(args) == 1 {
				if profile != "" || name != "" || write {
					return errors.New("--profile, --name and --write go with an ENTRY")
				}
				c, err := g.connect(ctx)
				if err != nil {
					return err
				}
				defer c.Close()
				var res api.AppImportResult
				if err := c.Call(ctx, api.MethodAppImport, api.AppImportParams{Host: host, All: all}, &res); err != nil {
					return err
				}
				if len(res.Entries) == 0 {
					fmt.Fprintf(out, "no apps found on %s\n", host)
					return nil
				}
				tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
				fmt.Fprintln(tw, "ENTRY\tKIND\tNAME")
				for _, e := range res.Entries {
					fmt.Fprintf(tw, "%s\t%s\t%s\n", e.ID, entryKind(e), e.Name)
				}
				tw.Flush()
				fmt.Fprintf(out, "\nAdd one with `tether app import %s ENTRY --write`.\n", host)
				return nil
			}

			cfg, err := config.Load(g.config)
			if err != nil {
				return err
			}
			id := args[1]
			prof, newProfile, err := importProfile(cfg, host, profile)
			if err != nil {
				return err
			}
			if name == "" {
				name = appNameFor(id)
			}
			for _, a := range cfg.Profiles[prof].Apps {
				if a.Name == name {
					return fmt.Errorf("profile %s already has an app named %s; give this one another with --name", prof, name)
				}
			}

			c, err := g.connect(ctx)
			if err != nil {
				return err
			}
			defer c.Close()
			var res api.AppImportResult
			params := api.AppImportParams{Host: host, ID: id, Profile: prof, Name: name}
			if err := c.Call(ctx, api.MethodAppImport, params, &res); err != nil {
				return err
			}
			if len(res.Entries) == 0 {
				return fmt.Errorf("no app %s on %s", id, host)
			}
			e := res.Entries[0]
			if e.Problem != "" {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s won't run as it is: %s\n", id, e.Problem)
			}
			newHost := ""
			if newProfile {
				newHost = host
			}
			snippet := appSnippet(prof, newHost, name, e)
			if !write {
				fmt.Fprint(out, snippet)
				return nil
			}
			if err := appendConfig(g.config, snippet); err != nil {
				fmt.Fprint(out, snippet)
				return err
			}
			fmt.Fprintf(out, "added %s/%s to %s\n", prof, name, g.config)
			var rr api.ReloadResult
			if err := c.Call(ctx, api.MethodReload, nil, &rr); err != nil {
				return fmt.Errorf("reloading the config: %w", err)
			}
			if e.Problem == "" {
				fmt.Fprintf(out, "run it with `tether app run %s/%s`\n", prof, name)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&profile, "profile", "", "the profile to add the app to (default: the one on HOST)")
	cmd.Flags().StringVar(&name, "name", "", "the app's name in the profile (default: from ENTRY)")
	cmd.Flags().BoolVar(&write, "write", false, "add the app to the config file and reload it, rather than print it")
	cmd.Flags().BoolVar(&all, "all", false, "list hidden entries too (NoDisplay, and ones that run in a terminal)")
	return cmd
}

// entryKind says how tether would run e, for the list.
func entryKind(e api.AppEntry) string {
	kind := "command"
	switch {
	case e.Flatpak != "":
		kind = "flatpak"
	case e.JetBrains:
		kind = "toolbox"
	case e.DesktopEntry != "":
		kind = "entry"
	}
	if e.Hidden {
		kind += " (hidden)"
	}
	return kind
}

// importProfile is the profile an app from host goes in: the one asked for,
// or the only one on host, or else a new one named after host (newProfile).
func importProfile(cfg *config.Config, host, asked string) (name string, newProfile bool, err error) {
	if asked != "" {
		p, ok := cfg.Profiles[asked]
		switch {
		case !ok:
			return asked, true, nil
		case p.Host != host:
			return "", false, fmt.Errorf("profile %s is on %s, not %s", asked, p.Host, host)
		}
		return asked, false, nil
	}
	var on []string
	for pname, p := range cfg.Profiles {
		if p.Host == host {
			on = append(on, pname)
		}
	}
	switch len(on) {
	case 0:
		if _, taken := cfg.Profiles[host]; taken {
			return "", false, fmt.Errorf("no profile on %s, and profile %s is on another host; pick one with --profile", host, host)
		}
		return host, true, nil
	case 1:
		return on[0], false, nil
	}
	slices.Sort(on)
	return "", false, fmt.Errorf("profiles %s are on %s; pick one with --profile", strings.Join(on, ", "), host)
}

var (
	notName   = regexp.MustCompile(`[^a-z0-9]+`)
	hashLike  = regexp.MustCompile(`^[0-9a-f]*[0-9][0-9a-f]*$`)
	reverseDN = regexp.MustCompile(`^[^.]+\.[^.]+\..+$`)
)

// appNameFor is a name for the app in desktop entry id: the last part of a
// reverse-DNS ID (org.kde.kate: kate), the product of a Toolbox IDE
// (jetbrains-datagrip-a1b2c3: datagrip), or else the ID, cut down to what
// app names may have.
func appNameFor(id string) string {
	n := strings.ToLower(id)
	if rest, ok := strings.CutPrefix(n, "jetbrains-"); ok {
		parts := strings.Split(rest, "-")
		for len(parts) > 1 && hashLike.MatchString(parts[len(parts)-1]) {
			parts = parts[:len(parts)-1]
		}
		n = strings.Join(parts, "-")
	} else if reverseDN.MatchString(n) {
		n = n[strings.LastIndexByte(n, '.')+1:]
	}
	n = strings.Trim(notName.ReplaceAllString(n, "-"), "-")
	if n == "" {
		return "app"
	}
	return n
}

// appSnippet is the config for app name, made from e, in profile; with the
// profile itself, on newHost, if that's set.
func appSnippet(profile, newHost, name string, e api.AppEntry) string {
	var b strings.Builder
	key := tomlKey(profile)
	if newHost != "" {
		fmt.Fprintf(&b, "[profiles.%s]\nhost = %s\n\n", key, tomlString(newHost))
	}
	fmt.Fprintf(&b, "[[profiles.%s.apps]]\n", key)
	fmt.Fprintf(&b, "name = %s\n", tomlString(name))
	if e.Name != "" {
		fmt.Fprintf(&b, "label = %s\n", tomlString(e.Name))
	}
	switch {
	case e.Flatpak != "":
		fmt.Fprintf(&b, "flatpak = %s\n", tomlString(e.Flatpak))
	case e.DesktopEntry != "":
		fmt.Fprintf(&b, "desktop_entry = %s\n", tomlString(e.DesktopEntry))
	default:
		q := make([]string, len(e.Command))
		for i, a := range e.Command {
			q[i] = tomlString(a)
		}
		fmt.Fprintf(&b, "command = [%s]\n", strings.Join(q, ", "))
	}
	// The app_id is worked out again at each launch, matching what the
	// window may have (toolkits differ: the aliases); app_id = ... would
	// pin it to one, so it's only noted here.
	switch {
	case e.AppID == "":
	case e.AppIDFrom == "binary":
		fmt.Fprintf(&b, "# app_id: guessed %q from the command's name; if the taskbar shows a generic icon,\n"+
			"# set app_id to the window's (Plasma: window rules → Detect Window Properties)\n", e.AppID)
	default:
		also := ""
		if len(e.AppIDAlts) > 0 {
			also = " (or " + strings.Join(e.AppIDAlts, ", ") + ")"
		}
		fmt.Fprintf(&b, "# windows: app_id %s%s, found at each launch\n", e.AppID, also)
	}
	if e.JetBrains {
		b.WriteString("# JetBrains IDEs draw on Wayland only with -Dawt.toolkit.name=WLToolkit in their\n" +
			"# VM options on the remote (Help → Edit Custom VM Options there)\n")
	}
	return b.String()
}

var bareKey = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func tomlKey(s string) string {
	if bareKey.MatchString(s) {
		return s
	}
	return tomlString(s)
}

// tomlString quotes s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\n':
			b.WriteString(`\n`)
		case '\t':
			b.WriteString(`\t`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04X`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

// appendConfig adds snippet at the end of the config file at path, if the
// result is a valid config, leaving the rest as it was.
func appendConfig(path, snippet string) error {
	old, err := os.ReadFile(path)
	mode := fs.FileMode(0o600)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	default:
		if fi, err := os.Stat(path); err == nil {
			mode = fi.Mode().Perm()
		}
	}
	var b bytes.Buffer
	b.Write(old)
	if len(old) > 0 {
		if !bytes.HasSuffix(old, []byte("\n")) {
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	b.WriteString(snippet)
	if _, err := config.Parse(b.Bytes()); err != nil {
		return fmt.Errorf("%s would be invalid with the app, so it's unchanged: %w", path, err)
	}
	// Write through a symlink, to its target; one into the Nix store is
	// home-manager's (programs.tether.settings), and read-only.
	target := path
	if t, err := filepath.EvalSymlinks(path); err == nil {
		target = t
	}
	if strings.HasPrefix(target, "/nix/store/") {
		return fmt.Errorf("%s comes from Nix (home-manager's programs.tether.settings): add the app there", path)
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".config-*.toml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, &b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), target)
}
