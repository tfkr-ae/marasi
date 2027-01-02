package extensions

import (
	"fmt"
	"math"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

const (
	// defaultWebSocketListLimit is the page size used when marasi:websocket():list
	// or marasi:websocket():messages omits opts.limit.
	defaultWebSocketListLimit = 200
	// maxWebSocketListLimit caps opts.limit for marasi:websocket() list/messages.
	maxWebSocketListLimit = 500
)

// WebSocketProvider supplies stored WebSocket connection and message reads for
// packaged Extensions and Workshop Bench scripts.
type WebSocketProvider interface {
	GetWebSocketRepo() (domain.WebSocketRepository, error)
}

type webSocketHandle struct {
	proxy ProxyService
}

func resolveWebSocketRepo(l *lua.State, proxy ProxyService) domain.WebSocketRepository {
	provider, ok := proxy.(WebSocketProvider)
	if !ok || provider == nil {
		lua.Errorf(l, "websocket repository is unavailable")
		return nil
	}
	repo, err := provider.GetWebSocketRepo()
	if err != nil {
		lua.Errorf(l, "%s", fmt.Sprintf("getting websocket repo: %s", err.Error()))
		return nil
	}
	if repo == nil {
		lua.Errorf(l, "websocket repository is unavailable")
		return nil
	}
	return repo
}

func pushMessageIndexComplete(l *lua.State, complete map[domain.JobName]bool) {
	l.CreateTable(0, 1)
	l.PushBoolean(complete[domain.JobMessageIndex])
	l.SetField(-2, "complete")
}

func pushWebSocketDeflateTable(l *lua.State, d *domain.WebSocketDeflate) {
	if d == nil {
		l.PushNil()
		return
	}
	l.CreateTable(0, 4)
	l.PushBoolean(d.ServerNoContextTakeover)
	l.SetField(-2, "server_no_context_takeover")
	l.PushBoolean(d.ClientNoContextTakeover)
	l.SetField(-2, "client_no_context_takeover")
	l.PushInteger(d.ServerMaxWindowBits)
	l.SetField(-2, "server_max_window_bits")
	l.PushInteger(d.ClientMaxWindowBits)
	l.SetField(-2, "client_max_window_bits")
}

func pushWebSocketConnectionTable(l *lua.State, c *domain.WebSocketConnection) {
	l.CreateTable(0, 13)
	l.PushString(c.ID.String())
	l.SetField(-2, "id")
	l.PushString(c.RequestID.String())
	l.SetField(-2, "request_id")
	l.PushString(c.State)
	l.SetField(-2, "state")
	l.PushString(c.Transport)
	l.SetField(-2, "transport")
	l.PushString(c.Host)
	l.SetField(-2, "host")
	l.PushString(c.Path)
	l.SetField(-2, "path")
	l.PushString(c.StartedAt.UTC().Format(time.RFC3339Nano))
	l.SetField(-2, "started_at")
	if c.ClosedAt != nil && !c.ClosedAt.IsZero() {
		l.PushString(c.ClosedAt.UTC().Format(time.RFC3339Nano))
	} else {
		l.PushNil()
	}
	l.SetField(-2, "closed_at")
	l.PushInteger(c.CloseCode)
	l.SetField(-2, "close_code")
	l.PushString(c.CloseReason)
	l.SetField(-2, "close_reason")
	pushWebSocketDeflateTable(l, c.Deflate)
	l.SetField(-2, "deflate")
	l.CreateTable(len(c.RemovedExtensions), 0)
	for i, ext := range c.RemovedExtensions {
		l.PushString(ext)
		l.RawSetInt(-2, i+1)
	}
	l.SetField(-2, "removed_extensions")
	l.PushNumber(float64(c.MessageCount))
	l.SetField(-2, "message_count")
}

func pushWebSocketMessageTable(l *lua.State, m *domain.WebSocketMessage, requestID uuid.UUID) {
	fields := 11
	if m.PayloadSize != nil {
		fields++
	}
	if m.PayloadTruncated != nil {
		fields++
	}
	l.CreateTable(0, fields)
	l.PushString(m.ID.String())
	l.SetField(-2, "id")
	l.PushString(m.ConnectionID.String())
	l.SetField(-2, "connection_id")
	reqID := requestID
	if reqID == uuid.Nil {
		reqID = m.RequestID
	}
	l.PushString(reqID.String())
	l.SetField(-2, "request_id")
	l.PushString(m.Direction)
	l.SetField(-2, "direction")
	l.PushInteger(m.Opcode)
	l.SetField(-2, "opcode")
	l.PushInteger(m.FrameCount)
	l.SetField(-2, "frame_count")
	l.PushBoolean(m.Compressed)
	l.SetField(-2, "compressed")
	l.PushString(string(m.Payload))
	l.SetField(-2, "payload")
	if m.PayloadSize != nil {
		l.PushNumber(float64(*m.PayloadSize))
		l.SetField(-2, "payload_size")
	}
	if m.PayloadTruncated != nil {
		l.PushBoolean(*m.PayloadTruncated)
		l.SetField(-2, "payload_truncated")
	}
	l.PushBoolean(m.IsBinary)
	l.SetField(-2, "is_binary")
	l.PushString(m.CreatedAt.UTC().Format(time.RFC3339Nano))
	l.SetField(-2, "created_at")
	pushMetadataMap(l, m.Metadata)
	l.SetField(-2, "metadata")
}

// RegisterWebSocketType registers the "websocket" userdata type returned by
// marasi:websocket(), providing Routes-VM-only plain-Lua-table reads of stored
// WebSocket connections and messages under traffic:read.
func RegisterWebSocketType(extension *Runtime, proxy ProxyService) {
	methods := []APIFunction{
		{
			Name:       "list",
			Signature:  "(opts?: {cursor?: string, limit?: integer}) -> table",
			Summary:    "Lists stored WebSocket connections, newest first, with cursor pagination (limit 1..500, default 200). Returns { items, next_cursor }.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "websocket").(*webSocketHandle)
				repo := resolveWebSocketRepo(l, handle.proxy)

				limit := defaultWebSocketListLimit
				var cursor *uuid.UUID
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
						case "cursor":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 2, "cursor must be a UUID string")
								return 0
							}
							raw, _ := l.ToString(-1)
							parsed, err := uuid.Parse(raw)
							if err != nil {
								l.Pop(2)
								lua.ArgumentError(l, 2, "cursor must be a valid UUID")
								return 0
							}
							cursor = &parsed
						case "limit":
							lim := int(parseLuaInt64Field(l, -1, 2, "limit"))
							if lim < 1 || lim > maxWebSocketListLimit {
								l.Pop(2)
								lua.ArgumentError(l, 2, fmt.Sprintf("limit must be between 1 and %d", maxWebSocketListLimit))
								return 0
							}
							limit = lim
						default:
							l.Pop(2)
							lua.ArgumentError(l, 2, "unknown option "+key)
							return 0
						}
						l.Pop(1)
					}
				}

				connections, nextCursor, err := repo.ListConnections(cursor, limit)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("websocket:list: %s", err.Error()))
					return 0
				}

				l.CreateTable(0, 2)
				l.CreateTable(len(connections), 0)
				for i, conn := range connections {
					pushWebSocketConnectionTable(l, conn)
					l.RawSetInt(-2, i+1)
				}
				l.SetField(-2, "items")
				if nextCursor != nil {
					l.PushString(nextCursor.String())
				} else {
					l.PushNil()
				}
				l.SetField(-2, "next_cursor")
				return 1
			},
		},
		{
			Name:       "get",
			Signature:  "(connection_id: string) -> table",
			Summary:    "Returns one stored WebSocket connection by its connection UUID.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "websocket").(*webSocketHandle)
				repo := resolveWebSocketRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "websocket connection")

				conn, err := repo.GetConnection(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("websocket:get %s: %s", id, err.Error()))
					return 0
				}
				pushWebSocketConnectionTable(l, conn)
				return 1
			},
		},
		{
			Name:       "get_by_request",
			Signature:  "(request_id: string) -> table",
			Summary:    "Returns the stored WebSocket connection opened by a traffic pair UUID.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "websocket").(*webSocketHandle)
				repo := resolveWebSocketRepo(l, handle.proxy)
				requestID := parseLuaUUIDArg(l, 2, "traffic pair")

				conn, err := repo.GetConnectionByRequestID(requestID)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("websocket:get_by_request %s: %s", requestID, err.Error()))
					return 0
				}
				pushWebSocketConnectionTable(l, conn)
				return 1
			},
		},
		{
			Name:       "messages",
			Signature:  "(connection_id: string, opts?: {query?: string, q?: string, direction?: string, cursor?: string, limit?: integer, payload_prefix?: integer}) -> table",
			Summary:    "Searches and lists stored messages of one WebSocket connection, newest first (limit 1..500, default 200). Supports an optional AIP-160 query, direction (\"client\" or \"server\"), cursor pagination, and payload_prefix (>= 0) to cap payload bytes and include payload_size and payload_truncated. Payload is a binary-safe Lua string (wrap with marasi.bytes(...) when returning binary bytes as JSON). Returns { items, next_cursor, index }.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "websocket").(*webSocketHandle)
				repo := resolveWebSocketRepo(l, handle.proxy)
				id := parseLuaUUIDArg(l, 2, "websocket connection")

				q := domain.WebSocketMessageQuery{Limit: defaultWebSocketListLimit}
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
							q.Text, _ = l.ToString(-1)
						case "direction":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 3, "direction must be \"client\" or \"server\"")
								return 0
							}
							dir, _ := l.ToString(-1)
							if dir != "client" && dir != "server" {
								l.Pop(2)
								lua.ArgumentError(l, 3, "direction must be \"client\" or \"server\"")
								return 0
							}
							q.Direction = dir
						case "cursor":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 3, "cursor must be a UUID string")
								return 0
							}
							raw, _ := l.ToString(-1)
							parsed, err := uuid.Parse(raw)
							if err != nil {
								l.Pop(2)
								lua.ArgumentError(l, 3, "cursor must be a valid UUID")
								return 0
							}
							q.Cursor = &parsed
						case "limit":
							lim := int(parseLuaInt64Field(l, -1, 3, "limit"))
							if lim < 1 || lim > maxWebSocketListLimit {
								l.Pop(2)
								lua.ArgumentError(l, 3, fmt.Sprintf("limit must be between 1 and %d", maxWebSocketListLimit))
								return 0
							}
							q.Limit = lim
						case "payload_prefix":
							pref := parseLuaInt64Field(l, -1, 3, "payload_prefix")
							if pref < 0 || pref > math.MaxInt32 {
								l.Pop(2)
								lua.ArgumentError(l, 3, fmt.Sprintf("payload_prefix must be between 0 and %d", math.MaxInt32))
								return 0
							}
							v := int(pref)
							q.PayloadPrefix = &v
						default:
							l.Pop(2)
							lua.ArgumentError(l, 3, "unknown option "+key)
							return 0
						}
						l.Pop(1)
					}
				}

				conn, err := repo.GetConnection(id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("websocket:messages %s: %s", id, err.Error()))
					return 0
				}

				page, err := repo.QueryMessagesContext(extension.currentContext(l), id, q)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("websocket:messages %s: %s", id, err.Error()))
					return 0
				}

				l.CreateTable(0, 3)
				l.CreateTable(len(page.Items), 0)
				for i, msg := range page.Items {
					pushWebSocketMessageTable(l, msg, conn.RequestID)
					l.RawSetInt(-2, i+1)
				}
				l.SetField(-2, "items")
				if page.NextCursor != nil {
					l.PushString(page.NextCursor.String())
				} else {
					l.PushNil()
				}
				l.SetField(-2, "next_cursor")
				pushMessageIndexComplete(l, page.Complete)
				l.SetField(-2, "index")
				return 1
			},
		},
		{
			Name:       "message",
			Signature:  "(connection_id: string, message_id: string) -> table",
			Summary:    "Returns one stored WebSocket message in full, with its complete uncompressed payload as a binary-safe Lua string (wrap with marasi.bytes(...) when returning binary bytes as JSON) and metadata.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "websocket").(*webSocketHandle)
				repo := resolveWebSocketRepo(l, handle.proxy)
				connID := parseLuaUUIDArg(l, 2, "websocket connection")
				msgID := parseLuaUUIDArg(l, 3, "websocket message")

				msg, err := repo.GetMessage(msgID)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("websocket:message %s/%s: %s", connID, msgID, err.Error()))
					return 0
				}
				if msg.ConnectionID != connID {
					lua.Errorf(l, "%s", fmt.Sprintf("websocket:message %s/%s: %s", connID, msgID, domain.ErrWebSocketMessageNotFound.Error()))
					return 0
				}
				pushWebSocketMessageTable(l, msg, msg.RequestID)
				return 1
			},
		},
	}

	RegisterType(extension, "websocket", "Routes-VM-only plain-table access to stored WebSocket connections and messages, from marasi:websocket().", methods, func(l *lua.State) int {
		_ = lua.CheckUserData(l, 1, "websocket").(*webSocketHandle)
		l.PushString("ExtensionWebSocket")
		return 1
	})
}
