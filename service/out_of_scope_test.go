package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

// recordingOrigin is a test origin that records the head of each request it
// receives.
type recordingOrigin struct {
	*httptest.Server
	mu    sync.Mutex
	heads []http.Header
	paths []string
}

func newRecordingOrigin(t *testing.T) *recordingOrigin {
	t.Helper()
	origin := &recordingOrigin{}
	origin.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin.mu.Lock()
		origin.heads = append(origin.heads, r.Header.Clone())
		origin.paths = append(origin.paths, r.URL.Path)
		origin.mu.Unlock()
		_, _ = io.WriteString(w, "origin "+r.URL.Path)
	}))
	t.Cleanup(origin.Close)
	return origin
}

// host is the origin's host:port.
func (o *recordingOrigin) host() string {
	return strings.TrimPrefix(o.URL, "http://")
}

// head waits for the origin to receive path, and returns its head.
func (o *recordingOrigin) head(t *testing.T, path string) http.Header {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		o.mu.Lock()
		for i, got := range o.paths {
			if got == path {
				head := o.heads[i]
				o.mu.Unlock()
				return head
			}
		}
		paths := append([]string(nil), o.paths...)
		o.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("\nwanted:\nthe origin to receive %s\ngot:\n%v", path, paths)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// extensionID returns the id of the project's extension called name.
func (s *upstreamProxyService) extensionID(t *testing.T, name string) string {
	t.Helper()
	for _, runtime := range s.proxy.Extensions {
		if runtime.Data.Name == name {
			return runtime.Data.ID.String()
		}
	}
	t.Fatalf("the %s extension was not loaded", name)
	return ""
}

// setLua replaces the Lua of the extension called name.
func (s *upstreamProxyService) setLua(t *testing.T, name, lua string) {
	t.Helper()
	s.mustCall(t, http.MethodPost, "/extension/"+s.extensionID(t, name), fmt.Sprintf(`{"lua_content":%q}`, lua))
}

// exclude adds a project rule that takes every request to host, a host
// or host:port, out of scope.
func (s *upstreamProxyService) exclude(t *testing.T, host string) {
	t.Helper()
	fields := map[string]any{"action": "exclude"}
	if name, port, err := net.SplitHostPort(host); err == nil {
		fields["host"], fields["port"] = regexp.QuoteMeta(name), port
	} else {
		fields["host"] = regexp.QuoteMeta(host)
	}
	s.addRule(t, ruleJSON(fields))
}

// storedPaths returns the paths of the stored pairs.
func (s *upstreamProxyService) storedPaths(t *testing.T) []string {
	t.Helper()
	list := decodeJSON[struct {
		Items []trafficSummary `json:"items"`
	}](t, s.mustCall(t, http.MethodGet, "/traffic", ""))
	var paths []string
	for _, item := range list.Items {
		paths = append(paths, item.Path)
	}
	return paths
}

// assertNothingStored ends live traffic, flushes the writer and checks that no
// pair was stored.
func (s *upstreamProxyService) assertNothingStored(t *testing.T) {
	t.Helper()
	if err := s.proxy.CloseLiveTrafficAndFlush(); err != nil {
		t.Fatalf("flushing the writer: %v", err)
	}
	if paths := s.storedPaths(t); len(paths) != 0 {
		t.Fatalf("\nwanted:\nno stored pair\ngot:\n%v", paths)
	}
}

func TestOutOfScopeIsUntouched(t *testing.T) {
	t.Parallel()

	t.Run("should send a skipped request with none of Marasi's headers and store nothing", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		origin := newRecordingOrigin(t)
		service.exclude(t, origin.host())

		request, err := http.NewRequest(http.MethodGet, origin.URL+"/skipped", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("x-armory-run-id", "not-a-run")
		request.Header.Set("x-marasi-metadata", `{"note":"internal"}`)
		request.Header.Set("x-extension-id", uuid.NewString())
		response, err := service.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != http.StatusOK || string(body) != "origin /skipped" {
			t.Fatalf("\nwanted:\n200 origin /skipped\ngot:\n%d %s", response.StatusCode, body)
		}
		head := origin.head(t, "/skipped")
		for _, name := range []string{"x-armory-run-id", "x-marasi-metadata", "x-extension-id"} {
			if values := head.Values(name); len(values) != 0 {
				t.Errorf("\nwanted:\nno %s at the origin\ngot:\n%v", name, values)
			}
		}
		service.assertNothingStored(t)
	})

	t.Run("should apply a waypoint to a skipped plain HTTP request", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		origin := newRecordingOrigin(t)
		service.mustCall(t, http.MethodPost, "/waypoint", fmt.Sprintf(`{"hostname":"target.test:80","override":%q}`, origin.host()))
		service.exclude(t, "target.test")

		if response, body := service.get(t, "http://target.test/waypoint"); response.StatusCode != http.StatusOK || body != "origin /waypoint" {
			t.Fatalf("\nwanted:\n200 origin /waypoint\ngot:\n%d %s", response.StatusCode, body)
		}
		service.assertNothingStored(t)
	})

	t.Run("should relay a skipped WebSocket upgrade both ways and store no connection", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			accept := sha1.Sum([]byte(r.Header.Get("Sec-WebSocket-Key") + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
			fmt.Fprintf(buffered, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\nSec-WebSocket-Accept: %s\r\n\r\n", base64.StdEncoding.EncodeToString(accept[:]))
			_ = buffered.Flush()
			// A masked text frame of "hello" from the client.
			frame := make([]byte, 2+4+5)
			if _, err := io.ReadFull(buffered, frame); err != nil {
				return
			}
			payload := make([]byte, 5)
			for i := range payload {
				payload[i] = frame[6+i] ^ frame[2+i%4]
			}
			if string(payload) != "hello" {
				return
			}
			// An unmasked text frame of "world" back.
			_, _ = buffered.Write([]byte{0x81, 0x05, 'w', 'o', 'r', 'l', 'd'})
			_ = buffered.Flush()
			_, _ = io.Copy(io.Discard, buffered)
		}))
		t.Cleanup(echo.Close)
		host := strings.TrimPrefix(echo.URL, "http://")
		service.exclude(t, host)

		conn, err := net.Dial("tcp", service.address)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		fmt.Fprintf(conn, "GET %s/ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Extensions: permessage-deflate\r\n\r\n", echo.URL, host)
		reader := bufio.NewReader(conn)
		response, err := http.ReadResponse(reader, nil)
		if err != nil {
			t.Fatalf("reading the upgrade response: %v", err)
		}
		if response.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("\nwanted:\n101\ngot:\n%d", response.StatusCode)
		}
		mask := []byte{1, 2, 3, 4}
		frame := []byte{0x81, 0x85}
		frame = append(frame, mask...)
		for i, b := range []byte("hello") {
			frame = append(frame, b^mask[i%4])
		}
		if _, err := conn.Write(frame); err != nil {
			t.Fatal(err)
		}
		reply := make([]byte, 7)
		if _, err := io.ReadFull(reader, reply); err != nil {
			t.Fatalf("reading the origin's frame: %v", err)
		}
		if want := []byte{0x81, 0x05, 'w', 'o', 'r', 'l', 'd'}; !bytes.Equal(reply, want) {
			t.Fatalf("\nwanted:\n%x\ngot:\n%x", want, reply)
		}
		service.assertNothingStored(t)
		if body := service.mustCall(t, http.MethodGet, "/websocket", ""); strings.Contains(body, `"id"`) {
			t.Fatalf("\nwanted:\nno WebSocket connection\ngot:\n%s", body)
		}
	})

	t.Run("should carry a skipped streamed pair end to end with no hook, hold or record", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		received := make(chan []byte, 4)
		origin := httptest.NewServer(h2c.NewHandler(grpcOrigin(received), &http2.Server{}))
		t.Cleanup(origin.Close)
		service.exclude(t, strings.TrimPrefix(origin.URL, "http://"))
		service.setLua(t, "workshop", `function processStreamMessage(message)
  message:set_payload("hooked")
end`)
		service.mustCall(t, http.MethodPost, "/checkpoint/stream-intercept", `{"stream_intercept":true}`)

		client := &http.Client{Transport: &http2.Transport{
			AllowHTTP: true,
			DialTLSContext: func(ctx context.Context, network, _ string, _ *tls.Config) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, service.address)
			},
		}}
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, origin.URL+"/test.Echo/PingPong", bytes.NewReader(grpcFrame([]byte("ping"))))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/grpc")
		request.Header.Set("Te", "trailers")
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("the call: %v", err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			t.Fatalf("reading the reply: %v", err)
		}
		select {
		case got := <-received:
			if string(got) != "ping" {
				t.Fatalf("\nwanted:\nthe origin to receive ping\ngot:\n%q", got)
			}
		case <-ctx.Done():
			t.Fatal("the origin received no message")
		}
		if !bytes.Equal(body, grpcFrame([]byte("reply"))) {
			t.Fatalf("\nwanted:\nthe origin's reply\ngot:\n%q", body)
		}
		if got := response.Trailer.Get("Grpc-Status"); got != "0" {
			t.Fatalf("\nwanted:\ngrpc-status 0 in the trailers\ngot:\n%q", got)
		}
		if held := service.mustCall(t, http.MethodGet, "/checkpoint", ""); strings.Contains(held, `"id"`) {
			t.Fatalf("\nwanted:\nnothing held\ngot:\n%s", held)
		}
		service.assertNothingStored(t)
	})

	t.Run("should store a launch and an Armory run's requests to an origin out of scope", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		service.exclude(t, service.originHost())

		launchpad := decodeJSON[struct {
			ID uuid.UUID `json:"id"`
		}](t, service.mustCall(t, http.MethodPost, "/launchpad", `{"name":"exempt"}`))
		startLaunch(t, service.server, launchpad.ID, launchBody(service.origin, "/launch"))

		if err := os.WriteFile(filepath.Join(service.configDir, "wordlists", "w.txt"), []byte("a\n"), 0600); err != nil {
			t.Fatal(err)
		}
		template := decodeJSON[struct {
			ID uuid.UUID `json:"id"`
		}](t, service.mustCall(t, http.MethodPost, "/armory/template", fmt.Sprintf(`{"name":"t","raw_template":%q}`, "GET /armory/@@x@@ HTTP/1.1\r\nHost: "+service.originHost()+"\r\n\r\n")))
		run := decodeJSON[struct {
			ID uuid.UUID `json:"id"`
		}](t, service.mustCall(t, http.MethodPost, "/armory/run", fmt.Sprintf(`{"template_id":%q,"attack_type":"harpoon","wordlists":["w.txt"],"use_https":false,"max_concurrent":1}`, template.ID)))
		service.mustCall(t, http.MethodPost, "/armory/run/"+run.ID.String()+"/start", "")

		service.pairID(t, "/launch")
		service.pairID(t, "/armory/a")
	})

	t.Run("should keep out of scope a request whose Armory run id names no live run", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		origin := newRecordingOrigin(t)
		service.exclude(t, origin.host())

		request, err := http.NewRequest(http.MethodGet, origin.URL+"/forged", nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("x-armory-run-id", uuid.NewString())
		response, err := service.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		response.Body.Close()
		if values := origin.head(t, "/forged").Values("x-armory-run-id"); len(values) != 0 {
			t.Errorf("\nwanted:\nno x-armory-run-id at the origin\ngot:\n%v", values)
		}
		service.assertNothingStored(t)
	})

	t.Run("should skip a request an extension sends to an origin out of scope", func(t *testing.T) {
		service := newUpstreamProxyService(t)
		origin := newRecordingOrigin(t)
		service.exclude(t, origin.host())
		service.setLua(t, "workshop", fmt.Sprintf(`function fetch()
  local res, err = marasi:builder():set_method("GET"):set_url(%q):send()
  if not res then error(err) end
end`, origin.URL+"/lua"))
		service.mustCall(t, http.MethodPost, "/extension/"+service.extensionID(t, "workshop")+"/call", `{"function":"fetch"}`)

		if values := origin.head(t, "/lua").Values("x-extension-id"); len(values) != 0 {
			t.Errorf("\nwanted:\nno x-extension-id at the origin\ngot:\n%v", values)
		}
		service.assertNothingStored(t)
	})
}
