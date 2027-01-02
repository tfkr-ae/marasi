package service

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestMCPTrafficTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	first := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/v1/users?a=1&b=<2>", 200)
	second := seedTrafficPair(t, lifecycle, "POST", "api.example.com", "/v1/orders", 201)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken

	t.Run("should list pairs that match a query", func(t *testing.T) {
		page := mcpCall[trafficPage](t, client, "traffic_list", map[string]any{"q": `method = "POST"`, "project_token": token})
		if len(page.Items) != 1 || page.Items[0].ID != second {
			t.Fatalf("\nwanted:\nonly %s\ngot:\n%v", second, page.Items)
		}
	})

	t.Run("should send limit, cursor and every exclude to the route", func(t *testing.T) {
		page := mcpCall[trafficPage](t, client, "traffic_list", map[string]any{"limit": 1})
		if len(page.Items) != 1 || page.NextCursor == nil {
			t.Fatalf("\nwanted:\n1 pair and a next cursor\ngot:\n%v", page)
		}
		next := mcpCall[trafficPage](t, client, "traffic_list", map[string]any{"limit": 1, "cursor": *page.NextCursor, "as_of": page.AsOf})
		if len(next.Items) != 1 || next.Items[0].ID != first {
			t.Fatalf("\nwanted:\n%s\ngot:\n%v", first, next.Items)
		}
		excluded := mcpCall[trafficPage](t, client, "traffic_list", map[string]any{"exclude": []string{"image/*", "application/json"}})
		if len(excluded.Items) != 0 {
			t.Fatalf("\nwanted:\nno pairs\ngot:\n%v", excluded.Items)
		}
	})

	t.Run("should send every excluded source to the route", func(t *testing.T) {
		sources := []string{"armory", "launchpad", "rig"}
		for name, arguments := range map[string]map[string]any{
			"traffic_list": {"exclude_source": sources}, "traffic_count": {"exclude_source": sources}, "traffic_types": {"exclude_source": sources},
			"traffic_sitemap": {"exclude_source": sources}, "traffic_sitemap_levels": {"nodes": []string{""}, "source_exclusion": sources},
			"traffic_count_by_path": {"exclude_source": sources}, "traffic_count_by_field": {"field": "length", "exclude_source": sources},
		} {
			// Only a read that leaves out a source reports source.complete.
			if got := client.call(t, name, arguments); !strings.Contains(string(got), `"source":{"complete":true}`) {
				t.Errorf("%s\nwanted:\nsource.complete true\ngot:\n%s", name, got)
			}
		}
	})

	t.Run("should get a pair, and leave its raw messages out with raw false", func(t *testing.T) {
		pair := mcpCall[trafficDetail](t, client, "traffic_get", map[string]any{"id": first})
		if pair.ID != first || pair.Request.Path != "/v1/users?a=1&b=<2>" || len(pair.Request.Raw) == 0 {
			t.Fatalf("\nwanted:\n%s with its raw request\ngot:\n%v", first, pair)
		}
		bare := mcpCall[trafficDetail](t, client, "traffic_get", map[string]any{"id": first, "raw": false})
		if bare.Request.Raw != nil || bare.Response.Raw != nil {
			t.Fatalf("\nwanted:\nno raw messages\ngot:\n%v", bare)
		}
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		client.refuse(t, "traffic_list", map[string]any{"q": "host ="}, "invalid_query")
		client.refuse(t, "traffic_list", map[string]any{"limit": 501}, "bad_request")
		client.refuse(t, "traffic_get", map[string]any{"id": uuid.New()}, "not_found")
		client.refuse(t, "traffic_get", map[string]any{"id": first, "project_token": "stale.0"}, "project_changed")
	})
}

func TestMCPTrafficCountTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	first := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/v1/users?a=1", 200)
	seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/v1/users?a=2", 500)
	last := seedTrafficPair(t, lifecycle, "POST", "cdn.example.com", "/upload", 500)
	client := newMCPTestClient(t, server)

	t.Run("should count the pairs that match a query between two ids", func(t *testing.T) {
		for _, test := range []struct {
			arguments map[string]any
			want      int
		}{
			{nil, 3},
			{map[string]any{"q": "status_code >= 500"}, 2},
			{map[string]any{"after": first}, 2},
			{map[string]any{"as_of": first}, 1},
			{map[string]any{"exclude": []string{"image/*", "application/json"}}, 0},
		} {
			got := mcpCall[trafficCount](t, client, "traffic_count", test.arguments)
			if got.Count != test.want || got.Capped || got.MatchedIn != nil {
				t.Errorf("%v\nwanted:\n%d, with no matched_in\ngot:\n%+v", test.arguments, test.want, got)
			}
		}
	})

	t.Run("should count each matched_in group", func(t *testing.T) {
		got := mcpCall[trafficCount](t, client, "traffic_count", map[string]any{
			"q": `request_head:"cdn.example"`, "matched_in": []string{"request_head,request_body", "note"},
		})
		if len(got.MatchedIn) != 2 || got.MatchedIn[0].Count != 1 || got.MatchedIn[1].Count != 0 {
			t.Fatalf("\nwanted:\n1 in the request and 0 in notes\ngot:\n%+v", got)
		}
	})

	t.Run("should count per value of a field", func(t *testing.T) {
		got := mcpCall[trafficFieldCounts](t, client, "traffic_count_by_field", map[string]any{"field": "status_code"})
		if len(got.Items) != 2 || got.Items[0] != (trafficFieldCount{Value: "500", Count: 2}) || got.AsOf == nil || *got.AsOf != last {
			t.Fatalf("\nwanted:\n500 twice first, as of %s\ngot:\n%+v", last, got)
		}
	})

	t.Run("should count per origin and path without its query", func(t *testing.T) {
		got := mcpCall[trafficPathCounts](t, client, "traffic_count_by_path", map[string]any{"q": `method = "GET"`})
		if len(got.Items) != 1 || got.Items[0] != (trafficPathCount{Origin: "https://api.example.com", Path: "/v1/users", Count: 2}) {
			t.Fatalf("\nwanted:\n/v1/users twice\ngot:\n%+v", got)
		}
	})

	t.Run("should count per content type", func(t *testing.T) {
		got := mcpCall[contentTypeCounts](t, client, "traffic_types", nil)
		if len(got.Items) != 1 || got.Items[0] != (contentTypeCount{ContentType: "application/json", Count: 3}) {
			t.Fatalf("\nwanted:\napplication/json 3 times\ngot:\n%+v", got)
		}
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		client.refuse(t, "traffic_count", map[string]any{"q": "host ="}, "invalid_query")
		client.refuse(t, "traffic_count", map[string]any{"q": `note:"abc"`, "matched_in": []string{"cookie"}}, "invalid_matched_in")
		client.refuse(t, "traffic_count_by_field", nil, "invalid_arguments")
		client.refuse(t, "traffic_count_by_field", map[string]any{"field": "host"}, "invalid_arguments")
		client.refuse(t, "traffic_count_by_path", map[string]any{"q": "host ="}, "invalid_query")
		for name, arguments := range map[string]map[string]any{
			"traffic_count": {}, "traffic_count_by_field": {"field": "length"}, "traffic_count_by_path": {}, "traffic_types": {},
		} {
			arguments["project_token"] = "stale.0"
			client.refuse(t, name, arguments, "project_changed")
		}
	})
}

func TestMCPTrafficSitemapTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	first := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/users/42", 200)
	seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/users/43", 500)
	last := seedTrafficPair(t, lifecycle, "GET", "cdn.example.com", "/app.js", 200)
	client := newMCPTestClient(t, server)
	const origin = "https://api.example.com"

	t.Run("should list the origins, then a node's children", func(t *testing.T) {
		origins := mcpCall[sitemapPage](t, client, "traffic_sitemap", map[string]any{"limit": 1})
		if len(origins.Items) != 1 || origins.Items[0].Name != origin || origins.Items[0].Errors != 1 || origins.NextCursor == nil {
			t.Fatalf("\nwanted:\n%s with 1 error, and a next cursor\ngot:\n%+v", origin, origins)
		}
		rest := mcpCall[sitemapPage](t, client, "traffic_sitemap", map[string]any{"cursor": origins.NextCursor})
		if len(rest.Items) != 1 || rest.Items[0].Name != "https://cdn.example.com" {
			t.Fatalf("\nwanted:\nthe other origin\ngot:\n%+v", rest)
		}
		children := mcpCall[sitemapPage](t, client, "traffic_sitemap", map[string]any{"node": origin + "/users"})
		if len(children.Items) != 1 || children.Items[0].Name != origin+"/users/{int}" || children.Items[0].Pairs != 2 {
			t.Fatalf("\nwanted:\n{int} with 2 pairs\ngot:\n%+v", children)
		}
	})

	t.Run("should count only the matching pairs up to as_of, for an empty query too", func(t *testing.T) {
		for query, want := range map[string]int64{"": 1, "status_code >= 200": 1} {
			got := mcpCall[sitemapPage](t, client, "traffic_sitemap", map[string]any{"q": query, "as_of": first})
			if len(got.Items) != 1 || got.Items[0].Pairs != want {
				t.Errorf("%q\nwanted:\n1 origin with %d pair\ngot:\n%+v", query, want, got)
			}
		}
	})

	t.Run("should read several levels in one read-only call", func(t *testing.T) {
		got := mcpCall[sitemapLevelsPage](t, client, "traffic_sitemap_levels", map[string]any{
			"nodes": []string{"", origin, "https://nowhere.test"}, "scope": "all",
			"selection": map[string]any{"query": "status_code >= 500", "as_of": last},
		})
		if len(got.Levels) != 3 || len(got.Levels[0].Items) != 2 || got.Levels[1].Items[0].Pairs != 2 || !got.Levels[2].Missing {
			t.Fatalf("\nwanted:\n2 origins, users with 2 pairs, and a missing node\ngot:\n%+v", got)
		}
		if matching := got.Levels[1].Items[0].Matching; matching == nil || *matching != 1 {
			t.Fatalf("\nwanted:\n1 matching pair\ngot:\n%+v", got.Levels[1].Items[0])
		}
		if !client.tools["traffic_sitemap_levels"].published.Annotations.ReadOnlyHint {
			t.Fatal("\nwanted:\ntraffic_sitemap_levels marked read-only\ngot:\nnot marked")
		}
	})

	t.Run("should page a level from its cursor, with no selection", func(t *testing.T) {
		page := mcpCall[sitemapLevelsPage](t, client, "traffic_sitemap_levels", map[string]any{"nodes": []string{""}, "limit": 1})
		next := mcpCall[sitemapLevelsPage](t, client, "traffic_sitemap_levels", map[string]any{
			"nodes": []string{""}, "limit": 1, "cursors": map[string]any{"": page.Levels[0].NextCursor},
		})
		if len(next.Levels[0].Items) != 1 || next.Levels[0].Items[0].Name != "https://cdn.example.com" || next.Levels[0].Items[0].Matching != nil {
			t.Fatalf("\nwanted:\nthe other origin, with no matching count\ngot:\n%+v", next)
		}
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		client.refuse(t, "traffic_sitemap", map[string]any{"node": "https://nowhere.test"}, "not_found")
		client.refuse(t, "traffic_sitemap", map[string]any{"q": ""}, "bad_request")
		client.refuse(t, "traffic_sitemap", map[string]any{"project_token": "stale.0"}, "project_changed")
		client.refuse(t, "traffic_sitemap_levels", map[string]any{"nodes": []string{}}, "bad_request")
		client.refuse(t, "traffic_sitemap_levels", map[string]any{"nodes": []string{""}, "scope": "matching"}, "bad_request")
		client.refuse(t, "traffic_sitemap_levels", map[string]any{"nodes": []string{""}, "scope": "some"}, "invalid_arguments")
		client.refuse(t, "traffic_sitemap_levels", map[string]any{"nodes": []string{""}, "project_token": "stale.0"}, "project_changed")
	})
}

func TestMCPTrafficValidateTool(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)

	t.Run("should return an empty object for a valid query", func(t *testing.T) {
		for _, arguments := range []map[string]any{
			nil,
			{"q": "status_code >= 500", "exclude": []string{"image/*"}, "order_by": "length desc"},
			{"q": `direction = "client" AND opcode = "text"`, "scope": "websocket_message"},
			{"q": `direction = "response" AND framing = "grpc"`, "scope": "stream_message"},
		} {
			if got := client.call(t, "traffic_validate", arguments); string(got) != "{}" {
				t.Errorf("%v\nwanted:\n{}\ngot:\n%s", arguments, got)
			}
		}
	})

	t.Run("should refuse an invalid query, sort, scope or combination", func(t *testing.T) {
		client.refuse(t, "traffic_validate", map[string]any{"q": "host ="}, "invalid_query")
		client.refuse(t, "traffic_validate", map[string]any{"order_by": "nothing"}, "invalid_query")
		client.refuse(t, "traffic_validate", map[string]any{"scope": "stream_message", "order_by": "length"}, "bad_request")
		client.refuse(t, "traffic_validate", map[string]any{"scope": "rigs"}, "invalid_arguments")
	})
}

func TestMCPTrafficMetadataTools(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	pair := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/", 200)
	client := newMCPTestClient(t, server)
	token := mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken

	t.Run("should replace the metadata, whose keys can be those of other inputs", func(t *testing.T) {
		if got := mcpCall[trafficMetadata](t, client, "traffic_metadata_get", map[string]any{"id": pair}); got["seeded"] != true {
			t.Fatalf("\nwanted:\nthe seeded metadata\ngot:\n%v", got)
		}
		const want = `{"id":"mine","project_token":"mine","triage":{"state":"seen","tags":[]},"empty":null}`
		updated := client.call(t, "traffic_metadata_update", map[string]any{"id": pair, "metadata": json.RawMessage(want), "project_token": token})
		read := client.call(t, "traffic_metadata_get", map[string]any{"id": pair})
		if !sameJSON(t, updated, []byte(want)) || !sameJSON(t, read, []byte(want)) {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s\nthen:\n%s", want, updated, read)
		}
	})

	t.Run("should answer an empty object when the metadata is emptied", func(t *testing.T) {
		client.call(t, "traffic_metadata_update", map[string]any{"id": pair, "metadata": map[string]any{}, "project_token": token})
		if got := client.call(t, "traffic_metadata_get", map[string]any{"id": pair}); string(got) != "{}" {
			t.Fatalf("\nwanted:\n{}\ngot:\n%s", got)
		}
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		metadata := map[string]any{}
		client.refuse(t, "traffic_metadata_get", map[string]any{"id": uuid.New()}, "not_found")
		client.refuse(t, "traffic_metadata_get", map[string]any{"id": pair, "project_token": "stale.0"}, "project_changed")
		client.refuse(t, "traffic_metadata_update", map[string]any{"id": uuid.New(), "metadata": metadata, "project_token": token}, "not_found")
		client.refuse(t, "traffic_metadata_update", map[string]any{"id": pair, "metadata": nil, "project_token": token}, "invalid_arguments")
		client.refuse(t, "traffic_metadata_update", map[string]any{"id": pair, "project_token": token}, "invalid_arguments")
		client.refuse(t, "traffic_metadata_update", map[string]any{"id": pair, "metadata": metadata}, "invalid_arguments")
		client.refuse(t, "traffic_metadata_update", map[string]any{"id": pair, "metadata": metadata, "project_token": "stale.0"}, "project_changed")
	})
}

func TestMCPTrafficRequestTool(t *testing.T) {
	t.Parallel()

	f := newStreamCheckpointFixture(t)
	f.addEchoSchema(t)
	client, _ := connectMCPTo(t, f.control)
	frame := grpcFrame([]byte("\x0a\x03a@b"))
	response := <-f.call(t, bytes.NewReader(frame), int64(len(frame)))
	if response == nil {
		t.Fatal("\nwanted:\na response\ngot:\nnone")
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	pair := f.pairOf(t)
	f.joined(t, pair.String(), "") // waits for the request direction to end

	t.Run("should join a gRPC call's messages into its raw request", func(t *testing.T) {
		got := mcpCall[joinedRequest](t, client, "traffic_request", map[string]any{"id": pair})
		if got.ID != pair || !got.Streamed || got.Messages != 1 || got.Framing != "" || !bytes.HasSuffix(got.Raw, frame) {
			t.Fatalf("\nwanted:\n1 message in its envelope and no framing\ngot:\n%+v", got)
		}
	})

	t.Run("should write the messages in the form asked for, with the framing to launch with", func(t *testing.T) {
		for form, want := range map[string]string{"named": "--- message named ---\nname: \"a@b\"\n", "protoscope": "--- message ---\n1:LEN {\"a@b\"}\n"} {
			got := mcpCall[joinedRequest](t, client, "traffic_request", map[string]any{"id": pair, "form": form})
			if got.Framing != "grpc" || !strings.HasSuffix(string(got.Raw), want) {
				t.Errorf("%s\nwanted:\n%q with framing grpc\ngot:\n%q %q", form, want, got.Raw, got.Framing)
			}
		}
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		client.refuse(t, "traffic_request", map[string]any{"id": uuid.New()}, "not_found")
		client.refuse(t, "traffic_request", map[string]any{"id": pair, "form": "typed"}, "invalid_arguments")
		client.refuse(t, "traffic_request", map[string]any{"id": pair, "project_token": "stale.0"}, "project_changed")
	})
}

func TestMCPTrafficResponseJoinedTool(t *testing.T) {
	t.Parallel()

	server, lifecycle, _, _ := newProjectOpenServer(t)
	proxy := lifecycle.proxy
	const head = "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n"
	stream := func(ending string) uuid.UUID {
		t.Helper()
		id := uuid.Must(uuid.NewV7())
		if err := proxy.TrafficRepo.InsertRequest(&domain.ProxyRequest{
			ID: id, Scheme: "https", Method: "GET", Host: "sse.example", Path: "/events",
			Raw: []byte("GET /events HTTP/1.1\r\nHost: sse.example\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		if err := proxy.StreamRepo.RecordStreamedPair(&domain.StreamedPairRecord{PairID: id, State: domain.StreamedState{
			Response: &domain.StreamedDirectionState{Framing: "sse", Ending: ending},
		}}); err != nil {
			t.Fatal(err)
		}
		if err := proxy.TrafficRepo.InsertResponse(&domain.ProxyResponse{
			ID: id, Status: "200 OK", StatusCode: 200, ContentType: "text/event-stream",
			Raw: []byte(head), Metadata: map[string]any{}, RespondedAt: time.Now(),
		}); err != nil {
			t.Fatal(err)
		}
		for _, payload := range []string{"data: one\n\n", "data: two\n\n"} {
			if err := proxy.StreamRepo.InsertStreamMessage(&domain.StreamMessage{
				ID: uuid.Must(uuid.NewV7()), PairID: id, Direction: domain.StreamDirectionResponse, Framing: "sse",
				Payload: []byte(payload), CreatedAt: time.Now(), Metadata: map[string]any{},
			}); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	ended, open := stream("complete"), stream("")
	plain := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/", 200)
	client := newMCPTestClient(t, server)
	const want = head + "data: one\n\ndata: two\n\n"

	t.Run("should return the response head and its events as a file", func(t *testing.T) {
		got := mcpCall[fileContent](t, client, "traffic_response_joined", map[string]any{"id": ended})
		if string(got.Content) != want || got.Encoding != "base64" || got.SizeBytes != int64(len(want)) || got.Filename == "" || got.MimeType != "application/octet-stream" {
			t.Fatalf("\nwanted:\n%q in base64\ngot:\n%+v", want, got)
		}
	})

	t.Run("should save the file to a path instead", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "events.txt")
		got := mcpCall[fileContent](t, client, "traffic_response_joined", map[string]any{"id": ended, "save_to": path})
		saved, err := os.ReadFile(path)
		if err != nil || string(saved) != want || got.Path != path || got.Content != nil {
			t.Fatalf("\nwanted:\n%q in %s\ngot:\n%q %v\n%+v", want, path, saved, err, got)
		}
		client.refuse(t, "traffic_response_joined", map[string]any{"id": ended, "save_to": path}, "path_already_exists")
	})

	t.Run("should pass on the control API's refusals", func(t *testing.T) {
		client.refuse(t, "traffic_response_joined", map[string]any{"id": open}, "stream_response_open")
		client.refuse(t, "traffic_response_joined", map[string]any{"id": plain}, "response_not_sse")
		client.refuse(t, "traffic_response_joined", map[string]any{"id": uuid.New()}, "not_found")
		client.refuse(t, "traffic_response_joined", map[string]any{"id": ended, "project_token": "stale.0"}, "project_changed")
	})
}
