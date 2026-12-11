package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ryanmwright/tether/internal/api"
	"github.com/ryanmwright/tether/internal/authkeys"
	"github.com/ryanmwright/tether/internal/config"
	"github.com/ryanmwright/tether/internal/gpg"
	"github.com/ryanmwright/tether/internal/kube"
	"github.com/ryanmwright/tether/internal/mount"
	"github.com/ryanmwright/tether/internal/openssh"
	"github.com/ryanmwright/tether/internal/rpc"
	"github.com/ryanmwright/tether/internal/usbip"
)

const doctorTimeout = 30 * time.Second

// doctor collects checks for one host. Nothing it runs changes anything,
// locally or on the remote.
type doctor struct {
	host, dest     string
	useGPG, gpgSSH bool
	gpgID          string // this machine's name in remote gpg socket paths
	mountHere      bool   // remote directories mounted on this machine
	mountThere     bool   // local directories mounted on the remote
	local          bool   // the host is this machine
	kube           *kube.Options
	kubeTargets    []kube.Source // claims mounted from the host
	useUSB         bool          // USB devices shared with the host
	usbHelper      func(context.Context) (int, error)
	authKeys       []config.AuthorizedKey // keys lent to the host, File absolute
	ssh            openssh.Options        // for reading lent keys from other machines
	apps           []doctorApp            // the profiles' apps on the host
	adhocApps      []config.App           // apps launched by hand on the host, still around
	waypipe        string                 // the local waypipe binary (defaults.waypipe)
	display        string                 // the caller's WAYLAND_DISPLAY and XDG_RUNTIME_DIR
	runtimeDir     string
	clientSocket   string // where a test waypipe client listens
	localWaypipe   string // the local waypipe's --version line
	log            *slog.Logger
	checks         []api.Check
}

type doctorApp struct {
	id  string
	app config.App
}

func (dr *doctor) add(section, name string, status api.CheckStatus, detail, fix string) {
	dr.checks = append(dr.checks, api.Check{Section: section, Name: name, Status: status, Detail: detail, Fix: fix})
}

func (d *Daemon) handleDoctor(ctx context.Context, params json.RawMessage) (any, error) {
	p, err := decode[api.DoctorParams](params)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	host, ok := d.host(p.Host)
	var s *session
	dr := &doctor{host: p.Host, dest: host.SSH, local: host.Local, usbHelper: d.usb.Port, ssh: d.opts.SSH}
	if ok {
		s = d.sessions[p.Host].s
		dr.gpgID = s.gpgID
		// Check gpg if anything could forward it to this host.
		for _, prof := range d.cfg.Profiles {
			if prof.Host == p.Host {
				dr.useGPG = dr.useGPG || prof.GPG || prof.GPGSSH
				dr.gpgSSH = dr.gpgSSH || prof.GPGSSH
			}
		}
		for key := range d.adhoc[p.Host] {
			dr.useGPG = dr.useGPG || key == gpgAgentForward || key == gpgSSHForward
			dr.gpgSSH = dr.gpgSSH || key == gpgSSHForward
		}
		var specs []mount.Spec
		for _, prof := range d.cfg.Profiles {
			if prof.Host == p.Host {
				for _, m := range prof.Mounts {
					if spec, err := m.Spec(host); err == nil {
						specs = append(specs, spec)
					}
				}
			}
		}
		for _, wm := range d.adhocMnt[p.Host] {
			specs = append(specs, wm.spec)
		}
		for _, spec := range specs {
			dr.mountHere = dr.mountHere || spec.Direction == mount.RemoteToLocal || spec.Direction == mount.PVCToLocal
			dr.mountThere = dr.mountThere || spec.Direction == mount.LocalToRemote
			if spec.Kube != nil {
				dr.kubeTargets = append(dr.kubeTargets, *spec.Kube)
			}
		}
		if host.Local || len(dr.kubeTargets) > 0 {
			opts := host.Kube.Options()
			dr.kube = &opts
			dr.mountHere = true
		}
		dr.useUSB = len(d.adhocUSB[p.Host]) > 0
		for _, prof := range d.cfg.Profiles {
			dr.useUSB = dr.useUSB || prof.Host == p.Host && len(prof.USB) > 0
		}
		for _, pname := range slices.Sorted(maps.Keys(d.cfg.Profiles)) {
			if prof := d.cfg.Profiles[pname]; prof.Host == p.Host {
				for _, a := range prof.Apps {
					dr.apps = append(dr.apps, doctorApp{id: a.ID(pname), app: a})
				}
			}
		}
		s.mu.Lock()
		for _, id := range slices.Sorted(maps.Keys(s.apps)) {
			if st := s.apps[id]; st.adhoc() {
				dr.adhocApps = append(dr.adhocApps, st.app)
			}
		}
		s.mu.Unlock()
		dr.waypipe = d.cfg.Defaults.Waypipe
		dr.display, dr.runtimeDir = p.WaylandDisplay, p.RuntimeDir
		dr.clientSocket = filepath.Join(filepath.Dir(d.opts.SocketPath), "doctor", p.Host+".wp")
		dr.log = d.log.With("host", p.Host, "doctor", true)
		for _, pname := range slices.Sorted(maps.Keys(d.cfg.Profiles)) {
			if prof := d.cfg.Profiles[pname]; prof.Host == p.Host {
				keys := profileAuthKeys(prof, d.home)
				for _, id := range slices.Sorted(maps.Keys(keys)) {
					dr.authKeys = append(dr.authKeys, keys[id].src)
				}
			}
		}
	}
	d.mu.Unlock()
	if !ok {
		return nil, rpc.Errorf(api.CodeNotFound, "no host named %q", p.Host)
	}

	ctx, cancel := context.WithTimeout(ctx, doctorTimeout)
	defer cancel()
	if dr.local {
		dr.checkLocalMounts()
		lm := openssh.StartLocal(d.log)
		dr.checkKube(ctx, lm)
		dr.checkApps(ctx, lm)
		return api.DoctorResult{Host: p.Host, Checks: dr.checks}, nil
	}
	dr.checkLocal(ctx)

	m := s.liveMaster()
	if m != nil {
		dr.add("connection", "connect", api.CheckOK, "using the running connection to "+dr.dest, "")
	} else {
		ctl := filepath.Join(filepath.Dir(d.opts.SocketPath), "doctor", p.Host)
		os.MkdirAll(filepath.Dir(ctl), 0o700)
		tmp, err := openssh.Start(ctx, d.opts.SSH, dr.dest, ctl, d.log.With("host", p.Host, "doctor", true))
		if err != nil {
			dr.add("connection", "connect", api.CheckFail, err.Error(), connectFix(err.Error(), dr.dest))
			return api.DoctorResult{Host: p.Host, Checks: dr.checks}, nil
		}
		defer tmp.Stop()
		m = tmp
		dr.add("connection", "connect", api.CheckOK, "connected to "+dr.dest, "")
	}
	dr.checkRemote(ctx, m)
	dr.checkApps(ctx, m)
	return api.DoctorResult{Host: p.Host, Checks: dr.checks}, nil
}

func (dr *doctor) checkLocal(ctx context.Context) {
	if out, err := exec.CommandContext(ctx, "ssh", "-V").CombinedOutput(); err != nil {
		dr.add("local", "ssh", api.CheckFail, "ssh not found on the daemon's PATH", "install OpenSSH, or add it to the daemon's PATH")
	} else {
		dr.add("local", "ssh", api.CheckOK, strings.TrimSpace(string(out)), "")
	}

	sock := os.Getenv("SSH_AUTH_SOCK")
	switch out, err := exec.CommandContext(ctx, "ssh-add", "-l").CombinedOutput(); {
	case sock == "":
		dr.add("local", "ssh agent", api.CheckWarn, "the daemon has no SSH_AUTH_SOCK",
			"keys with passphrases need an agent; start gpg-agent with enable-ssh-support or ssh-agent, then restart the daemon")
	case err == nil:
		n := len(strings.Split(strings.TrimSpace(string(out)), "\n"))
		dr.add("local", "ssh agent", api.CheckOK, fmt.Sprintf("%s (%d keys)", sock, n), "")
	case exitCode(err) == 1:
		dr.add("local", "ssh agent", api.CheckWarn, sock+" has no keys loaded", "add a key with ssh-add")
	default:
		dr.add("local", "ssh agent", api.CheckFail, fmt.Sprintf("can't reach the agent at %s", sock), "start the agent, or fix SSH_AUTH_SOCK for the daemon")
	}

	dr.checkLocalMounts()
	dr.checkLocalUSB(ctx)
	dr.checkLocalApps(ctx)
	if !dr.useGPG {
		dr.add("local", "gpg-agent", api.CheckSkip, "no profile on "+dr.host+" forwards gpg", "")
		return
	}
	extra, sshSock, err := gpg.LocalSockets(ctx, dr.gpgSSH)
	if err != nil {
		dr.add("local", "gpg-agent", api.CheckFail, err.Error(), "")
	} else {
		detail := "extra socket " + extra
		if sshSock != "" {
			detail += ", SSH socket " + sshSock
		}
		dr.add("local", "gpg-agent", api.CheckOK, detail, "")
		dr.checkPinentry(ctx)
	}
}

// checkPinentry checks that the local agent can ask for a PIN or passphrase
// for a remote's request. Such requests can't say where to ask, so the
// agent uses its default environment, which needs a display (the tray keeps
// one there).
func (dr *doctor) checkPinentry(ctx context.Context) {
	const name = "PIN prompts"
	env, err := gpg.StartupEnv(ctx)
	if err != nil {
		dr.add("local", name, api.CheckWarn, "couldn't check: "+err.Error(), "")
		return
	}
	if d := gpg.PromptDisplay(env); d != "" {
		dr.add("local", name, api.CheckOK, "for "+dr.host+"'s requests, shown on display "+d, "")
		return
	}
	detail := "gpg-agent has no display to ask for a PIN or passphrase on; " + dr.host + "'s requests that need one fail with \"Inappropriate ioctl for device\""
	if tty := env["GPG_TTY"]; tty != "" {
		detail = "gpg-agent has no display to ask for a PIN or passphrase on; for " + dr.host + "'s requests it asks in terminal " + tty + ", or fails with \"Inappropriate ioctl for device\""
	}
	dr.add("local", name, api.CheckWarn, detail,
		"run the tether tray, which keeps a display there, or run in a terminal on your desktop: gpg-connect-agent updatestartuptty /bye")
}

func (dr *doctor) checkRemote(ctx context.Context, m *openssh.Master) {
	dr.checkKube(ctx, m)
	dr.checkRemoteMounts(ctx, m)
	dr.checkRemoteUSB(ctx, m)
	dr.checkRemoteGPG(ctx, m)
	dr.checkAuthKeys(ctx, m)
	dr.checkRemoteApps(ctx, m)
}

// checkAuthKeys checks that each lent key can be read, and that the remote
// can take lent keys: an sshd with expiry-time, and an authorized_keys
// tether may rewrite.
func (dr *doctor) checkAuthKeys(ctx context.Context, m *openssh.Master) {
	if len(dr.authKeys) == 0 {
		return
	}
	for _, a := range dr.authKeys {
		var (
			k   authkeys.Key
			err error
		)
		if a.Host != "" {
			var out []byte
			if out, err = openssh.RunOnce(ctx, dr.ssh, a.Host, authkeys.FetchCommand(a.Path)); err == nil {
				k, err = authkeys.Parse(string(out))
			}
		} else {
			k, err = resolveAuthKey(a, nil)
		}
		if err != nil {
			fix := ""
			if a.Host != "" {
				fix = "check that `ssh " + a.Host + "` works without prompting, and the path"
			}
			dr.add("lent keys", a.Source(), api.CheckFail, err.Error(), fix)
			continue
		}
		dr.add("lent keys", a.Source(), api.CheckOK, strings.TrimSpace(k.Fingerprint+" "+k.Comment), "")
	}

	out, err := m.Run(ctx, authkeys.Script, authkeys.CheckCommand(dr.gpgID))
	if err != nil {
		dr.add("remote", "authorized_keys", api.CheckFail, "inspecting the remote failed: "+err.Error(), "")
		return
	}
	c := authkeys.ParseCheck(string(out))
	switch {
	case c.Version == "":
		dr.add("remote", "authorized_keys", api.CheckFail, "OpenSSH not found on "+dr.host,
			"lending keys needs OpenSSH >= "+authkeys.MinOpenSSH+" as the remote's sshd")
	case !authkeys.VersionOK(c.Version):
		dr.add("remote", "authorized_keys", api.CheckFail, "OpenSSH "+c.Version+" on "+dr.host+" has no expiry-time",
			"upgrade it to OpenSSH >= "+authkeys.MinOpenSSH)
	case c.Writable == "symlink":
		dr.add("remote", "authorized_keys", api.CheckFail, "~/.ssh/authorized_keys on "+dr.host+" is a symlink, managed elsewhere",
			"make it a regular file, or authorize the keys where it's managed instead")
	case c.Writable != "yes":
		dr.add("remote", "authorized_keys", api.CheckFail, "~/.ssh/authorized_keys on "+dr.host+" isn't writable", "")
	default:
		detail := fmt.Sprintf("OpenSSH %s; %d key(s) lent from this machine", c.Version, c.Ours)
		dr.add("remote", "authorized_keys", api.CheckOK, detail, "")
	}
}

// checkLocalUSB checks that the USB/IP helper answers.
func (dr *doctor) checkLocalUSB(ctx context.Context) {
	if !dr.useUSB {
		return
	}
	port, err := dr.usbHelper(ctx)
	if err != nil {
		dr.add("local", "usb", api.CheckFail, err.Error(),
			"set it up with `tether usbip-helper install` (NixOS: services.tether-usbip.enable)")
		return
	}
	dr.add("local", "usb", api.CheckOK, fmt.Sprintf("USB/IP helper running, port %d", port), "")
}

// checkRemoteUSB checks what attaching devices needs on the remote.
func (dr *doctor) checkRemoteUSB(ctx context.Context, m *openssh.Master) {
	if !dr.useUSB {
		return
	}
	out, err := m.Run(ctx, usbip.CheckScript, "sh -s")
	if err != nil {
		dr.add("remote", "usb", api.CheckFail, "inspecting the remote failed: "+err.Error(), "")
		return
	}
	facts := map[string]string{}
	for line := range strings.Lines(string(out)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		facts[k] = v
	}
	var problems, fixes []string
	if facts["usbip"] == "" {
		problems = append(problems, "usbip not found")
		fixes = append(fixes, "install it (Debian: apt install usbip)")
	}
	if facts["vhci"] != "yes" {
		problems = append(problems, "vhci-hcd module not loaded")
		fixes = append(fixes, "load it at boot: echo vhci-hcd | sudo tee /etc/modules-load.d/vhci-hcd.conf; sudo modprobe vhci-hcd")
	}
	if facts["usbip"] != "" && facts["root"] != "yes" && facts["sudo"] != "yes" {
		problems = append(problems, "no passwordless sudo for usbip")
		fixes = append(fixes, fmt.Sprintf("allow it in sudoers: YOUR-USER ALL=(root) NOPASSWD: %s", facts["usbip"]))
	}
	if len(problems) > 0 {
		dr.add("remote", "usb", api.CheckFail, strings.Join(problems, "; ")+" on "+dr.host,
			strings.Join(fixes, "; ")+" (NixOS: tether.remote.usb.enable)")
		return
	}
	dr.add("remote", "usb", api.CheckOK, "usbip, vhci-hcd and root access available", "")
}

// checkLocalMounts checks what mounting remote directories here needs.
func (dr *doctor) checkLocalMounts() {
	if !dr.mountHere {
		return
	}
	var problems, fixes []string
	if _, err := exec.LookPath("sshfs"); err != nil {
		problems = append(problems, "sshfs not found")
		fixes = append(fixes, "install sshfs (Fedora: fuse-sshfs, Debian: sshfs)")
	}
	if !setuidFusermount() {
		problems = append(problems, "no setuid fusermount3 on the daemon's PATH")
		fixes = append(fixes, "install fuse3 from your distribution; a Nix-built fusermount3 isn't setuid, so put /usr/bin before Nix profiles in the daemon's PATH")
	}
	if f, err := os.OpenFile("/dev/fuse", os.O_RDWR, 0); err != nil {
		problems = append(problems, "can't open /dev/fuse: "+err.Error())
		fixes = append(fixes, "load the fuse kernel module")
	} else {
		f.Close()
	}
	if len(problems) > 0 {
		dr.add("local", "mounts", api.CheckFail, strings.Join(problems, "; "), strings.Join(fixes, "; "))
		return
	}
	dr.add("local", "mounts", api.CheckOK, "sshfs and FUSE available for remote directories and claims", "")
}

// checkKube checks that kubectl works on the host and may run helper pods
// where claims are mounted from.
func (dr *doctor) checkKube(ctx context.Context, m *openssh.Master) {
	if dr.kube == nil {
		return
	}
	section := "remote"
	if dr.local {
		section = "local"
	}
	opts := *dr.kube
	version, err := kube.ClientVersion(ctx, m, opts)
	if err != nil {
		dr.add(section, "kubectl", api.CheckFail, err.Error(),
			fmt.Sprintf("install kubectl on %s, or set hosts.%s.kube.kubectl (and kubeconfig) if it isn't on the PATH of a non-interactive shell", dr.host, dr.host))
		return
	}
	dr.add(section, "kubectl", api.CheckOK, version, "")
	current, err := kube.CurrentContext(ctx, m, opts)
	if err != nil {
		dr.add(section, "kube context", api.CheckWarn, err.Error(), "name the context in each claim, or set one with kubectl config use-context")
	} else {
		dr.add(section, "kube context", api.CheckOK, "current context "+current, "")
	}

	// Check permissions where claims are mounted from, or in the current
	// context's default namespace.
	targets := dr.kubeTargets
	if len(targets) == 0 {
		targets = []kube.Source{{Context: current}}
	}
	seen := map[string]bool{}
	for _, t := range targets {
		if t.Context == "" {
			t.Context = current
		}
		where := t.Context + "/" + t.Namespace
		if t.Namespace == "" {
			where = t.Context
		}
		if t.Context == "" || seen[where] {
			continue
		}
		seen[where] = true
		missing, err := kube.MissingPermissions(ctx, m, opts, t.Context, t.Namespace)
		switch {
		case err != nil:
			dr.add(section, "kube access", api.CheckFail, where+": "+err.Error(), "")
		case len(missing) > 0:
			dr.add(section, "kube access", api.CheckFail, where+": not allowed to "+strings.Join(missing, ", "),
				"helper pods need create/get/delete on pods and create on pods/exec in the claim's namespace")
		default:
			dr.add(section, "kube access", api.CheckOK, where+": may run helper pods", "")
		}
	}
}

// setuidFusermount reports whether a usable (setuid) fusermount is around.
func setuidFusermount() bool {
	for _, name := range []string{"/run/wrappers/bin/fusermount3", "fusermount3", "fusermount"} {
		if p, err := exec.LookPath(name); err == nil {
			if fi, err := os.Stat(p); err == nil && fi.Mode()&os.ModeSetuid != 0 {
				return true
			}
		}
	}
	return false
}

// remoteMountScript reports, without changing anything, what the remote
// has for mounting local directories there.
const remoteMountScript = `echo "sshfs=$(command -v sshfs)"
f=$(command -v fusermount3 || command -v fusermount)
echo "fusermount=$f"
if [ -n "$f" ] && [ -u "$(readlink -f "$f")" ]; then echo setuid=yes; fi
if [ -r /dev/fuse ] && [ -w /dev/fuse ]; then echo fuse=yes; fi
`

// checkRemoteMounts checks what mounting local directories on the remote
// needs there.
func (dr *doctor) checkRemoteMounts(ctx context.Context, m *openssh.Master) {
	if !dr.mountThere {
		return
	}
	out, err := m.Run(ctx, remoteMountScript, "sh -s")
	if err != nil {
		dr.add("remote", "mounts", api.CheckFail, "inspecting the remote failed: "+err.Error(), "")
		return
	}
	facts := map[string]string{}
	for line := range strings.Lines(string(out)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		facts[k] = v
	}
	var problems []string
	if facts["sshfs"] == "" {
		problems = append(problems, "sshfs not found")
	}
	if facts["fusermount"] == "" || facts["setuid"] != "yes" {
		problems = append(problems, "no setuid fusermount")
	}
	if facts["fuse"] != "yes" {
		problems = append(problems, "/dev/fuse not usable")
	}
	if len(problems) > 0 {
		dr.add("remote", "mounts", api.CheckFail, strings.Join(problems, "; ")+" on "+dr.host,
			"install sshfs and fuse3 there (Debian: apt install sshfs fuse3; NixOS: enable tether.remote)")
		return
	}
	dr.add("remote", "mounts", api.CheckOK, "sshfs and FUSE available for local directories", "")
}

func (dr *doctor) checkRemoteGPG(ctx context.Context, m *openssh.Master) {
	if !dr.useGPG {
		dr.add("remote", "gpg", api.CheckSkip, "no profile on "+dr.host+" forwards gpg", "")
		return
	}
	out, err := m.Run(ctx, gpg.RemoteInfoScript, "sh -s")
	if err != nil {
		dr.add("remote", "gpg", api.CheckFail, "inspecting the remote failed: "+err.Error(), "")
		return
	}
	info := gpg.ParseRemoteInfo(string(out))
	if info.Gpgconf == "" {
		dr.add("remote", "gpg", api.CheckFail, "GnuPG is not installed on "+dr.host,
			"install it (Debian: apt install gnupg; NixOS: enable tether.remote)")
		return
	}
	dr.add("remote", "gpg", api.CheckOK, info.Version, "")
	dr.add("remote", "agent socket", api.CheckOK, info.Dirs["agent-socket"], "")
	dr.checkGPGHolder(ctx, m)

	if units := info.CompetingUnits(); len(units) > 0 {
		dr.add("remote", "remote gpg-agent", api.CheckWarn,
			"these units can start a gpg-agent on "+dr.host+" that takes over the forwarded socket: "+strings.Join(units, ", "),
			fmt.Sprintf("ssh %s systemctl --user mask --now %s   (NixOS: enable tether.remote)", dr.dest, strings.Join(gpg.AgentUnits(), " ")))
	} else {
		dr.add("remote", "remote gpg-agent", api.CheckOK, "no gpg-agent units will compete for the socket", "")
	}

	if local, err := gpg.LocalSecretKeys(ctx); err != nil {
		dr.add("remote", "public keys", api.CheckWarn, "couldn't list local secret keys: "+err.Error(), "")
	} else {
		var missing []string
		for _, fpr := range local {
			if !info.Fingerprints[fpr] {
				missing = append(missing, fpr)
			}
		}
		switch {
		case len(local) == 0:
			dr.add("remote", "public keys", api.CheckWarn, "no local secret keys to use remotely", "")
		case len(missing) > 0:
			dr.add("remote", "public keys", api.CheckWarn,
				fmt.Sprintf("%d of %d local keys are missing from %s's keyring; gpg there can't use them", len(missing), len(local), dr.host),
				fmt.Sprintf("gpg --export %s | ssh %s gpg --import", strings.Join(missing, " "), dr.dest))
		default:
			dr.add("remote", "public keys", api.CheckOK, fmt.Sprintf("all %d local keys are known on %s", len(local), dr.host), "")
		}
	}

	if dr.gpgSSH {
		dr.add("remote", "ssh socket", api.CheckOK, info.Dirs["agent-ssh-socket"],
			"remote shells need SSH_AUTH_SOCK set to this path: export SSH_AUTH_SOCK=\"$(gpgconf --list-dirs agent-ssh-socket)\" (the NixOS module does this)")
	}
}

// checkGPGHolder says whose agent gpg on the host uses.
func (dr *doctor) checkGPGHolder(ctx context.Context, m *openssh.Master) {
	out, err := m.Run(ctx, gpg.RemoteScript, gpg.RemoteCommand(gpg.ModeStatus, dr.gpgID, gpg.KindAgent))
	if err != nil {
		dr.add("remote", "gpg uses", api.CheckWarn, "couldn't check: "+err.Error(), "")
		return
	}
	sock := gpg.ParseSockets(string(out))[gpg.KindAgent]
	use := "tether gpg use " + dr.host
	switch name := gpg.HolderName(sock.Holder); {
	case sock.Holder == "":
		dr.add("remote", "gpg uses", api.CheckSkip, "no forwarded agent now; gpg there would start its own, without your keys", "")
	case sock.Holder == dr.gpgID:
		dr.add("remote", "gpg uses", api.CheckOK, "this machine's agent", "")
	case sock.Holder == gpg.HolderOther:
		dr.add("remote", "gpg uses", api.CheckWarn, name+", which doesn't have your keys", use)
	case !sock.Alive:
		dr.add("remote", "gpg uses", api.CheckWarn, name+"'s agent, which isn't answering (asleep or offline?)", use)
	default:
		dr.add("remote", "gpg uses", api.CheckOK, name+"'s agent, forwarded from there; "+use+" to use this machine's", "")
	}
}

// connectFix suggests a fix for a failed connection from ssh's message.
func connectFix(msg, dest string) string {
	switch {
	case strings.Contains(msg, "Host key verification failed"), strings.Contains(msg, "IDENTIFICATION HAS CHANGED"):
		return fmt.Sprintf("run `ssh %s` once and check/accept the host key; the daemon can't prompt", dest)
	case strings.Contains(msg, "Permission denied"):
		return "load the key into your agent (ssh-add); the daemon can't prompt for passphrases or passwords"
	case strings.Contains(msg, "Could not resolve hostname"):
		return "check the host name, or the alias in ~/.ssh/config"
	case strings.Contains(msg, "Connection refused"), strings.Contains(msg, "timed out"), strings.Contains(msg, "No route"):
		return fmt.Sprintf("check that %s is reachable and sshd is running", dest)
	}
	return fmt.Sprintf("try `ssh %s` by hand to see what's wrong", dest)
}

func exitCode(err error) int {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}
