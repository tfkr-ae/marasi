package service

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

// protoSchemaFetchRequest fetches a schema from an origin's reflection
// service. Name defaults to the origin's host. Each header is "Name: value".
type protoSchemaFetchRequest struct {
	Origin  string   `json:"origin"`
	Name    string   `json:"name"`
	Headers []string `json:"headers"`
}

// protoFetchInput is the body of POST /proto/schema/fetch.
type protoFetchInput struct {
	Origin  string   `json:"origin" jsonschema:"http or https URL of the gRPC origin, such as https://api.example.com"`
	Name    string   `json:"name,omitempty" jsonschema:"name for the schema; one of the same name is replaced. Default: the origin's host"`
	Headers []string `json:"headers,omitempty" jsonschema:"headers to send, each as 'Name: value', such as authorization for a reflection service that needs it"`
	requiredProjectToken
}

var _ = declareTool(routeTool[protoFetchInput, protoSchemaAdded](toolSpec{
	name:  "proto_fetch",
	route: "POST /proto/schema/fetch",
	// It replaces a schema of the same name.
	effect: toolDestroys,
	description: `Fetch a protobuf schema from an origin's gRPC server reflection service and add it, so messages read by field name with no .proto files. ` +
		`It sends requests to the origin, through Marasi's own proxy, so scope and the selected upstream proxy apply and the call is stored as traffic. ` +
		`An excluded origin is refused with out_of_scope, and one without reflection with no_reflection_service; use proto_add then. ` +
		`A schema of the same name is replaced. A method another schema already defines is refused with proto_schema_clash.`,
}))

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
		if err != nil || (origin.Scheme != "http" && origin.Scheme != "https") || origin.Hostname() == "" {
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
		addProtoSchema(w, r, proxy, events, domain.ProtoSchema{
			Name: name, Kind: domain.ProtoSchemaFromReflection, Origin: originName, DescriptorSet: set,
		}, http.StatusBadGateway, "proto_fetch_failed")
	})
}
