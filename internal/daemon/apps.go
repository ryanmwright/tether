package daemon

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ryanmwright/tether/internal/api"
	"github.com/ryanmwright/tether/internal/config"
	"github.com/ryanmwright/tether/internal/forward"
	"github.com/ryanmwright/tether/internal/openssh"
	"github.com/ryanmwright/tether/internal/rpc"
	"github.com/ryanmwright/tether/internal/waypipe"
)

const (
	// An app that exits 0 this soon after starting most likely handed its
	// work to a copy already running on the remote.
	handoffWindow = 3 * time.Second
	// on-failure restarts give up after this many failures in the window.
	restartLimit  = 3
	restartWindow = time.Minute
	// After the quit timeout, the launch script takes up to ~3s to stop
	// waypipe; this leaves room for that and the round trip.
	appStopGrace = 5 * time.Second
	appLogsKept  = 5
	// How long app.run waits for the remote app to start.
	appStartTimeout = 30 * time.Second
)

const handoffMsg = "exited immediately — probably handed off to an instance already running on the remote; close it there or see Troubleshooting"

// wantApp is an app a host offers: from an active profile.
type wantApp struct {
	app     config.App
	profile string
}

// appState is what status shows about an app. Guarded by session.mu.
type appState struct {
	state    api.AppState
	app      config.App
	profile  string // empty for an ad-hoc launch
	started  time.Time
	exitCode *int
	err      string
	logPath  string
	// display and runtimeDir are where it was last shown, for restarts.
	display, runtimeDir string
	// restartable: it stopped in a way restart = "on-failure" relaunches.
	restartable bool
	failures    []time.Time // recent abnormal exits
}

func (st *appState) adhoc() bool { return st.profile == "" }

// active says whether the app is running, or on its way up or down.
func (st *appState) active() bool {
	switch st.state {
	case api.AppStarting, api.AppRunning, api.AppStopping:
		return true
	}
	return false
}

// appRuntime is the session's apps. Only the session goroutine uses it.
type appRuntime struct {
	client     *waypipe.Client
	fwd        *forward.Spec // the forward of the remote socket to the client's
	procs      map[string]*appProc
	autostarts map[string]bool // autostarted on this connection while wanted
	pending    []appRequest    // waiting for the connection
	// The connection whose app entries are refreshed, and which ones were.
	entriesFor  *openssh.Master
	entriesDone map[string]bool
}

func newAppRuntime() *appRuntime {
	return &appRuntime{procs: map[string]*appProc{}, autostarts: map[string]bool{}}
}

// appProc is one run of the launch script over the connection.
type appProc struct {
	id          string
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	start       time.Time
	quitTimeout time.Duration
	stopping    bool // asked to stop; session goroutine only

	started chan struct{} // closed once the app runs remotely, or the script ended
	done    chan struct{} // closed when the script has ended

	mu       sync.Mutex
	out      waypipe.Output
	ready    time.Time // when the script said the app is up
	lastErr  string    // the script's last complaint on stderr
	exitCode int       // once done; -1 if ssh was killed
	once     sync.Once
}

func (p *appProc) markStarted() { p.once.Do(func() { close(p.started) }) }

// appRequest asks the session to launch or stop an app.
type appRequest struct {
	launch *appLaunch
	stop   string // the ID to stop
	reply  chan appReply
}

type appLaunch struct {
	id                  string
	app                 config.App
	profile             string
	display, runtimeDir string // the caller's; empty to find one
	// move says what to do when the app is open elsewhere already;
	// confirm says the user agreed to move it here, and force to kill it
	// if it doesn't quit.
	move           config.MoveMode
	confirm, force bool
	native         bool // on the local host: run here, natively
}

type appReply struct {
	proc *appProc
	err  error
}

// requestApp hands r to the session goroutine and waits for its answer.
func (s *session) requestApp(ctx context.Context, r appRequest) (*appProc, error) {
	r.reply = make(chan appReply, 1)
	select {
	case s.appReq <- r:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case rep := <-r.reply:
		return rep.proc, rep.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// handleAppRequest answers r, or holds it until the connection that's on
// its way is up.
func (s *session) handleAppRequest(ctx context.Context, m *openssh.Master, rt *appRuntime, r appRequest) {
	if m == nil {
		s.mu.Lock()
		connecting := s.want.dest != "" && s.state == api.StatePending
		s.mu.Unlock()
		if connecting && r.launch != nil {
			rt.pending = append(rt.pending, r)
			return
		}
		r.reply <- appReply{err: s.notConnected()}
		return
	}
	if r.launch != nil {
		p, err := s.launchApp(ctx, m, rt, *r.launch)
		r.reply <- appReply{proc: p, err: err}
		return
	}
	p := rt.procs[r.stop]
	if p == nil {
		r.reply <- appReply{err: fmt.Errorf("%s isn't running", r.stop)}
		return
	}
	s.stopApp(p)
	r.reply <- appReply{proc: p}
}

// flushPendingApps answers requests held for the connection: launches them
// once it's up, or fails them once it has failed.
func (s *session) flushPendingApps(ctx context.Context, m *openssh.Master, rt *appRuntime) {
	if len(rt.pending) == 0 {
		return
	}
	s.mu.Lock()
	connecting := s.want.dest != "" && s.state == api.StatePending
	s.mu.Unlock()
	if m == nil && connecting {
		return
	}
	pending := rt.pending
	rt.pending = nil
	for _, r := range pending {
		s.handleAppRequest(ctx, m, rt, r)
	}
}

func (s *session) notConnected() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != "" {
		return fmt.Errorf("%s isn't connected: %s", s.name, s.err)
	}
	return fmt.Errorf("%s isn't connected", s.name)
}

// syncApps stops apps that are no longer wanted and starts autostart apps
// and on-failure apps that need it. It reports whether something failed in
// a way worth retrying.
func (s *session) syncApps(ctx context.Context, m *openssh.Master, w want, rt *appRuntime) (failed bool) {
	select {
	case <-m.Done():
		return false // lost; handled once the loop sees it
	default:
	}
	for _, id := range slices.Sorted(maps.Keys(rt.procs)) {
		p := rt.procs[id]
		if _, ok := w.apps[id]; !ok && !p.stopping && !isAdhocApp(id) {
			s.log.Info("app no longer offered, stopping it", "app", id)
			s.stopApp(p)
		}
	}
	for id := range rt.autostarts {
		if _, ok := w.apps[id]; !ok {
			delete(rt.autostarts, id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(w.apps)) {
		if rt.procs[id] != nil {
			continue
		}
		wa := w.apps[id]
		st := s.appSnapshot(id)
		// Launches nobody asked for just now don't take the app from where
		// it's open: it shows as elsewhere instead.
		launch := appLaunch{id: id, app: wa.app, profile: wa.profile, display: st.display, runtimeDir: st.runtimeDir,
			move: config.MoveAsk}
		if wa.app.MoveMode() == config.MoveNever {
			launch.move = config.MoveNever
		}
		switch {
		case st.state == api.AppElsewhere:
			// Only an explicit launch takes it back.
		case wa.app.Autostart && !rt.autostarts[id]:
			s.log.Info("autostarting app", "app", id)
			if _, err := s.launchApp(ctx, m, rt, launch); err != nil {
				failed = true // e.g. no display yet: try again later
				continue
			}
			rt.autostarts[id] = true
		case wa.app.RestartPolicy() == config.RestartOnFailure && st.restartable:
			if n := recentFailures(st.failures); n >= restartLimit {
				s.updateApp(id, func(st *appState) {
					st.restartable = false
					st.err = fmt.Sprintf("%s (gave up after %d failures in %v)", st.err, n, restartWindow)
				})
				continue
			}
			s.log.Info("restarting app", "app", id)
			if _, err := s.launchApp(ctx, m, rt, launch); err != nil {
				failed = true
			}
		}
	}
	return failed
}

func recentFailures(times []time.Time) int {
	n := 0
	for _, t := range times {
		if time.Since(t) < restartWindow {
			n++
		}
	}
	return n
}

func isAdhocApp(id string) bool { return strings.Contains(id, ":") }

// launchApp starts the launch script for l, setting up the waypipe client
// and forward first if they aren't up. It returns without waiting for the
// app.
func (s *session) launchApp(ctx context.Context, m *openssh.Master, rt *appRuntime, l appLaunch) (*appProc, error) {
	if p := rt.procs[l.id]; p != nil {
		if p.stopping {
			return nil, fmt.Errorf("%s is stopping; try again once it has", l.id)
		}
		return p, nil // already running here
	}
	w := s.currentWant()
	p, err := s.startApp(ctx, m, w, rt, l)
	if err != nil {
		s.log.Warn("app launch failed", "app", l.id, "err", err)
		s.updateApp(l.id, func(st *appState) {
			*st = appState{state: api.AppFailed, app: l.app, profile: l.profile, err: err.Error(),
				display: l.display, runtimeDir: l.runtimeDir, failures: st.failures}
		})
		if len(rt.procs) == 0 {
			s.stopAppTransport(m, rt)
		}
		return nil, err
	}
	rt.procs[l.id] = p
	return p, nil
}

func (s *session) startApp(ctx context.Context, m *openssh.Master, w want, rt *appRuntime, l appLaunch) (*appProc, error) {
	// On the local host, the app runs natively, on this machine's display.
	native := m.IsLocal()
	var remote, display string
	var err error
	if native {
		if display, err = nativeDisplay(l.display, l.runtimeDir); err != nil {
			return nil, err
		}
	} else if remote, err = s.ensureAppTransport(ctx, m, w, rt, l.display, l.runtimeDir); err != nil {
		return nil, err
	}
	wa := appScript(l.app, w)
	wa.Native, wa.Display, wa.Socket, wa.Owner, wa.OwnerID = native, display, remote, s.owner, s.gpgID
	wa.Move, wa.Confirmed, wa.Force = string(cmp.Or(l.move, config.MoveNever)), l.confirm, l.force
	if !native && w.desktopEntries {
		// Before the app starts, so its window finds its taskbar icon.
		if key := s.resolveEntry(ctx, m, w, l.id, l.app, wa); key != "" && wa.Key == "" {
			wa.Key = key
		}
	}

	logPath, logFile, err := s.openAppLog(l)
	if err != nil {
		return nil, err
	}
	out := &lockedWriter{w: logFile}
	cmd := m.Command(nil, wa.Command())
	stdin, err := cmd.StdinPipe()
	if err != nil {
		logFile.Close()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		logFile.Close()
		return nil, err
	}
	p := &appProc{id: l.id, cmd: cmd, stdin: stdin, start: time.Now(), quitTimeout: wa.QuitTimeout,
		started: make(chan struct{}), done: make(chan struct{})}
	cmd.Stderr = &appStderr{p: p, w: out}
	if err := cmd.Start(); err != nil {
		logFile.Close()
		return nil, err
	}
	s.updateApp(l.id, func(st *appState) {
		*st = appState{state: api.AppStarting, app: l.app, profile: l.profile, started: p.start, logPath: logPath,
			display: l.display, runtimeDir: l.runtimeDir, failures: st.failures}
	})
	s.log.Info("app launched", "app", l.id, "log", logPath)
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			line := sc.Text()
			p.mu.Lock()
			ours := p.out.ParseLine(line)
			up := ours && strings.HasPrefix(line, "pid=") && p.ready.IsZero()
			if up {
				p.ready = time.Now()
			}
			p.mu.Unlock()
			if !ours {
				fmt.Fprintln(out, line)
			}
			if up {
				s.updateApp(l.id, func(st *appState) {
					if st.state == api.AppStarting {
						st.state = api.AppRunning
					}
				})
				p.markStarted()
			}
		}
		io.Copy(io.Discard, stdout)
		err := cmd.Wait()
		code := 0
		if ee, ok := errors.AsType[*exec.ExitError](err); ok {
			code = ee.ExitCode() // -1 when killed
		} else if err != nil {
			code = -1
		}
		p.mu.Lock()
		p.exitCode = code
		p.mu.Unlock()
		logFile.Close()
		close(p.done)
		p.markStarted()
		poke(s.appDied)
	}()
	return p, nil
}

// appScript is how the launch script runs a, before the parts that depend
// on the launch.
func appScript(a config.App, w want) waypipe.App {
	wa := waypipe.App{
		Kind:        waypipe.KindCommand,
		Argv:        slices.Concat(a.Command, a.Args),
		Key:         a.AppID,
		Env:         a.Env,
		DBus:        string(a.DBusMode()),
		NoPortal:    a.PortalMode() == config.PortalNone,
		Quit:        a.Quit,
		QuitTimeout: a.QuitTimeoutOrDefault(),
		WaypipeArgs: slices.Concat(w.waypipeArgs, a.WaypipeArgs),
		X11:         a.X11,
	}
	switch {
	case a.Flatpak != "":
		wa.Kind, wa.Target, wa.Argv = waypipe.KindFlatpak, a.Flatpak, a.Args
	case a.DesktopEntry != "":
		wa.Kind, wa.Target, wa.Argv = waypipe.KindDesktopEntry, a.DesktopEntry, a.Args
	}
	return wa
}

// nativeDisplay is the socket of the Wayland display a native app goes on:
// a full path, since the launch script's runtime directory is the daemon's,
// not necessarily the caller's.
func nativeDisplay(fromCaller, runtimeDir string) (string, error) {
	d, err := waypipe.ResolveDisplay(fromCaller, runtimeDir)
	if err != nil || filepath.IsAbs(d) {
		return d, err
	}
	return filepath.Join(cmp.Or(runtimeDir, os.Getenv("XDG_RUNTIME_DIR")), d), nil
}

// ensureAppTransport starts the local waypipe client and forwards the
// remote socket to it, unless they're up, and returns the remote socket.
func (s *session) ensureAppTransport(ctx context.Context, m *openssh.Master, w want, rt *appRuntime, display, runtimeDir string) (string, error) {
	if rt.client != nil {
		if display == "" || display == rt.client.Display {
			return rt.fwd.Listen.Socket, nil
		}
		if len(rt.procs) > 0 {
			return "", fmt.Errorf("apps from %s are showing on Wayland display %s; stop them to show apps on %s",
				s.name, rt.client.Display, display)
		}
		s.stopAppTransport(m, rt)
	}
	display, err := waypipe.ResolveDisplay(display, runtimeDir)
	if err != nil {
		return "", err
	}
	rctx, cancel := context.WithTimeout(ctx, controlTimeout)
	defer cancel()
	out, err := m.Run(rctx, "", waypipe.SocketCommand(s.gpgID))
	if err != nil {
		return "", fmt.Errorf("preparing the remote waypipe socket: %w", err)
	}
	remote, err := waypipe.ParseSocket(string(out))
	if err != nil {
		return "", fmt.Errorf("preparing the remote waypipe socket: %w", err)
	}
	title := cmp.Or(w.title, s.name)
	c, err := waypipe.StartClient(ctx, waypipe.ClientOptions{
		Binary:     w.waypipe,
		Socket:     filepath.Join(s.runDir, "waypipe-"+safeName(s.name)+".sock"),
		Display:    display,
		RuntimeDir: runtimeDir,
		Args:       []string{"--title-prefix", "[" + title + "] "},
	}, s.log.With("waypipe", "client"))
	if err != nil {
		return "", err
	}
	spec := forward.Spec{Kind: forward.Remote, Listen: forward.Endpoint{Socket: remote}, Target: forward.Endpoint{Socket: c.Socket}}
	if _, err := m.Forward(rctx, spec); err != nil {
		c.Stop()
		return "", fmt.Errorf("forwarding the waypipe socket: %w", err)
	}
	s.log.Info("waypipe client started", "display", display, "remote", remote)
	rt.client, rt.fwd = c, &spec
	go func() {
		<-c.Done()
		poke(s.appDied)
	}()
	return remote, nil
}

// stopAppTransport removes the forward (if m is still connected) and stops
// the client.
func (s *session) stopAppTransport(m *openssh.Master, rt *appRuntime) {
	if rt.fwd != nil && m != nil {
		ctx, cancel := context.WithTimeout(context.Background(), controlTimeout)
		if err := m.Cancel(ctx, *rt.fwd); err != nil {
			s.log.Debug("cancelling the waypipe forward", "err", err)
		}
		cancel()
	}
	if rt.client != nil {
		rt.client.Stop()
		s.log.Info("waypipe client stopped")
	}
	rt.client, rt.fwd = nil, nil
}

// stopApp asks the launch script to stop the app, waiting for it as long as
// it takes: it may ask whether to save.
func (s *session) stopApp(p *appProc) {
	if p.stopping {
		return
	}
	p.stopping = true
	io.WriteString(p.stdin, waypipe.StopLine)
	s.updateApp(p.id, func(st *appState) {
		if st.active() {
			st.state = api.AppStopping
		}
	})
}

// reapApps records apps whose launch script ended, and fails every app if
// the waypipe client died.
func (s *session) reapApps(m *openssh.Master, rt *appRuntime) {
	if c := rt.client; c != nil {
		select {
		case <-c.Done():
			s.log.Warn("waypipe client exited", "err", c.Err())
			msg := fmt.Sprintf("waypipe client exited: %v", c.Err())
			for id, p := range rt.procs {
				p.stdin.Close() // the app has no display left: quit it
				s.updateApp(id, func(st *appState) {
					st.state, st.err, st.restartable = api.AppFailed, msg, true
					st.failures = append(st.failures, time.Now())
				})
				delete(rt.procs, id)
				s.dropAdhocEntry(id)
			}
			rt.client = nil
			s.stopAppTransport(m, rt)
		default:
		}
	}
	for id, p := range rt.procs {
		select {
		case <-p.done:
		default:
			continue
		}
		delete(rt.procs, id)
		s.dropAdhocEntry(id)
		if droppedWithConnection(m, p) {
			s.updateApp(id, func(st *appState) {
				st.state, st.err, st.restartable = api.AppLost, "connection lost", true
			})
			continue
		}
		state, code, msg, restartable := classifyExit(p)
		s.log.Info("app ended", "app", id, "state", state, "status", code, "err", msg)
		s.updateApp(id, func(st *appState) {
			st.state, st.err, st.restartable = state, msg, restartable
			st.exitCode = &code
			if restartable {
				st.failures = append(st.failures, time.Now())
			}
		})
	}
	if len(rt.procs) == 0 && rt.client != nil {
		s.stopAppTransport(m, rt)
	}
}

// droppedWithConnection says whether p's ssh channel ended because the
// connection did, which ssh reports as 255 just before the master exits.
func droppedWithConnection(m *openssh.Master, p *appProc) bool {
	p.mu.Lock()
	dropped := p.exitCode == 255 && p.out.AppExit == nil && !p.out.Moved
	p.mu.Unlock()
	if !dropped || m == nil {
		return false
	}
	select {
	case <-m.Done():
		return true
	case <-time.After(2 * time.Second):
		return false
	}
}

// classifyExit says what the end of the launch script means for the app.
func classifyExit(p *appProc) (state api.AppState, code int, msg string, restartable bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	code = p.exitCode
	since := p.start
	if !p.ready.IsZero() {
		since = p.ready
	}
	quick := time.Since(since) < handoffWindow
	switch {
	case p.out.Moved || (code == waypipe.ExitMoved && p.out.AppExit == nil):
		return api.AppElsewhere, code, "moved to " + cmp.Or(p.out.MovedTo, "another machine"), false
	case code == waypipe.ExitFound && p.out.AppExit == nil:
		switch p.out.Found {
		case "here":
			return api.AppAvailable, code, "already open on this machine", false
		case "other":
			return api.AppElsewhere, code, "open on " + cmp.Or(p.out.FoundOwner, "another machine"), false
		}
		if p.out.FoundOwner != "" {
			return api.AppElsewhere, code, "open on " + p.out.FoundOwner, false
		}
		return api.AppElsewhere, code, "open on the remote itself", false
	case code == waypipe.ExitBusy && p.out.AppExit == nil:
		return api.AppElsewhere, code, cmp.Or(p.lastErr, "didn't quit where it's open"), false
	case p.stopping:
		if code == 128+int(syscall.SIGTERM) {
			code = 0 // the SIGTERM a stop ends with, for apps with no clean quit
		}
		return api.AppExited, code, "", false
	case code == 0 && quick:
		return api.AppFailed, code, handoffMsg, false
	case code == 0:
		return api.AppExited, code, "", false
	case p.out.AppExit == nil && (code == waypipe.ExitMissing || code == waypipe.ExitNotFound):
		return api.AppFailed, code, cmp.Or(p.lastErr, "not available on the remote"), false
	case code == -1:
		return api.AppFailed, code, "killed", true
	case p.out.AppExit == nil && code == 255:
		return api.AppFailed, code, cmp.Or(p.lastErr, "ssh failed"), true
	}
	return api.AppFailed, code, fmt.Sprintf("exited with status %d", code), true
}

// closeApps ends every app when the connection is about to go: the launch
// scripts get EOF, which gives each app its quit timeout, and this waits
// for them before taking the display away.
func (s *session) closeApps(m *openssh.Master, rt *appRuntime) {
	var wait time.Duration
	for _, p := range rt.procs {
		p.stdin.Close()
		wait = max(wait, p.quitTimeout)
	}
	if len(rt.procs) > 0 {
		deadline := time.NewTimer(wait + appStopGrace)
		for _, p := range rt.procs {
			select {
			case <-p.done:
			case <-deadline.C:
			}
		}
		deadline.Stop()
	}
	for id := range rt.procs {
		s.updateApp(id, func(st *appState) { st.state, st.restartable = api.AppExited, false })
		s.dropAdhocEntry(id)
	}
	clear(rt.procs)
	clear(rt.autostarts)
	s.stopAppTransport(m, rt)
	s.failPendingApps(rt, s.notConnected())
}

// loseApps marks running apps lost after the connection dropped. The
// launch scripts quit them on the remote by themselves.
func (s *session) loseApps(rt *appRuntime) {
	for id, p := range rt.procs {
		p.stdin.Close()
		s.updateApp(id, func(st *appState) {
			st.state, st.err, st.restartable = api.AppLost, "connection lost", true
		})
		s.dropAdhocEntry(id)
	}
	clear(rt.procs)
	clear(rt.autostarts) // autostart again after reconnecting
	if rt.client != nil {
		rt.client.Stop()
	}
	rt.client, rt.fwd = nil, nil
}

func (s *session) failPendingApps(rt *appRuntime, err error) {
	for _, r := range rt.pending {
		r.reply <- appReply{err: err}
	}
	rt.pending = nil
}

func (s *session) updateApp(id string, f func(*appState)) {
	s.mu.Lock()
	st := s.apps[id]
	if st == nil {
		st = &appState{}
		s.apps[id] = st
	}
	f(st)
	s.mu.Unlock()
	s.changed()
}

func (s *session) appSnapshot(id string) appState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st := s.apps[id]; st != nil {
		return *st
	}
	return appState{}
}

// pruneApps forgets apps that are neither offered nor running. Callers
// hold s.mu.
func (s *session) pruneApps(w want) {
	for id, st := range s.apps {
		if _, ok := w.apps[id]; !ok && !st.active() && !st.adhoc() {
			delete(s.apps, id)
		}
	}
}

// appStatuses reports the host's apps for status. Callers hold s.mu.
func (s *session) appStatuses() []api.AppStatus {
	ids := slices.Collect(maps.Keys(s.want.apps))
	for id := range s.apps {
		if _, ok := s.want.apps[id]; !ok {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	var out []api.AppStatus
	for _, id := range ids {
		a, profile := s.want.apps[id].app, s.want.apps[id].profile
		as := api.AppStatus{ID: id, State: api.AppAvailable}
		if st := s.apps[id]; st != nil {
			if _, ok := s.want.apps[id]; !ok {
				if !st.active() && !st.adhoc() {
					continue // no longer offered, and gone
				}
				a, profile = st.app, st.profile
			}
			as.State, as.Error, as.ExitCode, as.LogPath = st.state, st.err, st.exitCode, st.logPath
			if !st.started.IsZero() && st.active() {
				t := st.started
				as.Started = &t
			}
		}
		as.Name, as.Label, as.Profile = a.Name, a.Label, profile
		as.Command, as.Flatpak, as.DesktopEntry = slices.Concat(a.Command, a.Args), a.Flatpak, a.DesktopEntry
		if a.Command == nil {
			as.Command = nil
		}
		out = append(out, as)
	}
	return out
}

// profileApps is every app a profile offers, by ID.
func profileApps(name string, p config.Profile) map[string]wantApp {
	out := map[string]wantApp{}
	for _, a := range p.Apps {
		out[a.ID(name)] = wantApp{app: a, profile: name}
	}
	return out
}

// openAppLog creates the log file for a run of l, keeping the latest
// appLogsKept runs of the app.
func (s *session) openAppLog(l appLaunch) (string, *os.File, error) {
	dir := filepath.Join(s.runDir, "apps")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	prefix := safeName(s.name) + "-" + safeName(strings.ReplaceAll(l.id, "/", "-")) + "-"
	if isAdhocApp(l.id) {
		prefix = safeName(strings.Replace(l.id, ":", "-", 1)) + "-"
	}
	old, _ := filepath.Glob(filepath.Join(dir, prefix+"*.log"))
	var runs []int
	for _, f := range old {
		n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(f), prefix), ".log"))
		if err == nil {
			runs = append(runs, n)
		}
	}
	slices.Sort(runs)
	next := 1
	if len(runs) > 0 {
		next = runs[len(runs)-1] + 1
	}
	for len(runs) >= appLogsKept {
		os.Remove(filepath.Join(dir, prefix+strconv.Itoa(runs[0])+".log"))
		runs = runs[1:]
	}
	path := filepath.Join(dir, prefix+strconv.Itoa(next)+".log")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	return path, f, err
}

// safeName makes s usable in a file name.
func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == 0 || r == ':' {
			return '_'
		}
		return r
	}, s)
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// appStderr copies the launch script's stderr (and the app's output) to
// the log, remembering the script's own last complaint.
type appStderr struct {
	p    *appProc
	w    io.Writer
	part []byte
}

func (e *appStderr) Write(b []byte) (int, error) {
	e.part = append(e.part, b...)
	for {
		i := slices.Index(e.part, '\n')
		if i < 0 {
			break
		}
		line := string(e.part[:i])
		e.part = e.part[i+1:]
		if msg, ok := strings.CutPrefix(line, "tether-app: "); ok {
			e.p.mu.Lock()
			e.p.lastErr = msg
			e.p.mu.Unlock()
		} else if strings.HasPrefix(line, "ssh: ") || strings.HasPrefix(line, "mux_client") {
			e.p.mu.Lock()
			e.p.lastErr = line
			e.p.mu.Unlock()
		}
	}
	return e.w.Write(b)
}

// appRun asks for an app: a profile's (Profile and App), or an ad-hoc
// command on Host, as app.run gives it.
type appRun struct {
	Profile, App string
	Host         string
	Command      []string
	Env          map[string]string
	DBus         config.DBusMode
	X11          bool
	WaypipeArgs  []string
	// The caller's display, to show the app on; empty to find one.
	WaylandDisplay, RuntimeDir string
	// Confirm moves the app here if it's open elsewhere; Force kills it
	// there if it doesn't quit in time.
	Confirm, Force bool
}

// runApp launches an app, bringing its profile (or host) up first if it's
// down, and waits until the app runs on the remote or fails to. It returns
// the app's ID. An app that's already running isn't started twice. If the
// app is open elsewhere and moving it here needs the user's say, it starts
// nothing and returns what to ask.
func (d *Daemon) runApp(ctx context.Context, r appRun) (string, *api.AppConfirm, error) {
	l, host, err := d.appLaunch(r)
	if err != nil {
		return "", nil, err
	}
	d.mu.Lock()
	h := d.sessions[host]
	d.mu.Unlock()
	if h == nil {
		return "", nil, fmt.Errorf("unknown host %q", host)
	}
	// Moving the app here first may take its quit timeout.
	ctx, cancel := context.WithTimeout(ctx, connectTimeout+appStartTimeout+l.app.QuitTimeoutOrDefault())
	defer cancel()
	p, err := h.s.requestApp(ctx, appRequest{launch: &l})
	if err != nil {
		return l.id, nil, err
	}
	select {
	case <-p.started:
	case <-ctx.Done():
		return l.id, nil, fmt.Errorf("%s hasn't started yet; see its log", l.id)
	}
	// An app that hands off to a copy already on the remote exits within
	// the hand-off window: wait that long, so the caller hears about it.
	select {
	case <-p.done:
	default:
		p.mu.Lock()
		left := handoffWindow - time.Since(p.ready)
		p.mu.Unlock()
		t := time.NewTimer(left)
		defer t.Stop()
		select {
		case <-p.done:
		case <-t.C:
		case <-ctx.Done():
		}
	}
	select {
	case <-p.done:
	default:
		return l.id, nil, nil
	}
	p.mu.Lock()
	out, code := p.out, p.exitCode
	p.mu.Unlock()
	if code == waypipe.ExitFound && out.AppExit == nil && out.Found != "here" {
		title := cmp.Or(h.s.currentWant().title, host)
		if l.native {
			title = "" // it would be this machine
		}
		return l.id, moveQuestion(l.app, out, title), nil
	}
	if state, _, msg, _ := classifyExit(p); state != api.AppExited {
		if code == waypipe.ExitBusy && out.AppExit == nil {
			msg += "; try again, or force it to close"
		}
		return l.id, nil, errors.New(msg)
	}
	return l.id, nil, nil
}

// moveQuestion asks whether to move app here from where the launch script
// found it open. hostTitle names the host the app runs on, or is empty for
// this machine.
func moveQuestion(app config.App, out waypipe.Output, hostTitle string) *api.AppConfirm {
	c := &api.AppConfirm{Where: out.Found, Owner: out.FoundOwner, PIDs: out.FoundPIDs}
	name := app.DisplayLabel()
	switch {
	case out.Found == "other" && hostTitle == "":
		c.Message = fmt.Sprintf("%s is open on %s, shown there through tether. Close it there and open it here? It's asked to quit, and may ask there whether to save first.",
			name, cmp.Or(out.FoundOwner, "another machine"))
	case out.Found == "other":
		c.Message = fmt.Sprintf("%s is open on %s (from %s). Close it there and open it here? It's asked to quit, and may ask there whether to save first.",
			name, cmp.Or(out.FoundOwner, "another machine"), hostTitle)
	default:
		c.Message = fmt.Sprintf("%s is open on %s. Close it there and open it here? It's asked to quit; unsaved work there, and anything it holds only in memory, may be lost.",
			name, cmp.Or(out.FoundOwner, hostTitle))
	}
	return c
}

// appLaunch works out what r launches, and on which host, marking the
// profile or host wanted.
func (d *Daemon) appLaunch(r appRun) (appLaunch, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	l := appLaunch{display: r.WaylandDisplay, runtimeDir: r.RuntimeDir, confirm: r.Confirm, force: r.Force}
	if r.Profile != "" {
		p, ok := d.cfg.Profiles[r.Profile]
		if !ok {
			return l, "", rpc.Errorf(api.CodeNotFound, "no profile named %q", r.Profile)
		}
		i := slices.IndexFunc(p.Apps, func(a config.App) bool { return a.Name == r.App })
		if i < 0 {
			return l, "", rpc.Errorf(api.CodeNotFound, "profile %s has no app %q", r.Profile, r.App)
		}
		l.app, l.profile, l.id, l.move = p.Apps[i], r.Profile, p.Apps[i].ID(r.Profile), p.Apps[i].MoveMode()
		if h, ok := d.host(p.Host); ok {
			l.native = h.Local
		}
		if !d.active[r.Profile] {
			d.active[r.Profile] = true
			d.recompute()
		}
		return l, p.Host, nil
	}

	if len(r.Command) == 0 || r.Command[0] == "" {
		return l, "", errors.New("no command to run")
	}
	switch r.DBus {
	case "", config.DBusIsolated, config.DBusSession:
	default:
		return l, "", fmt.Errorf("dbus: must be %q or %q, not %q", config.DBusIsolated, config.DBusSession, r.DBus)
	}
	host, ok := d.host(r.Host)
	if !ok {
		return l, "", rpc.Errorf(api.CodeNotFound, "no host named %q", r.Host)
	}
	if host.Local {
		return l, "", errors.New("ad-hoc apps can't run on the local host; list the app in a profile on it")
	}
	name := safeName(filepath.Base(r.Command[0]))
	l.app = config.App{Name: name, Command: r.Command, Env: r.Env, DBus: r.DBus, X11: r.X11, WaypipeArgs: r.WaypipeArgs}
	l.id = r.Host + ":" + name
	l.move = config.MoveNever // a command run by hand: run it, whatever else runs
	if h := d.sessions[r.Host]; h != nil {
		h.s.mu.Lock()
		for n := 2; h.s.apps[l.id] != nil && h.s.apps[l.id].active(); n++ {
			l.id = fmt.Sprintf("%s:%s-%d", r.Host, name, n)
		}
		h.s.mu.Unlock()
	}
	if !d.upHosts[r.Host] {
		d.upHosts[r.Host] = true
		d.recompute()
	}
	return l, r.Host, nil
}

// stopApp asks a running app to quit, and returns without waiting: it may
// ask whether to save first. It returns the app's host.
func (d *Daemon) stopApp(ctx context.Context, id string) (string, error) {
	d.mu.Lock()
	host := ""
	if h, _, ok := strings.Cut(id, ":"); ok {
		host = h
	} else if profile, _, ok := strings.Cut(id, "/"); ok {
		host = d.cfg.Profiles[profile].Host
	}
	h := d.sessions[host]
	d.mu.Unlock()
	if h == nil {
		return "", rpc.Errorf(api.CodeNotFound, "no app %q", id)
	}
	_, err := h.s.requestApp(ctx, appRequest{stop: id})
	return host, err
}

func (d *Daemon) handleAppRun(ctx context.Context, params json.RawMessage) (any, error) {
	p, err := decode[api.AppRunParams](params)
	if err != nil {
		return nil, err
	}
	if (p.Profile == "") == (p.Host == "") {
		return nil, rpc.Errorf(rpc.CodeInvalidParams, "give a profile and app, or a host and command")
	}
	if p.Profile != "" && (p.App == "" || len(p.Command) > 0) {
		return nil, rpc.Errorf(rpc.CodeInvalidParams, "a profile's app takes its name, and no command")
	}
	id, confirm, err := d.runApp(ctx, appRun{
		Profile: p.Profile, App: p.App,
		Host: p.Host, Command: p.Command, Env: p.Env, DBus: config.DBusMode(p.DBus), X11: p.X11, WaypipeArgs: p.WaypipeArgs,
		WaylandDisplay: p.WaylandDisplay, RuntimeDir: p.RuntimeDir, Confirm: p.Confirm, Force: p.Force,
	})
	if err != nil {
		return nil, err
	}
	host := p.Host
	if host == "" {
		d.mu.Lock()
		host = d.cfg.Profiles[p.Profile].Host
		d.mu.Unlock()
	}
	return api.AppResult{ID: id, Host: host, Confirm: confirm, Generation: d.gen.Load()}, nil
}

func (d *Daemon) handleAppStop(ctx context.Context, params json.RawMessage) (any, error) {
	p, err := decode[api.AppStopParams](params)
	if err != nil {
		return nil, err
	}
	host, err := d.stopApp(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	return api.AppResult{ID: p.ID, Host: host, Generation: d.gen.Load()}, nil
}
