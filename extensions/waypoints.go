package extensions

import (
	"fmt"
	"strings"

	"github.com/Shopify/go-lua"
	"github.com/tfkr-ae/marasi/domain"
)

// WaypointsProvider supplies live hosts-style waypoint reads and persisted
// mutations for the Dual-VM runtime.
type WaypointsProvider interface {
	WaypointSnapshot() *domain.WaypointSnapshot
	ApplyWaypointChange(change func(domain.WaypointRepository) (publish bool, err error)) (bool, error)
}

// WaypointsEventObserver receives notifications when Lua waypoint mutations
// succeed so the service can publish waypoint.* SSE events.
type WaypointsEventObserver interface {
	OnWaypointAdded(snap *domain.WaypointSnapshot)
	OnWaypointUpdated(snap *domain.WaypointSnapshot)
	OnWaypointRemoved(snap *domain.WaypointSnapshot)
}

type waypointsHandle struct {
	proxy ProxyService
}

func resolveWaypointsProvider(l *lua.State, proxy ProxyService) WaypointsProvider {
	provider, ok := proxy.(WaypointsProvider)
	if !ok || provider == nil {
		lua.Errorf(l, "waypoints service is unavailable")
		return nil
	}
	return provider
}

func pushWaypointItemsTable(l *lua.State, items []*domain.Waypoint) {
	l.CreateTable(len(items), 0)
	for i, item := range items {
		l.CreateTable(0, 2)
		l.PushString(item.Hostname)
		l.SetField(-2, "hostname")
		l.PushString(item.Override)
		l.SetField(-2, "override")
		l.RawSetInt(-2, i+1)
	}
}

func pushWaypointResultTable(l *lua.State, snap *domain.WaypointSnapshot) {
	l.CreateTable(0, 2)
	pushWaypointItemsTable(l, snap.Items())
	l.SetField(-2, "items")
	l.PushString(snap.Text())
	l.SetField(-2, "text")
}

// RegisterWaypointsType registers the waypoints type returned by
// marasi:waypoints(). Read methods run in both VMs under waypoints:read; write
// methods run only in the Routes VM and Workshop Bench scripts under
// waypoints:write, editing the open project's hosts text directly and
// publishing waypoint.* SSE events.
func RegisterWaypointsType(extension *Runtime) {
	writable := func(l *lua.State) {
		if parentCtx := extension.parentExecutionContext(); parentCtx != nil && parentCtx.Err() != nil {
			lua.Errorf(l, "%s", fmt.Sprintf("waypoints: extension %s is no longer loaded", extension.MetadataSnapshot().Name))
		}
	}

	funcs := []APIFunction{
		{
			Name:       "list",
			Signature:  "() -> table",
			Summary:    "Returns the active waypoints as an array of {hostname, override} tables sorted by hostname.",
			VM:         VMBoth,
			Permission: domain.PermissionWaypointsRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "waypoints").(*waypointsHandle)
				provider := resolveWaypointsProvider(l, handle.proxy)
				pushWaypointItemsTable(l, provider.WaypointSnapshot().Items())
				return 1
			},
		},
		{
			Name:       "text",
			Signature:  "() -> string",
			Summary:    "Returns the open project's raw hosts-style waypoints text verbatim.",
			VM:         VMBoth,
			Permission: domain.PermissionWaypointsRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "waypoints").(*waypointsHandle)
				provider := resolveWaypointsProvider(l, handle.proxy)
				l.PushString(provider.WaypointSnapshot().Text())
				return 1
			},
		},
		{
			Name:       "resolve",
			Signature:  "(host_or_hostport: string) -> string|nil",
			Summary:    "Resolves a hostname or host:port against the live waypoints snapshot (case-insensitive, exact host:port beats host-only, following multi-hop chains) and returns the final dial override or nil when unmatched.",
			VM:         VMBoth,
			Permission: domain.PermissionWaypointsRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "waypoints").(*waypointsHandle)
				target := lua.CheckString(l, 2)
				provider := resolveWaypointsProvider(l, handle.proxy)
				resolved, ok := provider.WaypointSnapshot().Resolve(target)
				if !ok {
					l.PushNil()
					return 1
				}
				l.PushString(resolved)
				return 1
			},
		},
		{
			Name:       "add",
			Signature:  "(hostname: string, override: string) -> table",
			Summary:    "Appends a waypoint surgically to the open project's hosts text (optional :port on either side), updates live routing, publishes waypoint.added, and returns {items, text}. Raises an error on invalid input, duplicate match key, or cycle.",
			VM:         VMRoutes,
			Permission: domain.PermissionWaypointsWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "waypoints").(*waypointsHandle)
				hostname := lua.CheckString(l, 2)
				override := lua.CheckString(l, 3)
				writable(l)
				provider := resolveWaypointsProvider(l, handle.proxy)
				if _, err := provider.ApplyWaypointChange(func(repo domain.WaypointRepository) (bool, error) {
					return true, repo.CreateWaypoint(hostname, override)
				}); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("waypoints: adding %q: %s", hostname, err.Error()))
					return 0
				}
				snap := provider.WaypointSnapshot()
				if observer, ok := handle.proxy.(WaypointsEventObserver); ok && observer != nil {
					observer.OnWaypointAdded(snap)
				}
				pushWaypointResultTable(l, snap)
				return 1
			},
		},
		{
			Name:       "update",
			Signature:  "(hostname: string, override: string) -> table",
			Summary:    "Updates an existing waypoint surgically in the open project's hosts text (splitting it off a multi-host line when needed), updates live routing, publishes waypoint.updated when changed, and returns {items, text}. Raises an error when missing, invalid, or cyclic.",
			VM:         VMRoutes,
			Permission: domain.PermissionWaypointsWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "waypoints").(*waypointsHandle)
				hostname := lua.CheckString(l, 2)
				override := lua.CheckString(l, 3)
				writable(l)
				provider := resolveWaypointsProvider(l, handle.proxy)
				changed, err := provider.ApplyWaypointChange(func(repo domain.WaypointRepository) (bool, error) {
					return repo.UpdateWaypoint(hostname, override)
				})
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("waypoints: updating %q: %s", hostname, err.Error()))
					return 0
				}
				snap := provider.WaypointSnapshot()
				if changed {
					if observer, ok := handle.proxy.(WaypointsEventObserver); ok && observer != nil {
						observer.OnWaypointUpdated(snap)
					}
				}
				pushWaypointResultTable(l, snap)
				return 1
			},
		},
		{
			Name:       "remove",
			Signature:  "(hostname: string) -> table",
			Summary:    "Removes an existing waypoint surgically from the open project's hosts text while keeping comments and sibling hosts, updates live routing, publishes waypoint.removed, and returns {items, text}. Raises an error when missing or invalid.",
			VM:         VMRoutes,
			Permission: domain.PermissionWaypointsWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "waypoints").(*waypointsHandle)
				hostname := lua.CheckString(l, 2)
				writable(l)
				provider := resolveWaypointsProvider(l, handle.proxy)
				if _, err := provider.ApplyWaypointChange(func(repo domain.WaypointRepository) (bool, error) {
					return true, repo.DeleteWaypoint(hostname)
				}); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("waypoints: removing %q: %s", hostname, err.Error()))
					return 0
				}
				snap := provider.WaypointSnapshot()
				if observer, ok := handle.proxy.(WaypointsEventObserver); ok && observer != nil {
					observer.OnWaypointRemoved(snap)
				}
				pushWaypointResultTable(l, snap)
				return 1
			},
		},
		{
			Name:       "set_text",
			Signature:  "(text: string) -> table",
			Summary:    "Validates and atomically replaces the open project's hosts-style waypoints text, updates live routing, publishes waypoint.updated when changed, and returns {items, text}. Raises a line-numbered error on malformed lines, duplicates, or cycles.",
			VM:         VMRoutes,
			Permission: domain.PermissionWaypointsWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "waypoints").(*waypointsHandle)
				text := lua.CheckString(l, 2)
				writable(l)
				provider := resolveWaypointsProvider(l, handle.proxy)
				changed, err := provider.ApplyWaypointChange(func(repo domain.WaypointRepository) (bool, error) {
					return repo.SetWaypointText(text)
				})
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("waypoints: setting text: %s", err.Error()))
					return 0
				}
				snap := provider.WaypointSnapshot()
				if changed {
					if observer, ok := handle.proxy.(WaypointsEventObserver); ok && observer != nil {
						observer.OnWaypointUpdated(snap)
					}
				}
				pushWaypointResultTable(l, snap)
				return 1
			},
		},
	}

	RegisterType(extension, "waypoints", "The open project's hosts-style waypoints, from marasi:waypoints(). Read methods run in both VMs under waypoints:read; write methods run in the Routes VM and Workshop Bench scripts under waypoints:write and edit the project's hosts text directly.", funcs, func(l *lua.State) int {
		handle := lua.CheckUserData(l, 1, "waypoints").(*waypointsHandle)
		if provider, ok := handle.proxy.(WaypointsProvider); ok && provider != nil {
			items := provider.WaypointSnapshot().Items()
			var b strings.Builder
			fmt.Fprintf(&b, "Waypoints (%d)", len(items))
			for _, item := range items {
				fmt.Fprintf(&b, "\n  - %s -> %s", item.Hostname, item.Override)
			}
			l.PushString(b.String())
			return 1
		}
		l.PushString("Waypoints (unavailable)")
		return 1
	})
}
