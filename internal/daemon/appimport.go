package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ryanmwright/tether/internal/api"
	"github.com/ryanmwright/tether/internal/config"
	"github.com/ryanmwright/tether/internal/rpc"
	"github.com/ryanmwright/tether/internal/waypipe"
)

const appImportTimeout = 30 * time.Second

// handleAppImport lists a host's .desktop entries, or works one out fully
// (with what the launch script resolves it to, and its icon cached for the
// app it will become), for `tether app import`.
func (d *Daemon) handleAppImport(ctx context.Context, params json.RawMessage) (any, error) {
	p, err := decode[api.AppImportParams](params)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, appImportTimeout)
	defer cancel()
	m, host, release, err := d.hostMaster(ctx, p.Host)
	if err != nil {
		return nil, err
	}
	defer release()
	out, err := m.Run(ctx, "", waypipe.EntriesCommand(p.ID))
	if err != nil {
		return nil, fmt.Errorf("listing the .desktop entries on %s: %w", p.Host, err)
	}
	res := api.AppImportResult{Entries: []api.AppEntry{}}
	for _, e := range waypipe.ParseEntries(string(out)) {
		if !e.Launchable() || p.ID == "" && !p.All && !e.Listed() {
			continue
		}
		res.Entries = append(res.Entries, appEntry(e))
	}
	slices.SortFunc(res.Entries, func(a, b api.AppEntry) int { return strings.Compare(a.ID, b.ID) })
	if p.ID == "" {
		return res, nil
	}
	if len(res.Entries) == 0 {
		return nil, rpc.Errorf(api.CodeNotFound, "no app %s.desktop on %s; `tether app import %s` lists them", p.ID, p.Host, p.Host)
	}

	// What launching it would resolve it to.
	e := &res.Entries[0]
	resolve := func() (waypipe.Output, int, string) {
		a := config.App{Name: p.Name, Command: e.Command, Flatpak: e.Flatpak, DesktopEntry: e.DesktopEntry}
		wa := appScript(a, want{})
		wa.Resolve, wa.Move, wa.Native = true, string(config.MoveNever), host.Local
		wa.KnownIconStamp = waypipe.NoIconData
		if p.Profile != "" && p.Name != "" && !host.Local {
			_, wa.KnownIconStamp = d.desktop.CachedIcon(p.Host, p.Profile+"/"+p.Name)
		}
		return resolveApp(ctx, m, wa)
	}
	ro, code, msg := resolve()
	if code == waypipe.ExitNotFound && len(e.Command) > 0 {
		// The command doesn't run by itself (it's in the Nix store, or not
		// on the PATH a login has): run it through its entry.
		e.Command, e.DesktopEntry = nil, e.ID
		ro, code, msg = resolve()
	}
	if code != 0 || ro.AppID == "" {
		e.Problem = cmp.Or(msg, fmt.Sprintf("the launch script exited with status %d", code))
		return res, nil
	}
	e.AppID, e.AppIDAlts, e.AppIDFrom = ro.AppID, ro.AppIDAlts, ro.AppIDFrom
	e.Icon = ro.IconName
	if p.Profile != "" && p.Name != "" && !host.Local {
		if e.Icon, err = cacheIcon(d.desktop, p.Host, p.Profile+"/"+p.Name, ro); err != nil {
			d.log.Warn("caching the app's icon", "app", p.Profile+"/"+p.Name, "err", err)
		}
	}
	return res, nil
}

// appEntry is e as the API has it, run as e.Import says.
func appEntry(e waypipe.RemoteEntry) api.AppEntry {
	a := api.AppEntry{
		ID:        e.ID,
		Name:      e.Name,
		File:      e.File,
		Hidden:    !e.Listed(),
		JetBrains: e.JetBrains(),
	}
	switch kind, target, argv := e.Import(); kind {
	case waypipe.KindFlatpak:
		a.Flatpak = target
	case waypipe.KindDesktopEntry:
		a.DesktopEntry = target
	default:
		a.Command = argv
	}
	return a
}
