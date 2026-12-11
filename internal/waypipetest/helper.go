package waypipetest

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// RunHelper runs the fake waypipe or app when the test binary is run as one
// (from TestMain), and exits; otherwise it does nothing.
func RunHelper() {
	mode := os.Getenv("TETHER_WAYPIPETEST")
	if mode == "" {
		return
	}
	// Don't pass the marker on to the processes the fakes start.
	os.Unsetenv("TETHER_WAYPIPETEST")
	switch mode {
	case "waypipe":
		os.Exit(fakeWaypipe(os.Args[1:]))
	case "app":
		name := os.Getenv("TETHER_WAYPIPETEST_NAME")
		if name == "" {
			name = AppName
		}
		if filepath.Base(os.Args[0]) != name {
			// Run as its name, as a real app's command line shows it, so that
			// tether's move check finds it among running processes.
			os.Setenv("TETHER_WAYPIPETEST", mode)
			err := syscall.Exec("/proc/self/exe", append([]string{name}, os.Args[1:]...), os.Environ())
			fmt.Fprintln(os.Stderr, "waypipetest: re-exec:", err)
			os.Exit(2)
		}
		os.Exit(app(os.Args[1:]))
	}
	fmt.Fprintln(os.Stderr, "waypipetest: unknown mode", mode)
	os.Exit(2)
}

var recordMu sync.Mutex

// record appends r to the record file. Lines are written whole, with
// O_APPEND, so records from several processes don't interleave.
func record(r Record) {
	r.PID, r.Time = os.Getpid(), time.Now()
	line, _ := json.Marshal(r)
	recordMu.Lock()
	defer recordMu.Unlock()
	f, err := os.OpenFile(filepath.Join(os.Getenv("TETHER_WAYPIPETEST_DIR"), "records.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, "waypipetest:", err)
		return
	}
	defer f.Close()
	f.Write(append(line, '\n'))
}

// recordedEnv are the variables records keep: what tether sets for apps.
var recordedEnv = []string{
	"WAYLAND_DISPLAY", "DISPLAY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS",
	"QT_QPA_PLATFORM", "GDK_BACKEND", "MOZ_ENABLE_WAYLAND", "ELECTRON_OZONE_PLATFORM_HINT",
	"XDG_SESSION_TYPE", "GTK_USE_PORTAL", "QT_QPA_PLATFORMTHEME", "TETHER_APP_KEY",
}

func env() map[string]string {
	m := map[string]string{}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "TETHER_TEST_") {
			m[k] = v
		}
		for _, name := range recordedEnv {
			if k == name {
				m[k] = v
			}
		}
	}
	return m
}

// waypipe options that take a value, and those that don't.
var (
	valueOpts = map[string]bool{
		"-c": true, "--compress": true, "-s": true, "--socket": true, "--display": true,
		"--drm-node": true, "--remote-node": true, "--ssh-bin": true, "--remote-bin": true,
		"--remote-socket": true, "--threads": true, "--title-prefix": true, "--video": true, "--secctx": true,
	}
	flagOpts = map[string]bool{
		"-d": true, "--debug": true, "-n": true, "--no-gpu": true, "-o": true, "--oneshot": true,
		"--login-shell": true, "--unlink-socket": true, "--vsock": true, "--xwls": true,
	}
)

func fakeWaypipe(args []string) int {
	all := args
	opts := map[string]string{}
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		a := args[0]
		args = args[1:]
		if a == "-V" || a == "--version" {
			fmt.Println("waypipe " + Version)
			return 0
		}
		name, value, hasValue := strings.Cut(a, "=")
		switch {
		case flagOpts[name] && !hasValue:
			opts[name] = ""
		case valueOpts[name] && hasValue:
			opts[name] = value
		case valueOpts[name] && len(args) > 0:
			opts[name], args = args[0], args[1:]
		default:
			fmt.Fprintf(os.Stderr, "error: unexpected argument '%s' found\n", a)
			return 2
		}
	}
	socket := opts["--socket"]
	if socket == "" {
		socket = opts["-s"]
	}
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "error: a mode is required")
		return 2
	}
	switch args[0] {
	case "client":
		if socket == "" {
			socket = "/tmp/waypipe-client.sock"
		}
		return client(all, socket)
	case "server":
		if socket == "" {
			socket = "/tmp/waypipe-server.sock"
		}
		cmd := args[1:]
		if len(cmd) > 0 && cmd[0] == "--" {
			cmd = cmd[1:]
		}
		return server(all, socket, cmd)
	}
	fmt.Fprintf(os.Stderr, "error: unrecognized subcommand '%s'\n", args[0])
	return 2
}

func client(args []string, socket string) int {
	display := os.Getenv("WAYLAND_DISPLAY")
	if display == "" {
		fmt.Fprintln(os.Stderr, "waypipe client: WAYLAND_DISPLAY is not set")
		return 1
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		fmt.Fprintln(os.Stderr, "waypipe client:", err)
		return 1
	}
	record(Record{Kind: KindClient, Args: args, Display: display})
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			record(Record{Kind: KindClientAccepted})
			go func() {
				io.Copy(io.Discard, c)
				c.Close()
			}()
		}
	}()
	<-stop
	l.Close() // removes the socket
	return 0
}

func server(args []string, socket string, cmd []string) int {
	record(Record{Kind: KindServer, Args: args, Env: env()})
	if len(cmd) == 0 {
		fmt.Fprintln(os.Stderr, "waypipe server: no command")
		return 2
	}
	// The app's display: a socket of the fake's own, as waypipe makes.
	rt := os.Getenv("XDG_RUNTIME_DIR")
	if rt == "" {
		rt = os.TempDir()
	}
	display := filepath.Join(rt, "wayland-fake-"+strconv.Itoa(os.Getpid()))
	l, err := net.Listen("unix", display)
	if err != nil {
		fmt.Fprintln(os.Stderr, "waypipe server:", err)
		return 1
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			up, err := net.Dial("unix", socket)
			if err != nil {
				fmt.Fprintln(os.Stderr, "waypipe server: connecting to client:", err)
				c.Close()
				continue
			}
			record(Record{Kind: KindServerConnect})
			go func() { io.Copy(up, c); up.Close() }()
			go func() { io.Copy(c, up); c.Close() }()
		}
	}()

	app := exec.Command(cmd[0], cmd[1:]...)
	app.Stdin, app.Stdout, app.Stderr = os.Stdin, os.Stdout, os.Stderr
	app.Env = append(os.Environ(), "WAYLAND_DISPLAY="+display)
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM)
	if err := app.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "waypipe server:", err)
		return 1
	}
	done := make(chan struct{})
	go func() { app.Wait(); close(done) }()
	select {
	case <-done:
		return 0 // whatever the app's status, like waypipe 0.11
	case <-signals:
		record(Record{Kind: KindServerTerm})
		return 143
	}
}

func app(args []string) int {
	record(Record{Kind: KindApp, Args: args, Env: env()})
	connect, ignoreTerm := true, false
	exit := -1
	var after time.Duration
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--no-connect":
			connect = false
		case "--ignore-term":
			ignoreTerm = true
		case "--exit":
			i++
			exit, _ = strconv.Atoi(args[i])
		case "--after":
			i++
			after, _ = time.ParseDuration(args[i])
		}
	}
	if !connect {
		if exit < 0 {
			exit = 0
		}
		record(Record{Kind: KindAppExit, Args: []string{strconv.Itoa(exit)}})
		return exit
	}
	c, err := net.Dial("unix", displayPath(os.Getenv("WAYLAND_DISPLAY")))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake app: can't connect to the display:", err)
		return 1
	}
	defer c.Close()
	record(Record{Kind: KindAppConnected})

	signals := make(chan os.Signal, 1)
	if ignoreTerm {
		signal.Ignore(syscall.SIGTERM)
	} else {
		signal.Notify(signals, syscall.SIGTERM)
	}
	var timeout <-chan time.Time
	if exit >= 0 {
		timeout = time.After(after)
	}
	select {
	case <-signals:
		record(Record{Kind: KindAppTerm})
		return 0
	case <-timeout:
		record(Record{Kind: KindAppExit, Args: []string{strconv.Itoa(exit)}})
		return exit
	}
}

func displayPath(d string) string {
	if filepath.IsAbs(d) {
		return d
	}
	return filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), d)
}
