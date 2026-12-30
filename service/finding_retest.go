package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

type findingRetestResponse struct {
	ID        uuid.UUID           `json:"id"`
	FindingID uuid.UUID           `json:"finding_id"`
	Status    domain.RetestStatus `json:"status"`
	Note      string              `json:"note"`
	TestedAt  time.Time           `json:"tested_at"`
	CreatedAt time.Time           `json:"created_at"`
}

type findingRetestDetail struct {
	findingRetestResponse
	Items []trafficSummary `json:"items"`
}

// findingRetestList is the body of GET /finding/{id}/retest.
type findingRetestList struct {
	Items []findingRetestDetail `json:"items"`
}

// findingRetestDeletedResponse is the body of DELETE /finding/{id}/retest/{retest_id}.
type findingRetestDeletedResponse struct {
	FindingID uuid.UUID `json:"finding_id"`
	ID        uuid.UUID `json:"id"`
}

// findingRetestTrafficResponse is the body of POST /finding/{id}/retest/{retest_id}/traffic
// and DELETE /finding/{id}/retest/{retest_id}/traffic/{request_id}.
type findingRetestTrafficResponse struct {
	FindingID uuid.UUID `json:"finding_id"`
	RetestID  uuid.UUID `json:"retest_id"`
	ID        uuid.UUID `json:"id"`
}

// findingRetestListInput is the path of GET /finding/{id}/retest.
type findingRetestListInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the finding, from finding_list"`
	optionalProjectToken
}

var _ = declareTool(routeTool[findingRetestListInput, findingRetestList](toolSpec{
	name:   "finding_retest_list",
	route:  "GET /finding/{id}/retest",
	effect: toolReads,
	description: `List the retests recorded against a finding, oldest first by tested_at (then creation order). ` +
		`Each retest carries its status (Fixed, Partial, or Vulnerable), Markdown note, timestamps, and linked traffic pairs (items, oldest first).`,
}))

// findingRetestCreateInput is the path and body of POST /finding/{id}/retest.
type findingRetestCreateInput struct {
	ID       uuid.UUID   `json:"id" jsonschema:"id of the finding, from finding_list"`
	Status   string      `json:"status" enum:"Fixed,Partial,Vulnerable" jsonschema:"verdict of the retest: Fixed, Partial, or Vulnerable"`
	Note     string      `json:"note,omitempty" jsonschema:"Markdown note explaining what was retested and observed; cite finding artifacts with artifact:<id>"`
	TestedAt string      `json:"tested_at,omitempty" jsonschema:"when the retest was performed, as RFC 3339; defaults to now"`
	Requests []uuid.UUID `json:"requests,omitempty" jsonschema:"ids of the request/response pairs from this retest, from traffic_list; one unknown pair refuses the whole create"`
	requiredProjectToken
}

var _ = declareTool(routeTool[findingRetestCreateInput, findingRetestResponse](toolSpec{
	name:   "finding_retest_create",
	route:  "POST /finding/{id}/retest",
	effect: toolChanges,
	description: `Record a retest against a finding to capture remediation verification (Fixed, Partial, or Vulnerable) separately from the original discovery. ` +
		`Pass retest traffic in requests; one unknown pair refuses the whole create. Reference the finding's artifacts in note with artifact:<id>.`,
}))

// findingRetestGetInput is the path of GET /finding/{id}/retest/{retest_id}.
type findingRetestGetInput struct {
	ID       uuid.UUID `json:"id" jsonschema:"id of the finding, from finding_list"`
	RetestID uuid.UUID `json:"retest_id" jsonschema:"id of the retest, from finding_retest_list or finding_get"`
	optionalProjectToken
}

var _ = declareTool(routeTool[findingRetestGetInput, findingRetestDetail](toolSpec{
	name:   "finding_retest_get",
	route:  "GET /finding/{id}/retest/{retest_id}",
	effect: toolReads,
	description: `Read one retest of a finding, including its status, Markdown note, timestamps, and linked traffic pairs (items, oldest first). ` +
		`Pairs come without headers or bodies; read those with traffic_get.`,
}))

// findingRetestUpdateInput is the path and body of POST /finding/{id}/retest/{retest_id}.
type findingRetestUpdateInput struct {
	ID       uuid.UUID `json:"id" jsonschema:"id of the finding, from finding_list"`
	RetestID uuid.UUID `json:"retest_id" jsonschema:"id of the retest, from finding_retest_list or finding_get"`
	Status   string    `json:"status,omitempty" enum:"Fixed,Partial,Vulnerable" jsonschema:"new verdict: Fixed, Partial, or Vulnerable; leave out to keep it"`
	Note     string    `json:"note,omitempty" jsonschema:"new Markdown note replacing the old one; an empty string clears it; leave out to keep it"`
	TestedAt string    `json:"tested_at,omitempty" jsonschema:"new RFC 3339 timestamp for when the retest was performed; leave out to keep it"`
	requiredProjectToken
}

var _ = declareTool(routeTool[findingRetestUpdateInput, findingRetestResponse](toolSpec{
	name:   "finding_retest_update",
	route:  "POST /finding/{id}/retest/{retest_id}",
	effect: toolDestroys,
	description: `Update a finding retest's status, note, or tested_at timestamp. Fields you leave out keep their value; ` +
		`a sent note replaces the whole old one. Linked pairs change through finding_retest_link and finding_retest_unlink.`,
}))

// findingRetestDeleteInput is the path of DELETE /finding/{id}/retest/{retest_id}.
type findingRetestDeleteInput struct {
	ID       uuid.UUID `json:"id" jsonschema:"id of the finding, from finding_list"`
	RetestID uuid.UUID `json:"retest_id" jsonschema:"id of the retest, from finding_retest_list or finding_get"`
	requiredProjectToken
}

var _ = declareTool(routeTool[findingRetestDeleteInput, findingRetestDeletedResponse](toolSpec{
	name:        "finding_retest_delete",
	route:       "DELETE /finding/{id}/retest/{retest_id}",
	effect:      toolDestroys,
	description: `Delete a retest from a finding for good. Its linked pairs stay in the captured traffic, and the finding stays.`,
}))

// findingRetestLinkInput is the path and body of POST /finding/{id}/retest/{retest_id}/traffic.
type findingRetestLinkInput struct {
	ID       uuid.UUID `json:"id" jsonschema:"id of the finding, from finding_list"`
	RetestID uuid.UUID `json:"retest_id" jsonschema:"id of the retest, from finding_retest_list or finding_get"`
	trafficLinkInput
	requiredProjectToken
}

var _ = declareTool(trafficLinkTool[findingRetestLinkInput, findingRetestTrafficResponse](toolSpec{
	name:   "finding_retest_link",
	route:  "POST /finding/{id}/retest/{retest_id}/traffic",
	effect: toolChanges,
	description: `Link a request/response pair to a finding retest as remediation verification evidence. In the result, id is the pair's. ` +
		`A pair can be linked to the finding, to one or more retests, or both, but only once to each retest: a second time is refused with already_linked.`,
}))

// findingRetestUnlinkInput is the path of DELETE /finding/{id}/retest/{retest_id}/traffic/{request_id}.
type findingRetestUnlinkInput struct {
	ID        uuid.UUID `json:"id" jsonschema:"id of the finding, from finding_list"`
	RetestID  uuid.UUID `json:"retest_id" jsonschema:"id of the retest, from finding_retest_list or finding_get"`
	RequestID uuid.UUID `json:"request_id" jsonschema:"id of the linked pair, from items in finding_retest_get"`
	requiredProjectToken
}

var _ = declareTool(routeTool[findingRetestUnlinkInput, findingRetestTrafficResponse](toolSpec{
	name:        "finding_retest_unlink",
	route:       "DELETE /finding/{id}/retest/{retest_id}/traffic/{request_id}",
	effect:      toolDestroys,
	description: `Unlink a request/response pair from a finding retest. The pair stays in the captured traffic. In the result, id is the pair's.`,
}))

type retestDecodeError struct {
	code    string
	message string
}

func (e *retestDecodeError) Error() string { return e.message }

func addFindingRetestRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /finding/{id}/retest", func(w http.ResponseWriter, r *http.Request) {
		findingID, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetFinding(findingID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		retests, err := repo.ListFindingRetests(findingID)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		membersByRetest, err := repo.ListFindingRetestRequestsByFinding(findingID)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		writeJSON(w, r, http.StatusOK, findingRetestList{
			Items: findingRetestDetailsFromDomain(retests, membersByRetest),
		})
	})

	mux.HandleFunc("POST /finding/{id}/retest", func(w http.ResponseWriter, r *http.Request) {
		findingID, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		mutation, requests, err := decodeFindingRetestMutation(r, true)
		if err != nil {
			writeRetestDecodeError(w, r, err)
			return
		}
		if mutation.Status == nil {
			writeRefusal(w, r, http.StatusBadRequest, "invalid_retest_status", "status is required and must be one of Fixed, Partial, or Vulnerable")
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetFinding(findingID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if writeMissingCreateRequest(w, r, proxy, requests) {
			return
		}
		id, err := uuid.NewV7()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		if requests == nil {
			requests = []uuid.UUID{}
		}
		now := time.Now().UTC()
		testedAt := now
		if mutation.TestedAt != nil {
			testedAt = *mutation.TestedAt
		}
		retest := &domain.Retest{
			ID:        id,
			FindingID: findingID,
			Status:    *mutation.Status,
			Requests:  requests,
			TestedAt:  testedAt,
			CreatedAt: now,
		}
		if mutation.Note != nil {
			retest.Note = *mutation.Note
		}
		if err := repo.SaveFindingRetest(retest); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		stored, err := repo.GetFindingRetest(findingID, id)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		response := findingRetestResponseFromDomain(stored)
		events.publish("finding.retest.created", response)
		for _, requestID := range requests {
			events.publish("finding.retest.linked", findingRetestTrafficResponse{
				FindingID: findingID,
				RetestID:  id,
				ID:        requestID,
			})
		}
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("GET /finding/{id}/retest/{retest_id}", func(w http.ResponseWriter, r *http.Request) {
		findingID, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		retestID, ok := parsePathID(w, r, "retest_id")
		if !ok {
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		retest, err := repo.GetFindingRetest(findingID, retestID)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		members, err := repo.GetFindingRetestRequests(retestID)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		writeJSON(w, r, http.StatusOK, findingRetestDetail{
			findingRetestResponse: findingRetestResponseFromDomain(retest),
			Items:                 trafficSummariesFromDomain(members),
		})
	})

	mux.HandleFunc("POST /finding/{id}/retest/{retest_id}", func(w http.ResponseWriter, r *http.Request) {
		findingID, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		retestID, ok := parsePathID(w, r, "retest_id")
		if !ok {
			return
		}
		mutation, _, err := decodeFindingRetestMutation(r, false)
		if err != nil {
			writeRetestDecodeError(w, r, err)
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetFindingRetest(findingID, retestID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := repo.UpdateFindingRetest(findingID, retestID, mutation); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		stored, err := repo.GetFindingRetest(findingID, retestID)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := findingRetestResponseFromDomain(stored)
		events.publish("finding.retest.updated", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /finding/{id}/retest/{retest_id}", func(w http.ResponseWriter, r *http.Request) {
		findingID, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		retestID, ok := parsePathID(w, r, "retest_id")
		if !ok {
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err := repo.DeleteFindingRetest(findingID, retestID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := findingRetestDeletedResponse{FindingID: findingID, ID: retestID}
		events.publish("finding.retest.deleted", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("POST /finding/{id}/retest/{retest_id}/traffic", func(w http.ResponseWriter, r *http.Request) {
		findingID, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		retestID, ok := parsePathID(w, r, "retest_id")
		if !ok {
			return
		}
		requestID, err := decodeTrafficLink(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_finding_retest_request")
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetFindingRetest(findingID, retestID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		trafficRepo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := trafficRepo.GetRequestResponseRow(requestID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := repo.LinkRequestToFindingRetest(findingID, retestID, requestID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := findingRetestTrafficResponse{FindingID: findingID, RetestID: retestID, ID: requestID}
		events.publish("finding.retest.linked", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /finding/{id}/retest/{retest_id}/traffic/{request_id}", func(w http.ResponseWriter, r *http.Request) {
		findingID, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		retestID, ok := parsePathID(w, r, "retest_id")
		if !ok {
			return
		}
		requestID, ok := parsePathID(w, r, "request_id")
		if !ok {
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if err := repo.UnlinkRequestFromFindingRetest(findingID, retestID, requestID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := findingRetestTrafficResponse{FindingID: findingID, RetestID: retestID, ID: requestID}
		events.publish("finding.retest.unlinked", response)
		writeJSON(w, r, http.StatusOK, response)
	})
}

func writeRetestDecodeError(w http.ResponseWriter, r *http.Request, err error) {
	var decErr *retestDecodeError
	if errors.As(err, &decErr) {
		writeRefusal(w, r, http.StatusBadRequest, decErr.code, decErr.message)
		return
	}
	writeErrorCode(w, r, http.StatusBadRequest, "invalid_finding_retest_request")
}

func decodeFindingRetestMutation(r *http.Request, allowRequests bool) (domain.RetestMutation, []uuid.UUID, error) {
	var fields map[string]json.RawMessage
	if r.Body == nil || !decodeStrictJSON(r.Body, &fields) || fields == nil {
		return domain.RetestMutation{}, nil, errors.New("invalid finding retest request")
	}
	var mutation domain.RetestMutation
	var requests []uuid.UUID
	for name, raw := range fields {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			if name == "status" {
				return domain.RetestMutation{}, nil, &retestDecodeError{
					code:    "invalid_retest_status",
					message: "status must be one of Fixed, Partial, or Vulnerable",
				}
			}
			return domain.RetestMutation{}, nil, errors.New("invalid finding retest request")
		}
		switch name {
		case "status":
			var rawStatus string
			if err := json.Unmarshal(raw, &rawStatus); err != nil {
				return domain.RetestMutation{}, nil, &retestDecodeError{
					code:    "invalid_retest_status",
					message: "status must be one of Fixed, Partial, or Vulnerable",
				}
			}
			canonical, ok := domain.CanonicalRetestStatus(rawStatus)
			if !ok {
				return domain.RetestMutation{}, nil, &retestDecodeError{
					code:    "invalid_retest_status",
					message: "status must be one of Fixed, Partial, or Vulnerable",
				}
			}
			mutation.Status = &canonical
		case "note":
			if err := json.Unmarshal(raw, &mutation.Note); err != nil {
				return domain.RetestMutation{}, nil, err
			}
		case "tested_at":
			var rawTime string
			if err := json.Unmarshal(raw, &rawTime); err != nil || rawTime == "" {
				return domain.RetestMutation{}, nil, errors.New("invalid tested_at")
			}
			parsed, err := time.Parse(time.RFC3339Nano, rawTime)
			if err != nil {
				return domain.RetestMutation{}, nil, errors.New("invalid tested_at")
			}
			utc := parsed.UTC()
			mutation.TestedAt = &utc
		case "requests":
			if !allowRequests {
				return domain.RetestMutation{}, nil, errors.New("requests can only be set on create")
			}
			ids, err := decodeCreateRequests(raw)
			if err != nil {
				return domain.RetestMutation{}, nil, err
			}
			requests = ids
		default:
			return domain.RetestMutation{}, nil, errors.New("invalid finding retest request")
		}
	}
	return mutation, requests, nil
}

func findingRetestResponseFromDomain(retest *domain.Retest) findingRetestResponse {
	return findingRetestResponse{
		ID:        retest.ID,
		FindingID: retest.FindingID,
		Status:    retest.Status,
		Note:      retest.Note,
		TestedAt:  retest.TestedAt,
		CreatedAt: retest.CreatedAt,
	}
}

func findingRetestDetailsFromDomain(retests []*domain.Retest, membersByRetest map[uuid.UUID][]*domain.RequestResponseSummary) []findingRetestDetail {
	items := make([]findingRetestDetail, 0, len(retests))
	for _, retest := range retests {
		items = append(items, findingRetestDetail{
			findingRetestResponse: findingRetestResponseFromDomain(retest),
			Items:                 trafficSummariesFromDomain(membersByRetest[retest.ID]),
		})
	}
	return items
}
