package service

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

type failingTrafficReadRepo struct {
	domain.TrafficRepository
	err error
}

func (r *failingTrafficReadRepo) GetRequestResponseRows([]uuid.UUID) ([]*domain.RequestResponseRow, error) {
	return nil, r.err
}

func TestTrafficRead(t *testing.T) {
	t.Parallel()

	p := setupTrafficListProject(t)
	ids := make([]uuid.UUID, 10)
	for i := range ids {
		path := fmt.Sprintf("/items/%d?q=<b>&ok=1", i)
		ids[i] = p.insertPair(
			t,
			domain.ProxyRequest{
				Method: http.MethodGet,
				Host:   "api.example.com",
				Path:   path,
				Raw:    []byte(fmt.Sprintf("GET %s HTTP/1.1\r\nHost: api.example.com\r\n\r\n", path)),
			},
			domain.ProxyResponse{
				Status:      fmt.Sprintf("%d OK", 200+i),
				StatusCode:  200 + i,
				ContentType: "text/html",
				Length:      "10",
				Raw:         []byte(fmt.Sprintf("HTTP/1.1 %d OK\r\n\r\n<b>&%d</b>", 200+i, i)),
			},
		)
	}
	if err := p.repo.UpdateNote(ids[0], "note with <b>&</b>"); err != nil {
		t.Fatal(err)
	}
	if err := p.repo.UpdateMetadata(map[string]any{"tag": "first", "has_note": true}, ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := p.repo.SetHighlight(domain.Selection{IDs: []uuid.UUID{ids[0]}}, 3); err != nil {
		t.Fatal(err)
	}

	t.Run("should match GET /traffic/{id} identically for single pair with raw true and raw false", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			getQuery string
			postBody string
		}{
			{
				name:     "default raw true",
				getQuery: "",
				postBody: fmt.Sprintf(`{"ids":[%q]}`, ids[0]),
			},
			{
				name:     "explicit raw true",
				getQuery: "?raw=true",
				postBody: fmt.Sprintf(`{"ids":[%q],"raw":true}`, ids[0]),
			},
			{
				name:     "raw false",
				getQuery: "?raw=false",
				postBody: fmt.Sprintf(`{"ids":[%q],"raw":false}`, ids[0]),
			},
		} {
			t.Run("should match GET parity for "+tc.name, func(t *testing.T) {
				getResp := httptest.NewRecorder()
				p.server.ServeHTTP(getResp, httptest.NewRequest(http.MethodGet, "/traffic/"+ids[0].String()+tc.getQuery, nil))
				if getResp.Code != http.StatusOK {
					t.Fatalf("\nwanted:\n200 from GET /traffic/{id}\ngot:\n%d %s", getResp.Code, getResp.Body.String())
				}

				postResp := requestControlAPI(p.server, http.MethodPost, "/traffic/read", tc.postBody)
				if postResp.Code != http.StatusOK {
					t.Fatalf("\nwanted:\n200 from POST /traffic/read\ngot:\n%d %s", postResp.Code, postResp.Body.String())
				}

				var envelope struct {
					Items   []json.RawMessage `json:"items"`
					Missing []uuid.UUID       `json:"missing"`
				}
				if err := json.Unmarshal(postResp.Body.Bytes(), &envelope); err != nil {
					t.Fatalf("\nwanted:\nvalid JSON\ngot:\n%v (%s)", err, postResp.Body.String())
				}
				if len(envelope.Items) != 1 || len(envelope.Missing) != 0 {
					t.Fatalf("\nwanted:\n1 item and 0 missing\ngot:\n%d items, %d missing (%s)", len(envelope.Items), len(envelope.Missing), postResp.Body.String())
				}
				wantItem := bytes.TrimSpace(getResp.Body.Bytes())
				if !bytes.Equal(envelope.Items[0], wantItem) {
					t.Fatalf("\nwanted:\n%s\ngot:\n%s", wantItem, envelope.Items[0])
				}
			})
		}
	})

	t.Run("should return batch reads in request order and report missing ids without error", func(t *testing.T) {
		missing1 := uuid.New()
		missing2 := uuid.New()
		reqIDs := []uuid.UUID{ids[5], missing1, ids[1], ids[9], missing2}
		payload, err := json.Marshal(map[string]any{"ids": reqIDs})
		if err != nil {
			t.Fatal(err)
		}

		resp, body := requestJSON[trafficReadResult](t, p.server, http.MethodPost, "/traffic/read", string(payload))
		if resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		gotFound := make([]uuid.UUID, len(body.Items))
		for i, item := range body.Items {
			gotFound[i] = item.ID
		}
		wantFound := []uuid.UUID{ids[5], ids[1], ids[9]}
		if !slices.Equal(gotFound, wantFound) {
			t.Fatalf("\nwanted:\nfound %v\ngot:\n%v", wantFound, gotFound)
		}
		wantMissing := []uuid.UUID{missing1, missing2}
		if !slices.Equal(body.Missing, wantMissing) {
			t.Fatalf("\nwanted:\nmissing %v\ngot:\n%v", wantMissing, body.Missing)
		}
	})

	t.Run("should return empty items array when all requested ids are missing", func(t *testing.T) {
		missingID := uuid.New()
		resp := requestControlAPI(p.server, http.MethodPost, "/traffic/read", fmt.Sprintf(`{"ids":[%q]}`, missingID))
		want := fmt.Sprintf("{\"items\":[],\"missing\":[%q]}\n", missingID)
		assertControlAPIResponse(t, resp, http.StatusOK, want)
	})

	t.Run("should deduplicate repeated ids in first-seen order", func(t *testing.T) {
		missingID := uuid.New()
		payload, err := json.Marshal(map[string]any{
			"ids": []uuid.UUID{ids[2], missingID, ids[0], ids[2], missingID},
			"raw": false,
		})
		if err != nil {
			t.Fatal(err)
		}
		resp, body := requestJSON[trafficReadResult](t, p.server, http.MethodPost, "/traffic/read", string(payload))
		if resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if len(body.Items) != 2 || body.Items[0].ID != ids[2] || body.Items[1].ID != ids[0] {
			t.Fatalf("\nwanted:\n[%s, %s]\ngot:\n%+v", ids[2], ids[0], body.Items)
		}
		if body.Items[0].Request.Raw != nil || body.Items[0].Response.Raw != nil {
			t.Fatalf("\nwanted:\nraw omitted\ngot:\nreq=%v resp=%v", body.Items[0].Request.Raw, body.Items[0].Response.Raw)
		}
		if !slices.Equal(body.Missing, []uuid.UUID{missingID}) {
			t.Fatalf("\nwanted:\nmissing [%s]\ngot:\n%v", missingID, body.Missing)
		}
	})

	t.Run("should accept exactly the maximum batch size", func(t *testing.T) {
		batch := make([]uuid.UUID, maxTrafficReadIDs)
		for i := range batch {
			batch[i] = uuid.New()
		}
		batch[0] = ids[0]
		payload, err := json.Marshal(map[string]any{"ids": batch, "raw": false})
		if err != nil {
			t.Fatal(err)
		}
		resp, body := requestJSON[trafficReadResult](t, p.server, http.MethodPost, "/traffic/read", string(payload))
		if resp.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", resp.Code, resp.Body.String())
		}
		if len(body.Items) != 1 || body.Items[0].ID != ids[0] || len(body.Missing) != maxTrafficReadIDs-1 {
			t.Fatalf("\nwanted:\n1 item and %d missing\ngot:\n%d items and %d missing", maxTrafficReadIDs-1, len(body.Items), len(body.Missing))
		}
	})

	t.Run("should reject invalid requests with bad_request", func(t *testing.T) {
		tooMany := make([]uuid.UUID, maxTrafficReadIDs+1)
		for i := range tooMany {
			tooMany[i] = ids[0] // duplicates still count toward the cap
		}
		tooManyBody, err := json.Marshal(map[string]any{"ids": tooMany})
		if err != nil {
			t.Fatal(err)
		}
		cases := []struct {
			name string
			body string
		}{
			{"empty body", ""},
			{"malformed json", `{"ids":[`},
			{"unknown field", fmt.Sprintf(`{"ids":[%q],"extra":true}`, ids[0])},
			{"trailing json", fmt.Sprintf(`{"ids":[%q]} {}`, ids[0])},
			{"missing ids", `{}`},
			{"null ids", `{"ids":null}`},
			{"empty ids", `{"ids":[]}`},
			{"over batch cap", string(tooManyBody)},
			{"invalid uuid", `{"ids":["not-a-uuid"]}`},
			{"null element in ids", `{"ids":[null]}`},
			{"non-string element in ids", `{"ids":[123]}`},
			{"non-boolean raw", fmt.Sprintf(`{"ids":[%q],"raw":"false"}`, ids[0])},
		}
		for _, tc := range cases {
			t.Run("should reject "+tc.name, func(t *testing.T) {
				resp := requestControlAPI(p.server, http.MethodPost, "/traffic/read", tc.body)
				var errBody controlRefusalBody
				_ = json.Unmarshal(resp.Body.Bytes(), &errBody)
				if resp.Code != http.StatusBadRequest || errBody.Error != "bad_request" || errBody.Message == "" {
					t.Fatalf("\nwanted:\n400 bad_request with message\ngot:\n%d %s", resp.Code, resp.Body.String())
				}
			})
		}
	})

	t.Run("should return not_found when no project is open and internal_server_error on repository failure", func(t *testing.T) {
		nilRepoServer := newTestServer(&marasi.Proxy{}, func() {})
		resp := requestControlAPI(nilRepoServer, http.MethodPost, "/traffic/read", fmt.Sprintf(`{"ids":[%q]}`, ids[0]))
		assertControlAPIResponse(t, resp, http.StatusNotFound, "{\"error\":\"not_found\"}\n")

		failServer := newTestServer(&marasi.Proxy{TrafficRepo: &failingTrafficReadRepo{err: errors.New("boom")}}, func() {})
		failResp := requestControlAPI(failServer, http.MethodPost, "/traffic/read", fmt.Sprintf(`{"ids":[%q]}`, ids[0]))
		assertControlAPIResponse(t, failResp, http.StatusInternalServerError, "{\"error\":\"internal_server_error\"}\n")
	})

	t.Run("should keep GET /traffic/{id} working unchanged", func(t *testing.T) {
		missingResp := httptest.NewRecorder()
		p.server.ServeHTTP(missingResp, httptest.NewRequest(http.MethodGet, "/traffic/"+uuid.NewString(), nil))
		assertControlAPIResponse(t, missingResp, http.StatusNotFound, "{\"error\":\"not_found\"}\n")

		badIDResp := httptest.NewRecorder()
		p.server.ServeHTTP(badIDResp, httptest.NewRequest(http.MethodGet, "/traffic/not-a-uuid", nil))
		assertControlAPIResponse(t, badIDResp, http.StatusBadRequest, "{\"error\":\"bad_request\"}\n")

		readPathGet := httptest.NewRecorder()
		p.server.ServeHTTP(readPathGet, httptest.NewRequest(http.MethodGet, "/traffic/read", nil))
		assertControlAPIResponse(t, readPathGet, http.StatusBadRequest, "{\"error\":\"bad_request\"}\n")
	})
}

func TestTrafficReadCORSPreflight(t *testing.T) {
	t.Parallel()

	p := setupTrafficListProject(t)
	ids := make([]uuid.UUID, 10)
	for i := range ids {
		ids[i] = p.insertPair(
			t,
			domain.ProxyRequest{
				Method: http.MethodGet,
				Host:   "api.example.com",
				Path:   fmt.Sprintf("/cors/%d", i),
				Raw:    []byte(fmt.Sprintf("GET /cors/%d HTTP/1.1\r\nHost: api.example.com\r\n\r\n", i)),
			},
			domain.ProxyResponse{
				Status:      "200 OK",
				StatusCode:  http.StatusOK,
				ContentType: "application/json",
				Length:      "2",
				Raw:         []byte("HTTP/1.1 200 OK\r\n\r\n{}"),
			},
		)
	}

	var optionsCount atomic.Int32
	origin := "http://wails.localhost"
	_, token, address := startTestControlAddress(t, p.server)
	baseURL := "http://" + address

	// Simulate a browser's per-URL CORS preflight cache (keyed by exact URL).
	preflightCache := map[string]bool{}
	browserFetch := func(method, path string, body string) *http.Response {
		t.Helper()
		fullURL := baseURL + path
		if !preflightCache[fullURL] {
			preflight, err := http.NewRequest(http.MethodOptions, fullURL, nil)
			if err != nil {
				t.Fatal(err)
			}
			preflight.Header.Set("Origin", origin)
			preflight.Header.Set("Access-Control-Request-Method", method)
			preflight.Header.Set("Access-Control-Request-Headers", "Authorization, Content-Type")
			resp, err := http.DefaultClient.Do(preflight)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			optionsCount.Add(1)
			if resp.StatusCode != http.StatusNoContent {
				t.Fatalf("\nwanted:\n204 preflight for %s\ngot:\n%d", path, resp.StatusCode)
			}
			if got := resp.Header.Get("Access-Control-Allow-Origin"); got != origin {
				t.Fatalf("\nwanted:\nAccess-Control-Allow-Origin %q\ngot:\n%q", origin, got)
			}
			if got := resp.Header.Get("Access-Control-Max-Age"); got != controlPreflightMaxAge {
				t.Fatalf("\nwanted:\nAccess-Control-Max-Age %q\ngot:\n%q", controlPreflightMaxAge, got)
			}
			if got := resp.Header.Get("Access-Control-Allow-Methods"); !strings.Contains(got, method) {
				t.Fatalf("\nwanted:\nAccess-Control-Allow-Methods containing %s\ngot:\n%q", method, got)
			}
			if got := resp.Header.Get("Access-Control-Allow-Headers"); !strings.Contains(got, "Authorization") || !strings.Contains(got, "Content-Type") {
				t.Fatalf("\nwanted:\nAccess-Control-Allow-Headers containing Authorization and Content-Type\ngot:\n%q", got)
			}
			preflightCache[fullURL] = true
		}

		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, fullURL, reader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Origin", origin)
		req.Header.Set("Authorization", "Bearer "+token)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	t.Run("should reuse one cached OPTIONS preflight across 10 distinct pair reads", func(t *testing.T) {
		for _, id := range ids {
			resp := browserFetch(http.MethodPost, "/traffic/read", fmt.Sprintf(`{"ids":[%q]}`, id))
			raw, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("\nwanted:\n200\ngot:\n%d %s", resp.StatusCode, raw)
			}
			if got := resp.Header.Get("Access-Control-Allow-Origin"); got != origin {
				t.Fatalf("\nwanted:\nAccess-Control-Allow-Origin %q\ngot:\n%q", origin, got)
			}
			var decoded trafficReadResult
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			if len(decoded.Items) != 1 || decoded.Items[0].ID != id || len(decoded.Missing) != 0 {
				t.Fatalf("\nwanted:\nitem %s with no missing\ngot:\n%+v", id, decoded)
			}
		}
		if got := optionsCount.Load(); got != 1 {
			t.Fatalf("\nwanted:\n1 OPTIONS preflight for 10 distinct pair reads\ngot:\n%d", got)
		}
	})
}

func TestMCPTrafficRead(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	first := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/v1/a", 200)
	second := seedTrafficPair(t, lifecycle, "POST", "api.example.com", "/v1/b", 201)
	missing := uuid.New()
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken

	t.Run("should mark traffic_read as read-only and keep its input fields in step with the route", func(t *testing.T) {
		if !client.tools["traffic_read"].published.Annotations.ReadOnlyHint {
			t.Fatal("\nwanted:\ntraffic_read marked read-only\ngot:\nnot marked")
		}
		tool, route := jsonFields(reflect.TypeFor[trafficReadInput]()), jsonFields(reflect.TypeFor[trafficReadBody]())
		tool = slices.DeleteFunc(tool, func(name string) bool { return name == "project_token" })
		if !slices.Equal(tool, route) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", route, tool)
		}
	})

	t.Run("should read pairs in order with optional raw omission and report missing ids", func(t *testing.T) {
		got := mcpCall[trafficReadResult](t, client, "traffic_read", map[string]any{
			"ids":           []uuid.UUID{second, missing, first},
			"project_token": token,
		})
		if len(got.Items) != 2 || got.Items[0].ID != second || got.Items[1].ID != first {
			t.Fatalf("\nwanted:\n[%s, %s]\ngot:\n%+v", second, first, got.Items)
		}
		if len(got.Items[0].Request.Raw) == 0 || !slices.Equal(got.Missing, []uuid.UUID{missing}) {
			t.Fatalf("\nwanted:\nraw present and missing [%s]\ngot:\n%+v", missing, got)
		}

		bare := mcpCall[trafficReadResult](t, client, "traffic_read", map[string]any{
			"ids": []uuid.UUID{first},
			"raw": false,
		})
		if len(bare.Items) != 1 || bare.Items[0].Request.Raw != nil || bare.Items[0].Response.Raw != nil {
			t.Fatalf("\nwanted:\n1 item with raw omitted\ngot:\n%+v", bare)
		}
	})

	t.Run("should pass on bad_request and project_changed refusals", func(t *testing.T) {
		client.refuse(t, "traffic_read", map[string]any{"ids": []uuid.UUID{}}, "bad_request")
		client.refuse(t, "traffic_read", map[string]any{"ids": []uuid.UUID{first}, "project_token": "stale.0"}, "project_changed")
	})
}
