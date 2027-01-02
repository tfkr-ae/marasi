package db

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

func TestRepository_WriteCaptureBatch(t *testing.T) {
	openRepo := func(t *testing.T) *Repository {
		t.Helper()
		conn, err := New(filepath.Join(t.TempDir(), "batch.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("opening test db: %v", err)
		}
		repo := NewProxyRepo(conn)
		t.Cleanup(func() { repo.Close() })
		return repo
	}

	t.Run("should coalesce requests, responses, sitemap counts, status counts, and search index", func(t *testing.T) {
		repo := openRepo(t)
		now := time.Now().UTC()
		id1 := uuid.Must(uuid.NewV7())
		id2 := uuid.Must(uuid.NewV7())

		items := []any{
			&domain.ProxyRequest{
				ID: id1, Scheme: "https", Method: "GET", Host: "api.example.com", Path: "/users/1",
				Raw: []byte("GET /users/1 HTTP/1.1\r\nHost: api.example.com\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: now,
			},
			&domain.ProxyRequest{
				ID: id2, Scheme: "https", Method: "GET", Host: "api.example.com", Path: "/users/2",
				Raw: []byte("GET /users/2 HTTP/1.1\r\nHost: api.example.com\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: now.Add(time.Millisecond),
			},
			&domain.ProxyResponse{
				ID: id1, Status: "200 OK", StatusCode: 200, ContentType: "application/json", Length: "11",
				Raw: []byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n{\"ok\":true}"), Metadata: map[string]any{}, RespondedAt: now.Add(2 * time.Millisecond),
			},
			&domain.ProxyResponse{
				ID: id2, Status: "502 Bad Gateway", StatusCode: 502, ContentType: "text/plain", Length: "4",
				Raw: []byte("HTTP/1.1 502 Bad Gateway\r\nContent-Type: text/plain\r\n\r\nfail"), Metadata: map[string]any{}, RespondedAt: now.Add(3 * time.Millisecond),
			},
		}

		dropped, err := repo.WriteCaptureBatch(items)
		if err != nil {
			t.Fatalf("WriteCaptureBatch: %v", err)
		}
		if len(dropped) != 0 {
			t.Fatalf("\nwanted:\n0 dropped responses\ngot:\n%v", dropped)
		}

		// Verify sitemap counts match (origin has 2 pairs, 1 error; empty content_type bucket was cancelled out).
		page, err := repo.ListSitemapChildren(context.Background(), domain.SitemapQuery{Node: "", Limit: 10})
		if err != nil {
			t.Fatalf("ListSitemapChildren: %v", err)
		}
		if len(page.Children) != 1 || page.Children[0].Pairs != 2 || page.Children[0].Errors != 1 {
			t.Fatalf("\nwanted:\n1 origin with 2 pairs and 1 error\ngot:\n%+v", page.Children)
		}
		var emptyBuckets int
		if err := repo.reader.Get(&emptyBuckets, `SELECT count(*) FROM sitemap_count WHERE content_type = ''`); err != nil {
			t.Fatalf("checking empty sitemap buckets: %v", err)
		}
		if emptyBuckets != 0 {
			t.Fatalf("\nwanted:\n0 transient empty content_type buckets\ngot:\n%d", emptyBuckets)
		}

		// Verify status_code_count has 200=1 and 502=1 (and -1=0).
		counts, err := repo.CountTrafficByField(domain.TrafficFieldCountQuery{Field: "status_code"})
		if err != nil {
			t.Fatalf("CountTrafficByField: %v", err)
		}
		gotCodes := map[string]int{}
		for _, c := range counts.Counts {
			gotCodes[c.Value] = c.Count
		}
		if gotCodes["200"] != 1 || gotCodes["502"] != 1 || gotCodes["-1"] != 0 {
			t.Fatalf("\nwanted:\n200=1, 502=1, -1=0\ngot:\n%v", gotCodes)
		}

		// Verify both pairs are indexed and searchable after flushing.
		searchPage, err := repo.ListTraffic(domain.TrafficQuery{Text: `"fail"`, Limit: 10})
		if err != nil {
			t.Fatalf("ListTraffic: %v", err)
		}
		if len(searchPage.Items) != 1 || searchPage.Items[0].ID != id2 {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%+v", id2, searchPage.Items)
		}
	})

	t.Run("should drop a response for a missing pair without aborting healthy items in the batch", func(t *testing.T) {
		repo := openRepo(t)
		now := time.Now().UTC()
		liveID := uuid.Must(uuid.NewV7())
		missingID := uuid.Must(uuid.NewV7())

		dropped, err := repo.WriteCaptureBatch([]any{
			&domain.ProxyRequest{
				ID: liveID, Scheme: "http", Method: "GET", Host: "example.test", Path: "/live",
				Raw: []byte("GET /live HTTP/1.1\r\nHost: example.test\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: now,
			},
			&domain.ProxyResponse{
				ID: missingID, Status: "200 OK", StatusCode: 200, ContentType: "text/plain", Length: "2",
				Raw: []byte("HTTP/1.1 200 OK\r\n\r\nok"), Metadata: map[string]any{}, RespondedAt: now,
			},
			&domain.ProxyResponse{
				ID: liveID, Status: "200 OK", StatusCode: 200, ContentType: "text/plain", Length: "2",
				Raw: []byte("HTTP/1.1 200 OK\r\n\r\nok"), Metadata: map[string]any{}, RespondedAt: now,
			},
		})
		if err != nil {
			t.Fatalf("WriteCaptureBatch: %v", err)
		}
		if len(dropped) != 1 || dropped[0] != missingID {
			t.Fatalf("\nwanted:\ndropped [%s]\ngot:\n%v", missingID, dropped)
		}
		row, err := repo.GetRequestResponseRow(liveID)
		if err != nil {
			t.Fatalf("GetRequestResponseRow: %v", err)
		}
		if row.Response.StatusCode != 200 {
			t.Fatalf("\nwanted:\nstatus 200\ngot:\n%d", row.Response.StatusCode)
		}
	})

	t.Run("should batch websocket and stream messages and index them", func(t *testing.T) {
		repo := openRepo(t)
		now := time.Now().UTC()
		pairID := uuid.Must(uuid.NewV7())
		wsConnID := uuid.Must(uuid.NewV7())

		if err := repo.InsertRequest(&domain.ProxyRequest{
			ID: pairID, Scheme: "https", Method: "GET", Host: "stream.test", Path: "/feed",
			Raw: []byte("GET /feed HTTP/1.1\r\nHost: stream.test\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: now,
		}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
		if err := repo.InsertConnection(&domain.WebSocketConnection{
			ID: wsConnID, RequestID: pairID, State: "open", Transport: "wss", Host: "stream.test", Path: "/feed", StartedAt: now,
		}); err != nil {
			t.Fatalf("InsertConnection: %v", err)
		}

		wsID := uuid.Must(uuid.NewV7())
		streamID := uuid.Must(uuid.NewV7())
		if _, err := repo.WriteCaptureBatch([]any{
			&domain.WebSocketMessage{
				ID: wsID, ConnectionID: wsConnID, RequestID: pairID, Direction: "server",
				Opcode: 1, FrameCount: 1, Payload: []byte("hello websocket batch"), CreatedAt: now, Metadata: map[string]any{},
			},
			&domain.StreamMessage{
				ID: streamID, PairID: pairID, Direction: domain.StreamDirectionResponse,
				Framing: "sse", Payload: []byte("data: hello stream batch\n\n"), CreatedAt: now, Metadata: map[string]any{},
			},
		}); err != nil {
			t.Fatalf("WriteCaptureBatch: %v", err)
		}

		wsPage, err := repo.QueryMessages(wsConnID, domain.WebSocketMessageQuery{Text: `"websocket batch"`, Limit: 10})
		if err != nil {
			t.Fatalf("QueryMessages: %v", err)
		}
		if len(wsPage.Items) != 1 || wsPage.Items[0].ID != wsID {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%+v", wsID, wsPage.Items)
		}
		streamPage, err := repo.QueryStreamMessages(pairID, domain.StreamMessageQuery{Text: `"stream batch"`, Limit: 10})
		if err != nil {
			t.Fatalf("QueryStreamMessages: %v", err)
		}
		if len(streamPage.Items) != 1 || streamPage.Items[0].ID != streamID {
			t.Fatalf("\nwanted:\n[%s]\ngot:\n%+v", streamID, streamPage.Items)
		}
	})
}
