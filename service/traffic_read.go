package service

import (
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
)

// maxTrafficReadIDs is the most pair IDs one POST /traffic/read request
// accepts, bounding response size while covering single-pair opens and
// read-ahead batches.
const maxTrafficReadIDs = 64

// trafficReadBody is the JSON body of POST /traffic/read. IDs is decoded as
// strings first so JSON null elements fail UUID parsing instead of becoming
// uuid.Nil.
type trafficReadBody struct {
	IDs *[]string `json:"ids"`
	Raw *bool     `json:"raw"`
}

// trafficReadRequest is a validated POST /traffic/read request.
type trafficReadRequest struct {
	ids   []uuid.UUID
	parts pairParts
}

// trafficReadResult is the JSON body of POST /traffic/read. Items holds the
// found pairs in the order their IDs first appeared in the request, each
// identical to GET /traffic/{id}. Missing holds any requested IDs not in the
// open project, also in first-seen request order.
type trafficReadResult struct {
	Items   []trafficDetail `json:"items"`
	Missing []uuid.UUID     `json:"missing"`
}

// trafficReadInput is the body of POST /traffic/read as an MCP tool takes it.
// TestMCPTrafficReadInput keeps its fields in step with trafficReadBody.
type trafficReadInput struct {
	IDs []uuid.UUID `json:"ids" jsonschema:"1 to 64 pair ids to read, from traffic_list"`
	Raw *bool       `json:"raw,omitempty" jsonschema:"false leaves out the raw request and response, which can be large; default true"`
	optionalProjectToken
}

var _ = declareTool(routeTool[trafficReadInput, trafficReadResult](toolSpec{
	name:   "traffic_read",
	route:  "POST /traffic/read",
	effect: toolReads,
	description: `Read one or more captured HTTP request and response pairs in one call: headers, bodies, note, metadata and highlight, shaped identically to traffic_get. ` +
		`items holds the found pairs in request order (deduplicated) and missing lists any requested ids not in the open project; missing ids are not an error. ` +
		`Pass raw false to leave out raw request and response bytes when only metadata, notes or summaries are needed.`,
}))

// decodeTrafficReadRequest decodes and validates a POST /traffic/read body.
// Duplicate IDs are collapsed in first-seen order after enforcing the batch
// cap so a caller cannot amplify response size with repeated IDs.
func decodeTrafficReadRequest(r *http.Request) (trafficReadRequest, error) {
	var body trafficReadBody
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) {
		return trafficReadRequest{}, fmt.Errorf("request body must be a JSON object with ids")
	}
	if body.IDs == nil || len(*body.IDs) == 0 || len(*body.IDs) > maxTrafficReadIDs {
		return trafficReadRequest{}, fmt.Errorf("ids must contain between 1 and %d pair ids", maxTrafficReadIDs)
	}
	rawIDs := *body.IDs
	seen := make(map[uuid.UUID]struct{}, len(rawIDs))
	ids := make([]uuid.UUID, 0, len(rawIDs))
	for _, raw := range rawIDs {
		id, err := uuid.Parse(raw)
		if err != nil {
			return trafficReadRequest{}, fmt.Errorf("invalid pair id %q", raw)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	parts := pairParts{raw: true}
	if body.Raw != nil {
		parts.raw = *body.Raw
	}
	return trafficReadRequest{ids: ids, parts: parts}, nil
}

// addTrafficReadRoutes registers the fixed-URL traffic read route so browsers
// share one cached CORS preflight across every pair read instead of sending an
// OPTIONS round trip per pair UUID.
func addTrafficReadRoutes(mux routeMux, proxy *marasi.Proxy) {
	mux.HandleFunc("POST /traffic/read", func(w http.ResponseWriter, r *http.Request) {
		req, err := decodeTrafficReadRequest(r)
		if err != nil {
			writeRefusal(w, r, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		repo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		rows, err := repo.GetRequestResponseRows(req.ids)
		if r.Context().Err() != nil {
			return // the client went away; nobody reads the answer
		}
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		found := make(map[uuid.UUID]struct{}, len(rows))
		items := make([]trafficDetail, 0, len(rows))
		for _, row := range rows {
			found[row.Request.ID] = struct{}{}
			items = append(items, req.parts.apply(trafficDetailFromRow(row)))
		}
		missing := make([]uuid.UUID, 0, max(0, len(req.ids)-len(rows)))
		for _, id := range req.ids {
			if _, ok := found[id]; !ok {
				missing = append(missing, id)
			}
		}
		writeJSON(w, r, http.StatusOK, trafficReadResult{
			Items:   items,
			Missing: missing,
		})
	})
}
