package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/ryanmwright/tether/internal/api"
)

// appRunMsg is what app.run answered.
type appRunMsg struct {
	params api.AppRunParams
	title  string
	res    api.AppResult
	err    error
}

// appConfirm is the question shown when an app is open on another machine.
type appConfirm struct {
	params api.AppRunParams
	title  string
	q      api.AppConfirm
}

func (m Model) appStatus(host, id string) api.AppStatus {
	for _, a := range m.hostStatus(host).Apps {
		if a.ID == id {
			return a
		}
	}
	return api.AppStatus{ID: id, Name: id}
}

// appState is the dot an app's state gets.
func appState(s api.AppState) api.State {
	switch s {
	case api.AppRunning:
		return api.StateUp
	case api.AppStarting, api.AppStopping:
		return api.StatePending
	case api.AppElsewhere:
		return api.StateDegraded
	case api.AppFailed, api.AppLost:
		return api.StateError
	}
	return api.StateDown // available, exited
}

func appRunning(a api.AppStatus) bool {
	return a.State == api.AppRunning || a.State == api.AppStarting
}

// runApp asks the daemon to run an app on this session's display.
func (m Model) runApp(p api.AppRunParams, title string) tea.Cmd {
	p.WaylandDisplay, p.RuntimeDir = os.Getenv("WAYLAND_DISPLAY"), os.Getenv("XDG_RUNTIME_DIR")
	c := m.client
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
		defer cancel()
		var res api.AppResult
		err := c.Call(ctx, api.MethodAppRun, p, &res)
		return appRunMsg{params: p, title: title, res: res, err: err}
	}
}

// gotAppRun shows how a launch went, or asks whether to move the app here.
func (m Model) gotAppRun(msg appRunMsg) Model {
	switch {
	case msg.err != nil:
		m.flash, m.flashErr = "run "+msg.title+": "+msg.err.Error(), true
	case msg.res.Confirm != nil && msg.params.Confirm:
		m.flash, m.flashErr = msg.title+": still open elsewhere: "+msg.res.Confirm.Message, true
	case msg.res.Confirm != nil:
		m.mode, m.confirm = modeConfirm, appConfirm{params: msg.params, title: msg.title, q: *msg.res.Confirm}
	default:
		m.flash, m.flashErr = msg.title+" is running", false
	}
	return m
}

func (m Model) confirmKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	c := m.confirm
	switch msg.String() {
	case "y", "enter":
		c.params.Confirm = true
	case "f":
		c.params.Confirm, c.params.Force = true, true
	case "n", "esc", "q":
		m.mode = modeNormal
		m.flash, m.flashErr = c.title+": left where it is", false
		return m, nil
	default:
		return m, nil
	}
	m.mode = modeNormal
	m.flash, m.flashErr = c.title+": closing it there…", false
	return m, m.runApp(c.params, c.title)
}

func (m Model) confirmView() []string {
	c := m.confirm
	lines := []string{styleSection.Render("RUN " + strings.ToUpper(c.title)), ""}
	for line := range strings.SplitSeq(c.q.Message, ". ") {
		lines = append(lines, "  "+strings.TrimSuffix(line, ".")+".")
	}
	return append(lines, "",
		"  y  move it here: ask it to quit there (it may ask to save), then open it here",
		"  f  the same, but kill it there if it doesn't quit in time",
		"  n  leave it where it is")
}

// toggleApp runs a profile's app that isn't running.
func (m Model) toggleApp(r row) (tea.Model, tea.Cmd) {
	a := m.appStatus(r.host, r.name)
	switch {
	case appRunning(a):
		m.flash = a.Title() + " is running — x asks it to quit"
	case a.State == api.AppStopping:
		m.flash = a.Title() + " is quitting"
	case a.Profile == "":
		m.flash, m.flashErr = a.Title()+" was run ad hoc; a on the host runs a command again", true
	default:
		m.flash, m.flashErr = "starting "+a.Title()+" on "+m.title(r.host)+"…", false
		return m, m.runApp(api.AppRunParams{Profile: a.Profile, App: a.Name}, a.Title())
	}
	return m, nil
}

// removeApp asks a running app to quit.
func (m Model) removeApp(r row) (tea.Model, tea.Cmd) {
	a := m.appStatus(r.host, r.name)
	switch {
	case appRunning(a):
		return m, m.call("asked "+a.Title()+" to quit", api.MethodAppStop, api.AppStopParams{ID: a.ID})
	case a.State == api.AppStopping:
		m.flash = a.Title() + " is already quitting (it may be asking to save)"
	case a.Profile != "":
		m.flash, m.flashErr = fmt.Sprintf("%s comes from profile %s; take it out of the config to remove it", a.Title(), a.Profile), true
	default:
		m.flash = a.Title() + " isn't running"
	}
	return m, nil
}

var dbusChoices = []string{"private", "the host's session"}

// openAppForm opens the form for running a command on host, its windows
// shown here.
func openAppForm(m *Model, name string) tea.Cmd {
	host := m.title(name)
	f := form{title: "RUN AN APP ON " + host + ", ITS WINDOWS HERE", fields: []formField{
		textField("Command", "e.g. kate --new", "", "as you'd type it in a shell on "+host),
		choiceField("D-Bus", "←/→ private: its own bus, so it starts its own instance; session: "+host+"'s desktop", dbusChoices...),
		textField("Environment", "KEY=VALUE …", "", "optional"),
	}}
	f.build = func(v formValues) (formResult, error) {
		command, err := splitCommand(v.get(0, ""))
		if err != nil {
			return formResult{}, err
		}
		if len(command) == 0 {
			return formResult{}, errors.New("enter the command to run")
		}
		p := api.AppRunParams{Host: name, Command: command, DBus: "isolated",
			WaylandDisplay: os.Getenv("WAYLAND_DISPLAY"), RuntimeDir: os.Getenv("XDG_RUNTIME_DIR")}
		bus := "its own D-Bus"
		if v[1] == dbusChoices[1] {
			p.DBus, bus = "session", host+"'s D-Bus session"
		}
		for _, kv := range strings.Fields(v.get(2, "")) {
			k, val, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				return formResult{}, fmt.Errorf("environment: %q isn't KEY=VALUE", kv)
			}
			if p.Env == nil {
				p.Env = map[string]string{}
			}
			p.Env[k] = val
		}
		return formResult{
			preview: fmt.Sprintf("%s on %s, windows here, %s", strings.Join(command, " "), host, bus),
			done:    command[0] + " is running on " + host,
			method:  api.MethodAppRun,
			params:  p,
		}, nil
	}
	return m.openForm(f)
}

// splitCommand splits a command line into words, as a shell would without
// expanding anything: 'single' and "double" quotes, and \ escapes.
func splitCommand(s string) ([]string, error) {
	var words []string
	var word strings.Builder
	inWord := false
	var quote rune
	escaped := false
	for _, r := range s {
		switch {
		case escaped:
			word.WriteRune(r)
			escaped = false
		case quote == '\'':
			if r == '\'' {
				quote = 0
			} else {
				word.WriteRune(r)
			}
		case quote == '"':
			switch r {
			case '"':
				quote = 0
			case '\\':
				escaped = true
			default:
				word.WriteRune(r)
			}
		case r == '\\':
			escaped, inWord = true, true
		case r == '\'' || r == '"':
			quote, inWord = r, true
		case r == ' ' || r == '\t':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unmatched %c", quote)
	}
	if escaped {
		return nil, errors.New("a \\ at the end")
	}
	if inWord {
		words = append(words, word.String())
	}
	return words, nil
}
