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

type findingMutation = domain.FindingMutation

type findingResponse struct {
	ID            uuid.UUID  `json:"id"`
	TestCaseID    *uuid.UUID `json:"test_case_id"`
	Title         string     `json:"title"`
	Severity      string     `json:"severity"`
	CVSSVector    string     `json:"cvss_vector"`
	CVSSScore     float64    `json:"cvss_score"`
	WriteUp       string     `json:"writeup"`
	TreatmentPlan string     `json:"treatment_plan"`
	CreatedAt     time.Time  `json:"created_at"`
}

type findingSummary struct {
	ID         uuid.UUID  `json:"id"`
	Title      string     `json:"title"`
	Severity   string     `json:"severity"`
	TestCaseID *uuid.UUID `json:"test_case_id"`
	CVSSScore  float64    `json:"cvss_score"`
	CreatedAt  time.Time  `json:"created_at"`
}

type findingDetail struct {
	findingResponse
	Items     []trafficSummary      `json:"items"`
	Artifacts []artifactResponse    `json:"artifacts"`
	Retests   []findingRetestDetail `json:"retests"`
}

type findingTrafficResponse struct {
	FindingID uuid.UUID `json:"finding_id"`
	ID        uuid.UUID `json:"id"`
}

// findingList is the body of GET /finding.
type findingList struct {
	Items []findingSummary `json:"items"`
}

// findingFullList is the body of GET /finding?full=1.
type findingFullList struct {
	Items []findingDetail `json:"items"`
}

type findingIDLinksDetail struct {
	findingResponse
	Items     []uuid.UUID           `json:"items"`
	Artifacts []artifactResponse    `json:"artifacts"`
	Retests   []findingRetestDetail `json:"retests"`
}

// findingIDLinksList is the body of GET /finding?full=1&links=ids.
type findingIDLinksList struct {
	Items []findingIDLinksDetail `json:"items"`
}

// findingDeletedResponse is the body of DELETE /finding/{id}.
type findingDeletedResponse struct {
	ID uuid.UUID `json:"id"`
}

// findingListOutput is the output of finding_list: a findingList, or a
// findingFullList / findingIDLinksList with full.
type findingListOutput struct {
	Items []findingListItem `json:"items"`
}

type findingListItem struct {
	findingSummary
	CVSSVector    *string               `json:"cvss_vector,omitempty" jsonschema:"only with full"`
	WriteUp       *string               `json:"writeup,omitempty" jsonschema:"only with full"`
	TreatmentPlan *string               `json:"treatment_plan,omitempty" jsonschema:"only with full"`
	Items         []linkedTrafficItem   `json:"items,omitempty" jsonschema:"the linked pairs, oldest first (traffic summaries by default, or pair UUIDs when links is ids); only with full"`
	Artifacts     []artifactResponse    `json:"artifacts,omitempty" jsonschema:"only with full"`
	Retests       []findingRetestDetail `json:"retests,omitempty" jsonschema:"chronological retests with their linked pairs; only with full"`
}

// findingListInput is the query of GET /finding.
type findingListInput struct {
	Full  bool             `json:"full,omitempty" jsonschema:"return every finding as finding_get does, with its write-up, treatment plan, linked pairs, artifacts and retests"`
	Links logbookListLinks `json:"links,omitempty" jsonschema:"how linked pairs appear when full is true: summaries (default) or ids (pair UUIDs only, oldest first)"`
	optionalProjectToken
}

var _ = declareTool(routeTool[findingListInput, findingListOutput](toolSpec{
	name:   "finding_list",
	route:  "GET /finding",
	effect: toolReads,
	description: `List findings, the vulnerabilities recorded in the open project's Logbook, newest first. ` +
		`Each has its title, severity, CVSS score and test case; pass full to get the write-ups, linked pairs, artifacts and retests of all of them in one call, ` +
		`and links="ids" with full to get only linked pair UUIDs instead of traffic summaries. ` +
		`Check it before finding_create, so the same vulnerability is not filed twice.`,
}))

// findingCreateInput is the body of POST /finding.
type findingCreateInput struct {
	Title         string      `json:"title" jsonschema:"name of the vulnerability; cannot be empty"`
	Severity      string      `json:"severity,omitempty" enum:"Critical,High,Medium,Low,Informational," jsonschema:"rating of the score: 9.0-10.0 Critical, 7.0-8.9 High, 4.0-6.9 Medium, 0.1-3.9 Low, no score Informational; it is not worked out from cvss_vector"`
	CVSSVector    string      `json:"cvss_vector,omitempty" jsonschema:"full CVSS 3.1 base vector, as in CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:H; the score is worked out from it"`
	CVSSScore     float64     `json:"cvss_score,omitempty" jsonschema:"leave out: it is worked out from cvss_vector, and one that does not match is refused"`
	WriteUp       string      `json:"writeup,omitempty" jsonschema:"what the vulnerability is, its impact and how to reproduce it; Markdown that can cite finding artifacts with artifact:<id>"`
	TreatmentPlan string      `json:"treatment_plan,omitempty" jsonschema:"how to fix it; Markdown that can cite finding artifacts with artifact:<id>"`
	TestCaseID    *uuid.UUID  `json:"test_case_id,omitempty" jsonschema:"test case that found it, from test_case_list; leave out for none"`
	Requests      []uuid.UUID `json:"requests,omitempty" jsonschema:"ids of the request/response pairs that prove it, from traffic_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[findingCreateInput, findingResponse](toolSpec{
	name:   "finding_create",
	route:  "POST /finding",
	effect: toolChanges,
	description: `Create a finding: file a vulnerability you confirmed, with severity, CVSS score, write-up and evidence. ` +
		`Link the request that triggers it and the response that shows it with requests; one unknown pair refuses the whole create. ` +
		`File it under the test case that found it with test_case_id. Something you only tested, or could not confirm, is a test case: use test_case_create. ` +
		`Attach screenshots with artifact_upload_to_finding.`,
}))

// findingGetInput is the path of GET /finding/{id}.
type findingGetInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the finding, from finding_list"`
	optionalProjectToken
}

var _ = declareTool(routeTool[findingGetInput, findingDetail](toolSpec{
	name:   "finding_get",
	route:  "GET /finding/{id}",
	effect: toolReads,
	description: `Read one finding: its severity, CVSS vector and score, write-up and treatment plan, the linked request/response pairs (items, oldest first), the metadata of its artifacts, and its chronological retests. ` +
		`Pairs come without headers or bodies; read those with traffic_get. A finding is done when items holds every pair that proves it.`,
}))

// findingUpdateInput is the path and body of POST /finding/{id}.
type findingUpdateInput struct {
	ID            uuid.UUID  `json:"id" jsonschema:"id of the finding, from finding_list"`
	Title         string     `json:"title,omitempty" jsonschema:"new title; cannot be empty; leave out to keep it"`
	Severity      string     `json:"severity,omitempty" enum:"Critical,High,Medium,Low,Informational," jsonschema:"new severity; an empty one clears it; leave out to keep it, which also holds when cvss_vector changes the score"`
	CVSSVector    string     `json:"cvss_vector,omitempty" jsonschema:"new CVSS 3.1 base vector; the score is worked out from it; an empty one clears both; leave out to keep them"`
	CVSSScore     float64    `json:"cvss_score,omitempty" jsonschema:"leave out: it is worked out from cvss_vector, and one that does not match is refused"`
	WriteUp       string     `json:"writeup,omitempty" jsonschema:"new write-up, replacing the whole old one; an empty one clears it; leave out to keep it"`
	TreatmentPlan string     `json:"treatment_plan,omitempty" jsonschema:"new treatment plan, replacing the whole old one; an empty one clears it; leave out to keep it"`
	TestCaseID    *uuid.UUID `json:"test_case_id,omitempty" jsonschema:"test case to file it under; null unlinks it from its test case; leave out to keep it"`
	requiredProjectToken
}

var _ = declareTool(routeTool[findingUpdateInput, findingResponse](toolSpec{
	name:   "finding_update",
	route:  "POST /finding/{id}",
	effect: toolDestroys,
	description: `Update (edit) a finding's title, severity, CVSS vector, write-up, treatment plan or test case. Fields you leave out keep their value. ` +
		`A field you send replaces the old value, so to add to a write-up, read it with finding_get and send it back whole. ` +
		`A new cvss_vector does not change severity: send both. Linked pairs change through finding_link and finding_unlink.`,
}))

// findingDeleteInput is the path of DELETE /finding/{id}.
type findingDeleteInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the finding, from finding_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[findingDeleteInput, findingDeletedResponse](toolSpec{
	name:   "finding_delete",
	route:  "DELETE /finding/{id}",
	effect: toolDestroys,
	description: `Delete a finding for good, with its write-up and its artifacts. ` +
		`Its linked pairs stay in the captured traffic, and its test case stays.`,
}))

// findingLinkInput is the path and body of POST /finding/{id}/traffic.
type findingLinkInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the finding, from finding_list"`
	trafficLinkInput
	requiredProjectToken
}

var _ = declareTool(trafficLinkTool[findingLinkInput, findingTrafficResponse](toolSpec{
	name:   "finding_link",
	route:  "POST /finding/{id}/traffic",
	effect: toolChanges,
	description: `Link a request/response pair to a finding as evidence that proves the vulnerability. In the result, id is the pair's. ` +
		`A pair can be linked to many findings and test cases, but only once to each: a second time is refused with already_linked. ` +
		`For a test case use test_case_link, and for a file artifact_upload_to_finding.`,
}))

// findingUnlinkInput is the path of DELETE /finding/{id}/traffic/{request_id}.
type findingUnlinkInput struct {
	ID        uuid.UUID `json:"id" jsonschema:"id of the finding, from finding_list"`
	RequestID uuid.UUID `json:"request_id" jsonschema:"id of the linked pair, from items in finding_get"`
	requiredProjectToken
}

var _ = declareTool(routeTool[findingUnlinkInput, findingTrafficResponse](toolSpec{
	name:        "finding_unlink",
	route:       "DELETE /finding/{id}/traffic/{request_id}",
	effect:      toolDestroys,
	description: `Unlink a request/response pair from a finding. The pair stays in the captured traffic. In the result, id is the pair's.`,
}))

func addFindingRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	mux.HandleFunc("GET /finding", func(w http.ResponseWriter, r *http.Request) {
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		query, ok := parseLogbookListQuery(r)
		if !ok {
			writeErrorCode(w, r, http.StatusBadRequest, "bad_request")
			return
		}
		findings, err := repo.ListFindings()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		if query.full {
			var retestMembers map[uuid.UUID][]*domain.RequestResponseSummary
			if findingsHaveRetests(findings) {
				retestMembers, err = repo.ListFindingRetestRequests()
				if err != nil {
					writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
					return
				}
			}
			if query.links == logbookLinksIDs {
				memberIDs, err := repo.ListFindingRequestIDs()
				if err != nil {
					writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
					return
				}
				items := make([]findingIDLinksDetail, 0, len(findings))
				for _, finding := range findings {
					items = append(items, findingIDLinksDetailFromDomain(finding, memberIDs[finding.ID], retestMembers))
				}
				writeJSON(w, r, http.StatusOK, findingIDLinksList{Items: items})
				return
			}
			members, err := repo.ListFindingRequests()
			if err != nil {
				writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
				return
			}
			items := make([]findingDetail, 0, len(findings))
			for _, finding := range findings {
				items = append(items, findingDetailFromDomain(finding, members[finding.ID], retestMembers))
			}
			writeJSON(w, r, http.StatusOK, findingFullList{Items: items})
			return
		}
		items := make([]findingSummary, 0, len(findings))
		for _, finding := range findings {
			items = append(items, findingSummary{
				ID: finding.ID, Title: finding.Title, Severity: finding.Severity,
				TestCaseID: finding.TestCaseID, CVSSScore: finding.CVSSScore, CreatedAt: finding.CreatedAt,
			})
		}
		writeJSON(w, r, http.StatusOK, findingList{Items: items})
	})

	mux.HandleFunc("POST /finding", func(w http.ResponseWriter, r *http.Request) {
		mutation, requests, err := decodeFindingMutation(r)
		if err != nil || mutation.Title == nil || *mutation.Title == "" {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_finding_request")
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if mutation.TestCaseIDSet && mutation.TestCaseID != nil && !findingTestCaseExists(w, r, repo, *mutation.TestCaseID) {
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
		finding := &domain.Finding{ID: id, Title: *mutation.Title, Requests: requests, Artifacts: []*domain.ArtifactMetadata{}}
		if refusal := domain.NormalizeFindingCVSS(&mutation, finding); refusal != nil {
			writeRefusal(w, r, http.StatusBadRequest, refusal.Code, refusal.Message)
			return
		}
		applyFindingMutation(finding, mutation)
		if err := repo.SaveFinding(finding); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		finding, err = repo.GetFinding(id)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		response := findingResponseFromDomain(finding)
		events.publish("finding.created", response)
		for _, requestID := range requests {
			events.publish("finding.linked", findingTrafficResponse{FindingID: id, ID: requestID})
		}
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("GET /finding/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		finding, err := repo.GetFinding(id)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		members, err := repo.GetFindingRequests(id)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		retestMembers, err := repo.ListFindingRetestRequestsByFinding(id)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		writeJSON(w, r, http.StatusOK, findingDetailFromDomain(finding, members, retestMembers))
	})

	mux.HandleFunc("POST /finding/{id}/traffic", func(w http.ResponseWriter, r *http.Request) {
		findingID, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		requestID, err := decodeTrafficLink(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_finding_request")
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
		trafficRepo, err := proxy.GetTrafficRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := trafficRepo.GetRequestResponseRow(requestID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := repo.LinkRequestToFinding(findingID, requestID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := findingTrafficResponse{FindingID: findingID, ID: requestID}
		events.publish("finding.linked", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /finding/{id}/traffic/{request_id}", func(w http.ResponseWriter, r *http.Request) {
		findingID, ok := parsePathID(w, r, "id")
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
		if _, err := repo.GetFinding(findingID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := repo.UnlinkRequestFromFinding(findingID, requestID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := findingTrafficResponse{FindingID: findingID, ID: requestID}
		events.publish("finding.unlinked", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("POST /finding/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		mutation, requests, err := decodeFindingMutation(r)
		if err != nil || requests != nil || mutation.Title != nil && *mutation.Title == "" {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_finding_request")
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		finding, err := repo.GetFinding(id)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if mutation.TestCaseIDSet && mutation.TestCaseID != nil && !findingTestCaseExists(w, r, repo, *mutation.TestCaseID) {
			return
		}
		if refusal := domain.NormalizeFindingCVSS(&mutation, finding); refusal != nil {
			writeRefusal(w, r, http.StatusBadRequest, refusal.Code, refusal.Message)
			return
		}
		if err := repo.UpdateFinding(id, mutation); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		finding, err = repo.GetFinding(id)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := findingResponseFromDomain(finding)
		events.publish("finding.updated", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /finding/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetFinding(id); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := repo.DeleteFinding(id); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := findingDeletedResponse{ID: id}
		events.publish("finding.deleted", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	addFindingRetestRoutes(mux, proxy, events)
}

// decodeFindingMutation reads a finding create or update body. requests is
// nil unless the body sends "requests", which only a create takes.
func decodeFindingMutation(r *http.Request) (findingMutation, []uuid.UUID, error) {
	var fields map[string]json.RawMessage
	if r.Body == nil || !decodeStrictJSON(r.Body, &fields) || fields == nil {
		return findingMutation{}, nil, errors.New("invalid finding request")
	}
	var mutation findingMutation
	var requests []uuid.UUID
	for name, raw := range fields {
		isNull := bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
		if isNull && name != "test_case_id" {
			return findingMutation{}, nil, errors.New("invalid finding request")
		}
		switch name {
		case "title":
			if err := json.Unmarshal(raw, &mutation.Title); err != nil {
				return findingMutation{}, nil, err
			}
		case "severity":
			if err := json.Unmarshal(raw, &mutation.Severity); err != nil || mutation.Severity == nil {
				return findingMutation{}, nil, errors.New("invalid finding severity")
			}
			canonical, ok := domain.CanonicalFindingSeverity(*mutation.Severity)
			if !ok {
				return findingMutation{}, nil, errors.New("invalid finding severity")
			}
			*mutation.Severity = canonical
		case "cvss_vector":
			if err := json.Unmarshal(raw, &mutation.CVSSVector); err != nil {
				return findingMutation{}, nil, err
			}
		case "cvss_score":
			if err := json.Unmarshal(raw, &mutation.CVSSScore); err != nil {
				return findingMutation{}, nil, err
			}
		case "writeup":
			if err := json.Unmarshal(raw, &mutation.WriteUp); err != nil {
				return findingMutation{}, nil, err
			}
		case "treatment_plan":
			if err := json.Unmarshal(raw, &mutation.TreatmentPlan); err != nil {
				return findingMutation{}, nil, err
			}
		case "requests":
			ids, err := decodeCreateRequests(raw)
			if err != nil {
				return findingMutation{}, nil, err
			}
			requests = ids
		case "test_case_id":
			mutation.TestCaseIDSet = true
			if isNull {
				continue
			}
			var value string
			if err := json.Unmarshal(raw, &value); err != nil || value == "" {
				return findingMutation{}, nil, errors.New("invalid test case id")
			}
			id, err := uuid.Parse(value)
			if err != nil {
				return findingMutation{}, nil, errors.New("invalid test case id")
			}
			mutation.TestCaseID = &id
		default:
			return findingMutation{}, nil, errors.New("invalid finding request")
		}
	}
	return mutation, requests, nil
}

func applyFindingMutation(finding *domain.Finding, mutation findingMutation) {
	if mutation.Title != nil {
		finding.Title = *mutation.Title
	}
	if mutation.Severity != nil {
		finding.Severity = *mutation.Severity
	}
	if mutation.CVSSVector != nil {
		finding.CVSSVector = *mutation.CVSSVector
	}
	if mutation.CVSSScore != nil {
		finding.CVSSScore = *mutation.CVSSScore
	}
	if mutation.WriteUp != nil {
		finding.WriteUp = *mutation.WriteUp
	}
	if mutation.TreatmentPlan != nil {
		finding.TreatmentPlan = *mutation.TreatmentPlan
	}
	if mutation.TestCaseIDSet {
		finding.TestCaseID = mutation.TestCaseID
	}
}

func findingResponseFromDomain(finding *domain.Finding) findingResponse {
	return findingResponse{
		ID: finding.ID, TestCaseID: finding.TestCaseID, Title: finding.Title, Severity: finding.Severity,
		CVSSVector: finding.CVSSVector, CVSSScore: finding.CVSSScore, WriteUp: finding.WriteUp,
		TreatmentPlan: finding.TreatmentPlan, CreatedAt: finding.CreatedAt,
	}
}

// findingDetailFromDomain is the full record GET /finding/{id} returns, and
// each item of GET /finding?full=1. members is the finding's linked traffic,
// oldest-first, and retestMembers holds each retest's linked traffic keyed by
// retest id.
func findingDetailFromDomain(finding *domain.Finding, members []*domain.RequestResponseSummary, retestMembers map[uuid.UUID][]*domain.RequestResponseSummary) findingDetail {
	return findingDetail{
		findingResponse: findingResponseFromDomain(finding),
		Items:           trafficSummariesFromDomain(members),
		Artifacts:       artifactResponses(finding.Artifacts, nil, &finding.ID),
		Retests:         findingRetestDetailsFromDomain(finding.Retests, retestMembers),
	}
}

// findingIDLinksDetailFromDomain is each item of GET /finding?full=1&links=ids.
// memberIDs is the finding's linked traffic ids, oldest-first, and retestMembers
// holds each retest's linked traffic keyed by retest id.
func findingIDLinksDetailFromDomain(finding *domain.Finding, memberIDs []uuid.UUID, retestMembers map[uuid.UUID][]*domain.RequestResponseSummary) findingIDLinksDetail {
	return findingIDLinksDetail{
		findingResponse: findingResponseFromDomain(finding),
		Items:           requestIDsOrEmpty(memberIDs),
		Artifacts:       artifactResponses(finding.Artifacts, nil, &finding.ID),
		Retests:         findingRetestDetailsFromDomain(finding.Retests, retestMembers),
	}
}

func findingsHaveRetests(findings []*domain.Finding) bool {
	for _, finding := range findings {
		if len(finding.Retests) > 0 {
			return true
		}
	}
	return false
}

func findingTestCaseExists(w http.ResponseWriter, r *http.Request, repo domain.ReportingRepository, id uuid.UUID) bool {
	if _, err := repo.GetTestCase(id); err != nil {
		writeRepositoryError(w, r, err)
		return false
	}
	return true
}
