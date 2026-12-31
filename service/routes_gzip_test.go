package service

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
)

func gunzipBytes(t *testing.T, compressed []byte) []byte {
	t.Helper()
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatalf("opening gzip reader: %v", err)
	}
	defer reader.Close()
	raw, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("reading gzip body: %v", err)
	}
	return raw
}

func makeRealisticJS(targetBytes int) []byte {
	var buf bytes.Buffer
	buf.Grow(targetBytes + 256)
	i := 0
	for buf.Len() < targetBytes {
		fmt.Fprintf(&buf,
			"export function renderPanel_%d(state, router) {\n"+
				"  const items = state.entries.filter((row) => row.status >= 200 && row.host === 'app-%d.example.test');\n"+
				"  if (items.length === 0) { return router.navigate('/empty/%d'); }\n"+
				"  return items.map((row, idx) => ({ id: row.id, seq: idx + %d, label: row.method + ' ' + row.path }));\n"+
				"}\n",
			i, i%37, i%19, i,
		)
		i++
	}
	return buf.Bytes()[:targetBytes]
}

func TestAcceptsGzip(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		headers []string
		want    bool
	}{
		{name: "should reject when header is absent", headers: nil, want: false},
		{name: "should reject empty header", headers: []string{""}, want: false},
		{name: "should accept plain gzip", headers: []string{"gzip"}, want: true},
		{name: "should accept uppercase GZIP", headers: []string{"GZIP"}, want: true},
		{name: "should accept x-gzip alias", headers: []string{"x-gzip"}, want: true},
		{name: "should accept gzip in a list", headers: []string{"deflate, gzip, br"}, want: true},
		{name: "should accept gzip across multiple header lines", headers: []string{"deflate", "br, gzip;q=0.8"}, want: true},
		{name: "should accept gzip with positive qvalue", headers: []string{"gzip;q=0.5"}, want: true},
		{name: "should accept gzip with q=1.000", headers: []string{"gzip; q=1.000"}, want: true},
		{name: "should accept gzip with extra params and positive q", headers: []string{"gzip;level=4;q=0.9"}, want: true},
		{name: "should reject gzip;q=0", headers: []string{"gzip;q=0"}, want: false},
		{name: "should reject gzip;q=0.000", headers: []string{"gzip; q = 0.000"}, want: false},
		{name: "should reject gzip;q=0 even with wildcard *", headers: []string{"gzip;q=0, *;q=1"}, want: false},
		{name: "should accept explicit gzip when wildcard is q=0", headers: []string{"*;q=0, gzip;q=0.5"}, want: true},
		{name: "should accept bare wildcard *", headers: []string{"*"}, want: true},
		{name: "should accept wildcard with positive q", headers: []string{"*;q=0.5"}, want: true},
		{name: "should reject wildcard with q=0", headers: []string{"*;q=0"}, want: false},
		{name: "should reject non-gzip encodings", headers: []string{"deflate, br, zstd"}, want: false},
		{name: "should reject identity only", headers: []string{"identity"}, want: false},
		{name: "should reject substring coding names", headers: []string{"gzip2, mygzip"}, want: false},
		{name: "should reject invalid qvalue on gzip even with wildcard", headers: []string{"gzip;q=bad, *"}, want: false},
		{name: "should reject negative qvalue", headers: []string{"gzip;q=-0.5"}, want: false},
		{name: "should reject plus-signed qvalue", headers: []string{"gzip;q=+0.5"}, want: false},
		{name: "should reject qvalue above 1", headers: []string{"gzip;q=1.5"}, want: false},
		{name: "should reject gzip when duplicated with q=0", headers: []string{"gzip;q=1, gzip;q=0"}, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			headers := http.Header{}
			for _, value := range tc.headers {
				headers.Add("Accept-Encoding", value)
			}
			if got := acceptsGzip(headers); got != tc.want {
				t.Fatalf("\nwanted:\n%v for %v\ngot:\n%v", tc.want, tc.headers, got)
			}
		})
	}
}

func TestIsRemoteClient(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		remoteAddr string
		fromTool   bool
		want       bool
	}{
		{name: "should treat empty remote addr as local", remoteAddr: "", want: false},
		{name: "should treat unix socket @ as local", remoteAddr: "@", want: false},
		{name: "should treat unix socket path as local", remoteAddr: "/tmp/marasi.sock", want: false},
		{name: "should treat ipv4 loopback as local", remoteAddr: "127.0.0.1:54321", want: false},
		{name: "should treat other 127/8 loopback as local", remoteAddr: "127.0.0.2:8080", want: false},
		{name: "should treat ipv6 loopback as local", remoteAddr: "[::1]:54321", want: false},
		{name: "should treat ipv4-mapped ipv6 loopback as local", remoteAddr: "[::ffff:127.0.0.1]:54321", want: false},
		{name: "should treat ipv4 lan address as remote", remoteAddr: "192.168.1.42:54321", want: true},
		{name: "should treat tailscale address as remote", remoteAddr: "100.64.0.7:54321", want: true},
		{name: "should treat ipv4-mapped ipv6 remote as remote", remoteAddr: "[::ffff:10.0.0.2]:54321", want: true},
		{name: "should treat ipv6 global address as remote", remoteAddr: "[2001:db8::1]:54321", want: true},
		{name: "should treat zoned ipv6 link-local address as remote", remoteAddr: "[fe80::1%en0]:54321", want: true},
		{name: "should treat bare remote ip as remote", remoteAddr: "192.0.2.1", want: true},
		{name: "should treat in-process mcp tool call as local", remoteAddr: "192.0.2.1:1234", fromTool: true, want: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/traffic", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.fromTool {
				req = req.WithContext(context.WithValue(req.Context(), toolRequestKey{}, true))
			}
			if got := isRemoteClient(req); got != tc.want {
				t.Fatalf("\nwanted:\n%v for RemoteAddr=%q fromTool=%v\ngot:\n%v", tc.want, tc.remoteAddr, tc.fromTool, got)
			}
		})
	}

	t.Run("should treat nil request as local", func(t *testing.T) {
		if got := isRemoteClient(nil); got != false {
			t.Fatalf("\nwanted:\nfalse\ngot:\n%v", got)
		}
	})
}

func TestWriteJSONCompression(t *testing.T) {
	t.Parallel()

	largeValue := map[string]string{"payload": strings.Repeat("marasi-control-api-response-", 200)}
	smallValue := map[string]string{"status": "ok"}

	t.Run("should compress large responses for remote clients accepting gzip and preserve Vary", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/traffic", nil)
		req.RemoteAddr = "192.0.2.10:50000"
		req.Header.Set("Accept-Encoding", "gzip, deflate")

		rec := httptest.NewRecorder()
		rec.Header().Add("Vary", "Origin")
		rec.Header().Set("Content-Length", "999999")
		writeJSON(rec, req, http.StatusOK, largeValue)

		if rec.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusOK, rec.Code)
		}
		if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
			t.Fatalf("\nwanted:\ngzip\ngot:\n%q", got)
		}
		if got, want := rec.Header().Get("Content-Length"), strconv.Itoa(rec.Body.Len()); got != want {
			t.Fatalf("\nwanted:\nContent-Length %s\ngot:\n%s", want, got)
		}
		vary := strings.Join(rec.Header().Values("Vary"), ", ")
		if !strings.Contains(vary, "Origin") || !strings.Contains(vary, "Accept-Encoding") {
			t.Fatalf("\nwanted:\nVary containing Origin and Accept-Encoding\ngot:\n%q", vary)
		}
		decoded := gunzipBytes(t, rec.Body.Bytes())
		var got map[string]string
		if err := json.Unmarshal(decoded, &got); err != nil {
			t.Fatalf("unmarshaling gunzipped json: %v", err)
		}
		if got["payload"] != largeValue["payload"] {
			t.Fatalf("\nwanted:\n%d bytes payload\ngot:\n%d bytes payload", len(largeValue["payload"]), len(got["payload"]))
		}
		if rec.Body.Len() >= len(decoded) {
			t.Fatalf("\nwanted:\ncompressed bytes < %d\ngot:\n%d", len(decoded), rec.Body.Len())
		}
	})

	t.Run("should not duplicate Accept-Encoding in Vary", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/traffic", nil)
		req.RemoteAddr = "192.0.2.10:50000"
		req.Header.Set("Accept-Encoding", "gzip")

		rec := httptest.NewRecorder()
		rec.Header().Add("Vary", "Origin, accept-encoding")
		writeJSON(rec, req, http.StatusOK, largeValue)

		if got := len(rec.Header().Values("Vary")); got != 1 {
			t.Fatalf("\nwanted:\n1 Vary header value\ngot:\n%v", rec.Header().Values("Vary"))
		}
	})

	t.Run("should skip compression for remote clients without gzip but still set Vary", func(t *testing.T) {
		for _, header := range []string{"", "deflate, br", "gzip;q=0"} {
			req := httptest.NewRequest(http.MethodGet, "/traffic", nil)
			req.RemoteAddr = "192.0.2.10:50000"
			if header != "" {
				req.Header.Set("Accept-Encoding", header)
			}
			rec := httptest.NewRecorder()
			writeJSON(rec, req, http.StatusOK, largeValue)

			if got := rec.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("\nAccept-Encoding %q wanted:\nempty Content-Encoding\ngot:\n%q", header, got)
			}
			if got := strings.Join(rec.Header().Values("Vary"), ", "); !strings.Contains(got, "Accept-Encoding") {
				t.Fatalf("\nAccept-Encoding %q wanted:\nVary Accept-Encoding\ngot:\n%q", header, got)
			}
			var got map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatalf("unmarshaling uncompressed json for %q: %v", header, err)
			}
			if got["payload"] != largeValue["payload"] {
				t.Fatalf("\nwanted:\nmatching payload\ngot:\nmismatch")
			}
		}
	})

	t.Run("should skip compression and Vary for small responses", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/service/status", nil)
		req.RemoteAddr = "192.0.2.10:50000"
		req.Header.Set("Accept-Encoding", "gzip")

		rec := httptest.NewRecorder()
		writeJSON(rec, req, http.StatusOK, smallValue)

		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("\nwanted:\nempty Content-Encoding\ngot:\n%q", got)
		}
		if got := rec.Header().Values("Vary"); len(got) != 0 {
			t.Fatalf("\nwanted:\nno Vary header\ngot:\n%v", got)
		}
	})

	t.Run("should skip compression and Vary for loopback and unix socket clients", func(t *testing.T) {
		for _, remoteAddr := range []string{"127.0.0.1:54321", "[::1]:54321", "@", ""} {
			req := httptest.NewRequest(http.MethodGet, "/traffic", nil)
			req.RemoteAddr = remoteAddr
			req.Header.Set("Accept-Encoding", "gzip")

			rec := httptest.NewRecorder()
			writeJSON(rec, req, http.StatusOK, largeValue)

			if got := rec.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("\nRemoteAddr %q wanted:\nempty Content-Encoding\ngot:\n%q", remoteAddr, got)
			}
			if got := rec.Header().Values("Vary"); len(got) != 0 {
				t.Fatalf("\nRemoteAddr %q wanted:\nno Vary header\ngot:\n%v", remoteAddr, got)
			}
		}
	})

	t.Run("should enforce maxBytes against uncompressed json bytes before gzip", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/rigs/test/fn", nil)
		req.RemoteAddr = "192.0.2.10:50000"
		req.Header.Set("Accept-Encoding", "gzip")

		// largeValue is ~5600 bytes raw, <100 bytes gzipped; a 2048-byte limit must still reject it.
		rec := httptest.NewRecorder()
		writeJSONWithLimit(rec, req, http.StatusOK, largeValue, 2048, "response_too_large")

		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("\nwanted:\n%d\ngot:\n%d", http.StatusRequestEntityTooLarge, rec.Code)
		}
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("\nwanted:\nempty Content-Encoding on 413\ngot:\n%q", got)
		}
		if want := "{\"error\":\"response_too_large\"}\n"; rec.Body.String() != want {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", want, rec.Body.String())
		}
	})

	t.Run("should fall back to uncompressed when gzip does not shrink payload", func(t *testing.T) {
		randomBytes := make([]byte, 1200)
		if _, err := rand.Read(randomBytes); err != nil {
			t.Fatalf("generating random bytes: %v", err)
		}
		// Raw hex/base64 of random bytes can still compress slightly (base64 is 6 bits/byte),
		// so test gzipBytes directly with high-entropy raw bytes to prove the fallback guard.
		if _, ok := gzipBytes(randomBytes); ok {
			t.Fatalf("\nwanted:\ngzipBytes to reject incompressible random payload\ngot:\ncompressed")
		}
	})
}

func TestControlAPICompressionIntegration(t *testing.T) {
	t.Parallel()

	p := setupTrafficListProject(t)
	oneMBJS := makeRealisticJS(1 << 20)
	rawReq := []byte("GET /static/bundle.js HTTP/1.1\r\nHost: app.example.test\r\n\r\n")
	rawResp := append([]byte(fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Type: application/javascript\r\nContent-Length: %d\r\n\r\n", len(oneMBJS))), oneMBJS...)
	bigPairID := p.insertPair(t,
		domain.ProxyRequest{Method: http.MethodGet, Host: "app.example.test", Path: "/static/bundle.js", Raw: rawReq},
		domain.ProxyResponse{Status: "200 OK", StatusCode: http.StatusOK, ContentType: "application/javascript", Length: strconv.Itoa(len(oneMBJS)), Raw: rawResp},
	)
	for i := range 25 {
		path := fmt.Sprintf("/api/v1/items/%d", i)
		p.insertPair(t,
			domain.ProxyRequest{Method: http.MethodGet, Host: "app.example.test", Path: path, Raw: []byte("GET " + path + " HTTP/1.1\r\nHost: app.example.test\r\n\r\n")},
			domain.ProxyResponse{Status: "200 OK", StatusCode: http.StatusOK, ContentType: "application/json", Length: "128", Raw: []byte("HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n\r\n{\"ok\":true}")},
		)
	}

	t.Run("should compress large traffic list and 1 MB pair read for remote gzip client", func(t *testing.T) {
		for _, path := range []string{"/traffic?limit=50", "/traffic/" + bigPairID.String()} {
			rawReq := httptest.NewRequest(http.MethodGet, path, nil)
			rawReq.RemoteAddr = "192.0.2.50:54321"
			rawRec := httptest.NewRecorder()
			p.server.ServeHTTP(rawRec, rawReq)

			gzipReq := httptest.NewRequest(http.MethodGet, path, nil)
			gzipReq.RemoteAddr = "192.0.2.50:54321"
			gzipReq.Header.Set("Accept-Encoding", "gzip")
			gzipRec := httptest.NewRecorder()
			p.server.ServeHTTP(gzipRec, gzipReq)

			if rawRec.Code != http.StatusOK || gzipRec.Code != http.StatusOK {
				t.Fatalf("\n%s wanted:\n200/200\ngot:\n%d/%d", path, rawRec.Code, gzipRec.Code)
			}
			if got := rawRec.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("\n%s uncompressed wanted:\nempty Content-Encoding\ngot:\n%q", path, got)
			}
			if got := gzipRec.Header().Get("Content-Encoding"); got != "gzip" {
				t.Fatalf("\n%s compressed wanted:\ngzip\ngot:\n%q", path, got)
			}
			if got := gunzipBytes(t, gzipRec.Body.Bytes()); !bytes.Equal(got, rawRec.Body.Bytes()) {
				t.Fatalf("\n%s gunzipped body differed from uncompressed body (raw=%d, gunzip=%d)", path, rawRec.Body.Len(), len(got))
			}
			ratio := float64(rawRec.Body.Len()) / float64(gzipRec.Body.Len())
			t.Logf("%s: raw=%d bytes, gzip=%d bytes (%.2fx smaller)", path, rawRec.Body.Len(), gzipRec.Body.Len(), ratio)
			if ratio < 2.0 {
				t.Fatalf("\n%s wanted:\ncompression ratio >= 2.0x\ngot:\n%.2fx (raw=%d, gzip=%d)", path, ratio, rawRec.Body.Len(), gzipRec.Body.Len())
			}
		}
	})

	t.Run("should leave loopback traffic reads uncompressed", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/traffic/"+bigPairID.String(), nil)
		req.RemoteAddr = "127.0.0.1:54321"
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		p.server.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d", rec.Code)
		}
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("\nwanted:\nempty Content-Encoding on loopback\ngot:\n%q", got)
		}
		if !json.Valid(rec.Body.Bytes()) {
			t.Fatalf("\nwanted:\nvalid uncompressed json on loopback\ngot:\ninvalid json")
		}
	})

	t.Run("should never compress or delay GET /events for remote gzip client", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		pr, pw := io.Pipe()
		writer := &streamingTestResponseWriter{header: http.Header{}, body: pw, flushed: make(chan struct{}, 16)}
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/events", nil)
		req.RemoteAddr = "192.0.2.50:54321"
		req.Header.Set("Accept-Encoding", "gzip")

		done := make(chan struct{})
		go func() {
			defer close(done)
			defer pw.Close()
			p.server.ServeHTTP(writer, req)
		}()

		reader := bufio.NewReader(pr)
		line, err := reader.ReadString('\n')
		if err != nil || line != ": connected\n" {
			t.Fatalf("\nwanted:\n: connected\\n\ngot:\n%q %v", line, err)
		}
		if got := writer.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("\nwanted:\nempty Content-Encoding on /events\ngot:\n%q", got)
		}
		if got := writer.Header().Values("Vary"); len(got) != 0 {
			t.Fatalf("\nwanted:\nno Vary on /events\ngot:\n%v", got)
		}

		// Publish a large (>minGzipResponseBytes) event and verify it arrives immediately uncompressed.
		largeNote := strings.Repeat("event-payload-", 200)
		p.server.events.publish("note.updated", map[string]string{"id": uuid.NewString(), "note": largeNote})

		deadline := time.After(2 * time.Second)
		foundEvent := make(chan error, 1)
		go func() {
			for {
				text, readErr := reader.ReadString('\n')
				if readErr != nil {
					foundEvent <- readErr
					return
				}
				if strings.Contains(text, largeNote) {
					foundEvent <- nil
					return
				}
			}
		}()

		select {
		case err := <-foundEvent:
			if err != nil {
				t.Fatalf("reading live event: %v", err)
			}
		case <-deadline:
			t.Fatal("timed out waiting for immediate uncompressed event flush")
		}

		cancel()
		pr.Close()
		<-done
	})

	t.Run("should leave artifact binary downloads uncompressed for remote gzip client", func(t *testing.T) {
		repo := newTestRepository(t)
		server := newTestServer(&marasi.Proxy{ReportingRepo: repo}, func() {})

		created := requestControlAPI(server, http.MethodPost, "/test-case", `{"title":"Artifact test"}`)
		var tc struct {
			ID string `json:"id"`
		}
		if created.Code != http.StatusOK || json.Unmarshal(created.Body.Bytes(), &tc) != nil {
			t.Fatalf("creating test case: %d %s", created.Code, created.Body.String())
		}
		// Upload a >1 KiB compressible artifact to prove /content is never gzipped.
		artifactBytes := []byte(strings.Repeat("binary-artifact-content-", 200))
		uploadReq := httptest.NewRequest(http.MethodPost, "/test-case/"+tc.ID+"/artifact?filename=capture.bin", bytes.NewReader(artifactBytes))
		uploadRec := httptest.NewRecorder()
		server.ServeHTTP(uploadRec, uploadReq)
		var uploaded artifactResponse
		if uploadRec.Code != http.StatusOK || json.Unmarshal(uploadRec.Body.Bytes(), &uploaded) != nil {
			t.Fatalf("uploading artifact: %d %s", uploadRec.Code, uploadRec.Body.String())
		}

		dlReq := httptest.NewRequest(http.MethodGet, "/artifact/"+uploaded.ID.String()+"/content", nil)
		dlReq.RemoteAddr = "192.0.2.50:54321"
		dlReq.Header.Set("Accept-Encoding", "gzip")
		dlRec := httptest.NewRecorder()
		server.ServeHTTP(dlRec, dlReq)

		if dlRec.Code != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d", dlRec.Code)
		}
		if got := dlRec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("\nwanted:\nempty Content-Encoding on artifact download\ngot:\n%q", got)
		}
		if !bytes.Equal(dlRec.Body.Bytes(), artifactBytes) {
			t.Fatalf("\nwanted:\nexact %d artifact bytes\ngot:\n%d bytes", len(artifactBytes), dlRec.Body.Len())
		}
	})
}

type streamingTestResponseWriter struct {
	header  http.Header
	status  int
	body    *io.PipeWriter
	flushed chan struct{}
}

func (w *streamingTestResponseWriter) Header() http.Header { return w.header }

func (w *streamingTestResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *streamingTestResponseWriter) Write(p []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.body.Write(p)
}

func (w *streamingTestResponseWriter) Flush() {
	select {
	case w.flushed <- struct{}{}:
	default:
	}
}

func BenchmarkWriteJSONCompression(b *testing.B) {
	oneMBJS := makeRealisticJS(1 << 20)
	pairPayload := map[string]any{
		"id":           uuid.NewString(),
		"method":       "GET",
		"host":         "app.example.test",
		"path":         "/static/bundle.js",
		"status_code":  200,
		"content_type": "application/javascript",
		"response_raw": base64.StdEncoding.EncodeToString(oneMBJS),
	}

	type listRow struct {
		ID          string `json:"id"`
		Method      string `json:"method"`
		Host        string `json:"host"`
		Path        string `json:"path"`
		StatusCode  int    `json:"status_code"`
		ContentType string `json:"content_type"`
		Length      string `json:"length"`
	}
	rows := make([]listRow, 200)
	for i := range rows {
		rows[i] = listRow{
			ID:          uuid.NewString(),
			Method:      "GET",
			Host:        "api.example.test",
			Path:        fmt.Sprintf("/api/v1/resources/%d/details?page=%d", i, i%10),
			StatusCode:  200,
			ContentType: "application/json",
			Length:      strconv.Itoa(1024 + i*17),
		}
	}
	listPayload := map[string]any{"items": rows}

	cases := []struct {
		name       string
		value      any
		remoteAddr string
		acceptGzip bool
	}{
		{name: "list_200_loopback", value: listPayload, remoteAddr: "127.0.0.1:54321", acceptGzip: true},
		{name: "list_200_remote_raw", value: listPayload, remoteAddr: "192.0.2.1:54321", acceptGzip: false},
		{name: "list_200_remote_gzip", value: listPayload, remoteAddr: "192.0.2.1:54321", acceptGzip: true},
		{name: "pair_1mb_loopback", value: pairPayload, remoteAddr: "127.0.0.1:54321", acceptGzip: true},
		{name: "pair_1mb_remote_raw", value: pairPayload, remoteAddr: "192.0.2.1:54321", acceptGzip: false},
		{name: "pair_1mb_remote_gzip", value: pairPayload, remoteAddr: "192.0.2.1:54321", acceptGzip: true},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			req := httptest.NewRequest(http.MethodGet, "/traffic", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.acceptGzip {
				req.Header.Set("Accept-Encoding", "gzip")
			}
			// Warm up and measure wire size once.
			warm := httptest.NewRecorder()
			writeJSON(warm, req, http.StatusOK, tc.value)
			wireBytes := warm.Body.Len()

			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				rec := httptest.NewRecorder()
				writeJSON(rec, req, http.StatusOK, tc.value)
			}
			b.ReportMetric(float64(wireBytes), "wire_bytes")
		})
	}
}
