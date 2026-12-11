// Package config loads and validates tether's TOML configuration.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"

	"github.com/ryanmwright/tether/internal/authkeys"
	"github.com/ryanmwright/tether/internal/forward"
	"github.com/ryanmwright/tether/internal/kube"
	"github.com/ryanmwright/tether/internal/mount"
	"github.com/ryanmwright/tether/internal/openssh"
	"github.com/ryanmwright/tether/internal/usbip"
)

type Config struct {
	Defaults Defaults           `toml:"defaults"`
	Hosts    map[string]Host    `toml:"hosts"`
	Profiles map[string]Profile `toml:"profiles"`
}

type Defaults struct {
	ReconnectBackoff Backoff `toml:"reconnect_backoff"`
	// LocalHost offers the built-in "local" host (PVC mounts with kubectl on
	// this machine) when kubectl is installed. On by default.
	LocalHost bool `toml:"local_host"`
	// CheckTargets checks that forwards' targets answer, every 30 seconds.
	// On by default; off for targets that log every connection.
	CheckTargets bool `toml:"check_targets"`
	// Waypipe is the local waypipe binary for remote apps; default "waypipe"
	// on PATH.
	Waypipe string `toml:"waypipe"`
	// WaypipeArgs go to waypipe for every app, before the app's own
	// waypipe_args. Default DefaultWaypipeArgs.
	WaypipeArgs []string `toml:"waypipe_args"`
	// DesktopEntries lets tether write .desktop files for apps: launcher
	// entries and the entries that give remote windows their taskbar icons.
	// On by default.
	DesktopEntries bool `toml:"desktop_entries"`
}

type Host struct {
	// SSH is the destination passed to ssh, usually an alias from
	// ~/.ssh/config. Defaults to the host's name.
	SSH         string `toml:"ssh"`
	Autoconnect bool   `toml:"autoconnect"`
	// DisplayName is shown for the host in the tray and terminal UI instead
	// of its name, e.g. when the name is an IP address. Commands still take
	// the name.
	DisplayName string `toml:"display_name"`
	// Local makes this host stand for this machine, with no SSH: only PVC
	// mounts, with kubectl run here.
	Local bool `toml:"local"`
	Kube  Kube `toml:"kube"`
}

// LocalHost is the name of the built-in local host, present when kubectl is
// installed here and no configured host has that name.
const LocalHost = "local"

// Dest is where the host's session connects: its ssh destination, or
// openssh.LocalDest for a local host.
func (h Host) Dest() string {
	if h.Local {
		return openssh.LocalDest
	}
	return h.SSH
}

// Kube says how to run kubectl on a host and what helper pods look like;
// see kube.Options.
type Kube struct {
	Kubectl      string            `toml:"kubectl"`
	Kubeconfig   string            `toml:"kubeconfig"`
	Image        string            `toml:"image"`
	SFTPServer   string            `toml:"sftp_server"`
	RunAsUser    *int64            `toml:"run_as_user"`
	RunAsGroup   *int64            `toml:"run_as_group"`
	FSGroup      *int64            `toml:"fs_group"`
	MountRoot    string            `toml:"mount_root"`
	StartTimeout Duration          `toml:"start_timeout"`
	Env          map[string]string `toml:"env"`
}

func (k Kube) Options() kube.Options {
	return kube.Options{
		Kubectl:      k.Kubectl,
		Kubeconfig:   k.Kubeconfig,
		Image:        k.Image,
		SFTPServer:   k.SFTPServer,
		RunAsUser:    k.RunAsUser,
		RunAsGroup:   k.RunAsGroup,
		FSGroup:      k.FSGroup,
		MountRoot:    k.MountRoot,
		StartTimeout: time.Duration(k.StartTimeout),
		Env:          k.Env,
	}.WithDefaults()
}

// Duration is a time.Duration written as "2m".
type Duration time.Duration

func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(string(text))
	if err != nil || v <= 0 {
		return fmt.Errorf("invalid duration %q", text)
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalText() ([]byte, error) { return []byte(time.Duration(d).String()), nil }

// Profile is a named bundle of forwards, gpg, mounts, USB devices, lent
// keys and remote apps on one host.
type Profile struct {
	Host        string   `toml:"host"`
	Autoconnect bool     `toml:"autoconnect"`
	GPG         bool     `toml:"gpg"`     // forward gpg-agent
	GPGSSH      bool     `toml:"gpg_ssh"` // forward gpg-agent's SSH socket
	Forwards    []string `toml:"forwards"`
	Mounts      []Mount  `toml:"mounts"`
	USB         []string `toml:"usb"` // devices to share: bus IDs or vendor:product
	// AuthorizedKeys are public keys the host accepts while the profile is
	// up: lines tether adds to its ~/.ssh/authorized_keys and removes again.
	AuthorizedKeys []AuthorizedKey `toml:"authorized_keys"`
	// Apps can be launched on the host and shown here as local windows.
	Apps []App `toml:"apps"`
}

// AuthorizedKey is a public key to lend a host, from exactly one of Key,
// File or Host.
type AuthorizedKey struct {
	Key  string `toml:"key"`  // the key itself, "ssh-ed25519 AAAA… comment"
	File string `toml:"file"` // a .pub file here
	// Host is an ssh destination to read the key from, at Path there
	// (default: the first of ~/.ssh/id_ed25519.pub, id_ecdsa.pub, id_rsa.pub).
	Host string `toml:"host"`
	Path string `toml:"path"`
	// From restricts where the key may log in from (sshd's from="…").
	From string `toml:"from"`
	// Restrict turns off forwarding, agent, X11 and pty for the key (sshd's
	// restrict).
	Restrict bool `toml:"restrict"`
}

// Source names where the key comes from, e.g. "file:~/c.pub".
func (a AuthorizedKey) Source() string {
	switch {
	case a.Key != "":
		if k, err := authkeys.Parse(a.Key); err == nil {
			return "key:" + k.Fingerprint
		}
		return "key"
	case a.File != "":
		return "file:" + a.File
	case a.Path != "":
		return "host:" + a.Host + ":" + a.Path
	default:
		return "host:" + a.Host
	}
}

// ID tells the key apart from others on a host: its source and options.
func (a AuthorizedKey) ID() string {
	id := a.Source()
	if a.From != "" {
		id += " from=" + a.From
	}
	if a.Restrict {
		id += " restrict"
	}
	return id
}

func (a AuthorizedKey) validate() error {
	n := 0
	for _, s := range []string{a.Key, a.File, a.Host} {
		if s != "" {
			n++
		}
	}
	if n != 1 {
		return errors.New("needs exactly one of key, file or host")
	}
	if a.Path != "" && a.Host == "" {
		return errors.New("path is only for host")
	}
	if a.Key != "" {
		if _, err := authkeys.Parse(a.Key); err != nil {
			return err
		}
	}
	if a.Host != "" && !validDest(a.Host) {
		return fmt.Errorf("invalid ssh destination %q", a.Host)
	}
	if a.Path != "" && strings.ContainsFunc(a.Path, unicode.IsControl) {
		return fmt.Errorf("invalid path %q", a.Path)
	}
	if a.From != "" {
		return authkeys.ValidateFrom(a.From)
	}
	return nil
}

type Direction = mount.Direction

const (
	RemoteToLocal = mount.RemoteToLocal
	LocalToRemote = mount.LocalToRemote
)

type Mount struct {
	Direction Direction `toml:"direction"`
	Remote    string    `toml:"remote"`
	Local     string    `toml:"local"`
	Options   []string  `toml:"options"`
	// PVC mounts a Kubernetes claim here instead: "[context/]namespace/claim".
	// Direction and Remote are then unused.
	PVC      string `toml:"pvc"`
	SubPath  string `toml:"sub_path"`
	ReadOnly bool   `toml:"read_only"`
}

// Spec is the mount as the mount package describes it, not yet normalized.
// A PVC mount gets the host's kube options, and its default mount point if
// Local is empty.
func (m Mount) Spec(h Host) (mount.Spec, error) {
	if m.PVC == "" {
		return mount.Spec{Direction: m.Direction, Remote: m.Remote, Local: m.Local, Options: m.Options}, nil
	}
	k, err := kube.ParseRef(m.PVC)
	if err != nil {
		return mount.Spec{}, err
	}
	k.SubPath, k.ReadOnly, k.Opts = m.SubPath, m.ReadOnly, h.Kube.Options()
	local := m.Local
	if local == "" {
		local = mount.DefaultPVCLocal(k.Opts.MountRoot, k)
	}
	return mount.Spec{Direction: mount.PVCToLocal, Local: local, Options: m.Options, Kube: &k}, nil
}

// Backoff is a reconnect delay range, written as "1s..60s" or a single
// duration for a fixed delay.
type Backoff struct {
	Min, Max time.Duration
}

func (b *Backoff) UnmarshalText(text []byte) error {
	lo, hi, isRange := strings.Cut(string(text), "..")
	if !isRange {
		hi = lo
	}
	var err error
	if b.Min, err = time.ParseDuration(strings.TrimSpace(lo)); err != nil {
		return fmt.Errorf("invalid backoff %q: %w", text, err)
	}
	if b.Max, err = time.ParseDuration(strings.TrimSpace(hi)); err != nil {
		return fmt.Errorf("invalid backoff %q: %w", text, err)
	}
	if b.Min <= 0 || b.Max < b.Min {
		return fmt.Errorf("invalid backoff %q: need 0 < min <= max", text)
	}
	return nil
}

func (b Backoff) MarshalText() ([]byte, error) {
	return []byte(b.Min.String() + ".." + b.Max.String()), nil
}

func Default() *Config {
	return &Config{
		Defaults: Defaults{ReconnectBackoff: Backoff{Min: time.Second, Max: time.Minute}, LocalHost: true, CheckTargets: true, WaypipeArgs: slices.Clone(DefaultWaypipeArgs), DesktopEntries: true},
		Hosts:    map[string]Host{},
		Profiles: map[string]Profile{},
	}
}

// Load reads the config at path. A missing file yields the default (empty)
// config.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Default(), nil
	}
	if err != nil {
		return nil, err
	}
	c, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

func Parse(data []byte) (*Config, error) {
	c := Default()
	md, err := toml.Decode(string(data), c)
	if err != nil {
		return nil, err
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("unknown keys: %s", strings.Join(keys, ", "))
	}
	for name, h := range c.Hosts {
		if h.SSH == "" && !h.Local {
			h.SSH = name
			c.Hosts[name] = h
		}
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return c, nil
}

var namePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidateHost checks one host's name and ssh destination.
func ValidateHost(name string, h Host) error {
	var errs []error
	if !namePattern.MatchString(name) {
		errs = append(errs, fmt.Errorf("hosts.%s: name must match %s", name, namePattern))
	}
	if strings.ContainsFunc(h.DisplayName, unicode.IsControl) {
		errs = append(errs, fmt.Errorf("hosts.%s.display_name: no control characters or line breaks", name))
	}
	if err := h.Kube.Options().Validate(); err != nil {
		errs = append(errs, fmt.Errorf("hosts.%s.kube: %w", name, err))
	}
	if h.Local {
		return errors.Join(errs...)
	}
	if !validDest(h.SSH) {
		errs = append(errs, fmt.Errorf("hosts.%s.ssh: invalid destination %q", name, h.SSH))
	}
	return errors.Join(errs...)
}

// validDest checks an ssh destination. It is passed to ssh as an argument,
// so it must not be mistaken for an option.
func validDest(dest string) bool {
	return dest != "" && !strings.HasPrefix(dest, "-") && !strings.ContainsFunc(dest, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	})
}

func validateMount(m Mount, h Host, home string) error {
	switch {
	case m.PVC != "" && (m.Remote != "" || m.Direction != ""):
		return errors.New("pvc can't be combined with remote or direction")
	case m.PVC == "" && (m.SubPath != "" || m.ReadOnly):
		return errors.New("sub_path and read_only are only for pvc mounts")
	case m.PVC == "" && h.Local:
		return errors.New("the host is local, so it can only have pvc mounts")
	case m.PVC == "" && (m.Remote == "" || m.Local == ""):
		return errors.New("remote and local are required")
	}
	spec, err := m.Spec(h)
	if err != nil {
		return err
	}
	_, err = mount.Normalize(spec, home)
	return err
}

// Validate reports every problem found, not just the first.
func (c *Config) Validate() error {
	home, _ := os.UserHomeDir()
	var errs []error
	if strings.HasPrefix(c.Defaults.Waypipe, "-") || strings.ContainsFunc(c.Defaults.Waypipe, unicode.IsControl) {
		errs = append(errs, fmt.Errorf("defaults.waypipe: invalid path %q", c.Defaults.Waypipe))
	}
	if err := validateArgs(c.Defaults.WaypipeArgs); err != nil {
		errs = append(errs, fmt.Errorf("defaults.waypipe_args: %w", err))
	}
	for _, name := range slices.Sorted(maps.Keys(c.Hosts)) {
		if err := ValidateHost(name, c.Hosts[name]); err != nil {
			errs = append(errs, err)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(c.Profiles)) {
		p := c.Profiles[name]
		if !namePattern.MatchString(name) {
			errs = append(errs, fmt.Errorf("profiles.%s: name must match %s", name, namePattern))
		}
		host, known := c.Hosts[p.Host]
		if p.Host == LocalHost && !known && c.Defaults.LocalHost {
			host, known = Host{Local: true}, true // the built-in local host
		}
		if p.Host == "" {
			errs = append(errs, fmt.Errorf("profiles.%s.host: required", name))
		} else if !known {
			errs = append(errs, fmt.Errorf("profiles.%s.host: unknown host %q", name, p.Host))
		}
		if host.Local && (p.GPG || p.GPGSSH || len(p.USB) > 0 || len(p.AuthorizedKeys) > 0 || len(p.Apps) > 0) {
			errs = append(errs, fmt.Errorf("profiles.%s: host %q is local, so it can only have PVC mounts and Kubernetes forwards", name, p.Host))
		}
		for i, f := range p.Forwards {
			_, spec, err := forward.ParseInput(f)
			switch {
			case err != nil:
				errs = append(errs, fmt.Errorf("profiles.%s.forwards[%d]: %w", name, i, err))
			case host.Local && spec.Kind != forward.Kube:
				errs = append(errs, fmt.Errorf("profiles.%s.forwards[%d]: host %q is local, so it can only have Kubernetes forwards (K:…)", name, i, p.Host))
			}
		}
		for i, m := range p.Mounts {
			if err := validateMount(m, host, home); err != nil {
				errs = append(errs, fmt.Errorf("profiles.%s.mounts[%d]: %w", name, i, err))
			}
		}
		for i, u := range p.USB {
			if _, err := usbip.ParseSpec(u); err != nil {
				errs = append(errs, fmt.Errorf("profiles.%s.usb[%d]: %w", name, i, err))
			}
		}
		for i, a := range p.AuthorizedKeys {
			if err := a.validate(); err != nil {
				errs = append(errs, fmt.Errorf("profiles.%s.authorized_keys[%d]: %w", name, i, err))
			}
		}
		errs = append(errs, validateApps(name, p.Apps)...)
	}
	return errors.Join(errs...)
}
