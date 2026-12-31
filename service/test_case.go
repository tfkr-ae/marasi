package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

type testCaseMutation = domain.TestCaseMutation

type testCaseResponse struct {
	ID          uuid.UUID `json:"id"`
	Title       string    `json:"title"`
	Description string    `json:"description"`
	Category    string    `json:"category"`
	Tags        []string  `json:"tags"`
	Note        string    `json:"note"`
	CreatedAt   time.Time `json:"created_at"`
}

type testCaseSummary struct {
	ID        uuid.UUID `json:"id"`
	Title     string    `json:"title"`
	Category  string    `json:"category"`
	Tags      []string  `json:"tags"`
	CreatedAt time.Time `json:"created_at"`
}

type testCaseDetail struct {
	testCaseResponse
	Items     []trafficSummary   `json:"items"`
	Artifacts []artifactResponse `json:"artifacts"`
}

type testCaseTrafficResponse struct {
	TestCaseID uuid.UUID `json:"test_case_id"`
	ID         uuid.UUID `json:"id"`
}

// testCaseList is the body of GET /test-case.
type testCaseList struct {
	Items []testCaseSummary `json:"items"`
}

// testCaseFullList is the body of GET /test-case?full=1.
type testCaseFullList struct {
	Items []testCaseDetail `json:"items"`
}

type testCaseIDLinksDetail struct {
	testCaseResponse
	Items     []uuid.UUID        `json:"items"`
	Artifacts []artifactResponse `json:"artifacts"`
}

// testCaseIDLinksList is the body of GET /test-case?full=1&links=ids.
type testCaseIDLinksList struct {
	Items []testCaseIDLinksDetail `json:"items"`
}

// testCaseDeletedResponse is the body of DELETE /test-case/{id}.
type testCaseDeletedResponse struct {
	ID uuid.UUID `json:"id"`
}

type logbookListLinks string

const (
	logbookLinksSummaries logbookListLinks = "summaries"
	logbookLinksIDs       logbookListLinks = "ids"
)

var _ = typeSchema[logbookListLinks](enumSchema(logbookLinksSummaries, logbookLinksIDs))

// linkedTrafficItem is one element of items in test_case_list and finding_list:
// a trafficSummary by default, or a pair UUID string when links is "ids".
type linkedTrafficItem struct {
	trafficSummary
	IDOnly bool
}

// UnmarshalJSON decodes either a traffic summary object or a bare pair UUID
// string.
func (item *linkedTrafficItem) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var id uuid.UUID
		if err := json.Unmarshal(trimmed, &id); err != nil {
			return err
		}
		*item = linkedTrafficItem{trafficSummary: trafficSummary{ID: id}, IDOnly: true}
		return nil
	}
	var summary trafficSummary
	if err := json.Unmarshal(trimmed, &summary); err != nil {
		return err
	}
	*item = linkedTrafficItem{trafficSummary: summary}
	return nil
}

func init() {
	summary, err := schemaFor(reflect.TypeFor[trafficSummary]())
	if err != nil {
		panic(err)
	}
	typeSchema[linkedTrafficItem](&jsonschema.Schema{
		Description: "a linked traffic summary, or its pair UUID when links is ids",
		AnyOf: []*jsonschema.Schema{
			summary,
			{Type: "string", Format: "uuid"},
		},
	})
}

// testCaseListOutput is the output of test_case_list: a testCaseList, or a
// testCaseFullList / testCaseIDLinksList with full.
type testCaseListOutput struct {
	Items []testCaseListItem `json:"items"`
}

type testCaseListItem struct {
	testCaseSummary
	Description *string             `json:"description,omitempty" jsonschema:"only with full"`
	Note        *string             `json:"note,omitempty" jsonschema:"only with full"`
	Items       []linkedTrafficItem `json:"items,omitempty" jsonschema:"the linked pairs, oldest first (traffic summaries by default, or pair UUIDs when links is ids); only with full"`
	Artifacts   []artifactResponse  `json:"artifacts,omitempty" jsonschema:"only with full"`
}

// testCaseListInput is the query of GET /test-case.
type testCaseListInput struct {
	Full  bool             `json:"full,omitempty" jsonschema:"return every test case as test_case_get does, with its description, note, linked pairs and artifacts"`
	Links logbookListLinks `json:"links,omitempty" jsonschema:"how linked pairs appear when full is true: summaries (default) or ids (pair UUIDs only, oldest first)"`
	optionalProjectToken
}

var _ = declareTool(routeTool[testCaseListInput, testCaseListOutput](toolSpec{
	name:   "test_case_list",
	route:  "GET /test-case",
	effect: toolReads,
	description: `List test cases, the Logbook's records of what was tested in the open project, newest first. ` +
		`Each has its title, category and tags; pass full to get the notes, linked pairs and artifacts of all of them in one call, ` +
		`and links="ids" with full to get only linked pair UUIDs instead of traffic summaries. ` +
		`Check it before you test something, to see whether it was done already. Vulnerabilities are findings: see finding_list.`,
}))

// testCaseCreateInput is the body of POST /test-case.
type testCaseCreateInput struct {
	Title       string      `json:"title" jsonschema:"what is tested; cannot be empty"`
	Description string      `json:"description,omitempty" jsonschema:"what the test checks and how"`
	Category    string      `json:"category,omitempty" jsonschema:"free text, such as Authorization"`
	Tags        []string    `json:"tags,omitempty" jsonschema:"free-text tags"`
	Note        string      `json:"note,omitempty" jsonschema:"what you did and what you saw"`
	Requests    []uuid.UUID `json:"requests,omitempty" jsonschema:"ids of the request/response pairs to link as evidence, from traffic_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[testCaseCreateInput, testCaseResponse](toolSpec{
	name:   "test_case_create",
	route:  "POST /test-case",
	effect: toolChanges,
	description: `Create a test case in the Logbook: a record of one thing you tested, whether or not it was vulnerable. ` +
		`Put what you did and saw in note, and link the pairs that show it with requests; one unknown pair refuses the whole create. ` +
		`Record a confirmed vulnerability with finding_create, filed under this test case. test_case_checklist has predefined test cases to start from.`,
}))

// testCaseGetInput is the path of GET /test-case/{id}.
type testCaseGetInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the test case, from test_case_list"`
	optionalProjectToken
}

var _ = declareTool(routeTool[testCaseGetInput, testCaseDetail](toolSpec{
	name:   "test_case_get",
	route:  "GET /test-case/{id}",
	effect: toolReads,
	description: `Read one test case: its description, note and tags, the linked request/response pairs (items, oldest first) and the metadata of its artifacts. ` +
		`Pairs come without headers or bodies; read those with traffic_get. To find the findings filed under it, look for its id in test_case_id in finding_list.`,
}))

// testCaseUpdateInput is the path and body of POST /test-case/{id}.
type testCaseUpdateInput struct {
	ID          uuid.UUID `json:"id" jsonschema:"id of the test case, from test_case_list"`
	Title       string    `json:"title,omitempty" jsonschema:"new title; cannot be empty; leave out to keep it"`
	Description string    `json:"description,omitempty" jsonschema:"new description; an empty one clears it; leave out to keep it"`
	Category    string    `json:"category,omitempty" jsonschema:"new category; an empty one clears it; leave out to keep it"`
	Tags        []string  `json:"tags,omitempty" jsonschema:"every tag it should have, replacing the old ones; an empty list clears them; leave out to keep them"`
	Note        string    `json:"note,omitempty" jsonschema:"new note, replacing the whole old one; an empty one clears it; leave out to keep it"`
	requiredProjectToken
}

var _ = declareTool(routeTool[testCaseUpdateInput, testCaseResponse](toolSpec{
	name:   "test_case_update",
	route:  "POST /test-case/{id}",
	effect: toolDestroys,
	description: `Update (edit) a test case's title, description, category, tags or note. Fields you leave out keep their value. ` +
		`A field you send replaces the old value, so to add to a note, read it with test_case_get and send it back whole. ` +
		`Linked pairs change through test_case_link and test_case_unlink.`,
}))

// testCaseDeleteInput is the path of DELETE /test-case/{id}.
type testCaseDeleteInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the test case, from test_case_list"`
	requiredProjectToken
}

var _ = declareTool(routeTool[testCaseDeleteInput, testCaseDeletedResponse](toolSpec{
	name:   "test_case_delete",
	route:  "DELETE /test-case/{id}",
	effect: toolDestroys,
	description: `Delete a test case for good, with its note and its artifacts. ` +
		`Its linked pairs stay in the captured traffic, and its findings stay but are no longer filed under a test case.`,
}))

// testCaseLinkInput is the path and body of POST /test-case/{id}/traffic.
type testCaseLinkInput struct {
	ID uuid.UUID `json:"id" jsonschema:"id of the test case, from test_case_list"`
	trafficLinkInput
	requiredProjectToken
}

var _ = declareTool(trafficLinkTool[testCaseLinkInput, testCaseTrafficResponse](toolSpec{
	name:   "test_case_link",
	route:  "POST /test-case/{id}/traffic",
	effect: toolChanges,
	description: `Link a request/response pair to a test case as evidence of what was tested. In the result, id is the pair's. ` +
		`A pair can be linked to many test cases and findings, but only once to each: a second time is refused with already_linked. ` +
		`For a finding use finding_link, and for a file artifact_upload_to_test_case.`,
}))

// testCaseUnlinkInput is the path of DELETE /test-case/{id}/traffic/{request_id}.
type testCaseUnlinkInput struct {
	ID        uuid.UUID `json:"id" jsonschema:"id of the test case, from test_case_list"`
	RequestID uuid.UUID `json:"request_id" jsonschema:"id of the linked pair, from items in test_case_get"`
	requiredProjectToken
}

var _ = declareTool(routeTool[testCaseUnlinkInput, testCaseTrafficResponse](toolSpec{
	name:        "test_case_unlink",
	route:       "DELETE /test-case/{id}/traffic/{request_id}",
	effect:      toolDestroys,
	description: `Unlink a request/response pair from a test case. The pair stays in the captured traffic. In the result, id is the pair's.`,
}))

// trafficLinkInput is embedded in the input of a trafficLinkTool. The routes
// call the pair id, as they call their own record in the path, so the tool
// names it as the unlink routes do.
type trafficLinkInput struct {
	RequestID uuid.UUID `json:"request_id" in:"tool" jsonschema:"id of the request/response pair to link, from traffic_list"`
}

func (i trafficLinkInput) linkedPair() uuid.UUID { return i.RequestID }

// trafficLinkTool returns a tool whose route reads its body with
// decodeTrafficLink. In embeds trafficLinkInput.
func trafficLinkTool[In interface{ linkedPair() uuid.UUID }, Out any](spec toolSpec) *mcpTool {
	return customTool(spec, func(ctx context.Context, call *toolCall, input In) (Out, error) {
		return sendToolBody[Out](ctx, call, map[string]uuid.UUID{"id": input.linkedPair()})
	})
}

func addTestCaseRoutes(mux routeMux, proxy *marasi.Proxy, events *eventBroadcaster) {
	addTestCaseChecklistRoute(mux, proxy)

	mux.HandleFunc("GET /test-case", func(w http.ResponseWriter, r *http.Request) {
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
		testCases, err := repo.ListTestCases()
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		if query.full {
			if query.links == logbookLinksIDs {
				memberIDs, err := repo.ListTestCaseRequestIDs()
				if err != nil {
					writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
					return
				}
				items := make([]testCaseIDLinksDetail, 0, len(testCases))
				for _, testCase := range testCases {
					items = append(items, testCaseIDLinksDetailFromDomain(testCase, memberIDs[testCase.ID]))
				}
				writeJSON(w, r, http.StatusOK, testCaseIDLinksList{Items: items})
				return
			}
			members, err := repo.ListTestCaseRequests()
			if err != nil {
				writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
				return
			}
			items := make([]testCaseDetail, 0, len(testCases))
			for _, testCase := range testCases {
				items = append(items, testCaseDetailFromDomain(testCase, members[testCase.ID]))
			}
			writeJSON(w, r, http.StatusOK, testCaseFullList{Items: items})
			return
		}
		items := make([]testCaseSummary, 0, len(testCases))
		for _, testCase := range testCases {
			tags := testCase.Tags
			if tags == nil {
				tags = []string{}
			}
			items = append(items, testCaseSummary{ID: testCase.ID, Title: testCase.Title, Category: testCase.Category, Tags: tags, CreatedAt: testCase.CreatedAt})
		}
		writeJSON(w, r, http.StatusOK, testCaseList{Items: items})
	})

	mux.HandleFunc("POST /test-case", func(w http.ResponseWriter, r *http.Request) {
		mutation, requests, err := decodeTestCaseMutation(r)
		if err != nil || mutation.Title == nil || *mutation.Title == "" {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_test_case_request")
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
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
		testCase := &domain.TestCase{ID: id, Title: *mutation.Title, Tags: []string{}, Requests: requests, Artifacts: []*domain.ArtifactMetadata{}}
		applyTestCaseMutation(testCase, mutation)
		if err := repo.SaveTestCase(testCase); err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		testCase, err = repo.GetTestCase(id)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		response := testCaseResponseFromDomain(testCase)
		events.publish("test-case.created", response)
		for _, requestID := range requests {
			events.publish("test-case.linked", testCaseTrafficResponse{TestCaseID: id, ID: requestID})
		}
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("GET /test-case/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		testCase, err := repo.GetTestCase(id)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		members, err := repo.GetTestCaseRequests(id)
		if err != nil {
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		writeJSON(w, r, http.StatusOK, testCaseDetailFromDomain(testCase, members))
	})

	mux.HandleFunc("POST /test-case/{id}/traffic", func(w http.ResponseWriter, r *http.Request) {
		testCaseID, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		requestID, err := decodeTrafficLink(r)
		if err != nil {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_test_case_request")
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetTestCase(testCaseID); err != nil {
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
		if err := repo.LinkRequestToTestCase(testCaseID, requestID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := testCaseTrafficResponse{TestCaseID: testCaseID, ID: requestID}
		events.publish("test-case.linked", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /test-case/{id}/traffic/{request_id}", func(w http.ResponseWriter, r *http.Request) {
		testCaseID, ok := parsePathID(w, r, "id")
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
		if _, err := repo.GetTestCase(testCaseID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := repo.UnlinkRequestFromTestCase(testCaseID, requestID); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := testCaseTrafficResponse{TestCaseID: testCaseID, ID: requestID}
		events.publish("test-case.unlinked", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("POST /test-case/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		mutation, requests, err := decodeTestCaseMutation(r)
		if err != nil || requests != nil || mutation.Title != nil && *mutation.Title == "" {
			writeErrorCode(w, r, http.StatusBadRequest, "invalid_test_case_request")
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetTestCase(id); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := repo.UpdateTestCase(id, mutation); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		testCase, err := repo.GetTestCase(id)
		if err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := testCaseResponseFromDomain(testCase)
		events.publish("test-case.updated", response)
		writeJSON(w, r, http.StatusOK, response)
	})

	mux.HandleFunc("DELETE /test-case/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := parsePathID(w, r, "id")
		if !ok {
			return
		}
		repo, err := proxy.GetReportingRepo()
		if err != nil {
			writeErrorCode(w, r, http.StatusNotFound, "not_found")
			return
		}
		if _, err := repo.GetTestCase(id); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		if err := repo.DeleteTestCase(id); err != nil {
			writeRepositoryError(w, r, err)
			return
		}
		response := testCaseDeletedResponse{ID: id}
		events.publish("test-case.deleted", response)
		writeJSON(w, r, http.StatusOK, response)
	})
}

// decodeTestCaseMutation reads a test case create or update body. requests is
// nil unless the body sends "requests", which only a create takes.
func decodeTestCaseMutation(r *http.Request) (testCaseMutation, []uuid.UUID, error) {
	var fields map[string]json.RawMessage
	if r.Body == nil || !decodeStrictJSON(r.Body, &fields) || fields == nil {
		return testCaseMutation{}, nil, errors.New("invalid test case request")
	}
	var mutation testCaseMutation
	var requests []uuid.UUID
	for name, raw := range fields {
		if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return testCaseMutation{}, nil, errors.New("invalid test case request")
		}
		switch name {
		case "title":
			if err := json.Unmarshal(raw, &mutation.Title); err != nil {
				return testCaseMutation{}, nil, err
			}
		case "description":
			if err := json.Unmarshal(raw, &mutation.Description); err != nil {
				return testCaseMutation{}, nil, err
			}
		case "category":
			if err := json.Unmarshal(raw, &mutation.Category); err != nil {
				return testCaseMutation{}, nil, err
			}
		case "tags":
			if err := json.Unmarshal(raw, &mutation.Tags); err != nil {
				return testCaseMutation{}, nil, err
			}
		case "note":
			if err := json.Unmarshal(raw, &mutation.Note); err != nil {
				return testCaseMutation{}, nil, err
			}
		case "requests":
			ids, err := decodeCreateRequests(raw)
			if err != nil {
				return testCaseMutation{}, nil, err
			}
			requests = ids
		default:
			return testCaseMutation{}, nil, errors.New("invalid test case request")
		}
	}
	return mutation, requests, nil
}

func decodeTrafficLink(r *http.Request) (uuid.UUID, error) {
	var body struct {
		ID string `json:"id"`
	}
	if r.Body == nil || !decodeStrictJSON(r.Body, &body) {
		return uuid.Nil, errors.New("invalid traffic link")
	}
	return uuid.Parse(body.ID)
}

func applyTestCaseMutation(testCase *domain.TestCase, mutation testCaseMutation) {
	if mutation.Title != nil {
		testCase.Title = *mutation.Title
	}
	if mutation.Description != nil {
		testCase.Description = *mutation.Description
	}
	if mutation.Category != nil {
		testCase.Category = *mutation.Category
	}
	if mutation.Tags != nil {
		testCase.Tags = *mutation.Tags
	}
	if mutation.Note != nil {
		testCase.Note = *mutation.Note
	}
}

func testCaseResponseFromDomain(testCase *domain.TestCase) testCaseResponse {
	tags := testCase.Tags
	if tags == nil {
		tags = []string{}
	}
	return testCaseResponse{
		ID:          testCase.ID,
		Title:       testCase.Title,
		Description: testCase.Description,
		Category:    testCase.Category,
		Tags:        tags,
		Note:        testCase.Note,
		CreatedAt:   testCase.CreatedAt,
	}
}

// testCaseDetailFromDomain is the full record GET /test-case/{id} returns,
// and each item of GET /test-case?full=1. members is the test case's linked
// traffic, oldest-first.
func testCaseDetailFromDomain(testCase *domain.TestCase, members []*domain.RequestResponseSummary) testCaseDetail {
	return testCaseDetail{
		testCaseResponse: testCaseResponseFromDomain(testCase),
		Items:            trafficSummariesFromDomain(members),
		Artifacts:        artifactResponses(testCase.Artifacts, &testCase.ID, nil),
	}
}

// testCaseIDLinksDetailFromDomain is each item of GET /test-case?full=1&links=ids.
// memberIDs is the test case's linked traffic ids, oldest-first.
func testCaseIDLinksDetailFromDomain(testCase *domain.TestCase, memberIDs []uuid.UUID) testCaseIDLinksDetail {
	return testCaseIDLinksDetail{
		testCaseResponse: testCaseResponseFromDomain(testCase),
		Items:            requestIDsOrEmpty(memberIDs),
		Artifacts:        artifactResponses(testCase.Artifacts, &testCase.ID, nil),
	}
}

// requestIDsOrEmpty returns ids, or an empty non-nil slice so a record without
// linked traffic encodes "items":[].
func requestIDsOrEmpty(ids []uuid.UUID) []uuid.UUID {
	if ids == nil {
		return []uuid.UUID{}
	}
	return ids
}

// trafficSummariesFromDomain converts linked traffic, never returning nil, so
// a record without traffic encodes "items":[].
func trafficSummariesFromDomain(members []*domain.RequestResponseSummary) []trafficSummary {
	items := make([]trafficSummary, 0, len(members))
	for _, member := range members {
		items = append(items, trafficSummaryFromDomain(member))
	}
	return items
}

type logbookListQuery struct {
	full  bool
	links logbookListLinks
}

// parseLogbookListQuery reads the full and links query parameters of GET
// /finding and GET /test-case. Absent full means the summary list; otherwise
// it must parse as a bool. links is accepted only when full is true, and must
// be "summaries" (the default) or "ids".
func parseLogbookListQuery(r *http.Request) (logbookListQuery, bool) {
	query := r.URL.Query()
	parsed := logbookListQuery{links: logbookLinksSummaries}
	if values, present := query["full"]; present {
		if len(values) != 1 {
			return logbookListQuery{}, false
		}
		if values[0] != "" {
			full, err := strconv.ParseBool(values[0])
			if err != nil {
				return logbookListQuery{}, false
			}
			parsed.full = full
		}
	}
	if values, present := query["links"]; present {
		if !parsed.full || len(values) != 1 {
			return logbookListQuery{}, false
		}
		switch logbookListLinks(values[0]) {
		case logbookLinksSummaries:
			parsed.links = logbookLinksSummaries
		case logbookLinksIDs:
			parsed.links = logbookLinksIDs
		default:
			return logbookListQuery{}, false
		}
	}
	return parsed, true
}
