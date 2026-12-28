package extensions

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// DocumentProvider supplies owner-scoped Project Document Store persistence,
// configured size/quota limits, and lifecycle hooks (data_fingerprint refresh
// and metadata-only SSE event publishing) for packaged Extensions.
type DocumentProvider interface {
	GetDocumentRepo() (domain.DocumentRepository, error)
	DocumentLimits() domain.DocumentLimits
	OnDocumentCreated(ctx context.Context, meta domain.DocumentMetadata) error
	OnDocumentUpdated(ctx context.Context, meta domain.DocumentMetadata) error
	OnDocumentDeleted(ctx context.Context, meta domain.DocumentMetadata) error
	OnDocumentAttachmentCreated(ctx context.Context, change domain.DocumentAttachmentChange) error
	OnDocumentAttachmentDeleted(ctx context.Context, change domain.DocumentAttachmentChange) error
}

type documentsHandle struct {
	proxy ProxyService
}

func resolveDocumentProvider(l *lua.State, proxy ProxyService) (DocumentProvider, domain.DocumentRepository) {
	provider, ok := proxy.(DocumentProvider)
	if !ok || provider == nil {
		lua.Errorf(l, "documents store is unavailable")
		return nil, nil
	}
	repo, err := provider.GetDocumentRepo()
	if err != nil {
		lua.Errorf(l, "%s", fmt.Sprintf("getting document repo: %s", err.Error()))
		return nil, nil
	}
	return provider, repo
}

func currentDocumentOwner(l *lua.State, extension *Runtime) domain.DocumentOwner {
	extID := extension.currentInstallationID(l)
	if extID == uuid.Nil {
		lua.Errorf(l, "documents: extension installation ID is nil")
		return domain.DocumentOwner{}
	}
	return domain.DocumentOwner{
		Type: domain.DocumentOwnerExtension,
		ID:   extID.String(),
	}
}

func parseLuaUUIDArg(l *lua.State, argIdx int, label string) uuid.UUID {
	raw := lua.CheckString(l, argIdx)
	id, err := uuid.Parse(raw)
	if err != nil {
		lua.ArgumentError(l, argIdx, fmt.Sprintf("invalid %s UUID", label))
		return uuid.Nil
	}
	return id
}

func parseLuaInt64Field(l *lua.State, valIdx, argIdx int, field string) int64 {
	if l.TypeOf(valIdx) != lua.TypeNumber {
		lua.ArgumentError(l, argIdx, field+" must be an integer")
		return 0
	}
	num, _ := l.ToNumber(valIdx)
	if math.IsNaN(num) || math.IsInf(num, 0) || num != math.Trunc(num) {
		lua.ArgumentError(l, argIdx, field+" must be an integer")
		return 0
	}
	return int64(num)
}

func parseLuaIfMatchField(l *lua.State, valIdx, argIdx int) int64 {
	switch l.TypeOf(valIdx) {
	case lua.TypeNumber:
		rev := parseLuaInt64Field(l, valIdx, argIdx, "if_match")
		if rev < 1 {
			lua.ArgumentError(l, argIdx, "if_match must be >= 1")
			return 0
		}
		return rev
	case lua.TypeString:
		raw, _ := l.ToString(valIdx)
		rev, err := domain.ParseDocumentIfMatch(raw)
		if err != nil {
			lua.ArgumentError(l, argIdx, err.Error())
			return 0
		}
		return rev
	default:
		lua.ArgumentError(l, argIdx, "if_match must be an integer or string revision")
		return 0
	}
}

func encodeLuaDocumentBody(l *lua.State, valIdx, argIdx int) json.RawMessage {
	val, err := luaToJSONValue(l, valIdx, true)
	if err != nil {
		lua.ArgumentError(l, argIdx, fmt.Sprintf("invalid body: %s", err.Error()))
		return nil
	}
	raw, err := marshalJSONNoEscape(val)
	if err != nil {
		lua.ArgumentError(l, argIdx, fmt.Sprintf("encoding body: %s", err.Error()))
		return nil
	}
	return json.RawMessage(raw)
}

func pushDocumentMetadataTable(l *lua.State, meta domain.DocumentMetadata) {
	l.CreateTable(0, 11)
	l.PushString(meta.ID.String())
	l.SetField(-2, "id")
	l.PushString(string(meta.OwnerType))
	l.SetField(-2, "owner_type")
	l.PushString(meta.OwnerID)
	l.SetField(-2, "owner_id")
	l.PushString(meta.Kind)
	l.SetField(-2, "kind")
	l.PushString(meta.Name)
	l.SetField(-2, "name")
	l.PushNumber(float64(meta.Revision))
	l.SetField(-2, "revision")
	l.PushNumber(float64(meta.DataVersion))
	l.SetField(-2, "data_version")
	l.PushNumber(float64(meta.BodySize))
	l.SetField(-2, "body_size")
	l.PushNumber(float64(meta.AttachmentCount))
	l.SetField(-2, "attachment_count")
	l.PushString(meta.CreatedAt.UTC().Format(time.RFC3339Nano))
	l.SetField(-2, "created_at")
	l.PushString(meta.UpdatedAt.UTC().Format(time.RFC3339Nano))
	l.SetField(-2, "updated_at")
}

func pushDocumentTable(l *lua.State, doc domain.Document) error {
	pushDocumentMetadataTable(l, doc.DocumentMetadata)
	var decoded any
	if err := json.Unmarshal(doc.Body, &decoded); err != nil {
		l.Pop(1)
		return fmt.Errorf("decoding document %s body: %w", doc.ID, err)
	}
	pushJSONValue(l, decoded)
	l.SetField(-2, "body")
	return nil
}

func pushDocumentAttachmentMetadataTable(l *lua.State, meta domain.DocumentAttachmentMetadata) {
	l.CreateTable(0, 6)
	l.PushString(meta.ID.String())
	l.SetField(-2, "id")
	l.PushString(meta.DocumentID.String())
	l.SetField(-2, "document_id")
	l.PushString(meta.Filename)
	l.SetField(-2, "filename")
	l.PushString(meta.MimeType)
	l.SetField(-2, "mime_type")
	l.PushNumber(float64(meta.Size))
	l.SetField(-2, "size")
	l.PushString(meta.CreatedAt.UTC().Format(time.RFC3339Nano))
	l.SetField(-2, "created_at")
}

// RegisterDocumentsType registers the "documents" userdata type returned by
// marasi:documents(), providing Routes-VM-only, SQL-owner-scoped JSON Document
// CRUD and binary Document attachment operations.
func RegisterDocumentsType(extension *Runtime, proxy ProxyService) {
	methods := []APIFunction{
		{
			Name:      "list",
			Signature: "(kind?: string|table, opts?: table) -> table",
			Summary:   "Lists this extension's documents with optional kind filter, limit, cursor, and include_body flag. Returns { items = [...], next_cursor = string|nil }.",
			VM:        VMRoutes,
			Effect:    EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "documents").(*documentsHandle)
				_, repo := resolveDocumentProvider(l, handle.proxy)
				owner := currentDocumentOwner(l, extension)

				var query domain.DocumentListQuery
				var optsIdx int
				if !l.IsNoneOrNil(2) {
					switch l.TypeOf(2) {
					case lua.TypeString:
						query.Kind, _ = l.ToString(2)
						if !l.IsNoneOrNil(3) {
							lua.CheckType(l, 3, lua.TypeTable)
							optsIdx = 3
						}
					case lua.TypeTable:
						optsIdx = 2
					default:
						lua.ArgumentError(l, 2, "expected string kind or options table")
						return 0
					}
				} else if !l.IsNoneOrNil(3) {
					lua.CheckType(l, 3, lua.TypeTable)
					optsIdx = 3
				}

				if optsIdx > 0 {
					l.PushNil()
					for l.Next(optsIdx) {
						if l.TypeOf(-2) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, optsIdx, "options keys must be strings")
							return 0
						}
						key, _ := l.ToString(-2)
						switch key {
						case "kind":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, optsIdx, "kind must be a string")
								return 0
							}
							if query.Kind == "" {
								query.Kind, _ = l.ToString(-1)
							}
						case "limit":
							lim := int(parseLuaInt64Field(l, -1, optsIdx, "limit"))
							if lim < 1 {
								l.Pop(2)
								lua.ArgumentError(l, optsIdx, "limit must be >= 1")
								return 0
							}
							query.Limit = lim
						case "cursor":
							if l.TypeOf(-1) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, optsIdx, "cursor must be a string")
								return 0
							}
							query.Cursor, _ = l.ToString(-1)
						case "include_body":
							if l.TypeOf(-1) != lua.TypeBoolean {
								l.Pop(2)
								lua.ArgumentError(l, optsIdx, "include_body must be a boolean")
								return 0
							}
							query.IncludeBody = l.ToBoolean(-1)
						default:
							l.Pop(2)
							lua.ArgumentError(l, optsIdx, "unknown option "+key)
							return 0
						}
						l.Pop(1)
					}
				}

				if query.Kind != "" {
					if err := domain.ValidateDocumentKind(query.Kind); err != nil {
						lua.Errorf(l, "%s", fmt.Sprintf("documents:list: %s", err.Error()))
						return 0
					}
				}
				maxLimit := domain.MaxDocumentListLimit
				if query.IncludeBody {
					maxLimit = domain.MaxDocumentIncludeBodyLimit
				}
				if query.Limit > maxLimit {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:list: limit %d exceeds maximum %d", query.Limit, maxLimit))
					return 0
				}

				page, err := repo.ListDocumentsContext(extension.currentContext(l), owner, query)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:list: %s", err.Error()))
					return 0
				}

				l.CreateTable(0, 2)
				l.CreateTable(len(page.Items), 0)
				for i, item := range page.Items {
					pushDocumentMetadataTable(l, item.DocumentMetadata)
					if query.IncludeBody && len(item.Body) > 0 {
						var decoded any
						if err := json.Unmarshal(item.Body, &decoded); err != nil {
							lua.Errorf(l, "%s", fmt.Sprintf("documents:list: decoding body for %s: %s", item.ID, err.Error()))
							return 0
						}
						pushJSONValue(l, decoded)
						l.SetField(-2, "body")
					}
					l.RawSetInt(-2, i+1)
				}
				l.SetField(-2, "items")
				if page.NextCursor != nil {
					l.PushString(*page.NextCursor)
				} else {
					l.PushNil()
				}
				l.SetField(-2, "next_cursor")
				return 1
			},
		},
		{
			Name:      "get",
			Signature: "(id: string) -> table",
			Summary:   "Returns one document owned by this extension, including its decoded JSON body.",
			VM:        VMRoutes,
			Effect:    EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "documents").(*documentsHandle)
				_, repo := resolveDocumentProvider(l, handle.proxy)
				owner := currentDocumentOwner(l, extension)
				id := parseLuaUUIDArg(l, 2, "document")

				doc, err := repo.GetDocumentContext(extension.currentContext(l), owner, id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:get %s: %s", id, err.Error()))
					return 0
				}
				if err := pushDocumentTable(l, doc); err != nil {
					lua.Errorf(l, "%s", err.Error())
					return 0
				}
				return 1
			},
		},
		{
			Name:      "batch_get",
			Signature: "(ids: table) -> table",
			Summary:   "Returns an array of documents owned by this extension matching the requested UUID list (at most 50 IDs).",
			VM:        VMRoutes,
			Effect:    EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "documents").(*documentsHandle)
				_, repo := resolveDocumentProvider(l, handle.proxy)
				owner := currentDocumentOwner(l, extension)
				lua.CheckType(l, 2, lua.TypeTable)

				n := l.RawLength(2)
				if n > domain.MaxDocumentBatchGetIDs {
					lua.ArgumentError(l, 2, fmt.Sprintf("batch_get accepts at most %d ids", domain.MaxDocumentBatchGetIDs))
					return 0
				}
				ids := make([]uuid.UUID, 0, n)
				for i := 1; i <= n; i++ {
					l.RawGetInt(2, i)
					if l.TypeOf(-1) != lua.TypeString {
						l.Pop(1)
						lua.ArgumentError(l, 2, "ids must be an array of UUID strings")
						return 0
					}
					raw, _ := l.ToString(-1)
					l.Pop(1)
					parsed, err := uuid.Parse(raw)
					if err != nil {
						lua.ArgumentError(l, 2, fmt.Sprintf("invalid document UUID %q", raw))
						return 0
					}
					ids = append(ids, parsed)
				}

				docs, err := repo.BatchGetDocumentsContext(extension.currentContext(l), owner, ids)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:batch_get: %s", err.Error()))
					return 0
				}

				l.CreateTable(len(docs), 0)
				for i, doc := range docs {
					if err := pushDocumentTable(l, doc); err != nil {
						lua.Errorf(l, "%s", err.Error())
						return 0
					}
					l.RawSetInt(-2, i+1)
				}
				return 1
			},
		},
		{
			Name:      "create",
			Signature: "(kind: string, opts: {name: string, body: any, data_version?: integer}) -> table",
			Summary:   "Creates a new JSON document owned by this extension, honors configured limits/quotas, refreshes data_fingerprint, and publishes document.created.",
			VM:        VMRoutes,
			Effect:    EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "documents").(*documentsHandle)
				provider, repo := resolveDocumentProvider(l, handle.proxy)
				owner := currentDocumentOwner(l, extension)
				kind := lua.CheckString(l, 2)
				refuseSettingsKind(l, kind)
				lua.CheckType(l, 3, lua.TypeTable)

				var (
					name        string
					hasName     bool
					body        json.RawMessage
					hasBody     bool
					dataVersion *int64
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
					case "name":
						if l.TypeOf(-1) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 3, "name must be a string")
							return 0
						}
						name, _ = l.ToString(-1)
						hasName = true
					case "body":
						body = encodeLuaDocumentBody(l, l.Top(), 3)
						hasBody = true
					case "data_version":
						v := parseLuaInt64Field(l, -1, 3, "data_version")
						dataVersion = &v
					default:
						l.Pop(2)
						lua.ArgumentError(l, 3, "unknown option "+key)
						return 0
					}
					l.Pop(1)
				}
				if !hasName {
					lua.ArgumentError(l, 3, "name is required")
					return 0
				}
				if !hasBody {
					lua.ArgumentError(l, 3, "body is required")
					return 0
				}

				doc, err := repo.CreateDocument(owner, domain.DocumentCreate{
					Kind:        kind,
					Name:        name,
					Body:        body,
					DataVersion: dataVersion,
					Limits:      provider.DocumentLimits(),
				})
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:create: %s", err.Error()))
					return 0
				}
				if err := provider.OnDocumentCreated(extension.currentContext(l), doc.DocumentMetadata); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:create: %s", err.Error()))
					return 0
				}
				if err := pushDocumentTable(l, doc); err != nil {
					lua.Errorf(l, "%s", err.Error())
					return 0
				}
				return 1
			},
		},
		{
			Name:      "update",
			Signature: "(id: string, opts: {body: any, name?: string, data_version?: integer, if_match?: integer|string}) -> table",
			Summary:   "Updates an existing document owned by this extension with optional optimistic if_match revision check, refreshes data_fingerprint, and publishes document.updated.",
			VM:        VMRoutes,
			Effect:    EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "documents").(*documentsHandle)
				provider, repo := resolveDocumentProvider(l, handle.proxy)
				owner := currentDocumentOwner(l, extension)
				id := parseLuaUUIDArg(l, 2, "document")
				refuseSettingsDocument(l, extension, repo, owner, id)
				lua.CheckType(l, 3, lua.TypeTable)

				var (
					name        *string
					body        json.RawMessage
					hasBody     bool
					dataVersion *int64
					ifMatch     *int64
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
					case "name":
						if l.TypeOf(-1) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 3, "name must be a string")
							return 0
						}
						v, _ := l.ToString(-1)
						name = &v
					case "body":
						body = encodeLuaDocumentBody(l, l.Top(), 3)
						hasBody = true
					case "data_version":
						v := parseLuaInt64Field(l, -1, 3, "data_version")
						dataVersion = &v
					case "if_match":
						v := parseLuaIfMatchField(l, -1, 3)
						ifMatch = &v
					default:
						l.Pop(2)
						lua.ArgumentError(l, 3, "unknown option "+key)
						return 0
					}
					l.Pop(1)
				}
				if !hasBody {
					lua.ArgumentError(l, 3, "body is required")
					return 0
				}

				doc, err := repo.UpdateDocument(owner, id, domain.DocumentUpdate{
					Name:             name,
					Body:             body,
					DataVersion:      dataVersion,
					ExpectedRevision: ifMatch,
					Limits:           provider.DocumentLimits(),
				})
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:update %s: %s", id, err.Error()))
					return 0
				}
				if err := provider.OnDocumentUpdated(extension.currentContext(l), doc.DocumentMetadata); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:update %s: %s", id, err.Error()))
					return 0
				}
				if err := pushDocumentTable(l, doc); err != nil {
					lua.Errorf(l, "%s", err.Error())
					return 0
				}
				return 1
			},
		},
		{
			Name:      "rename",
			Signature: "(id: string, name: string, opts?: {if_match?: integer|string}) -> table",
			Summary:   "Renames a document owned by this extension without modifying its body, refreshes data_fingerprint, and publishes document.updated.",
			VM:        VMRoutes,
			Effect:    EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "documents").(*documentsHandle)
				provider, repo := resolveDocumentProvider(l, handle.proxy)
				owner := currentDocumentOwner(l, extension)
				id := parseLuaUUIDArg(l, 2, "document")
				refuseSettingsDocument(l, extension, repo, owner, id)
				name := lua.CheckString(l, 3)

				var ifMatch *int64
				if !l.IsNoneOrNil(4) {
					switch l.TypeOf(4) {
					case lua.TypeTable:
						l.PushNil()
						for l.Next(4) {
							if l.TypeOf(-2) != lua.TypeString {
								l.Pop(2)
								lua.ArgumentError(l, 4, "options keys must be strings")
								return 0
							}
							key, _ := l.ToString(-2)
							switch key {
							case "if_match":
								v := parseLuaIfMatchField(l, -1, 4)
								ifMatch = &v
							default:
								l.Pop(2)
								lua.ArgumentError(l, 4, "unknown option "+key)
								return 0
							}
							l.Pop(1)
						}
					case lua.TypeNumber, lua.TypeString:
						v := parseLuaIfMatchField(l, 4, 4)
						ifMatch = &v
					default:
						lua.ArgumentError(l, 4, "expected options table or if_match revision")
						return 0
					}
				}

				meta, err := repo.RenameDocument(owner, id, domain.DocumentRename{
					Name:             name,
					ExpectedRevision: ifMatch,
				})
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:rename %s: %s", id, err.Error()))
					return 0
				}
				if err := provider.OnDocumentUpdated(extension.currentContext(l), meta); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:rename %s: %s", id, err.Error()))
					return 0
				}
				pushDocumentMetadataTable(l, meta)
				return 1
			},
		},
		{
			Name:      "delete",
			Signature: "(id: string) -> table",
			Summary:   "Deletes a document (and its attachments) owned by this extension, refreshes data_fingerprint, and publishes document.deleted.",
			VM:        VMRoutes,
			Effect:    EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "documents").(*documentsHandle)
				provider, repo := resolveDocumentProvider(l, handle.proxy)
				owner := currentDocumentOwner(l, extension)
				id := parseLuaUUIDArg(l, 2, "document")
				refuseSettingsDocument(l, extension, repo, owner, id)

				meta, err := repo.DeleteDocument(owner, id)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:delete %s: %s", id, err.Error()))
					return 0
				}
				if err := provider.OnDocumentDeleted(extension.currentContext(l), meta); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:delete %s: %s", id, err.Error()))
					return 0
				}
				l.CreateTable(0, 1)
				l.PushString(meta.ID.String())
				l.SetField(-2, "id")
				return 1
			},
		},
		{
			Name:      "list_attachments",
			Signature: "(doc_id: string) -> table",
			Summary:   "Lists metadata for all binary attachments belonging to one of this extension's documents.",
			VM:        VMRoutes,
			Effect:    EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "documents").(*documentsHandle)
				_, repo := resolveDocumentProvider(l, handle.proxy)
				owner := currentDocumentOwner(l, extension)
				docID := parseLuaUUIDArg(l, 2, "document")

				items, err := repo.ListDocumentAttachmentsContext(extension.currentContext(l), owner, docID)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:list_attachments %s: %s", docID, err.Error()))
					return 0
				}
				l.CreateTable(len(items), 0)
				for i, meta := range items {
					pushDocumentAttachmentMetadataTable(l, meta)
					l.RawSetInt(-2, i+1)
				}
				return 1
			},
		},
		{
			Name:      "get_attachment",
			Signature: "(doc_id: string, attachment_id: string) -> table",
			Summary:   "Returns a document attachment's metadata and binary-safe raw data string.",
			VM:        VMRoutes,
			Effect:    EffectRead,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "documents").(*documentsHandle)
				_, repo := resolveDocumentProvider(l, handle.proxy)
				owner := currentDocumentOwner(l, extension)
				docID := parseLuaUUIDArg(l, 2, "document")
				attID := parseLuaUUIDArg(l, 3, "attachment")

				att, err := repo.GetDocumentAttachmentContext(extension.currentContext(l), owner, docID, attID)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:get_attachment %s/%s: %s", docID, attID, err.Error()))
					return 0
				}
				pushDocumentAttachmentMetadataTable(l, att.DocumentAttachmentMetadata)
				l.PushString(string(att.Data))
				l.SetField(-2, "data")
				return 1
			},
		},
		{
			Name:      "create_attachment",
			Signature: "(doc_id: string, opts: {filename: string, mime_type?: string, data: string}) -> table",
			Summary:   "Uploads an immutable binary attachment to a document owned by this extension, honoring size/quota limits, refreshing data_fingerprint, and publishing document.attachment.created.",
			VM:        VMRoutes,
			Effect:    EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "documents").(*documentsHandle)
				provider, repo := resolveDocumentProvider(l, handle.proxy)
				owner := currentDocumentOwner(l, extension)
				docID := parseLuaUUIDArg(l, 2, "document")
				refuseSettingsDocument(l, extension, repo, owner, docID)
				lua.CheckType(l, 3, lua.TypeTable)

				var (
					filename    string
					hasFilename bool
					mimeType    string
					data        []byte
					hasData     bool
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
					case "filename":
						if l.TypeOf(-1) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 3, "filename must be a string")
							return 0
						}
						filename, _ = l.ToString(-1)
						hasFilename = true
					case "mime_type":
						if l.TypeOf(-1) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 3, "mime_type must be a string")
							return 0
						}
						mimeType, _ = l.ToString(-1)
					case "data":
						if l.TypeOf(-1) != lua.TypeString {
							l.Pop(2)
							lua.ArgumentError(l, 3, "data must be a string")
							return 0
						}
						raw, _ := l.ToString(-1)
						data = []byte(raw)
						hasData = true
					default:
						l.Pop(2)
						lua.ArgumentError(l, 3, "unknown option "+key)
						return 0
					}
					l.Pop(1)
				}
				if !hasFilename {
					lua.ArgumentError(l, 3, "filename is required")
					return 0
				}
				if !hasData {
					lua.ArgumentError(l, 3, "data is required")
					return 0
				}

				created, err := repo.CreateDocumentAttachment(owner, docID, domain.DocumentAttachmentCreate{
					Filename: filename,
					MimeType: mimeType,
					Data:     data,
					Limits:   provider.DocumentLimits(),
				})
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:create_attachment %s: %s", docID, err.Error()))
					return 0
				}
				if err := provider.OnDocumentAttachmentCreated(extension.currentContext(l), created); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:create_attachment %s: %s", docID, err.Error()))
					return 0
				}
				pushDocumentAttachmentMetadataTable(l, created.DocumentAttachmentMetadata)
				return 1
			},
		},
		{
			Name:      "delete_attachment",
			Signature: "(doc_id: string, attachment_id: string) -> table",
			Summary:   "Deletes a binary attachment from a document owned by this extension, refreshes data_fingerprint, and publishes document.attachment.deleted.",
			VM:        VMRoutes,
			Effect:    EffectWrite,
			Function: func(l *lua.State) int {
				handle := lua.CheckUserData(l, 1, "documents").(*documentsHandle)
				provider, repo := resolveDocumentProvider(l, handle.proxy)
				owner := currentDocumentOwner(l, extension)
				docID := parseLuaUUIDArg(l, 2, "document")
				refuseSettingsDocument(l, extension, repo, owner, docID)
				attID := parseLuaUUIDArg(l, 3, "attachment")

				deleted, err := repo.DeleteDocumentAttachment(owner, docID, attID)
				if err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:delete_attachment %s/%s: %s", docID, attID, err.Error()))
					return 0
				}
				if err := provider.OnDocumentAttachmentDeleted(extension.currentContext(l), deleted); err != nil {
					lua.Errorf(l, "%s", fmt.Sprintf("documents:delete_attachment %s/%s: %s", docID, attID, err.Error()))
					return 0
				}
				l.CreateTable(0, 2)
				l.PushString(deleted.ID.String())
				l.SetField(-2, "id")
				l.PushString(deleted.DocumentID.String())
				l.SetField(-2, "document_id")
				return 1
			},
		},
	}

	RegisterType(extension, "documents", "Owner-scoped JSON Document and binary attachment store for this extension, from marasi:documents(). Routes VM only.", methods, func(l *lua.State) int {
		_ = lua.CheckUserData(l, 1, "documents").(*documentsHandle)
		l.PushString("ExtensionDocuments")
		return 1
	})
}
