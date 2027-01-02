package extensions

import (
	"fmt"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

const (
	// defaultStreamListLimit is the page size used when marasi:streams():messages
	// omits opts.limit.
	defaultStreamListLimit = 200
	// maxStreamListLimit caps opts.limit for marasi:streams():messages.
	maxStreamListLimit = 500
)

// StreamsProvider supplies stored stream message reads and the open project's
// protobuf schemas for packaged Extensions and Workshop Bench scripts.
type StreamsProvider interface {
	GetStreamRepo() (domain.StreamRepository, error)
	ProtoSchemas() stream.ProtoSchemas
}

type streamsHandle struct {
	proxy ProxyService
}

func resolveStreamsProvider(l *lua.State, proxy ProxyService) (StreamsProvider, domain.StreamRepository) {
	provider, ok := proxy.(StreamsProvider)
	if !ok || provider == nil {
		lua.Errorf(l, "stream repository is unavailable")
		return nil, nil
	}
	repo, err := provider.GetStreamRepo()
	if err != nil {
		lua.Errorf(l, "%s", fmt.Sprintf("getting stream repo: %s", err.Error()))
		return nil, nil
	}
	if repo == nil {
		lua.Errorf(l, "stream repository is unavailable")
		return nil, nil
	}
	return provider, repo
}

func pushStreamMessageTable(l *lua.State, m *domain.StreamMessage, withText bool, text, form *string) {
	fields := 9
	if withText {
		fields = 11
	}
	l.CreateTable(0, fields)
	l.PushString(m.ID.String())
	l.SetField(-2, "id")
	l.PushString(m.PairID.String())
	l.SetField(-2, "pair_id")
	l.PushString(m.Direction)
	l.SetField(-2, "direction")
	l.PushString(m.Framing)
	l.SetField(-2, "framing")
	if m.Flags != nil {
		l.PushInteger(int(*m.Flags))
	} else {
		l.PushNil()
	}
	l.SetField(-2, "flags")
	l.PushString(string(m.Payload))
	l.SetField(-2, "payload")
	l.PushBoolean(m.Compressed)
	l.SetField(-2, "compressed")
	l.PushString(m.CreatedAt.UTC().Format(time.RFC3339Nano))
	l.SetField(-2, "created_at")
	pushMetadataMap(l, m.Metadata)
	l.SetField(-2, "metadata")
	if withText {
		if text != nil {
			l.PushString(*text)
		} else {
			l.PushNil()
		}
		l.SetField(-2, "text")
		if form != nil {
			l.PushString(*form)
		} else {
			l.PushNil()
		}
		l.SetField(-2, "form")
	}
}

// RegisterStreamsType registers the "streams" userdata type returned by
// marasi:streams(), providing Routes-VM-only plain-Lua-table reads of stored
// stream messages (gRPC, gRPC-Web, Connect, SSE, NDJSON) under traffic:read.
func RegisterStreamsType(extension *Runtime, proxy ProxyService) {
	methods := []APIFunction{
		{
			Name:       "messages",
			Signature:  "(pair_id: string, opts?: {query?: string, q?: string, direction?: string, cursor?: string, limit?: integer}) -> table",
			Summary:    "Searches and lists stored stream messages of one streamed pair, oldest first (limit 1..500, default 200). Supports an optional AIP-160 query, direction (\"request\" or \"response\"), and cursor pagination. Payload is a binary-safe Lua string without its envelope (decompressed for gzip/deflate; wrap with marasi.bytes(...) when returning binary bytes as JSON). Returns { items, next_cursor, index }.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "streams").(*streamsHandle)
				_, streamRepo := resolveStreamsProvider(l, handle.proxy)
				trafficRepo := resolveTrafficRepo(l, handle.proxy)
				if trafficRepo == nil {
					lua.Errorf(l, "traffic repository is unavailable")
					return 0
				}
				pairID := parseLuaUUIDArg(l, 2, "traffic pair")

				q := domain.StreamMessageQuery{Limit: defaultStreamListLimit}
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
								lua.ArgumentError(l, 3, "direction must be \"request\" or \"response\"")
								return 0
							}
							dir, _ := l.ToString(-1)
							if dir != domain.StreamDirectionRequest && dir != domain.StreamDirectionResponse {
								l.Pop(2)
								lua.ArgumentError(l, 3, "direction must be \"request\" or \"response\"")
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
							if lim < 1 || lim > maxStreamListLimit {
								l.Pop(2)
								lua.ArgumentError(l, 3, fmt.Sprintf("limit must be between 1 and %d", maxStreamListLimit))
								return 0
							}
							q.Limit = lim
						default:
							l.Pop(2)
							lua.ArgumentError(l, 3, "unknown option "+key)
							return 0
						}
						l.Pop(1)
					}
				}

				if _, err := trafficRepo.GetMetadata(pairID); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("streams:messages %s: %s", pairID, err.Error()))
					return 0
				}

				page, err := streamRepo.QueryStreamMessagesContext(extension.currentContext(l), pairID, q)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("streams:messages %s: %s", pairID, err.Error()))
					return 0
				}

				l.CreateTable(0, 3)
				l.CreateTable(len(page.Items), 0)
				for i, msg := range page.Items {
					pushStreamMessageTable(l, msg, false, nil, nil)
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
			Signature:  "(pair_id: string, message_id: string, opts?: {form?: string}) -> table",
			Summary:    "Returns one stored stream message with its decoded text form (text and form fields; nil when none, such as SSE, NDJSON, or undecoded compressed payloads). opts.form may be \"named\" (requires a matching protobuf schema) or \"protoscope\"; defaults to \"named\" when a schema matches, \"protoscope\" otherwise.",
			VM:         VMRoutes,
			Permission: domain.PermissionTrafficRead,
			Effect:     EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "streams").(*streamsHandle)
				provider, streamRepo := resolveStreamsProvider(l, handle.proxy)
				pairID := parseLuaUUIDArg(l, 2, "traffic pair")
				msgID := parseLuaUUIDArg(l, 3, "stream message")

				var wantForm stream.Form
				if !l.IsNoneOrNil(4) {
					lua.CheckType(l, 4, lua.TypeTable)
					l.PushNil()
					for l.Next(4) {
						if l.TypeOf(-2) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 4, "options keys must be strings")
							return 0
						}
						key, _ := l.ToString(-2)
						switch key {
						case "form":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 4, "form must be \"named\" or \"protoscope\"")
								return 0
							}
							raw, _ := l.ToString(-1)
							parsed, err := stream.ParseForm(raw)
							if err != nil || parsed == "" {
								l.Pop(2)
								lua.ArgumentError(l, 4, "form must be \"named\" or \"protoscope\"")
								return 0
							}
							wantForm = parsed
						default:
							l.Pop(2)
							lua.ArgumentError(l, 4, "unknown option "+key)
							return 0
						}
						l.Pop(1)
					}
				}

				msg, err := streamRepo.GetStreamMessage(msgID)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("streams:message %s/%s: %s", pairID, msgID, err.Error()))
					return 0
				}
				if msg.PairID != pairID {
					lua.Errorf(l, "%s", fmt.Sprintf("streams:message %s/%s: %s", pairID, msgID, domain.ErrStreamMessageNotFound.Error()))
					return 0
				}

				var (
					text *string
					form *string
				)
				if stream.PayloadDecoded(msg.Compressed, msg.Metadata) {
					trafficRepo := resolveTrafficRepo(l, handle.proxy)
					if trafficRepo != nil {
						row, err := trafficRepo.GetRequestResponseRow(pairID)
						if err != nil {
							lua.Errorf(l, "%s", fmt.Sprintf("streams:message %s/%s: %s", pairID, msgID, err.Error()))
							return 0
						}
						var flags byte
						if msg.Flags != nil {
							flags = *msg.Flags
						}
						subj := stream.TextSubject{
							Path:         stream.RequestPath(row.Request.Path),
							Direction:    msg.Direction,
							ContentType:  stream.HeadContentType(row.Request.Raw, row.Response.Raw, row.Response.ContentType, msg.Direction == domain.StreamDirectionResponse),
							Flags:        flags,
							ProtoSchemas: provider.ProtoSchemas(),
						}
						decoded, gotForm, ok, err := subj.TextIn(msg.Payload, wantForm)
						if err != nil {
							lua.Errorf(l, "%s", fmt.Sprintf("streams:message %s/%s: %s", pairID, msgID, err.Error()))
							return 0
						}
						if ok {
							text = &decoded
							if gotForm != "" {
								f := string(gotForm)
								form = &f
							}
						}
					}
				}

				pushStreamMessageTable(l, msg, true, text, form)
				return 1
			},
		},
	}

	RegisterType(extension, "streams", "Routes-VM-only plain-table access to stored stream messages of streamed pairs, from marasi:streams().", methods, func(l *lua.State) int {
		_ = lua.CheckUserData(l, 1, "streams").(*streamsHandle)
		l.PushString("ExtensionStreams")
		return 1
	})
}
