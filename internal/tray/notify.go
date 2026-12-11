package tray

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"

	"github.com/ryanmwright/tether/internal/api"
)

// Notice is a desktop notification about a change. Key groups notices about
// the same thing, so a newer one replaces an older one on screen.
type Notice struct {
	Key     string
	Summary string
	Body    string
	Urgent  bool
	// Button, when Action is set, labels a button that runs it.
	Button string
	Action *Action
}

// Changes lists what's worth telling the user between two snapshots:
// forwards, mounts, USB devices or running apps failing, apps closed by a
// lost connection or moved to another machine, and which machine's keys gpg on
// a host uses, with a button to use this one's. Hosts' connections are
// connAlerts' job.
func Changes(prev, cur api.Status) []Notice {
	before := map[string]api.HostStatus{}
	for _, h := range prev.Hosts {
		before[h.Name] = h
	}
	var notices []Notice
	for _, h := range cur.Hosts {
		old, known := before[h.Name]
		if !known {
			continue
		}
		key := "host:" + h.Name

		if by, was := gpgUsedBy(h), gpgUsedBy(old); by != was {
			switch {
			case by != "":
				notices = append(notices, Notice{Key: key + ":gpg", Summary: "gpg on " + h.Title() + ": in use by " + by,
					Body:   "gpg there uses " + by + "'s keys, not this machine's. Yours stay forwarded, ready.",
					Button: "Use this machine's keys", Action: gpgClaimAction(h)})
			case gpgOn(h):
				notices = append(notices, Notice{Key: key + ":gpg", Summary: "gpg on " + h.Title() + ": using this machine's keys",
					Body: "It was using " + was + "'s."})
			}
		}

		oldFwd := map[string]api.ForwardStatus{}
		for _, f := range old.Forwards {
			oldFwd[f.Spec] = f
		}
		for _, f := range h.Forwards {
			if f.State == api.StateError && oldFwd[f.Spec].State != api.StateError {
				notices = append(notices, Notice{Key: key + ":fwd:" + f.Spec, Summary: fmt.Sprintf("%s: %s failed", h.Title(), f.Spec), Body: f.Error})
			}
		}
		oldMnt := map[string]api.MountStatus{}
		for _, m := range old.Mounts {
			oldMnt[m.Key] = m
		}
		for _, m := range h.Mounts {
			if m.State == api.StateError && oldMnt[m.Key].State != api.StateError {
				notices = append(notices, Notice{Key: key + ":mount:" + m.Key, Summary: h.Title() + ": mount failed", Body: m.Key + "\n" + m.Error})
			}
		}
		oldUSB := map[string]api.USBStatus{}
		for _, u := range old.USB {
			oldUSB[u.Device] = u
		}
		for _, u := range h.USB {
			if u.State == api.StateError && oldUSB[u.Device].State != api.StateError {
				notices = append(notices, Notice{Key: key + ":usb:" + u.Device, Summary: h.Title() + ": USB device " + u.Device + " failed", Body: u.Error})
			}
		}
		oldKey := map[string]api.AuthKeyStatus{}
		for _, k := range old.AuthorizedKeys {
			oldKey[k.Name()] = k
		}
		for _, k := range h.AuthorizedKeys {
			if k.State == api.StateError && oldKey[k.Name()].State != api.StateError {
				notices = append(notices, Notice{Key: key + ":key:" + k.Name(), Summary: h.Title() + ": lending key " + k.Source + " failed", Body: k.Error})
			}
		}
		oldApp := map[string]api.AppStatus{}
		for _, a := range old.Apps {
			oldApp[a.ID] = a
		}
		var lost []string
		for _, a := range h.Apps {
			was := oldApp[a.ID].State
			switch {
			case a.State == was:
			case a.State == api.AppElsewhere:
				// e.g. "Kate: moved to office-laptop"
				notices = append(notices, Notice{Key: key + ":app:" + a.ID, Summary: a.Title() + ": " + a.Detail(),
					Body: "Run it here again to bring it back."})
			case a.State == api.AppFailed && was == api.AppRunning:
				// A launch that fails is told to whoever launched it.
				n := Notice{Key: key + ":app:" + a.ID, Summary: h.Title() + ": " + a.Title() + " failed", Body: a.Detail()}
				if a.Profile != "" {
					n.Button, n.Action = "Run again", appRunAction(a)
				}
				notices = append(notices, n)
			case a.State == api.AppLost:
				lost = append(lost, a.Title())
			}
		}
		// One notice for the windows a dropped connection took away.
		if len(lost) > 0 {
			notices = append(notices, Notice{Key: key + ":apps-lost",
				Summary: fmt.Sprintf("%s: connection lost, %s closed", h.Title(), strings.Join(lost, ", ")),
				Body:    "Apps set to restart open again when it reconnects."})
		}
	}
	return notices
}

// How long a host must stay unconnected before the user is told: longer for
// one that hasn't connected yet, which may be a VM still booting along with
// this machine.
const (
	firstConnectGrace = 2 * time.Minute
	reconnectGrace    = 20 * time.Second
)

// connAlerts tells the user about hosts that stay unconnected, not about
// each failed attempt: a host is reported once it has been failing for a
// grace period, and its coming back only if it was reported.
type connAlerts struct {
	show         func(Notice)
	first, again time.Duration // grace periods

	mu    sync.Mutex
	hosts map[string]*connAlert
}

type connAlert struct {
	up    bool        // connected, last it was settled
	lost  bool        // it was connected when it started failing
	title string      // the host's, for people
	err   string      // the latest error
	timer *time.Timer // running while it fails, until it's reported
	gen   int         // which timer is current
	told  bool        // reported as not connected
}

func newConnAlerts(show func(Notice)) *connAlerts {
	return &connAlerts{show: show, first: firstConnectGrace, again: reconnectGrace, hosts: map[string]*connAlert{}}
}

// update follows a status; an empty one forgets every host.
func (c *connAlerts) update(st api.Status) {
	var notices []Notice
	c.mu.Lock()
	seen := map[string]bool{}
	for _, h := range st.Hosts {
		seen[h.Name] = true
		a := c.hosts[h.Name]
		if a == nil {
			a = &connAlert{}
			c.hosts[h.Name] = a
		}
		a.title = h.Title()
		switch h.State {
		case api.StateUp, api.StateDegraded:
			a.stop()
			if a.told {
				notices = append(notices, Notice{Key: "host:" + h.Name, Summary: h.Title() + ": connected again"})
			}
			a.up, a.told = true, false
		case api.StateError:
			a.err = h.Error
			if a.timer == nil && !a.told {
				grace := c.first
				if a.up {
					grace = c.again
				}
				a.lost, a.up = a.up, false
				a.gen++
				name, gen := h.Name, a.gen
				a.timer = time.AfterFunc(grace, func() { c.expire(name, gen) })
			}
		case api.StateDown: // disconnected on purpose
			a.stop()
			a.up, a.told = false, false
		}
		// Pending: connecting, or retrying while failing; wait and see.
	}
	for name, a := range c.hosts {
		if !seen[name] {
			a.stop()
			delete(c.hosts, name)
		}
	}
	c.mu.Unlock()
	for _, n := range notices {
		c.show(n)
	}
}

// expire reports a host whose grace period, timer gen, ran out.
func (c *connAlerts) expire(name string, gen int) {
	c.mu.Lock()
	a := c.hosts[name]
	if a == nil || a.timer == nil || a.gen != gen {
		c.mu.Unlock()
		return
	}
	a.timer, a.told = nil, true
	n := Notice{Key: "host:" + name, Summary: a.title + ": not connected", Body: a.err + "\nRetrying in the background.", Urgent: true}
	if a.lost {
		n.Summary = a.title + ": connection lost"
	}
	c.mu.Unlock()
	c.show(n)
}

func (a *connAlert) stop() {
	if a.timer != nil {
		a.timer.Stop()
		a.timer = nil
	}
}

// Notifier shows notices through the freedesktop notification service.
type Notifier struct {
	conn *dbus.Conn

	mu      sync.Mutex
	ids     map[string]uint32    // last notification per key, to replace it
	actions map[uint32]*Action   // what each notification's button does
	answers map[uint32]chan bool // Ask's notifications: whether the button was clicked
}

const (
	notifications      = "org.freedesktop.Notifications"
	notificationsPath  = "/org/freedesktop/Notifications"
	notificationAction = "act"
)

// NewNotifier connects to the notification service. onAction runs the
// action of a notice whose button (or body) is clicked.
func NewNotifier(onAction func(*Action)) (*Notifier, error) {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, err
	}
	n := &Notifier{conn: conn, ids: map[string]uint32{}, actions: map[uint32]*Action{}, answers: map[uint32]chan bool{}}
	if err := conn.AddMatchSignal(dbus.WithMatchInterface(notifications), dbus.WithMatchObjectPath(notificationsPath)); err == nil {
		signals := make(chan *dbus.Signal, 16)
		conn.Signal(signals)
		go func() {
			for sig := range signals { // closed with the connection
				n.signal(sig, onAction)
			}
		}()
	}
	return n, nil
}

func (n *Notifier) signal(sig *dbus.Signal, onAction func(*Action)) {
	if len(sig.Body) == 0 {
		return
	}
	id, _ := sig.Body[0].(uint32)
	n.mu.Lock()
	a := n.actions[id]
	if ch := n.answers[id]; ch != nil {
		switch sig.Name {
		case notifications + ".ActionInvoked":
			key, _ := sig.Body[len(sig.Body)-1].(string)
			ch <- key == notificationAction
			delete(n.answers, id)
		case notifications + ".NotificationClosed":
			ch <- false
			delete(n.answers, id)
		}
	}
	switch sig.Name {
	case notifications + ".ActionInvoked":
	case notifications + ".NotificationClosed":
		delete(n.actions, id)
		a = nil
	default:
		a = nil
	}
	n.mu.Unlock()
	if a != nil && onAction != nil {
		onAction(a)
	}
}

func (n *Notifier) Show(notice Notice) error {
	urgency := byte(1)
	if notice.Urgent {
		urgency = 2
	}
	actions := []string{}
	if notice.Action != nil {
		// "default" is clicking the notification itself.
		actions = []string{"default", notice.Button, notificationAction, notice.Button}
	}
	n.mu.Lock()
	replaces := n.ids[notice.Key]
	n.mu.Unlock()
	obj := n.conn.Object(notifications, notificationsPath)
	call := obj.Call(notifications+".Notify", 0,
		"tether", replaces, "network-server", notice.Summary, notice.Body,
		actions, map[string]dbus.Variant{"urgency": dbus.MakeVariant(urgency)}, int32(-1))
	if call.Err != nil {
		return call.Err
	}
	var id uint32
	if err := call.Store(&id); err != nil {
		return err
	}
	n.mu.Lock()
	n.ids[notice.Key] = id
	if notice.Action != nil {
		n.actions[id] = notice.Action
	} else {
		delete(n.actions, id)
	}
	n.mu.Unlock()
	return nil
}

// Ask shows notice as a question, with notice.Button as the answer yes, and
// waits for one: true when the button is clicked; false when the notice is
// dismissed, or ctx ends first (the notice is then taken down).
func (n *Notifier) Ask(ctx context.Context, notice Notice) (bool, error) {
	ch := make(chan bool, 1)
	obj := n.conn.Object(notifications, notificationsPath)
	// Held until the answer has somewhere to go.
	n.mu.Lock()
	call := obj.Call(notifications+".Notify", 0,
		"tether", n.ids[notice.Key], "network-server", notice.Summary, notice.Body,
		[]string{notificationAction, notice.Button},
		map[string]dbus.Variant{"urgency": dbus.MakeVariant(byte(2))}, int32(0))
	var id uint32
	err := call.Err
	if err == nil {
		err = call.Store(&id)
	}
	if err == nil {
		n.ids[notice.Key] = id
		n.answers[id] = ch
	}
	n.mu.Unlock()
	if err != nil {
		return false, err
	}
	select {
	case yes := <-ch:
		return yes, nil
	case <-ctx.Done():
		n.mu.Lock()
		delete(n.answers, id)
		n.mu.Unlock()
		obj.Call(notifications+".CloseNotification", 0, id)
		return false, ctx.Err()
	}
}

func (n *Notifier) Close() error { return n.conn.Close() }

// askTimeout is how long a move question waits for an answer.
const askTimeout = 2 * time.Minute

// AskMove asks, as a notification, whether to move an app that is open on
// another machine here (q from api.AppResult.Confirm). It waits up to
// ctx's deadline; false is no, a dismissed notice, or no answer in time.
func AskMove(ctx context.Context, n *Notifier, q api.AppConfirm) (bool, error) {
	// The first sentence says where it is; the rest is the question.
	summary, body, _ := strings.Cut(q.Message, ". ")
	return n.Ask(ctx, Notice{Key: "app-run", Summary: strings.TrimSuffix(summary, "."), Body: body, Button: "Move it here"})
}
