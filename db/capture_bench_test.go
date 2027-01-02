package db

// BenchmarkCapturePair measures the writer's cost of capturing one pair: the
// proxy's InsertRequest then InsertResponse on a project that grows by one
// pair per iteration. The pairs have the shape of the proxied throughput
// check (rate.sh in the verify-marasi skill's evidence): a small GET with a
// short text/plain response, so the cost is the per-pair write overhead, not
// tokenising large bodies. ns/op is the mean per-pair capture time, and
// pairs/s its inverse. Run it at the size the throughput check reaches:
//
//	GOWORK=off go test -run '^$' -bench CapturePair -benchtime 50000x ./db/

import (
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"google.golang.org/protobuf/encoding/protowire"
)

func BenchmarkCapturePair(b *testing.B) {
	conn, err := New(filepath.Join(b.TempDir(), "capture.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		b.Fatalf("opening the project: %v", err)
	}
	repo := NewProxyRepo(conn)
	b.Cleanup(func() { repo.Close() })

	const host = "127.0.0.1:63258"
	b.ResetTimer()
	start := time.Now()
	for i := range b.N {
		id, err := uuid.NewV7()
		if err != nil {
			b.Fatal(err)
		}
		path := fmt.Sprintf("/c/%d", i)
		requestedAt := time.Now()
		req := &domain.ProxyRequest{
			ID:          id,
			Scheme:      "http",
			Method:      "GET",
			Host:        host,
			Path:        path,
			Raw:         fmt.Appendf(nil, "GET http://%s%s HTTP/1.1\r\nHost: %s\r\nAccept-Encoding: identity\r\n\r\n", host, path, host),
			Metadata:    map[string]any{},
			RequestedAt: requestedAt,
		}
		if err := repo.InsertRequest(req); err != nil {
			b.Fatal(err)
		}
		body := "default " + path
		resp := &domain.ProxyResponse{
			ID:          id,
			Status:      "200 OK",
			StatusCode:  200,
			ContentType: "text/plain",
			Length:      fmt.Sprint(len(body)),
			Raw: fmt.Appendf(nil, "HTTP/1.1 200 OK\r\nServer: BaseHTTP/0.6 Python/3.14.8\r\nDate: %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\n\r\n%s",
				requestedAt.UTC().Format(time.RFC1123), len(body), body),
			Metadata:    map[string]any{},
			RespondedAt: time.Now(),
		}
		if err := repo.InsertResponse(resp); err != nil {
			b.Fatal(err)
		}
	}
	// Index whatever capture left queued, so its cost counts too.
	if err := repo.flushIndexQueue(); err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(b.N)/time.Since(start).Seconds(), "pairs/s")
}

// BenchmarkCaptureWebSocketMessage measures the writer's throughput when
// capturing WebSocket messages (queuing into message_index_pending) both with
// and without the batched FTS5 index flush included.
//
//	GOWORK=off go test -run '^$' -bench CaptureWebSocketMessage -benchtime 20000x ./db/
func BenchmarkCaptureWebSocketMessage(b *testing.B) {
	for _, flush := range []bool{false, true} {
		name := "queue-only"
		if flush {
			name = "with-flush"
		}
		b.Run(name, func(b *testing.B) {
			conn, err := New(filepath.Join(b.TempDir(), "capture-ws.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				b.Fatalf("opening the project: %v", err)
			}
			repo := NewProxyRepo(conn)
			b.Cleanup(func() { repo.Close() })

			pairID := uuid.Must(uuid.NewV7())
			now := time.Now().UTC()
			if err := repo.InsertRequest(&domain.ProxyRequest{
				ID: pairID, Scheme: "wss", Method: "GET", Host: "127.0.0.1:63258", Path: "/ws",
				Raw: []byte("GET /ws HTTP/1.1\r\nHost: 127.0.0.1:63258\r\nUpgrade: websocket\r\n\r\n"), Metadata: map[string]any{}, RequestedAt: now,
			}); err != nil {
				b.Fatal(err)
			}
			if err := repo.InsertResponse(&domain.ProxyResponse{
				ID: pairID, Status: "101 Switching Protocols", StatusCode: 101, ContentType: "application/octet-stream",
				Raw: []byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\n\r\n"), Metadata: map[string]any{}, RespondedAt: now,
			}); err != nil {
				b.Fatal(err)
			}
			wsConnID := uuid.Must(uuid.NewV7())
			if err := repo.InsertConnection(&domain.WebSocketConnection{
				ID: wsConnID, RequestID: pairID, State: "open", Transport: "wss",
				Host: "127.0.0.1:63258", Path: "/ws", StartedAt: now,
			}); err != nil {
				b.Fatal(err)
			}

			b.ResetTimer()
			start := time.Now()
			for i := range b.N {
				id, err := uuid.NewV7()
				if err != nil {
					b.Fatal(err)
				}
				err = repo.InsertMessage(&domain.WebSocketMessage{
					ID:           id,
					ConnectionID: wsConnID,
					RequestID:    pairID,
					Direction:    "server",
					Opcode:       1,
					FrameCount:   1,
					Payload:      fmt.Appendf(nil, `{"type":"tick","seq":%d,"body":"captured frame %d"}`, i, i),
					CreatedAt:    time.Now().UTC(),
					Metadata:     map[string]any{},
				})
				if err != nil {
					b.Fatal(err)
				}
			}
			if flush {
				if err := repo.flushMessageIndexQueue(); err != nil {
					b.Fatal(err)
				}
			}
			elapsed := time.Since(start)
			b.StopTimer()
			b.ReportMetric(float64(b.N)/elapsed.Seconds(), "msgs/s")
		})
	}
}

// BenchmarkCaptureStreamMessage measures the writer's throughput when capturing
// protobuf gRPC and SSE stream messages (queuing into message_index_pending),
// both queue-only and with the batched FTS5 index flush included.
//
//	GOWORK=off go test -run '^$' -bench CaptureStreamMessage -benchtime 20000x ./db/
func BenchmarkCaptureStreamMessage(b *testing.B) {
	modes := []struct {
		name        string
		framing     string
		contentType string
		proto       bool
	}{
		{"proto", "grpc", "application/grpc", true},
		{"sse", "sse", "text/event-stream", false},
	}
	for _, mode := range modes {
		for _, flush := range []bool{false, true} {
			suffix := "queue-only"
			if flush {
				suffix = "with-flush"
			}
			b.Run(mode.name+"/"+suffix, func(b *testing.B) {
				conn, err := New(filepath.Join(b.TempDir(), "capture-stream.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
				if err != nil {
					b.Fatalf("opening the project: %v", err)
				}
				repo := NewProxyRepo(conn)
				b.Cleanup(func() { repo.Close() })

				pairID := uuid.Must(uuid.NewV7())
				now := time.Now().UTC()
				if err := repo.InsertRequest(&domain.ProxyRequest{
					ID: pairID, Scheme: "https", Method: "POST", Host: "127.0.0.1:63258", Path: "/stream",
					Raw: fmt.Appendf(nil, "POST /stream HTTP/1.1\r\nHost: 127.0.0.1:63258\r\nContent-Type: %s\r\n\r\n", mode.contentType), Metadata: map[string]any{}, RequestedAt: now,
				}); err != nil {
					b.Fatal(err)
				}
				if err := repo.InsertResponse(&domain.ProxyResponse{
					ID: pairID, Status: "200 OK", StatusCode: 200, ContentType: mode.contentType,
					Raw: fmt.Appendf(nil, "HTTP/1.1 200 OK\r\nContent-Type: %s\r\n\r\n", mode.contentType), Metadata: map[string]any{}, RespondedAt: now,
				}); err != nil {
					b.Fatal(err)
				}
				zero := uint8(0)
				b.ResetTimer()
				start := time.Now()
				for i := range b.N {
					id, err := uuid.NewV7()
					if err != nil {
						b.Fatal(err)
					}
					var payload []byte
					var flags *uint8
					if mode.proto {
						flags = &zero
						payload = protowire.AppendTag(payload, 1, protowire.BytesType)
						payload = protowire.AppendString(payload, "event")
						payload = protowire.AppendTag(payload, 2, protowire.VarintType)
						payload = protowire.AppendVarint(payload, uint64(i))
						payload = protowire.AppendTag(payload, 3, protowire.BytesType)
						payload = protowire.AppendString(payload, fmt.Sprintf("captured stream message %d", i))
					} else {
						payload = fmt.Appendf(nil, "event: tick\ndata: {\"seq\":%d,\"msg\":\"captured stream message %d\"}\n\n", i, i)
					}
					err = repo.InsertStreamMessage(&domain.StreamMessage{
						ID:        id,
						PairID:    pairID,
						Direction: domain.StreamDirectionResponse,
						Framing:   mode.framing,
						Flags:     flags,
						Payload:   payload,
						CreatedAt: time.Now().UTC(),
						Metadata:  map[string]any{},
					})
					if err != nil {
						b.Fatal(err)
					}
				}
				if flush {
					if err := repo.flushMessageIndexQueue(); err != nil {
						b.Fatal(err)
					}
				}
				elapsed := time.Since(start)
				b.StopTimer()
				b.ReportMetric(float64(b.N)/elapsed.Seconds(), "msgs/s")
			})
		}
	}
}

// BenchmarkCapturePairBatch measures WriteCaptureBatch throughput across
// realistic batch sizes (matching WriteToDB draining queued capture bursts).
//
//	GOWORK=off go test -run '^$' -bench CapturePairBatch -benchtime 2000x ./db/
func BenchmarkCapturePairBatch(b *testing.B) {
	for _, batchPairs := range []int{16, 64, 128} {
		b.Run(fmt.Sprintf("pairs=%d", batchPairs), func(b *testing.B) {
			conn, err := New(filepath.Join(b.TempDir(), "capture-batch.marasi"), slog.New(slog.NewTextHandler(io.Discard, nil)))
			if err != nil {
				b.Fatalf("opening the project: %v", err)
			}
			repo := NewProxyRepo(conn)
			b.Cleanup(func() { repo.Close() })

			const host = "127.0.0.1:63258"
			batch := make([]any, 0, batchPairs*2)
			b.ReportAllocs()
			b.ResetTimer()
			start := time.Now()
			for i := range b.N {
				id, err := uuid.NewV7()
				if err != nil {
					b.Fatal(err)
				}
				path := fmt.Sprintf("/c/%d", i)
				requestedAt := time.Now()
				req := &domain.ProxyRequest{
					ID:          id,
					Scheme:      "http",
					Method:      "GET",
					Host:        host,
					Path:        path,
					Raw:         fmt.Appendf(nil, "GET http://%s%s HTTP/1.1\r\nHost: %s\r\nAccept-Encoding: identity\r\n\r\n", host, path, host),
					Metadata:    map[string]any{},
					RequestedAt: requestedAt,
				}
				body := "default " + path
				resp := &domain.ProxyResponse{
					ID:          id,
					Status:      "200 OK",
					StatusCode:  200,
					ContentType: "text/plain",
					Length:      fmt.Sprint(len(body)),
					Raw: fmt.Appendf(nil, "HTTP/1.1 200 OK\r\nServer: BaseHTTP/0.6 Python/3.14.8\r\nDate: %s\r\nContent-Type: text/plain\r\nContent-Length: %d\r\n\r\n%s",
						requestedAt.UTC().Format(time.RFC1123), len(body), body),
					Metadata:    map[string]any{},
					RespondedAt: time.Now(),
				}
				batch = append(batch, req, resp)
				if len(batch) >= batchPairs*2 {
					if _, err := repo.WriteCaptureBatch(batch); err != nil {
						b.Fatal(err)
					}
					batch = batch[:0]
				}
			}
			if len(batch) > 0 {
				if _, err := repo.WriteCaptureBatch(batch); err != nil {
					b.Fatal(err)
				}
			}
			if err := repo.flushIndexQueue(); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			b.ReportMetric(float64(b.N)/time.Since(start).Seconds(), "pairs/s")
		})
	}
}
