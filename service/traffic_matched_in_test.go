package service

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/db"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/protoscope"
)

type matchedInProject struct {
	repo      *db.Repository
	server    *Server
	pairs     map[string]uuid.UUID
	findingID uuid.UUID
	tcID      uuid.UUID
	lpID      uuid.UUID
	wsConnID  uuid.UUID
}

func setupMatchedInProject(t *testing.T) *matchedInProject {
	t.Helper()
	database, err := db.New(filepath.Join(t.TempDir(), "project.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("opening database: %v", err)
	}
	t.Cleanup(func() { _ = database.Close() })
	repo := db.NewProxyRepo(database)
	proxy := &marasi.Proxy{
		TrafficRepo:   repo,
		WebSocketRepo: repo,
		StreamRepo:    repo,
		ReportingRepo: repo,
		LaunchpadRepo: repo,
	}
	p := &matchedInProject{
		repo:   repo,
		server: newTestServer(proxy, func() {}),
		pairs:  map[string]uuid.UUID{},
	}

	type pairSeed struct {
		name        string
		host        string
		path        string
		status      int
		reqHeaders  string
		reqBody     string
		respHeaders string
		respBody    []byte
		respCT      string
		note        string
		meta        map[string]any
		reqFraming  string
		respFraming string
	}

	var gzBuf bytes.Buffer
	gzw := gzip.NewWriter(&gzBuf)
	_, _ = gzw.Write([]byte("compressed gzipbody_tok payload"))
	_ = gzw.Close()

	// >256 KB body with "pastcut_tok" only past the 256 KB index cap.
	overCapBody := strings.Repeat("x", 260<<10) + " pastcut_tok"

	seeds := []pairSeed{
		{
			name:       "req_head",
			host:       "alpha.example.com",
			path:       "/req-head",
			status:     200,
			reqHeaders: "X-Custom-Token: universal_tok headonly_tok\r\n",
			respBody:   []byte("plain response"),
			respCT:     "text/plain",
		},
		{
			name:     "req_body",
			host:     "alpha.example.com",
			path:     "/req-body",
			status:   200,
			reqBody:  "body with universal_tok reqbody_tok aaaaaa",
			respBody: []byte("plain response"),
			respCT:   "text/plain",
		},
		{
			name:        "resp_head",
			host:        "beta.example.com",
			path:        "/resp-head",
			status:      200,
			respHeaders: "X-Resp-Tag: universal_tok resphead_tok\r\n",
			respBody:    []byte("plain response"),
			respCT:      "text/plain",
		},
		{
			name:     "resp_body",
			host:     "beta.example.com",
			path:     "/resp-body",
			status:   500,
			respBody: []byte("error universal_tok respbody_tok card=1234567890123456"),
			respCT:   "text/plain",
		},
		{
			name:        "gzip_body",
			host:        "beta.example.com",
			path:        "/gzip",
			status:      200,
			respHeaders: "Content-Encoding: gzip\r\n",
			respBody:    gzBuf.Bytes(),
			respCT:      "text/plain",
		},
		{
			name:     "cut_body",
			host:     "beta.example.com",
			path:     "/cut",
			status:   200,
			respBody: []byte(overCapBody),
			respCT:   "text/plain",
			note:     "note has pastcut_tok only",
		},
		{
			name:     "note_only",
			host:     "gamma.example.com",
			path:     "/note",
			status:   200,
			respBody: []byte("ordinary body"),
			respCT:   "text/plain",
			note:     "investigate universal_tok noteonly_tok TODO",
		},
		{
			name:     "meta_only",
			host:     "gamma.example.com",
			path:     "/meta",
			status:   200,
			respBody: []byte("ordinary body"),
			respCT:   "text/plain",
			meta:     map[string]any{"tag": "universal_tok", "extension": "workshop", "count": 42, "flag": true, "empty": nil},
		},
		{
			name:     "finding_only",
			host:     "delta.example.com",
			path:     "/finding",
			status:   200,
			respBody: []byte("ordinary body"),
			respCT:   "text/plain",
		},
		{
			name:     "tc_only",
			host:     "delta.example.com",
			path:     "/testcase",
			status:   200,
			respBody: []byte("ordinary body"),
			respCT:   "text/plain",
		},
		{
			name:     "ws_pair",
			host:     "ws.example.com",
			path:     "/socket",
			status:   101,
			respBody: nil,
		},
		{
			name:        "stream_pair",
			host:        "grpc.example.com",
			path:        "/users.Service/GetUser",
			status:      200,
			reqHeaders:  "Content-Type: application/grpc+proto\r\n",
			respCT:      "application/grpc+proto",
			reqFraming:  "grpc",
			respFraming: "grpc",
		},
		{
			name:        "multi_hit",
			host:        "multi.example.com",
			path:        "/all",
			status:      200,
			reqHeaders:  "X-Multi: universal_tok\r\n",
			reqBody:     "request universal_tok",
			respHeaders: "X-Multi-Resp: universal_tok\r\n",
			respBody:    []byte("response universal_tok"),
			respCT:      "text/plain",
			note:        "note universal_tok",
			meta:        map[string]any{"owner": "universal_tok"},
		},
	}

	for _, s := range seeds {
		time.Sleep(2 * time.Millisecond)
		id := uuid.Must(uuid.NewV7())
		now := time.Now().UTC().Truncate(time.Millisecond)
		reqRaw := fmt.Sprintf("POST %s HTTP/1.1\r\nHost: %s\r\n%s\r\n%s", s.path, s.host, s.reqHeaders, s.reqBody)
		meta := s.meta
		if meta == nil {
			meta = map[string]any{}
		}
		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID:          id,
			Scheme:      "https",
			Method:      "POST",
			Host:        s.host,
			Path:        s.path,
			Raw:         []byte(reqRaw),
			Metadata:    meta,
			RequestedAt: now,
		}); err != nil {
			t.Fatalf("InsertRequest %s: %v", s.name, err)
		}
		respHead := fmt.Sprintf("HTTP/1.1 %d OK\r\n", s.status)
		if s.respCT != "" {
			respHead += "Content-Type: " + s.respCT + "\r\n"
		}
		respHead += s.respHeaders + "\r\n"
		respRaw := append([]byte(respHead), s.respBody...)
		if err := repo.InsertResponse(&domain.ProxyResponse{
			ID:          id,
			Status:      fmt.Sprintf("%d OK", s.status),
			StatusCode:  s.status,
			ContentType: s.respCT,
			Length:      fmt.Sprintf("%d", len(s.respBody)),
			Raw:         respRaw,
			Metadata:    map[string]any{},
			RespondedAt: now.Add(time.Millisecond),
		}); err != nil {
			t.Fatalf("InsertResponse %s: %v", s.name, err)
		}
		if s.note != "" {
			if err := repo.UpdateNote(id, s.note); err != nil {
				t.Fatalf("UpdateNote %s: %v", s.name, err)
			}
		}
		if s.reqFraming != "" || s.respFraming != "" {
			var state domain.StreamedState
			if s.reqFraming != "" {
				state.Request = &domain.StreamedDirectionState{Framing: s.reqFraming}
			}
			if s.respFraming != "" {
				state.Response = &domain.StreamedDirectionState{Framing: s.respFraming}
			}
			if err := repo.RecordStreamedPair(&domain.StreamedPairRecord{PairID: id, State: state}); err != nil {
				t.Fatalf("RecordStreamedPair %s: %v", s.name, err)
			}
		}
		p.pairs[s.name] = id
	}

	// Finding linked to finding_only and multi_hit.
	p.findingID = uuid.Must(uuid.NewV7())
	if err := repo.SaveFinding(&domain.Finding{
		ID:            p.findingID,
		Title:         "IDOR finding with universal_tok",
		CVSSVector:    "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:H/I:H/A:N",
		CVSSScore:     8.5,
		Severity:      "High",
		WriteUp:       "Observed CVE-2026-9999",
		TreatmentPlan: "Fix authorization check",
		Requests:      []uuid.UUID{p.pairs["finding_only"], p.pairs["multi_hit"]},
	}); err != nil {
		t.Fatalf("SaveFinding: %v", err)
	}

	// Test case linked to tc_only and multi_hit.
	p.tcID = uuid.Must(uuid.NewV7())
	if err := repo.SaveTestCase(&domain.TestCase{
		ID:          p.tcID,
		Title:       "OAuth test case with universal_tok",
		Description: "Verify step-42 token exchange",
		Category:    "Authentication",
		Tags:        []string{"owasp", "v2"},
		Note:        "tc note",
		Requests:    []uuid.UUID{p.pairs["tc_only"], p.pairs["multi_hit"]},
	}); err != nil {
		t.Fatalf("SaveTestCase: %v", err)
	}

	// WebSocket connection + messages on ws_pair.
	p.wsConnID = uuid.Must(uuid.NewV7())
	if err := repo.InsertConnection(&domain.WebSocketConnection{
		ID: p.wsConnID, RequestID: p.pairs["ws_pair"], State: "open", Transport: "wss",
		Host: "ws.example.com", Path: "/socket", StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("InsertConnection: %v", err)
	}
	wsMsgs := []struct {
		opcode   int
		isBinary bool
		payload  []byte
		meta     map[string]any
	}{
		{opcode: 1, isBinary: false, payload: []byte("ws frame universal_tok wsmsg_tok aaaaaa"), meta: map[string]any{"room": "lobby"}},
		{opcode: 2, isBinary: true, payload: []byte(`{"utf8":"wsbin_tok"}`), meta: map[string]any{}},
		{opcode: 2, isBinary: true, payload: []byte{0x00, 0xff, 'o', 'p', 'a', 'q', 'u', 'e', '_', 't', 'o', 'k'}, meta: map[string]any{}},
	}
	for _, m := range wsMsgs {
		time.Sleep(time.Millisecond)
		if err := repo.InsertMessage(&domain.WebSocketMessage{
			ID:           uuid.Must(uuid.NewV7()),
			ConnectionID: p.wsConnID,
			Direction:    "client",
			Opcode:       m.opcode,
			FrameCount:   1,
			Payload:      m.payload,
			IsBinary:     m.isBinary,
			CreatedAt:    time.Now().UTC(),
			Metadata:     m.meta,
		}); err != nil {
			t.Fatalf("InsertMessage: %v", err)
		}
	}

	// Stream message (protobuf) on stream_pair.
	protoBytes, err := protoscope.Encode("1:LEN {\"proto_universal_tok streammsg_tok aaaaaa\"}\n")
	if err != nil {
		t.Fatalf("protoscope.Encode: %v", err)
	}
	if err := repo.InsertStreamMessage(&domain.StreamMessage{
		ID:        uuid.Must(uuid.NewV7()),
		PairID:    p.pairs["stream_pair"],
		Direction: domain.StreamDirectionRequest,
		Framing:   "grpc",
		Payload:   protoBytes,
		CreatedAt: time.Now().UTC(),
		Metadata:  map[string]any{"trace": "universal_tok"},
	}); err != nil {
		t.Fatalf("InsertStreamMessage: %v", err)
	}

	// Launchpad holding several pairs across sources.
	lpID, err := repo.CreateLaunchpad("triage", "provenance test launchpad")
	if err != nil {
		t.Fatalf("CreateLaunchpad: %v", err)
	}
	p.lpID = lpID
	for _, name := range []string{"req_head", "resp_body", "note_only", "finding_only", "multi_hit"} {
		if err := repo.LinkRequestToLaunchpad(p.pairs[name], lpID); err != nil {
			t.Fatalf("LinkRequestToLaunchpad %s: %v", name, err)
		}
	}

	return p
}

func (p *matchedInProject) getTrafficRaw(t *testing.T, query string) (int, []byte) {
	t.Helper()
	target := "/traffic?limit=50"
	if query != "" {
		target += "&q=" + url.QueryEscape(query)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	p.server.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func (p *matchedInProject) getLaunchpadRaw(t *testing.T, query string) (int, []byte) {
	t.Helper()
	target := "/launchpad/" + p.lpID.String()
	if query != "" {
		target += "?q=" + url.QueryEscape(query)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	p.server.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func (p *matchedInProject) pairName(id uuid.UUID) string {
	for name, pid := range p.pairs {
		if pid == id {
			return name
		}
	}
	return id.String()
}

// parseMatchedInByName decodes items from a /traffic or /launchpad/{id} body
// and returns a map of pair name -> matched_in slice (nil when the key is
// absent in JSON, non-nil slice when present).
func (p *matchedInProject) parseMatchedInByName(t *testing.T, body []byte) (map[string][]string, map[string]bool) {
	t.Helper()
	var envelope struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decoding response JSON: %v\nbody: %s", err, string(body))
	}
	values := make(map[string][]string, len(envelope.Items))
	present := make(map[string]bool, len(envelope.Items))
	for _, rawItem := range envelope.Items {
		var id uuid.UUID
		if err := json.Unmarshal(rawItem["id"], &id); err != nil {
			t.Fatalf("decoding item id: %v", err)
		}
		name := p.pairName(id)
		rawMatched, ok := rawItem["matched_in"]
		present[name] = ok
		if ok {
			var list []string
			if err := json.Unmarshal(rawMatched, &list); err != nil {
				t.Fatalf("decoding matched_in for %s: %v", name, err)
			}
			values[name] = list
		} else {
			values[name] = nil
		}
	}
	return values, present
}

func TestTrafficMatchedIn_FastPathsAndNegation(t *testing.T) {
	p := setupMatchedInProject(t)

	t.Run("should omit matched_in on unfiltered and structured-only queries", func(t *testing.T) {
		queries := []string{
			"",
			`host = "beta.example.com" AND status_code >= 500`,
			`method = "POST" AND path = "/req-*"`,
			`websocket:*`,
			`streamed:*`,
			`launchpad:*`,
		}
		for _, q := range queries {
			code, body := p.getTrafficRaw(t, q)
			if code != http.StatusOK {
				t.Fatalf("query %q: status = %d, body = %s", q, code, string(body))
			}
			values, present := p.parseMatchedInByName(t, body)
			if len(values) == 0 {
				t.Fatalf("query %q: expected at least one item", q)
			}
			for name, hasKey := range present {
				if hasKey {
					t.Errorf("query %q: pair %s unexpectedly included matched_in (%v)", q, name, values[name])
				}
			}
		}
	})

	t.Run("should omit matched_in on negated-only content and cross-source queries", func(t *testing.T) {
		queries := []string{
			`NOT "universal_tok"`,
			`NOT finding:"IDOR"`,
			`NOT note:"TODO"`,
			`finding != "` + p.findingID.String() + `"`,
			`finding.severity != "high"`,
			`finding.cvss_score != 8.5`,
			`test_case != "` + p.tcID.String() + `"`,
			`test_case.category != "Authentication"`,
			`metadata.extension != "workshop"`,
			`NOT (note:"TODO" OR finding:"IDOR")`,
		}
		for _, q := range queries {
			code, body := p.getTrafficRaw(t, q)
			if code != http.StatusOK {
				t.Fatalf("query %q: status = %d, body = %s", q, code, string(body))
			}
			values, present := p.parseMatchedInByName(t, body)
			if len(values) == 0 {
				t.Fatalf("query %q: expected at least one item", q)
			}
			for name, hasKey := range present {
				if hasKey {
					t.Errorf("query %q: pair %s unexpectedly included matched_in (%v)", q, name, values[name])
				}
			}
		}
	})

	t.Run("should attach matched_in on single-source and top-level AND queries", func(t *testing.T) {
		cases := []struct {
			query string
			want  map[string][]string
		}{
			{
				query: `request_head:"headonly_tok"`,
				want:  map[string][]string{"req_head": {"request_head"}},
			},
			{
				query: `request_body:"reqbody_tok"`,
				want:  map[string][]string{"req_body": {"request_body"}},
			},
			{
				query: `response_head:"resphead_tok"`,
				want:  map[string][]string{"resp_head": {"response_head"}},
			},
			{
				query: `response_body:"respbody_tok" AND status_code >= 500`,
				want:  map[string][]string{"resp_body": {"response_body"}},
			},
			{
				query: `regex(response_body, "card=\\d{16}")`,
				want:  map[string][]string{"resp_body": {"response_body"}},
			},
			{
				query: `note:"noteonly_tok"`,
				want:  map[string][]string{"note_only": {"note"}},
			},
			{
				query: `note:*`,
				want: map[string][]string{
					"cut_body":  {"note"},
					"note_only": {"note"},
					"multi_hit": {"note"},
				},
			},
			{
				query: `regex(note, "TODO")`,
				want:  map[string][]string{"note_only": {"note"}},
			},
			{
				query: `metadata:"workshop"`,
				want:  map[string][]string{"meta_only": {"metadata"}},
			},
			{
				query: `metadata.extension = "workshop"`,
				want:  map[string][]string{"meta_only": {"metadata"}},
			},
			{
				query: `metadata.empty:*`,
				want:  map[string][]string{"meta_only": {"metadata"}},
			},
			{
				query: `regex(metadata.extension, "^work")`,
				want:  map[string][]string{"meta_only": {"metadata"}},
			},
			{
				query: `finding:"IDOR"`,
				want: map[string][]string{
					"finding_only": {"finding"},
					"multi_hit":    {"finding"},
				},
			},
			{
				query: `finding:*`,
				want: map[string][]string{
					"finding_only": {"finding"},
					"multi_hit":    {"finding"},
				},
			},
			{
				query: `finding = "` + p.findingID.String() + `"`,
				want: map[string][]string{
					"finding_only": {"finding"},
					"multi_hit":    {"finding"},
				},
			},
			{
				query: `finding.severity = "high" AND finding.cvss_score >= 8.0`,
				want: map[string][]string{
					"finding_only": {"finding"},
					"multi_hit":    {"finding"},
				},
			},
			{
				query: `regex(finding, "CVE-2026-\\d+")`,
				want: map[string][]string{
					"finding_only": {"finding"},
					"multi_hit":    {"finding"},
				},
			},
			{
				query: `test_case:"OAuth"`,
				want: map[string][]string{
					"tc_only":   {"test_case"},
					"multi_hit": {"test_case"},
				},
			},
			{
				query: `test_case:*`,
				want: map[string][]string{
					"tc_only":   {"test_case"},
					"multi_hit": {"test_case"},
				},
			},
			{
				query: `test_case = "` + p.tcID.String() + `"`,
				want: map[string][]string{
					"tc_only":   {"test_case"},
					"multi_hit": {"test_case"},
				},
			},
			{
				query: `test_case.category = "Authentication" AND test_case.tags:"v2"`,
				want: map[string][]string{
					"tc_only":   {"test_case"},
					"multi_hit": {"test_case"},
				},
			},
			{
				query: `test_case.tags:*`,
				want: map[string][]string{
					"tc_only":   {"test_case"},
					"multi_hit": {"test_case"},
				},
			},
			{
				query: `regex(test_case, "step-\\d+")`,
				want: map[string][]string{
					"tc_only":   {"test_case"},
					"multi_hit": {"test_case"},
				},
			},
			{
				query: `websocket_message:"wsmsg_tok"`,
				want:  map[string][]string{"ws_pair": {"websocket_message"}},
			},
			{
				query: `websocket_message:*`,
				want:  map[string][]string{"ws_pair": {"websocket_message"}},
			},
			{
				query: `regex(websocket_message, "wsmsg_\\w+")`,
				want:  map[string][]string{"ws_pair": {"websocket_message"}},
			},
			{
				query: `stream_message:"streammsg_tok"`,
				want:  map[string][]string{"stream_pair": {"stream_message"}},
			},
			{
				query: `stream_message:*`,
				want:  map[string][]string{"stream_pair": {"stream_message"}},
			},
			{
				query: `regex(stream_message, "streammsg_\\w+")`,
				want:  map[string][]string{"stream_pair": {"stream_message"}},
			},
			{
				// Top-level AND of two distinct sources -> sorted, deduplicated.
				query: `response_body:"universal_tok" AND note:"universal_tok"`,
				want:  map[string][]string{"multi_hit": {"note", "response_body"}},
			},
			{
				// Positive + negated -> only positive source appears.
				query: `response_body:"universal_tok" AND NOT note:"universal_tok"`,
				want:  map[string][]string{"resp_body": {"response_body"}},
			},
		}

		for _, tc := range cases {
			code, body := p.getTrafficRaw(t, tc.query)
			if code != http.StatusOK {
				t.Fatalf("query %q: status = %d, body = %s", tc.query, code, string(body))
			}
			got, _ := p.parseMatchedInByName(t, body)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("query %q:\nwanted: %v\ngot:    %v", tc.query, tc.want, got)
			}
		}
	})
}

func TestTrafficMatchedIn_HTTPNoteMetadataDynamic(t *testing.T) {
	p := setupMatchedInProject(t)

	t.Run("should evaluate HTTP heads/bodies, note, and metadata accurately in OR queries", func(t *testing.T) {
		cases := []struct {
			name  string
			query string
			want  map[string][]string
		}{
			{
				name:  "OR across request_head, response_body, note, metadata",
				query: `request_head:"universal_tok" OR response_body:"universal_tok" OR note:"universal_tok" OR metadata:"universal_tok"`,
				want: map[string][]string{
					"req_head":  {"request_head"},
					"resp_body": {"response_body"},
					"note_only": {"note"},
					"meta_only": {"metadata"},
					"multi_hit": {"metadata", "note", "request_head", "response_body"},
				},
			},
			{
				name:  "OR across all four HTTP head/body columns",
				query: `request_head:"universal_tok" OR request_body:"universal_tok" OR response_head:"universal_tok" OR response_body:"universal_tok"`,
				want: map[string][]string{
					"req_head":  {"request_head"},
					"req_body":  {"request_body"},
					"resp_head": {"response_head"},
					"resp_body": {"response_body"},
					"multi_hit": {"request_body", "request_head", "response_body", "response_head"},
				},
			},
			{
				name:  "OR combining structured host filter with note omits matched_in on host-only matches",
				query: `host = "alpha.example.com" OR note:"noteonly_tok"`,
				want: map[string][]string{
					"req_head":  nil,
					"req_body":  nil,
					"note_only": {"note"},
				},
			},
			{
				name:  "top-level AND combined with OR branch",
				query: `note:"universal_tok" AND (host = "gamma.example.com" OR response_body:"universal_tok")`,
				want: map[string][]string{
					"note_only": {"note"},
					"multi_hit": {"note", "response_body"},
				},
			},
			{
				name:  "OR with regex on response_body and note",
				query: `regex(response_body, "card=\\d{16}") OR regex(note, "TODO")`,
				want: map[string][]string{
					"resp_body": {"response_body"},
					"note_only": {"note"},
				},
			},
			{
				name:  "OR with metadata key predicates (equals, present, regex) and note:*",
				query: `metadata.count = 42 OR metadata.flag = true OR metadata.empty = null OR regex(metadata.extension, "^work") OR note:"noteonly_tok"`,
				want: map[string][]string{
					"meta_only": {"metadata"},
					"note_only": {"note"},
				},
			},
			{
				name:  "OR with gzipped response body",
				query: `response_body:"gzipbody_tok" OR note:"noteonly_tok"`,
				want: map[string][]string{
					"gzip_body": {"response_body"},
					"note_only": {"note"},
				},
			},
			{
				name:  "respects 256 KB body index cap when computing response_body provenance",
				query: `response_body:"pastcut_tok" OR note:"pastcut_tok"`,
				want: map[string][]string{
					"cut_body": {"note"},
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				code, body := p.getTrafficRaw(t, tc.query)
				if code != http.StatusOK {
					t.Fatalf("query %q: status = %d, body = %s", tc.query, code, string(body))
				}
				got, present := p.parseMatchedInByName(t, body)
				if !reflect.DeepEqual(got, tc.want) {
					t.Errorf("query %q:\nwanted: %v\ngot:    %v", tc.query, tc.want, got)
				}
				for name, wantSlice := range tc.want {
					if wantSlice == nil && present[name] {
						t.Errorf("query %q: pair %s should omit matched_in in JSON", tc.query, name)
					}
				}
			})
		}
	})
}

func TestTrafficMatchedIn_CrossSourceAndBareText(t *testing.T) {
	p := setupMatchedInProject(t)

	cases := []struct {
		name  string
		query string
		want  map[string][]string
	}{
		{
			name:  "bare text universal search across all 10 sources",
			query: `"universal_tok"`,
			want: map[string][]string{
				"req_head":     {"request_head"},
				"req_body":     {"request_body"},
				"resp_head":    {"response_head"},
				"resp_body":    {"response_body"},
				"note_only":    {"note"},
				"meta_only":    {"metadata"},
				"finding_only": {"finding"},
				"tc_only":      {"test_case"},
				"ws_pair":      {"websocket_message"},
				"stream_pair":  {"stream_message"},
				"multi_hit":    {"finding", "metadata", "note", "request_body", "request_head", "response_body", "response_head", "test_case"},
			},
		},
		{
			name:  "bare text matches UTF-8 inside binary WebSocket frame",
			query: `"wsbin_tok"`,
			want: map[string][]string{
				"ws_pair": {"websocket_message"},
			},
		},
		{
			name:  "bare text skips opaque binary WebSocket blob",
			query: `"opaque_tok"`,
			want:  map[string][]string{},
		},
		{
			name:  "bare text matches protobuf text form in stream message",
			query: `"proto_universal_tok"`,
			want: map[string][]string{
				"stream_pair": {"stream_message"},
			},
		},
		{
			name:  "repeated-trigram bare text across HTTP, WebSocket, and stream messages",
			query: `"aaaaaa"`,
			want: map[string][]string{
				"req_body":    {"request_body"},
				"ws_pair":     {"websocket_message"},
				"stream_pair": {"stream_message"},
			},
		},
		{
			name:  "OR across finding.*, test_case.*, websocket_message, and stream_message",
			query: `finding.severity = "high" OR test_case.tags:"owasp" OR websocket_message:"wsmsg_tok" OR stream_message:"streammsg_tok"`,
			want: map[string][]string{
				"finding_only": {"finding"},
				"tc_only":      {"test_case"},
				"ws_pair":      {"websocket_message"},
				"stream_pair":  {"stream_message"},
				"multi_hit":    {"finding", "test_case"},
			},
		},
		{
			name:  "OR across finding/test_case regexes and message regexes",
			query: `regex(finding, "CVE-2026-\\d+") OR regex(test_case, "step-\\d+") OR regex(websocket_message, "wsbin_\\w+") OR regex(stream_message, "proto_\\w+")`,
			want: map[string][]string{
				"finding_only": {"finding"},
				"tc_only":      {"test_case"},
				"ws_pair":      {"websocket_message"},
				"stream_pair":  {"stream_message"},
				"multi_hit":    {"finding", "test_case"},
			},
		},
		{
			name:  "OR across presence probes finding:*, test_case:*, websocket_message:*, stream_message:*",
			query: `finding:* OR test_case:* OR websocket_message:* OR stream_message:*`,
			want: map[string][]string{
				"finding_only": {"finding"},
				"tc_only":      {"test_case"},
				"ws_pair":      {"websocket_message"},
				"stream_pair":  {"stream_message"},
				"multi_hit":    {"finding", "test_case"},
			},
		},
		{
			name:  "OR across finding UUID, test_case category, and structured host filter",
			query: `finding = "` + p.findingID.String() + `" OR test_case.category = "Authentication" OR host = "alpha.example.com"`,
			want: map[string][]string{
				"req_head":     nil,
				"req_body":     nil,
				"finding_only": {"finding"},
				"tc_only":      {"test_case"},
				"multi_hit":    {"finding", "test_case"},
			},
		},
		{
			name:  "bare text with negated cross-source condition excludes negated pairs and source",
			query: `"universal_tok" AND NOT finding:"IDOR" AND NOT test_case:"OAuth"`,
			want: map[string][]string{
				"req_head":    {"request_head"},
				"req_body":    {"request_body"},
				"resp_head":   {"response_head"},
				"resp_body":   {"response_body"},
				"note_only":   {"note"},
				"meta_only":   {"metadata"},
				"ws_pair":     {"websocket_message"},
				"stream_pair": {"stream_message"},
			},
		},
		{
			name:  "OR with negated cross-source branch and positive note branch emits only positive matches",
			query: `NOT finding:"IDOR" OR note:"noteonly_tok"`,
			want: map[string][]string{
				"req_head":    nil,
				"req_body":    nil,
				"resp_head":   nil,
				"resp_body":   nil,
				"gzip_body":   nil,
				"cut_body":    nil,
				"note_only":   {"note"},
				"meta_only":   nil,
				"tc_only":     nil,
				"ws_pair":     nil,
				"stream_pair": nil,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := p.getTrafficRaw(t, tc.query)
			if code != http.StatusOK {
				t.Fatalf("query %q: status = %d, body = %s", tc.query, code, string(body))
			}
			got, present := p.parseMatchedInByName(t, body)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("query %q:\nwanted: %v\ngot:    %v", tc.query, tc.want, got)
			}
			for name, wantSlice := range tc.want {
				if wantSlice == nil && present[name] {
					t.Errorf("query %q: pair %s should omit matched_in in JSON", tc.query, name)
				}
			}
		})
	}
}

func TestTrafficMatchedIn_Launchpad(t *testing.T) {
	p := setupMatchedInProject(t)

	cases := []struct {
		name  string
		query string
		want  map[string][]string
	}{
		{
			name:  "unfiltered launchpad read omits matched_in",
			query: "",
			want: map[string][]string{
				"req_head":     nil,
				"resp_body":    nil,
				"note_only":    nil,
				"finding_only": nil,
				"multi_hit":    nil,
			},
		},
		{
			name:  "structured-only launchpad query omits matched_in",
			query: `host = "beta.example.com" AND status_code >= 500`,
			want: map[string][]string{
				"resp_body": nil,
			},
		},
		{
			name:  "negated-only launchpad query omits matched_in",
			query: `NOT finding:"IDOR"`,
			want: map[string][]string{
				"req_head":  nil,
				"resp_body": nil,
				"note_only": nil,
			},
		},
		{
			name:  "single-source launchpad query attaches matched_in",
			query: `note:"universal_tok"`,
			want: map[string][]string{
				"note_only": {"note"},
				"multi_hit": {"note"},
			},
		},
		{
			name:  "multi-source OR on launchpad evaluates provenance per entry",
			query: `finding:"IDOR" OR response_body:"universal_tok"`,
			want: map[string][]string{
				"resp_body":    {"response_body"},
				"finding_only": {"finding"},
				"multi_hit":    {"finding", "response_body"},
			},
		},
		{
			name:  "bare-text universal search on launchpad evaluates all sources",
			query: `"universal_tok"`,
			want: map[string][]string{
				"req_head":     {"request_head"},
				"resp_body":    {"response_body"},
				"note_only":    {"note"},
				"finding_only": {"finding"},
				"multi_hit":    {"finding", "metadata", "note", "request_body", "request_head", "response_body", "response_head", "test_case"},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := p.getLaunchpadRaw(t, tc.query)
			if code != http.StatusOK {
				t.Fatalf("launchpad query %q: status = %d, body = %s", tc.query, code, string(body))
			}
			got, present := p.parseMatchedInByName(t, body)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("launchpad query %q:\nwanted: %v\ngot:    %v", tc.query, tc.want, got)
			}
			for name, wantSlice := range tc.want {
				if wantSlice == nil && present[name] {
					t.Errorf("launchpad query %q: pair %s should omit matched_in in JSON", tc.query, name)
				}
			}
		})
	}
}
