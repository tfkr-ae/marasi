package extensions

import (
	"fmt"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/core"
	"github.com/tfkr-ae/marasi/domain"
)

// LaunchpadProvider supplies Launchpad repository reads, pending-launch-safe
// mutations, and live launches for the Routes VM.
type LaunchpadProvider interface {
	GetLaunchpadRepo() (domain.LaunchpadRepository, error)
	DeleteLaunchpad(id uuid.UUID) error
	UnlinkRequestFromLaunchpad(requestID, launchpadID uuid.UUID) error
	MoveLaunchpadEntries(move domain.LaunchpadMove) ([]uuid.UUID, error)
	LaunchWithOptions(options domain.LaunchOptions) (uuid.UUID, error)
}

// LaunchpadEventObserver receives notifications when Lua launchpad mutations
// succeed so the service can publish control API SSE events.
type LaunchpadEventObserver interface {
	OnLaunchpadCreated(lp *domain.Launchpad)
	OnLaunchpadUpdated(lp *domain.Launchpad)
	OnLaunchpadDeleted(id uuid.UUID)
	OnLaunchpadLinked(launchpadID, requestID uuid.UUID)
	OnLaunchpadUnlinked(launchpadID, requestID uuid.UUID)
	OnLaunchpadEntryRenamed(launchpadID, requestID uuid.UUID, name string)
	OnLaunchpadEntriesMoved(sourceID, targetID uuid.UUID, requestIDs []uuid.UUID)
}

type launchpadHandle struct {
	proxy ProxyService
}

func resolveLaunchpadProvider(l *lua.State, proxy ProxyService) (LaunchpadProvider, domain.LaunchpadRepository) {
	provider, ok := proxy.(LaunchpadProvider)
	if !ok || provider == nil {
		lua.Errorf(l, "launchpad service is unavailable")
		return nil, nil
	}
	repo, err := provider.GetLaunchpadRepo()
	if err != nil {
		lua.Errorf(l, "%s", fmt.Sprintf("getting launchpad repo: %s", err.Error()))
		return nil, nil
	}
	return provider, repo
}

func pushLaunchpadSummaryTable(l *lua.State, lp *domain.Launchpad, includeCounts bool) {
	l.CreateTable(0, 6)
	l.PushString(lp.ID.String())
	l.SetField(-2, "id")
	l.PushString(lp.Name)
	l.SetField(-2, "name")
	l.PushString(lp.Description)
	l.SetField(-2, "description")
	if includeCounts {
		l.PushInteger(lp.EntryCount)
		l.SetField(-2, "entry_count")
		if lp.LastStatusCode != nil {
			l.PushInteger(*lp.LastStatusCode)
		} else {
			l.PushNil()
		}
		l.SetField(-2, "last_status_code")
		l.CreateTable(len(lp.Hosts), 0)
		for i, host := range lp.Hosts {
			l.PushString(host)
			l.RawSetInt(-2, i+1)
		}
		l.SetField(-2, "hosts")
	}
}

func parseLuaLaunchTarget(l *lua.State, tblIdx, argIdx int) domain.LaunchTarget {
	if l.TypeOf(tblIdx) != lua.TypeTable {
		lua.ArgumentError(l, argIdx, "target must be a table")
		return domain.LaunchTarget{}
	}
	absIdx := tblIdx
	if absIdx < 0 {
		absIdx = l.Top() + absIdx + 1
	}
	var target domain.LaunchTarget
	l.PushNil()
	for l.Next(absIdx) {
		if l.TypeOf(-2) != lua.TypeString {
			l.Pop(2)
			lua.ArgumentError(l, argIdx, "target keys must be strings")
			return domain.LaunchTarget{}
		}
		key, _ := l.ToString(-2)
		switch key {
		case "host":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "target.host must be a string")
				return domain.LaunchTarget{}
			}
			target.Host, _ = l.ToString(-1)
		case "port":
			port := int(parseLuaInt64Field(l, -1, argIdx, "target.port"))
			if port < 1 || port > 65535 {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "target.port must be between 1 and 65535")
				return domain.LaunchTarget{}
			}
			target.Port = port
		case "tls":
			if l.TypeOf(-1) != lua.TypeBoolean {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "target.tls must be a boolean")
				return domain.LaunchTarget{}
			}
			target.TLS = l.ToBoolean(-1)
		case "sni":
			if l.TypeOf(-1) != lua.TypeString {
				l.Pop(2)
				lua.ArgumentError(l, argIdx, "target.sni must be a string")
				return domain.LaunchTarget{}
			}
			target.SNI, _ = l.ToString(-1)
		case "alpn":
			target.ALPN = parseLuaStringArray(l, -1, argIdx, "target.alpn")
		default:
			l.Pop(2)
			lua.ArgumentError(l, argIdx, "unknown target field "+key)
			return domain.LaunchTarget{}
		}
		l.Pop(1)
	}
	normalized, err := target.Normalize()
	if err != nil {
		lua.ArgumentError(l, argIdx, err.Error())
		return domain.LaunchTarget{}
	}
	return normalized
}

// RegisterLaunchpadType registers the "launchpad" userdata type returned by
// marasi:launchpad(), providing Routes-VM-only Launchpad reads under
// launchpad:read, organization writes under launchpad:write, and live launches
// requiring both launchpad:write and network.
func RegisterLaunchpadType(extension *Runtime, proxy ProxyService) {
	methods := []APIFunction{
		{
			Name:       "list",
			Signature:  "() -> table",
			Summary:    "Lists all launchpads in the open project as plain Lua tables with id, name, description, entry_count, last_status_code, and hosts.",
			VM:         VMRoutes,
			Permission: domain.PermissionLaunchpadRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "launchpad").(*launchpadHandle)
				_, repo := resolveLaunchpadProvider(l, handle.proxy)
				launchpads, err := repo.GetLaunchpads()
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:list: %s", err.Error()))
					return 0
				}
				l.CreateTable(len(launchpads), 0)
				for i, lp := range launchpads {
					pushLaunchpadSummaryTable(l, lp, true)
					l.RawSetInt(-2, i+1)
				}
				return 1
			},
		},
		{
			Name:       "get",
			Signature:  "(id: string, opts?: {query?: string, exclude?: table, order_by?: string}) -> table",
			Summary:    "Returns one launchpad (with id, name, description, entry_count, last_status_code, and hosts) and its linked entries as plain Lua tables.",
			VM:         VMRoutes,
			Permission: domain.PermissionLaunchpadRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "launchpad").(*launchpadHandle)
				_, repo := resolveLaunchpadProvider(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "launchpad")

				var (
					query   string
					exclude []string
					orderBy string
				)
				if !l.IsNoneOrNil(3) {
					lua.CheckType(l, 3, lua.TypeTable)
					l.PushNil()
					for l.Next(3) {
						if l.TypeOf(-2) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 3, "options keys must be strings")
							return 0
						}
						key, _ := l.ToString(-2)
						switch key {
						case "query", "q":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 3, key+" must be a string")
								return 0
							}
							query, _ = l.ToString(-1)
						case "exclude":
							exclude = parseLuaStringArray(l, -1, 3, "exclude")
						case "order_by":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 3, "order_by must be a string")
								return 0
							}
							orderBy, _ = l.ToString(-1)
						default:
							l.Pop(2)
							lua.ArgumentError(l, 3, "unknown option "+key)
							return 0
						}
						l.Pop(1)
					}
				}

				lp, err := repo.GetLaunchpad(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:get %s: %s", id, err.Error()))
					return 0
				}
				members, complete, err := repo.GetLaunchpadRequests(id, query, exclude, orderBy)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:get %s entries: %s", id, err.Error()))
					return 0
				}

				pushLaunchpadSummaryTable(l, lp, true)
				l.CreateTable(len(members), 0)
				for i, member := range members {
					pushTrafficSummaryTable(l, member)
					l.PushString(member.EntryName)
					l.SetField(-2, "name")
					l.RawSetInt(-2, i+1)
				}
				l.SetField(-2, "items")
				pushSearchIndexComplete(l, complete)
				l.SetField(-2, "index")
				return 1
			},
		},
		{
			Name:       "create",
			Signature:  "(name: string|table, description?: string) -> table",
			Summary:    "Creates a new launchpad and returns its summary table.",
			VM:         VMRoutes,
			Permission: domain.PermissionLaunchpadWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "launchpad").(*launchpadHandle)
				_, repo := resolveLaunchpadProvider(l, handle.proxy)

				var name, description string
				switch l.TypeOf(2) {
				case lua.TypeString:
					name, _ = l.ToString(2)
					if !l.IsNoneOrNil(3) {
						description = lua.CheckString(l, 3)
					}
				case lua.TypeTable:
					l.PushNil()
					for l.Next(2) {
						if l.TypeOf(-2) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 2, "field names must be strings")
							return 0
						}
						key, _ := l.ToString(-2)
						switch key {
						case "name":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 2, "name must be a string")
								return 0
							}
							name, _ = l.ToString(-1)
						case "description":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 2, "description must be a string")
								return 0
							}
							description, _ = l.ToString(-1)
						default:
							l.Pop(2)
							lua.ArgumentError(l, 2, "unknown field "+key)
							return 0
						}
						l.Pop(1)
					}
				default:
					lua.ArgumentError(l, 2, "expected name string or options table")
					return 0
				}
				if name == "" {
					lua.ArgumentError(l, 2, "name is required")
					return 0
				}

				id, err := repo.CreateLaunchpad(name, description)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:create: %s", err.Error()))
					return 0
				}
				lp := &domain.Launchpad{ID: id, Name: name, Description: description}
				if obs, ok := handle.proxy.(LaunchpadEventObserver); ok && obs != nil {
					obs.OnLaunchpadCreated(lp)
				}
				pushLaunchpadSummaryTable(l, lp, false)
				return 1
			},
		},
		{
			Name:       "update",
			Signature:  "(id: string, fields: {name?: string, description?: string}) -> table",
			Summary:    "Updates the name and/or description of an existing launchpad.",
			VM:         VMRoutes,
			Permission: domain.PermissionLaunchpadWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "launchpad").(*launchpadHandle)
				_, repo := resolveLaunchpadProvider(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "launchpad")
				lua.CheckType(l, 3, lua.TypeTable)

				var name, description *string
				l.PushNil()
				for l.Next(3) {
					if l.TypeOf(-2) != lua.TypeString {
						l.Pop(2)
						lua.ArgumentError(l, 3, "field names must be strings")
						return 0
					}
					key, _ := l.ToString(-2)
					switch key {
					case "name":
						if l.TypeOf(-1) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 3, "name must be a string")
							return 0
						}
						v, _ := l.ToString(-1)
						if v == "" {
							l.Pop(2)
							lua.ArgumentError(l, 3, "name must not be empty")
							return 0
						}
						name = &v
					case "description":
						if l.TypeOf(-1) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 3, "description must be a string")
							return 0
						}
						v, _ := l.ToString(-1)
						description = &v
					default:
						l.Pop(2)
						lua.ArgumentError(l, 3, "unknown field "+key)
						return 0
					}
					l.Pop(1)
				}

				if err := repo.UpdateLaunchpad(id, name, description); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:update %s: %s", id, err.Error()))
					return 0
				}
				lp, err := repo.GetLaunchpad(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:update %s: %s", id, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LaunchpadEventObserver); ok && obs != nil {
					obs.OnLaunchpadUpdated(lp)
				}
				pushLaunchpadSummaryTable(l, lp, false)
				return 1
			},
		},
		{
			Name:       "delete",
			Signature:  "(id: string)",
			Summary:    "Deletes an existing launchpad (refusing if a launch is pending).",
			VM:         VMRoutes,
			Permission: domain.PermissionLaunchpadWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "launchpad").(*launchpadHandle)
				provider, repo := resolveLaunchpadProvider(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "launchpad")
				if _, err := repo.GetLaunchpad(id); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:delete %s: %s", id, err.Error()))
					return 0
				}
				if err := provider.DeleteLaunchpad(id); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:delete %s: %s", id, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LaunchpadEventObserver); ok && obs != nil {
					obs.OnLaunchpadDeleted(id)
				}
				return 0
			},
		},
		{
			Name:       "link",
			Signature:  "(launchpad_id: string, request_id: string)",
			Summary:    "Links a stored request/response pair to a launchpad as its last entry.",
			VM:         VMRoutes,
			Permission: domain.PermissionLaunchpadWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "launchpad").(*launchpadHandle)
				_, repo := resolveLaunchpadProvider(l, handle.proxy)
				lpID := parseLuaUUIDArg(l, 2, "launchpad")
				reqID := parseLuaUUIDArg(l, 3, "traffic pair")
				if _, err := repo.GetLaunchpad(lpID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:link %s: %s", lpID, err.Error()))
					return 0
				}
				verifyTrafficPairsExist(l, handle.proxy, []uuid.UUID{reqID})
				if err := repo.LinkRequestToLaunchpad(reqID, lpID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:link %s/%s: %s", lpID, reqID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LaunchpadEventObserver); ok && obs != nil {
					obs.OnLaunchpadLinked(lpID, reqID)
				}
				return 0
			},
		},
		{
			Name:       "unlink",
			Signature:  "(launchpad_id: string, request_id: string)",
			Summary:    "Unlinks a request/response pair from a launchpad (refusing if its launch is pending).",
			VM:         VMRoutes,
			Permission: domain.PermissionLaunchpadWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "launchpad").(*launchpadHandle)
				provider, repo := resolveLaunchpadProvider(l, handle.proxy)
				lpID := parseLuaUUIDArg(l, 2, "launchpad")
				reqID := parseLuaUUIDArg(l, 3, "traffic pair")
				if _, err := repo.GetLaunchpad(lpID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:unlink %s: %s", lpID, err.Error()))
					return 0
				}
				if err := provider.UnlinkRequestFromLaunchpad(reqID, lpID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:unlink %s/%s: %s", lpID, reqID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LaunchpadEventObserver); ok && obs != nil {
					obs.OnLaunchpadUnlinked(lpID, reqID)
				}
				return 0
			},
		},
		{
			Name:       "rename_entry",
			Signature:  "(launchpad_id: string, request_id: string, name: string)",
			Summary:    "Renames a launchpad entry (pass \"\" to clear the entry name).",
			VM:         VMRoutes,
			Permission: domain.PermissionLaunchpadWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "launchpad").(*launchpadHandle)
				_, repo := resolveLaunchpadProvider(l, handle.proxy)
				lpID := parseLuaUUIDArg(l, 2, "launchpad")
				reqID := parseLuaUUIDArg(l, 3, "traffic pair")
				name := lua.CheckString(l, 4)

				if err := repo.RenameLaunchpadEntry(lpID, reqID, name); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:rename_entry %s/%s: %s", lpID, reqID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LaunchpadEventObserver); ok && obs != nil {
					obs.OnLaunchpadEntryRenamed(lpID, reqID, name)
				}
				return 0
			},
		},
		{
			Name:       "move_entries",
			Signature:  "(source_launchpad_id: string, opts: {request_ids: table, target_launchpad_id?: string, before_request_id?: string}) -> table",
			Summary:    "Moves or reorders launchpad entries atomically, returning an array of moved pair UUIDs in their new order.",
			VM:         VMRoutes,
			Permission: domain.PermissionLaunchpadWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "launchpad").(*launchpadHandle)
				provider, _ := resolveLaunchpadProvider(l, handle.proxy)
				sourceID := parseLuaUUIDArg(l, 2, "launchpad")
				lua.CheckType(l, 3, lua.TypeTable)

				move := domain.LaunchpadMove{
					SourceID: sourceID,
					TargetID: sourceID,
				}
				l.PushNil()
				for l.Next(3) {
					if l.TypeOf(-2) != lua.TypeString {
						l.Pop(2)
						lua.ArgumentError(l, 3, "options keys must be strings")
						return 0
					}
					key, _ := l.ToString(-2)
					switch key {
					case "request_ids":
						move.RequestIDs = parseLuaUUIDArray(l, -1, 3, "request_ids")
					case "target_launchpad_id":
						if l.TypeOf(-1) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 3, "target_launchpad_id must be a UUID string")
							return 0
						}
						raw, _ := l.ToString(-1)
						parsed, err := uuid.Parse(raw)
						if err != nil {
							l.Pop(2)
							lua.ArgumentError(l, 3, "invalid target_launchpad_id UUID")
							return 0
						}
						move.TargetID = parsed
					case "before_request_id":
						if l.TypeOf(-1) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 3, "before_request_id must be a UUID string")
							return 0
						}
						raw, _ := l.ToString(-1)
						parsed, err := uuid.Parse(raw)
						if err != nil {
							l.Pop(2)
							lua.ArgumentError(l, 3, "invalid before_request_id UUID")
							return 0
						}
						move.BeforeID = parsed
					default:
						l.Pop(2)
						lua.ArgumentError(l, 3, "unknown option "+key)
						return 0
					}
					l.Pop(1)
				}
				if len(move.RequestIDs) == 0 {
					lua.ArgumentError(l, 3, "request_ids must be a non-empty array")
					return 0
				}

				moved, err := provider.MoveLaunchpadEntries(move)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:move_entries %s: %s", sourceID, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(LaunchpadEventObserver); ok && obs != nil {
					obs.OnLaunchpadEntriesMoved(move.SourceID, move.TargetID, moved)
				}
				l.CreateTable(len(moved), 0)
				for i, id := range moved {
					l.PushString(id.String())
					l.RawSetInt(-2, i+1)
				}
				return 1
			},
		},
		{
			Name:             "launch",
			Signature:        "(launchpad_id: string, opts: {raw: string, scheme?: string, use_https?: boolean, mode?: string, target?: table, read_timeout_ms?: integer}) -> table",
			Summary:          "Launches a raw request from a launchpad through the proxy, tagging the pair with this rig's identity. Requires both launchpad:write and network.",
			VM:               VMRoutes,
			Permission:       domain.PermissionLaunchpadWrite,
			ExtraPermissions: []domain.ExtensionPermission{domain.PermissionNetwork},
			Effect:           EffectNetwork,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "launchpad").(*launchpadHandle)
				provider, repo := resolveLaunchpadProvider(l, handle.proxy)
				lpID := parseLuaUUIDArg(l, 2, "launchpad")
				lua.CheckType(l, 3, lua.TypeTable)

				var (
					raw         []byte
					hasRaw      bool
					mode        = domain.LaunchModeNormal
					scheme      string
					hasScheme   bool
					useHTTPS    bool
					hasUseHTTPS bool
					target      *domain.LaunchTarget
					readTimeout *time.Duration
				)
				l.PushNil()
				for l.Next(3) {
					if l.TypeOf(-2) != lua.TypeString {
						l.Pop(2)
						lua.ArgumentError(l, 3, "options keys must be strings")
						return 0
					}
					key, _ := l.ToString(-2)
					switch key {
					case "raw":
						if l.TypeOf(-1) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 3, "raw must be a string")
							return 0
						}
						s, _ := l.ToString(-1)
						raw = []byte(s)
						hasRaw = true
					case "mode":
						if l.TypeOf(-1) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 3, "mode must be \"normal\" or \"raw\"")
							return 0
						}
						m, _ := l.ToString(-1)
						switch m {
						case string(domain.LaunchModeNormal):
							mode = domain.LaunchModeNormal
						case string(domain.LaunchModeRaw):
							mode = domain.LaunchModeRaw
						default:
							l.Pop(2)
							lua.ArgumentError(l, 3, "mode must be \"normal\" or \"raw\"")
							return 0
						}
					case "scheme":
						if l.TypeOf(-1) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 3, "scheme must be \"http\" or \"https\"")
							return 0
						}
						s, _ := l.ToString(-1)
						if s != "http" && s != "https" {
							l.Pop(2)
							lua.ArgumentError(l, 3, "scheme must be \"http\" or \"https\"")
							return 0
						}
						scheme = s
						hasScheme = true
					case "use_https":
						if l.TypeOf(-1) != lua.TypeBoolean {
							l.Pop(2)
							lua.ArgumentError(l, 3, "use_https must be a boolean")
							return 0
						}
						useHTTPS = l.ToBoolean(-1)
						hasUseHTTPS = true
					case "target":
						t := parseLuaLaunchTarget(l, -1, 3)
						target = &t
					case "read_timeout_ms":
						ms := parseLuaInt64Field(l, -1, 3, "read_timeout_ms")
						if ms < 0 {
							l.Pop(2)
							lua.ArgumentError(l, 3, "read_timeout_ms must be >= 0")
							return 0
						}
						d := time.Duration(ms) * time.Millisecond
						readTimeout = &d
					default:
						l.Pop(2)
						lua.ArgumentError(l, 3, "unknown option "+key)
						return 0
					}
					l.Pop(1)
				}
				if !hasRaw {
					lua.ArgumentError(l, 3, "raw is required")
					return 0
				}
				if target != nil {
					if hasScheme && (scheme == "https") != target.TLS {
						lua.ArgumentError(l, 3, "scheme conflicts with target.tls")
						return 0
					}
					if hasUseHTTPS && useHTTPS != target.TLS {
						lua.ArgumentError(l, 3, "use_https conflicts with target.tls")
						return 0
					}
					useHTTPS = target.TLS
				} else if hasScheme {
					useHTTPS = (scheme == "https")
				}

				nextChain := extension.nextSenderChain(l)
				if len(nextChain) > core.MaxExtensionChainDepth {
					lua.Errorf(l, "extension sender chain depth exceeds maximum of %d", core.MaxExtensionChainDepth)
					return 0
				}

				if _, err := repo.GetLaunchpad(lpID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:launch %s: %s", lpID, err.Error()))
					return 0
				}

				launchID, err := provider.LaunchWithOptions(domain.LaunchOptions{
					Raw:            raw,
					LaunchpadID:    lpID,
					Mode:           mode,
					UseHTTPS:       useHTTPS,
					Target:         target,
					ReadTimeout:    readTimeout,
					ExtensionID:    extension.currentInstallationID(l),
					ExtensionChain: nextChain,
				})
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("launchpad:launch %s: %s", lpID, err.Error()))
					return 0
				}

				l.CreateTable(0, 2)
				l.PushString(launchID.String())
				l.SetField(-2, "launch_id")
				l.PushString(string(domain.LaunchPending))
				l.SetField(-2, "status")
				return 1
			},
		},
	}

	RegisterType(extension, "launchpad", "Routes-VM-only plain-table access to Launchpads, entries, and rig-tagged launches, from marasi:launchpad().", methods, func(l *lua.State) int {
		_ = lua.CheckUserData(l, 1, "launchpad").(*launchpadHandle)
		l.PushString("ExtensionLaunchpad")
		return 1
	})
}
