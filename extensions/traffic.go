package extensions

import (
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

const (
	// defaultTrafficListLimit is the page size used when marasi:traffic():list
	// omits opts.limit.
	defaultTrafficListLimit = 200
	// maxTrafficListLimit caps opts.limit for marasi:traffic():list.
	maxTrafficListLimit = 500
)

// TrafficEventObserver receives notifications when Lua traffic annotation
// writes succeed so the service can publish control API SSE events.
type TrafficEventObserver interface {
	OnTrafficMetadataUpdated(id uuid.UUID, metadata map[string]any)
	OnTrafficNoteUpdated(id uuid.UUID, note string)
	OnTrafficNoteDeleted(id uuid.UUID)
	OnTrafficHighlightChanged(id uuid.UUID, count int)
}

type trafficHandle struct {
	proxy ProxyService
}

func resolveTrafficRepo(l *lua.State, proxy ProxyService) domain.TrafficRepository {
	if proxy == nil {
		lua.Errorf(l, "traffic repository is unavailable")
		return nil
	}
	repo, err := proxy.GetTrafficRepo()
	if err != nil {
		lua.Errorf(l, "%s", fmt.Sprintf("getting traffic repo: %s", err.Error()))
		return nil
	}
	return repo
}

func normalizedProtocol(proto string) string {
	if proto == "" {
		return domain.ProtocolHTTP1
	}
	return proto
}

func pushRouteSnapshot(l *lua.State, route *domain.RouteSnapshot) {
	if route == nil {
		l.PushNil()
		return
	}
	l.CreateTable(0, 2)
	l.PushString(route.Name)
	l.SetField(-2, "name")
	l.PushString(route.Address)
	l.SetField(-2, "address")
}

func pushStreamedState(l *lua.State, st *domain.StreamedState) {
	if st == nil {
		l.PushNil()
		return
	}
	pushDir := func(d *domain.StreamedDirectionState) {
		if d == nil {
			l.PushNil()
			return
		}
		l.CreateTable(0, 2)
		l.PushString(d.Framing)
		l.SetField(-2, "framing")
		if d.Ending != "" {
			l.PushString(d.Ending)
		} else {
			l.PushNil()
		}
		l.SetField(-2, "ending")
	}
	l.CreateTable(0, 2)
	pushDir(st.Request)
	l.SetField(-2, "request")
	pushDir(st.Response)
	l.SetField(-2, "response")
}

func pushIndexCut(l *lua.State, cut domain.IndexCut) {
	l.CreateTable(0, 2)
	l.PushBoolean(cut.RequestBody)
	l.SetField(-2, "request_body")
	l.PushBoolean(cut.ResponseBody)
	l.SetField(-2, "response_body")
}

func pushSearchIndexComplete(l *lua.State, complete map[domain.JobName]bool) {
	_, found := complete[domain.JobTrafficIndex]
	done := found
	for _, name := range domain.SearchIndexJobs {
		if finished, ok := complete[name]; ok && !finished {
			done = false
		}
	}
	l.CreateTable(0, 1)
	l.PushBoolean(done)
	l.SetField(-2, "complete")
}

func pushMetadataMap(l *lua.State, m map[string]any) {
	if m == nil {
		l.CreateTable(0, 0)
		return
	}
	pushJSONValue(l, m)
}

func pushTrafficSummaryTable(l *lua.State, s *domain.RequestResponseSummary) {
	l.CreateTable(0, 20)
	l.PushString(s.ID.String())
	l.SetField(-2, "id")
	l.PushNumber(float64(s.Number))
	l.SetField(-2, "number")
	l.PushString(s.Scheme)
	l.SetField(-2, "scheme")
	l.PushString(s.Method)
	l.SetField(-2, "method")
	l.PushString(s.Host)
	l.SetField(-2, "host")
	l.PushString(s.Path)
	l.SetField(-2, "path")
	l.PushString(s.Status)
	l.SetField(-2, "status")
	l.PushInteger(s.StatusCode)
	l.SetField(-2, "status_code")
	l.PushString(s.ContentType)
	l.SetField(-2, "content_type")
	l.PushString(s.Length)
	l.SetField(-2, "length")
	pushMetadataMap(l, s.Metadata)
	l.SetField(-2, "metadata")
	l.PushString(s.RequestedAt.UTC().Format(time.RFC3339Nano))
	l.SetField(-2, "requested_at")
	if !s.RespondedAt.IsZero() && s.StatusCode != -1 {
		l.PushString(s.RespondedAt.UTC().Format(time.RFC3339Nano))
	} else {
		l.PushNil()
	}
	l.SetField(-2, "responded_at")
	if s.Highlight != nil {
		l.PushInteger(*s.Highlight)
	} else {
		l.PushNil()
	}
	l.SetField(-2, "highlight")
	pushRouteSnapshot(l, s.Route)
	l.SetField(-2, "upstream_proxy")
	l.PushString(normalizedProtocol(s.ClientProtocol))
	l.SetField(-2, "client_protocol")
	l.PushString(normalizedProtocol(s.OriginProtocol))
	l.SetField(-2, "origin_protocol")
	pushStreamedState(l, s.Streamed)
	l.SetField(-2, "streamed")
	if s.GRPCStatus != nil {
		l.PushInteger(*s.GRPCStatus)
		l.SetField(-2, "grpc_status")
	}
	pushIndexCut(l, s.IndexCut)
	l.SetField(-2, "index_cut")
	if len(s.MatchedIn) > 0 {
		l.CreateTable(len(s.MatchedIn), 0)
		for i, src := range s.MatchedIn {
			l.PushString(src)
			l.RawSetInt(-2, i+1)
		}
		l.SetField(-2, "matched_in")
	}
}

func pushTrafficDetailTable(l *lua.State, row *domain.RequestResponseRow) {
	l.CreateTable(0, 13)
	l.PushString(row.Request.ID.String())
	l.SetField(-2, "id")
	l.PushNumber(float64(row.Request.Number))
	l.SetField(-2, "number")
	l.PushString(row.Note)
	l.SetField(-2, "note")
	pushMetadataMap(l, row.Metadata)
	l.SetField(-2, "metadata")
	if row.Highlight != nil {
		l.PushInteger(*row.Highlight)
	} else {
		l.PushNil()
	}
	l.SetField(-2, "highlight")
	pushRouteSnapshot(l, row.Route)
	l.SetField(-2, "upstream_proxy")
	l.PushString(normalizedProtocol(row.Request.ClientProtocol))
	l.SetField(-2, "client_protocol")
	l.PushString(normalizedProtocol(row.Request.OriginProtocol))
	l.SetField(-2, "origin_protocol")
	pushStreamedState(l, row.Streamed)
	l.SetField(-2, "streamed")
	if row.Response.GRPCStatus != nil {
		l.PushInteger(*row.Response.GRPCStatus)
		l.SetField(-2, "grpc_status")
	}
	pushIndexCut(l, row.IndexCut)
	l.SetField(-2, "index_cut")

	// request sub-table
	l.CreateTable(0, 8)
	l.PushString(row.Request.ID.String())
	l.SetField(-2, "id")
	l.PushString(row.Request.Scheme)
	l.SetField(-2, "scheme")
	l.PushString(row.Request.Method)
	l.SetField(-2, "method")
	l.PushString(row.Request.Host)
	l.SetField(-2, "host")
	l.PushString(row.Request.Path)
	l.SetField(-2, "path")
	l.PushString(string(row.Request.Raw))
	l.SetField(-2, "raw")
	pushMetadataMap(l, row.Metadata)
	l.SetField(-2, "metadata")
	l.PushString(row.Request.RequestedAt.UTC().Format(time.RFC3339Nano))
	l.SetField(-2, "requested_at")
	l.SetField(-2, "request")

	// response sub-table
	l.CreateTable(0, 8)
	l.PushString(row.Response.ID.String())
	l.SetField(-2, "id")
	l.PushString(row.Response.Status)
	l.SetField(-2, "status")
	l.PushInteger(row.Response.StatusCode)
	l.SetField(-2, "status_code")
	l.PushString(row.Response.ContentType)
	l.SetField(-2, "content_type")
	l.PushString(row.Response.Length)
	l.SetField(-2, "length")
	l.PushString(string(row.Response.Raw))
	l.SetField(-2, "raw")
	pushMetadataMap(l, row.Response.Metadata)
	l.SetField(-2, "metadata")
	if !row.Response.RespondedAt.IsZero() && row.Response.StatusCode != -1 {
		l.PushString(row.Response.RespondedAt.UTC().Format(time.RFC3339Nano))
	} else {
		l.PushNil()
	}
	l.SetField(-2, "responded_at")
	l.SetField(-2, "response")
}

func parseLuaStringArray(l *lua.State, tblIdx, argIdx int, field string) []string {
	if l.TypeOf(tblIdx) != lua.TypeTable {
		lua.ArgumentError(l, argIdx, field+" must be an array of strings")
		return nil
	}
	absIdx := tblIdx
	if absIdx < 0 {
		absIdx = l.Top() + absIdx + 1
	}
	n := l.RawLength(absIdx)
	out := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		l.RawGetInt(absIdx, i)
		if l.TypeOf(-1) != lua.TypeString {
			l.Pop(1)
			lua.ArgumentError(l, argIdx, field+" entries must be strings")
			return nil
		}
		s, _ := l.ToString(-1)
		l.Pop(1)
		out = append(out, s)
	}
	return out
}

func parseLuaUUIDArray(l *lua.State, tblIdx, argIdx int, field string) []uuid.UUID {
	strs := parseLuaStringArray(l, tblIdx, argIdx, field)
	out := make([]uuid.UUID, len(strs))
	for i, s := range strs {
		id, err := uuid.Parse(s)
		if err != nil {
			lua.ArgumentError(l, argIdx, fmt.Sprintf("%s contains invalid UUID %q", field, s))
			return nil
		}
		out[i] = id
	}
	return out
}

// RegisterTrafficType registers the "traffic" userdata type returned by
// marasi:traffic(), providing Routes-VM-only plain-Lua-table traffic reads
// under traffic:read and annotation writes under traffic:write.
func RegisterTrafficType(extension *Runtime, proxy ProxyService) {
	methods := []APIFunction{
		{
			Name:       "get",
			Signature:  "(id: string) -> table",
			Summary:    "Returns the full plain-table detail of one stored request/response pair.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "traffic").(*trafficHandle)
				repo := resolveTrafficRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "traffic pair")

				row, err := repo.GetRequestResponseRow(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("traffic:get %s: %s", id, err.Error()))
					return 0
				}
				pushTrafficDetailTable(l, row)
				return 1
			},
		},
		{
			Name:       "list",
			Signature:  "(opts?: {query?: string, exclude?: table, exclude_source?: table, order_by?: string, cursor?: string, direction?: string, as_of?: string, limit?: integer}) -> table",
			Summary:    "Lists stored request/response pairs matching an optional AIP-160 query with cursor pagination. exclude hides content types and exclude_source hides pairs an Armory run (\"armory\"), a launch (\"launchpad\") or a rig/Workshop RequestBuilder (\"rig\") sent. Returns { items, next_cursor, prev_cursor, as_of, index }.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "traffic").(*trafficHandle)
				repo := resolveTrafficRepo(l, handle.proxy)

				q := domain.TrafficQuery{Limit: defaultTrafficListLimit}
				if !l.IsNoneOrNil(2) {
					lua.CheckType(l, 2, lua.TypeTable)
					l.PushNil()
					for l.Next(2) {
						if l.TypeOf(-2) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 2, "options keys must be strings")
							return 0
						}
						key, _ := l.ToString(-2)
						switch key {
						case "query", "q":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 2, key+" must be a string")
								return 0
							}
							q.Text, _ = l.ToString(-1)
						case "exclude":
							q.Exclusion = parseLuaStringArray(l, -1, 2, "exclude")
						case "exclude_source":
							q.SourceExclusion = parseLuaStringArray(l, -1, 2, "exclude_source")
						case "order_by":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 2, "order_by must be a string")
								return 0
							}
							q.OrderBy, _ = l.ToString(-1)
						case "cursor":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 2, "cursor must be a string")
								return 0
							}
							q.Cursor, _ = l.ToString(-1)
						case "direction":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 2, "direction must be \"forward\" or \"backward\"")
								return 0
							}
							dir, _ := l.ToString(-1)
							switch dir {
							case "forward", "":
								q.Direction = domain.Forward
							case "backward":
								q.Direction = domain.Backward
							default:
								l.Pop(2)
								lua.ArgumentError(l, 2, "direction must be \"forward\" or \"backward\"")
								return 0
							}
						case "as_of":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 2, "as_of must be a UUID string")
								return 0
							}
							raw, _ := l.ToString(-1)
							parsed, err := uuid.Parse(raw)
							if err != nil {
								l.Pop(2)
								lua.ArgumentError(l, 2, "as_of must be a valid UUID")
								return 0
							}
							q.AsOf = &parsed
						case "limit":
							lim := int(parseLuaInt64Field(l, -1, 2, "limit"))
							if lim < 1 || lim > maxTrafficListLimit {
								l.Pop(2)
								lua.ArgumentError(l, 2, fmt.Sprintf("limit must be between 1 and %d", maxTrafficListLimit))
								return 0
							}
							q.Limit = lim
						default:
							l.Pop(2)
							lua.ArgumentError(l, 2, "unknown option "+key)
							return 0
						}
						l.Pop(1)
					}
				}

				page, err := repo.ListTrafficContext(extension.currentContext(l), q)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("traffic:list: %s", err.Error()))
					return 0
				}

				l.CreateTable(0, 5)
				l.CreateTable(len(page.Items), 0)
				for i, item := range page.Items {
					pushTrafficSummaryTable(l, item)
					l.RawSetInt(-2, i+1)
				}
				l.SetField(-2, "items")
				if page.NextCursor != nil {
					l.PushString(*page.NextCursor)
				} else {
					l.PushNil()
				}
				l.SetField(-2, "next_cursor")
				if page.PrevCursor != nil {
					l.PushString(*page.PrevCursor)
				} else {
					l.PushNil()
				}
				l.SetField(-2, "prev_cursor")
				if page.AsOf != nil {
					l.PushString(page.AsOf.String())
				} else {
					l.PushNil()
				}
				l.SetField(-2, "as_of")
				pushSearchIndexComplete(l, page.Complete)
				l.SetField(-2, "index")
				return 1
			},
		},
		{
			Name:       "count",
			Signature:  "(opts?: {query?: string, exclude?: table, exclude_source?: table, as_of?: string, after?: string}) -> table",
			Summary:    "Counts stored request/response pairs matching an optional AIP-160 query, leaving out exclude and exclude_source as traffic:list does. Returns { count, capped, index }.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "traffic").(*trafficHandle)
				repo := resolveTrafficRepo(l, handle.proxy)

				var q domain.TrafficCountQuery
				if !l.IsNoneOrNil(2) {
					lua.CheckType(l, 2, lua.TypeTable)
					l.PushNil()
					for l.Next(2) {
						if l.TypeOf(-2) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 2, "options keys must be strings")
							return 0
						}
						key, _ := l.ToString(-2)
						switch key {
						case "query", "q":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 2, key+" must be a string")
								return 0
							}
							q.Text, _ = l.ToString(-1)
						case "exclude":
							q.Exclusion = parseLuaStringArray(l, -1, 2, "exclude")
						case "exclude_source":
							q.SourceExclusion = parseLuaStringArray(l, -1, 2, "exclude_source")
						case "as_of":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 2, "as_of must be a UUID string")
								return 0
							}
							raw, _ := l.ToString(-1)
							parsed, err := uuid.Parse(raw)
							if err != nil {
								l.Pop(2)
								lua.ArgumentError(l, 2, "as_of must be a valid UUID")
								return 0
							}
							q.AsOf = &parsed
						case "after":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 2, "after must be a UUID string")
								return 0
							}
							raw, _ := l.ToString(-1)
							parsed, err := uuid.Parse(raw)
							if err != nil {
								l.Pop(2)
								lua.ArgumentError(l, 2, "after must be a valid UUID")
								return 0
							}
							q.After = &parsed
						default:
							l.Pop(2)
							lua.ArgumentError(l, 2, "unknown option "+key)
							return 0
						}
						l.Pop(1)
					}
				}

				res, err := repo.CountTrafficContext(extension.currentContext(l), q)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("traffic:count: %s", err.Error()))
					return 0
				}

				l.CreateTable(0, 3)
				l.PushInteger(res.Count)
				l.SetField(-2, "count")
				l.PushBoolean(res.Capped)
				l.SetField(-2, "capped")
				pushSearchIndexComplete(l, res.Complete)
				l.SetField(-2, "index")
				return 1
			},
		},
		{
			Name:       "get_metadata",
			Signature:  "(id: string) -> table",
			Summary:    "Returns the metadata table of a stored request/response pair.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "traffic").(*trafficHandle)
				repo := resolveTrafficRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "traffic pair")

				meta, err := repo.GetMetadata(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("traffic:get_metadata %s: %s", id, err.Error()))
					return 0
				}
				pushMetadataMap(l, meta)
				return 1
			},
		},
		{
			Name:       "get_note",
			Signature:  "(id: string) -> string|nil",
			Summary:    "Returns the note of a stored request/response pair, or nil if the pair has no note.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "traffic").(*trafficHandle)
				repo := resolveTrafficRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "traffic pair")

				note, err := repo.GetNote(id)
				if err != nil {
					if errors.Is(err, sql.ErrNoRows) {
						if _, rowErr := repo.GetRequestResponseRow(id); rowErr != nil {
							lua.Errorf(l, "%s", fmt.Sprintf("traffic:get_note %s: %s", id, rowErr.Error()))
							return 0
						}
						l.PushNil()
						return 1
					}
					lua.Errorf(l, "%s", fmt.Sprintf("traffic:get_note %s: %s", id, err.Error()))
					return 0
				}
				l.PushString(note)
				return 1
			},
		},
		{
			Name:       "set_metadata",
			Signature:  "(id: string, metadata: table)",
			Summary:    "Replaces the metadata of a stored request/response pair.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "traffic").(*trafficHandle)
				repo := resolveTrafficRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "traffic pair")
				metadata := checkMetadata(l, 3)

				if _, err := repo.GetMetadata(id); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("traffic:set_metadata %s: %s", id, err.Error()))
					return 0
				}
				note, noteErr := repo.GetNote(id)
				if noteErr != nil && !errors.Is(noteErr, sql.ErrNoRows) {
					lua.Errorf(l, "%s", fmt.Sprintf("traffic:set_metadata %s: %s", id, noteErr.Error()))
					return 0
				}
				stored := make(map[string]any, len(metadata))
				for k, v := range metadata {
					if k == "has_note" {
						continue
					}
					stored[k] = v
				}

				if err := repo.UpdateMetadata(stored, id); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("traffic:set_metadata %s: %s", id, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(TrafficEventObserver); ok && obs != nil {
					wire := make(map[string]any, len(stored)+1)
					maps.Copy(wire, stored)
					if noteErr == nil && note != "" {
						wire["has_note"] = float64(1)
					}
					obs.OnTrafficMetadataUpdated(id, wire)
				}
				return 0
			},
		},
		{
			Name:       "set_note",
			Signature:  "(id: string, note: string|nil)",
			Summary:    "Sets the note of a stored request/response pair, or clears it when note is nil or empty.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "traffic").(*trafficHandle)
				repo := resolveTrafficRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "traffic pair")

				if _, err := repo.GetRequestResponseRow(id); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("traffic:set_note %s: %s", id, err.Error()))
					return 0
				}

				clearNote := false
				var note string
				if l.IsNoneOrNil(3) {
					clearNote = true
				} else {
					note = lua.CheckString(l, 3)
					if note == "" {
						clearNote = true
					}
				}

				if clearNote {
					if err := repo.DeleteNote(id); err != nil && !errors.Is(err, sql.ErrNoRows) {
						lua.Errorf(l, "%s", fmt.Sprintf("traffic:set_note %s: %s", id, err.Error()))
						return 0
					}
					if obs, ok := handle.proxy.(TrafficEventObserver); ok && obs != nil {
						obs.OnTrafficNoteDeleted(id)
					}
					return 0
				}

				if err := repo.UpdateNote(id, note); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("traffic:set_note %s: %s", id, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(TrafficEventObserver); ok && obs != nil {
					obs.OnTrafficNoteUpdated(id, note)
				}
				return 0
			},
		},
		{
			Name:       "set_highlight",
			Signature:  "(id: string, highlight: integer|nil)",
			Summary:    "Sets a highlight (1..8) on a stored request/response pair, or clears it when highlight is nil.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficWrite,
			Effect:     EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "traffic").(*trafficHandle)
				repo := resolveTrafficRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "traffic pair")

				if _, err := repo.GetRequestResponseRow(id); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("traffic:set_highlight %s: %s", id, err.Error()))
					return 0
				}

				sel := domain.Selection{IDs: []uuid.UUID{id}}
				var (
					count int
					err   error
				)
				if l.IsNoneOrNil(3) {
					count, err = repo.ClearHighlight(sel)
				} else {
					h := int(parseLuaInt64Field(l, 3, 3, "highlight"))
					if h < domain.MinHighlight || h > domain.MaxHighlight {
						lua.ArgumentError(l, 3, fmt.Sprintf("highlight must be an integer between %d and %d or nil", domain.MinHighlight, domain.MaxHighlight))
						return 0
					}
					count, err = repo.SetHighlight(sel, h)
				}
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("traffic:set_highlight %s: %s", id, err.Error()))
					return 0
				}
				if obs, ok := handle.proxy.(TrafficEventObserver); ok && obs != nil {
					obs.OnTrafficHighlightChanged(id, count)
				}
				return 0
			},
		},
	}

	RegisterType(extension, "traffic", "Routes-VM-only plain-table access to stored traffic and pair annotations, from marasi:traffic().", methods, func(l *lua.State) int {
		_ = lua.CheckUserData(l, 1, "traffic").(*trafficHandle)
		l.PushString("ExtensionTraffic")
		return 1
	})
}
