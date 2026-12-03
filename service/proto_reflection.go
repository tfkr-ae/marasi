package service

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/protoschema"
)

// protoSchemaFetchRequest fetches a schema from an origin's reflection
// service. Name defaults to the origin's host. Each header is "Name: value".
type protoSchemaFetchRequest struct {
	Origin  string   `json:"origin"`
	Name    string   `json:"name"`
	Headers []string `json:"headers"`
}

// addProtoSchemaFetchRoute registers POST /proto/schema/fetch, which reads
// a schema by server reflection through the proxy listener, so the call is
// stored as a streamed pair, and adds it like POST /proto/schema.
func addProtoSchemaFetchRoute(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("POST /proto/schema/fetch", func(w http.ResponseWriter, r *http.Request) {
		var request protoSchemaFetchRequest
		if !decodeStrictJSON(r.Body, &request) {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_proto_fetch", "the body is not a schema fetch request")
			return
		}
		origin, err := url.Parse(strings.TrimSpace(request.Origin))
		if err != nil || (origin.Scheme != "http" && origin.Scheme != "https") || origin.Host == "" {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_proto_fetch", "origin must be an http or https URL")
			return
		}
		header := http.Header{}
		for _, line := range request.Headers {
			name, value, ok := strings.Cut(line, ":")
			name = strings.TrimSpace(name)
			if !ok || name == "" {
				writeRefusal(w, r, http.StatusBadRequest, "invalid_proto_fetch", "a header must be \"Name: value\": "+line)
				return
			}
			header.Add(name, strings.TrimSpace(value))
		}
		name := strings.TrimSpace(request.Name)
		if name == "" {
			name = origin.Hostname()
		}
		if proxy.ProtoSchemaRepo == nil {
			writeRefusal(w, r, http.StatusNotFound, "not_found", "no project is open")
			return
		}

		set, err := proxy.FetchProtoSchema(r.Context(), origin, header)
		switch {
		case errors.Is(err, marasi.ErrOriginOutOfScope):
			writeRefusal(w, r, http.StatusForbidden, "out_of_scope", err.Error())
			return
		case errors.Is(err, marasi.ErrNoReflectionService):
			writeRefusal(w, r, http.StatusUnprocessableEntity, "no_reflection_service", err.Error())
			return
		case err != nil:
			writeRefusal(w, r, http.StatusBadGateway, "proto_fetch_failed", err.Error())
			return
		}

		originName := origin.Scheme + "://" + origin.Host
		schema, change, err := proxy.AddProtoSchema(domain.ProtoSchema{
			Name: name, Kind: domain.ProtoSchemaFromReflection, Origin: originName, DescriptorSet: set,
		})
		var clash *protoschema.ClashError
		switch {
		case errors.As(err, &clash):
			writeRefusal(w, r, http.StatusConflict, "proto_schema_clash", clash.Error())
			return
		case errors.Is(err, protoschema.ErrInvalidDescriptorSet):
			writeRefusal(w, r, http.StatusBadGateway, "proto_fetch_failed", err.Error())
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
}
