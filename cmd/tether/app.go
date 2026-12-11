package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/ryanmwright/tether/internal/api"
	"github.com/ryanmwright/tether/internal/tray"
)

func newAppCmd(g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "app",
		Short: "Run remote apps here, through waypipe",
		Long: "Run apps on a host and show their windows here, through waypipe:\n\n" +
			"  tether app run office/kate          an app from a profile (brings it up)\n" +
			"  tether app run devbox -- gedit x    any command, ad hoc (connects the host)\n\n" +
			"Windows open on this session's Wayland display. Stopping an app asks it to\n" +
			"quit, so it can offer to save first. Profiles list their apps in the config\n" +
			"([[profiles.NAME.apps]]). Needs waypipe here and on the host.",
	}
	cmd.AddCommand(newAppRunCmd(g), newAppLsCmd(g), newAppStopCmd(g), newAppLogsCmd(g), newAppImportCmd(g))
	return cmd
}

// appRunParams turns the arguments of `app run` into API params: one
// PROFILE/APP, or HOST and a command.
func appRunParams(args []string, dbus string, env, waypipeArgs []string) (api.AppRunParams, error) {
	var p api.AppRunParams
	if len(args) == 1 {
		profile, app, ok := strings.Cut(args[0], "/")
		if !ok || profile == "" || app == "" {
			return p, fmt.Errorf("%q: give PROFILE/APP, or HOST -- COMMAND", args[0])
		}
		if dbus != "" || len(env) > 0 || len(waypipeArgs) > 0 {
			return p, errors.New("--dbus, --env and --waypipe-arg are for ad-hoc commands; set a profile's app up in the config")
		}
		p.Profile, p.App = profile, app
	} else {
		if strings.Contains(args[0], "/") {
			return p, fmt.Errorf("%s: a profile's app takes no command, and flags go before it", args[0])
		}
		command := args[1:]
		if command[0] == "--" { // flags stop at HOST, so cobra leaves it in
			command = command[1:]
		}
		if len(command) == 0 {
			return p, errors.New("no command to run")
		}
		p.Host, p.Command, p.DBus, p.WaypipeArgs = args[0], command, dbus, waypipeArgs
		for _, kv := range env {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				return p, fmt.Errorf("--env %q: want KEY=VALUE", kv)
			}
			if p.Env == nil {
				p.Env = map[string]string{}
			}
			p.Env[k] = v
		}
	}
	// The windows go to this session's display, wherever the daemon runs.
	p.WaylandDisplay = os.Getenv("WAYLAND_DISPLAY")
	p.RuntimeDir = os.Getenv("XDG_RUNTIME_DIR")
	return p, nil
}

func newAppRunCmd(g *globalFlags) *cobra.Command {
	var dbus string
	var env, waypipeArgs []string
	var yes, force, notify bool
	cmd := &cobra.Command{
		Use:   "run (PROFILE/APP | HOST [--] COMMAND [ARG...])",
		Short: "Run an app from a profile, or a command on a host, with its windows here",
		Long: "Run an app from a profile, or a command on a host, and show its windows\n" +
			"here. Returns once the app runs on the remote, or with why it didn't. Flags\n" +
			"go before HOST; everything after HOST is the command.\n\n" +
			"A profile's app has one copy: if it's open elsewhere (on the host itself, or\n" +
			"shown on another machine), running it here offers to close it there first\n" +
			"(its move setting: \"ask\", \"auto\" or \"never\"). It's asked to quit, and is\n" +
			"left alone if it doesn't within its quit_timeout, unless --force.",
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) (err error) {
			var n *tray.Notifier
			if notify {
				if n, err = tray.NewNotifier(nil); err != nil {
					n = nil // no notification service: say it on stderr only
				} else {
					defer n.Close()
					defer func() {
						if err != nil && !errors.Is(err, errDeclined) {
							n.Show(tray.Notice{Key: "app-run", Summary: "Couldn't run " + appRunName(args), Body: err.Error(), Urgent: true})
						}
					}()
				}
			}
			params, err := appRunParams(args, dbus, env, waypipeArgs)
			if err != nil {
				return err
			}
			params.Confirm, params.Force = yes, force
			ctx := cmd.Context()
			c, err := g.connect(ctx)
			if err != nil {
				return err
			}
			defer c.Close()
			var res api.AppResult
			if err := c.Call(ctx, api.MethodAppRun, params, &res); err != nil {
				return err
			}
			if q := res.Confirm; q != nil {
				if n != nil {
					actx, cancel := context.WithTimeout(ctx, askTimeout)
					// The first sentence says where it is; the rest is the question.
					summary, body, _ := strings.Cut(q.Message, ". ")
					ok, err := n.Ask(actx, tray.Notice{Key: "app-run", Summary: strings.TrimSuffix(summary, "."), Body: body, Button: "Move it here"})
					cancel()
					if err != nil && !errors.Is(err, context.DeadlineExceeded) {
						return err
					}
					if !ok {
						return fmt.Errorf("%s: left where it is: %w", res.ID, errDeclined)
					}
				} else if !isTerminal(cmd.InOrStdin()) {
					fmt.Fprintln(cmd.ErrOrStderr(), q.Message)
					return fmt.Errorf("%s: not moved; run with --yes to move it here", res.ID)
				} else if !confirm(cmd, q.Message) {
					return fmt.Errorf("%s: left where it is", res.ID)
				}
				params.Confirm = true
				fmt.Fprintf(cmd.OutOrStdout(), "%s: closing it there...\n", res.ID)
				if err := c.Call(ctx, api.MethodAppRun, params, &res); err != nil {
					return err
				}
				if res.Confirm != nil {
					return fmt.Errorf("%s: still open elsewhere: %s", res.ID, res.Confirm.Message)
				}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s: running\n", res.ID)
			return nil
		},
	}
	cmd.Flags().SetInterspersed(false) // the command's own flags are its own
	cmd.Flags().StringVar(&dbus, "dbus", "", `D-Bus session for the app: "isolated" (default: a private bus) or "session" (the host desktop's)`)
	cmd.Flags().StringArrayVar(&env, "env", nil, "set KEY=VALUE in the app's environment (repeatable)")
	cmd.Flags().StringArrayVar(&waypipeArgs, "waypipe-arg", nil, "extra argument for the remote waypipe server, e.g. --waypipe-arg=--video=hw (repeatable)")
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "if it's open elsewhere, close it there and open it here without asking")
	cmd.Flags().BoolVar(&force, "force", false, "kill it where it's open if it doesn't quit in time")
	cmd.Flags().BoolVar(&notify, "notify", false, "ask and report through desktop notifications, not the terminal (for launchers; tether's .desktop entries use it)")
	return cmd
}

// askTimeout is how long app run --notify waits for an answer.
const askTimeout = 2 * time.Minute

// errDeclined: the user said no; nothing to report.
var errDeclined = errors.New("declined")

// appRunName is what app run's args name, for messages: the profile's app,
// or the command.
func appRunName(args []string) string {
	for i, a := range args {
		if a == "--" && i+1 < len(args) {
			return args[i+1]
		}
	}
	if len(args) > 1 {
		return args[1]
	}
	return args[0]
}

// isTerminal says whether r is an interactive terminal.
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	_, err := unix.IoctlGetTermios(int(f.Fd()), unix.TCGETS)
	return err == nil
}

// confirm asks a yes/no question on the terminal; no is the default.
func confirm(cmd *cobra.Command, question string) bool {
	fmt.Fprintf(cmd.OutOrStdout(), "%s [y/N] ", question)
	line, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return true
	}
	return false
}

func newAppLsCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "ls",
		Short: "List the apps active profiles offer, and those running",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			g.noAutostart = true
			c, err := g.connect(ctx)
			if err != nil {
				return err
			}
			defer c.Close()
			var st api.Status
			if err := c.Call(ctx, api.MethodStatus, nil, &st); err != nil {
				return err
			}
			if !hasApps(&st) {
				fmt.Fprintln(cmd.OutOrStdout(), "no apps: active profiles offer none, and none run")
				return nil
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			defer tw.Flush()
			printApps(tw, &st, false)
			return nil
		},
	}
}

func hasApps(st *api.Status) bool {
	for _, h := range st.Hosts {
		if len(h.Apps) > 0 {
			return true
		}
	}
	return false
}

// printApps writes the apps table, after a blank line if gap is set.
func printApps(tw io.Writer, st *api.Status, gap bool) {
	if gap {
		fmt.Fprintln(tw)
	}
	fmt.Fprintln(tw, "APP\tHOST\tFROM\tSTATE\tDETAIL")
	for _, h := range st.Hosts {
		for _, a := range h.Apps {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", a.ID, h.Title(), source(nonEmpty(a.Profile), a.Profile == ""), a.State, a.Detail())
		}
	}
}

func nonEmpty(s string) []string {
	if s == "" {
		return nil
	}
	return []string{s}
}

func newAppStopCmd(g *globalFlags) *cobra.Command {
	return &cobra.Command{
		Use:   "stop ID",
		Short: "Ask a running app to quit (it may ask to save first)",
		Long: "Ask a running app to quit. It may ask whether to save first, and takes as\n" +
			"long as that needs; `tether app ls` shows it as stopping until it's gone.\n" +
			"ID is as `tether app ls` shows it: PROFILE/APP, or HOST:NAME.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			g.noAutostart = true
			c, err := g.connect(ctx)
			if err != nil {
				return err
			}
			defer c.Close()
			var res api.AppResult
			if err := c.Call(ctx, api.MethodAppStop, api.AppStopParams{ID: args[0]}, &res); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s: asked to quit\n", res.ID)
			return nil
		},
	}
}

func newAppLogsCmd(g *globalFlags) *cobra.Command {
	var follow bool
	cmd := &cobra.Command{
		Use:   "logs ID",
		Short: "Show the output of an app's latest run",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			g.noAutostart = true
			c, err := g.connect(ctx)
			if err != nil {
				return err
			}
			defer c.Close()
			var st api.Status
			if err := c.Call(ctx, api.MethodStatus, nil, &st); err != nil {
				return err
			}
			a, ok := findApp(&st, args[0])
			if !ok {
				return fmt.Errorf("no app %q; see `tether app ls`", args[0])
			}
			if a.LogPath == "" {
				return fmt.Errorf("%s hasn't run yet", a.ID)
			}
			f, err := os.Open(a.LogPath)
			if err != nil {
				return err
			}
			defer f.Close()
			out := cmd.OutOrStdout()
			if _, err := io.Copy(out, f); err != nil {
				return err
			}
			if !follow {
				return nil
			}
			// Like tail -f: the daemon only ever appends.
			t := time.NewTicker(250 * time.Millisecond)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-t.C:
					if _, err := io.Copy(out, f); err != nil {
						return err
					}
				}
			}
		},
	}
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "keep printing new output")
	return cmd
}

func findApp(st *api.Status, id string) (api.AppStatus, bool) {
	for _, h := range st.Hosts {
		for _, a := range h.Apps {
			if a.ID == id {
				return a, true
			}
		}
	}
	return api.AppStatus{}, false
}
