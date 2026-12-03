package service

import (
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"time"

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

// protoSchemaAddRequest adds a schema from a base64 descriptor set.
type protoSchemaAddRequest struct {
	Name          string  `json:"name"`
	DescriptorSet *string `json:"descriptor_set"`
}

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
		if request.DescriptorSet == nil {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_proto_schema", "a schema needs a descriptor_set")
			return
		}
		set, err := base64.StdEncoding.DecodeString(*request.DescriptorSet)
		if err != nil {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_proto_schema", "descriptor_set is not base64")
			return
		}
		schema, change, err := proxy.AddProtoSchema(name, protoschema.SourceDescriptorSet, "", set)
		var clash *protoschema.ClashError
		switch {
		case errors.As(err, &clash):
			writeRefusal(w, r, http.StatusConflict, "proto_schema_clash", clash.Error())
			return
		case errors.Is(err, protoschema.ErrInvalidDescriptorSet):
			writeRefusal(w, r, http.StatusBadRequest, "invalid_proto_schema", err.Error())
			return
		case errors.Is(err, marasi.ErrProtoSchemaRepoNotFound):
			writeRefusal(w, r, http.StatusNotFound, "not_found", "no project is open")
			return
		case err != nil:
			writeRefusal(w, r, http.StatusInternalServerError, "internal_server_error", err.Error())
			return
		}
		events.publish("proto.schema.changed", protoSchemaChangedEvent{Name: name, Change: change})
		writeJSON(w, r, http.StatusOK, protoSchemaAdded{protoSchemaDetail: protoSchemaDetailOf(schema), Change: change})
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
