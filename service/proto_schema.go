package service

import (
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/protoschema"
)

// Protobuf schemas (GLOSSARY) of the open project, under /proto/schema
// (docs/adr/2026-12-03-protobuf-schemas-decode-by-name-per-project.md). A
// change to them alters how stored and held stream messages read, so each
// one publishes proto.schema.changed.

// protoSchemaSummary is a schema as the list shows it.
type protoSchemaSummary struct {
	Name string `json:"name"`
	// Source is how it was added: proto, descriptor-set or reflection.
	Source string `json:"source"`
	// Origin is the origin a reflection fetch read it from.
	Origin      string    `json:"origin,omitempty"`
	MethodCount int       `json:"method_count"`
	AddedAt     time.Time `json:"added_at"`
}

type protoSchemaList struct {
	Items []protoSchemaSummary `json:"items"`
}

// protoSchemaDetail is one schema with its services, methods and message
// types.
type protoSchemaDetail struct {
	protoSchemaSummary
	Services []protoServiceResponse `json:"services"`
	Messages []string               `json:"messages"`
}

type protoServiceResponse struct {
	Name    string                `json:"name"`
	Methods []protoMethodResponse `json:"methods"`
}

type protoMethodResponse struct {
	Name            string `json:"name"`
	Path            string `json:"path"`
	Input           string `json:"input"`
	Output          string `json:"output"`
	ClientStreaming bool   `json:"client_streaming"`
	ServerStreaming bool   `json:"server_streaming"`
}

// protoSchemaAdded answers an add: the schema, and whether it was added or
// replaced one of its name.
type protoSchemaAdded struct {
	protoSchemaDetail
	Change marasi.ProtoSchemaChange `json:"change"`
}

// protoSchemaChangedEvent is the data of proto.schema.changed.
type protoSchemaChangedEvent struct {
	Name   string                   `json:"name"`
	Change marasi.ProtoSchemaChange `json:"change"`
}

// protoSchemaAddRequest adds a schema from either .proto files or a base64
// descriptor set.
type protoSchemaAddRequest struct {
	Name          string          `json:"name"`
	Files         []protoFileBody `json:"files"`
	DescriptorSet *string         `json:"descriptor_set"`
}

// protoFileBody is an uploaded .proto file: the relative path imports name
// it by, and its contents.
type protoFileBody struct {
	Path    string `json:"path" jsonschema:"relative path that import lines name the file by, such as acme/user.proto"`
	Content string `json:"content" jsonschema:"the file's text"`
}

var _ = typeSchema[marasi.ProtoSchemaChange](&jsonschema.Schema{
	Type: "string",
	Enum: []any{string(marasi.ProtoSchemaAdded), string(marasi.ProtoSchemaReplaced), string(marasi.ProtoSchemaRemoved)},
})

// protoListInput is the query of GET /proto/schema.
type protoListInput struct {
	optionalProjectToken
}

var _ = declareTool(routeTool[protoListInput, protoSchemaList](toolSpec{
	name:   "proto_list",
	route:  "GET /proto/schema",
	effect: toolReads,
	description: `List the open project's protobuf schemas, which decode gRPC, gRPC-Web and Connect messages by field name, with their source and method count. ` +
		`Read a schema's services and methods with proto_get.`,
}))

// protoGetInput is the path of GET /proto/schema/{name}.
type protoGetInput struct {
	Name string `json:"name" jsonschema:"name of the schema, from proto_list"`
	optionalProjectToken
}

var _ = declareTool(routeTool[protoGetInput, protoSchemaDetail](toolSpec{
	name:   "proto_get",
	route:  "GET /proto/schema/{name}",
	effect: toolReads,
	description: `Read a protobuf schema's gRPC services, methods and message type names. ` +
		`Each method's path is the request path a call to it has in traffic, so compare them with traffic to find methods nothing has called yet. It does not list the fields of a message type.`,
}))

// protoAddInput is the body of POST /proto/schema.
type protoAddInput struct {
	Name          string          `json:"name" jsonschema:"name for the schema; one of the same name is replaced"`
	Files         []protoFileBody `json:"files,omitempty" jsonschema:"the .proto files, compiled together. Give either files or descriptor_set"`
	DescriptorSet *string         `json:"descriptor_set,omitempty" jsonschema:"base64 of a serialized FileDescriptorSet, from protoc --include_imports -o or buf build -o. Give either files or descriptor_set"`
	requiredProjectToken
}

var _ = declareTool(routeTool[protoAddInput, protoSchemaAdded](toolSpec{
	name:  "proto_add",
	route: "POST /proto/schema",
	// It replaces a schema of the same name.
	effect: toolDestroys,
	description: `Add a protobuf schema from .proto files or a descriptor set, so gRPC, gRPC-Web and Connect messages read and edit by field name, including those captured before. ` +
		`It takes the files' contents, not paths. Give every file they import too, except the google/protobuf ones, each under the path its import line uses; a compile error names the file and line. ` +
		`A schema of the same name is replaced, and change says so. A method another schema already defines is refused with proto_schema_clash. ` +
		`If the origin serves gRPC reflection, proto_fetch needs no files.`,
}))

// protoRemoveInput is the path of DELETE /proto/schema/{name}.
type protoRemoveInput struct {
	Name string `json:"name" jsonschema:"name of the schema, from proto_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[protoRemoveInput, protoSchemaChangedEvent](toolSpec{
	name:   "proto_remove",
	route:  "DELETE /proto/schema/{name}",
	effect: toolDestroys,
	description: `Remove a protobuf schema from the open project. Captured messages stay, but the methods it defined read as protoscope, without field names, from then on. ` +
		`To replace a schema, call proto_add with the same name instead.`,
}))

func addProtoSchemaRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /proto/schema", func(w http.ResponseWriter, r *http.Request) {
		if proxy.ProtoSchemaRepo == nil {
			writeRefusal(w, r, http.StatusNotFound, "not_found", "no project is open")
			return
		}
		items := []protoSchemaSummary{}
		for _, schema := range proxy.ProtoSchemaIndex().Schemas() {
			items = append(items, protoSchemaSummaryOf(schema))
		}
		writeJSON(w, r, http.StatusOK, protoSchemaList{Items: items})
	})

	mux.HandleFunc("GET /proto/schema/{name}", func(w http.ResponseWriter, r *http.Request) {
		schema, ok := proxy.ProtoSchemaIndex().Schema(r.PathValue("name"))
		if !ok {
			writeRefusal(w, r, http.StatusNotFound, "not_found", "no protobuf schema is named "+r.PathValue("name"))
			return
		}
		writeJSON(w, r, http.StatusOK, protoSchemaDetailOf(schema))
	})

	mux.HandleFunc("POST /proto/schema", func(w http.ResponseWriter, r *http.Request) {
		var request protoSchemaAddRequest
		if !decodeStrictJSON(r.Body, &request) {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_proto_schema", "the body is not a schema add request")
			return
		}
		name := strings.TrimSpace(request.Name)
		if name == "" {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_proto_schema", "a schema needs a name")
			return
		}
		if (len(request.Files) == 0) == (request.DescriptorSet == nil) {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_proto_schema", "a schema needs either files or a descriptor_set")
			return
		}
		kind, set, ok := protoSchemaDefinitions(w, r, request)
		if !ok {
			return
		}
		addProtoSchema(w, r, proxy, events, domain.ProtoSchema{Name: name, Kind: kind, DescriptorSet: set}, http.StatusBadRequest, "invalid_proto_schema")
	})

	mux.HandleFunc("DELETE /proto/schema/{name}", func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("name")
		err := proxy.RemoveProtoSchema(name)
		switch {
		case errors.Is(err, domain.ErrProtoSchemaNotFound):
			writeRefusal(w, r, http.StatusNotFound, "not_found", "no protobuf schema is named "+name)
			return
		case errors.Is(err, marasi.ErrProtoSchemaRepoNotFound):
			writeRefusal(w, r, http.StatusNotFound, "not_found", "no project is open")
			return
		case err != nil:
			writeRefusal(w, r, http.StatusInternalServerError, "internal_server_error", err.Error())
			return
		}
		event := protoSchemaChangedEvent{Name: name, Change: marasi.ProtoSchemaRemoved}
		events.publish("proto.schema.changed", event)
		writeJSON(w, r, http.StatusOK, event)
	})
}

// addProtoSchema stores added, announces it and answers with it.
// invalidStatus and invalidCode refuse a descriptor set that does not decode.
func addProtoSchema(w http.ResponseWriter, r *http.Request, proxy *marasi.Proxy, events *eventBroadcaster, added domain.ProtoSchema, invalidStatus int, invalidCode string) {
	schema, change, err := proxy.AddProtoSchema(added)
	var clash *protoschema.ClashError
	switch {
	case errors.As(err, &clash):
		writeRefusal(w, r, http.StatusConflict, "proto_schema_clash", clash.Error())
		return
	case errors.Is(err, protoschema.ErrInvalidDescriptorSet):
		writeRefusal(w, r, invalidStatus, invalidCode, err.Error())
		return
	case errors.Is(err, marasi.ErrProtoSchemaRepoNotFound):
		writeRefusal(w, r, http.StatusNotFound, "not_found", "no project is open")
		return
	case err != nil:
		writeRefusal(w, r, http.StatusInternalServerError, "internal_server_error", err.Error())
		return
	}
	events.publish("proto.schema.changed", protoSchemaChangedEvent{Name: added.Name, Change: change})
	writeJSON(w, r, http.StatusOK, protoSchemaAdded{protoSchemaDetail: protoSchemaDetailOf(schema), Change: change})
}

// protoSchemaDefinitions is the source kind and descriptor set of an add
// request, compiling its .proto files when it has them. It writes the
// refusal and returns false when they do not compile or decode.
func protoSchemaDefinitions(w http.ResponseWriter, r *http.Request, request protoSchemaAddRequest) (domain.ProtoSchemaSource, []byte, bool) {
	if request.DescriptorSet != nil {
		set, err := base64.StdEncoding.DecodeString(*request.DescriptorSet)
		if err != nil {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_proto_schema", "descriptor_set is not base64")
			return "", nil, false
		}
		return domain.ProtoSchemaFromDescriptorSet, set, true
	}
	files := make(map[string]string, len(request.Files))
	for _, file := range request.Files {
		if file.Path == "" {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_proto_schema", "each file needs a path")
			return "", nil, false
		}
		if _, ok := files[file.Path]; ok {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_proto_schema", "two files have the path "+file.Path)
			return "", nil, false
		}
		files[file.Path] = file.Content
	}
	set, err := protoschema.CompileProtoFiles(r.Context(), files)
	if err != nil {
		writeRefusal(w, r, http.StatusBadRequest, "invalid_proto_schema", err.Error())
		return "", nil, false
	}
	return domain.ProtoSchemaFromProto, set, true
}

func protoSchemaSummaryOf(schema *protoschema.Schema) protoSchemaSummary {
	return protoSchemaSummary{
		Name: schema.Name, Source: string(schema.Kind), Origin: schema.Origin,
		MethodCount: len(schema.Methods()), AddedAt: schema.AddedAt,
	}
}

func protoSchemaDetailOf(schema *protoschema.Schema) protoSchemaDetail {
	detail := protoSchemaDetail{protoSchemaSummary: protoSchemaSummaryOf(schema), Services: []protoServiceResponse{}, Messages: schema.Messages()}
	if detail.Messages == nil {
		detail.Messages = []string{}
	}
	for _, service := range schema.Services() {
		response := protoServiceResponse{Name: service.Name, Methods: []protoMethodResponse{}}
		for _, method := range service.Methods {
			response.Methods = append(response.Methods, protoMethodResponse{
				Name: method.Name, Path: method.Path,
				Input: string(method.Input.FullName()), Output: string(method.Output.FullName()),
				ClientStreaming: method.ClientStreaming, ServerStreaming: method.ServerStreaming,
			})
		}
		detail.Services = append(detail.Services, response)
	}
	return detail
}
