package marasi

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/upstreamtest"
)

type scriptedRawOrigin struct {
	addr     string
	host     string
	port     int
	received chan []byte
}

func newScriptedRawOrigin(t *testing.T, handler func(conn net.Conn, got chan<- []byte)) *scriptedRawOrigin {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening scripted raw origin: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("splitting origin addr: %v", err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil {
		t.Fatalf("parsing origin port: %v", err)
	}
	origin := &scriptedRawOrigin{
		addr:     ln.Addr().String(),
		host:     host,
		port:     port,
		received: make(chan []byte, 8),
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				handler(c, origin.received)
			}(conn)
		}
	}()
	return origin
}

func (o *scriptedRawOrigin) nextReceived(t *testing.T) []byte {
	t.Helper()
	select {
	case b := <-o.received:
		return b
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for raw bytes at origin")
		return nil
	}
}

func gzipBytes(t *testing.T, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(plain); err != nil {
		t.Fatalf("gzipping: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("closing gzip: %v", err)
	}
	return buf.Bytes()
}

func TestProxy_RawLaunch_ExactBytesAndMetadata(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name       string
		payload    []byte
		wantMethod string
		wantPath   string
		wantHost   string // empty means expect target host:port
	}{
		{
			name:       "combined Content-Length and Transfer-Encoding",
			payload:    []byte("POST /smuggle HTTP/1.1\r\nHost: spoofed.internal\r\nContent-Length: 4\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n"),
			wantMethod: "POST",
			wantPath:   "/smuggle",
			wantHost:   "spoofed.internal",
		},
		{
			name:       "wrong Content-Length kept untouched",
			payload:    []byte("POST /wrong-cl HTTP/1.1\r\nHost: spoofed.internal\r\nContent-Length: 999\r\n\r\nhi"),
			wantMethod: "POST",
			wantPath:   "/wrong-cl",
			wantHost:   "spoofed.internal",
		},
		{
			name:       "malformed request line",
			payload:    []byte("NOT_A_VALID_REQUEST_LINE\r\nX-Foo: bar\r\n\r\n"),
			wantMethod: "",
			wantPath:   "",
		},
		{
			name:       "missing Host falls back to target",
			payload:    []byte("GET /no-host?a=1 HTTP/1.1\r\nX-Only: yes\r\n\r\n"),
			wantMethod: "GET",
			wantPath:   "/no-host?a=1",
		},
		{
			name:       "arbitrary binary non-HTTP bytes",
			payload:    []byte{0x00, 0x01, 0x16, 0x03, 0x01, 0xff, 'R', 'A', 'W'},
			wantMethod: "",
			wantPath:   "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			origin := newScriptedRawOrigin(t, func(conn net.Conn, got chan<- []byte) {
				buf := make([]byte, len(tc.payload))
				if _, err := io.ReadFull(conn, buf); err != nil {
					return
				}
				got <- buf
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 2\r\n\r\nok")
			})
			h := startLaunchHarness(t)

			launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw:         tc.payload,
				LaunchpadID: h.launchpadID,
				Mode:        domain.LaunchModeRaw,
				Target: &domain.LaunchTarget{
					Host: origin.host,
					Port: origin.port,
					TLS:  false,
				},
			})
			if err != nil {
				t.Fatalf("LaunchSyncWithOptions() error: %v", err)
			}
			if launch.Status != domain.LaunchCompleted {
				t.Fatalf("launch status\nwanted:\ncompleted\ngot:\n%+v", launch)
			}

			gotWire := origin.nextReceived(t)
			if !bytes.Equal(gotWire, tc.payload) {
				t.Fatalf("origin wire bytes\nwanted:\n%q\ngot:\n%q", tc.payload, gotWire)
			}

			stored, err := h.repository.GetRequestResponseRow(launch.ID)
			if err != nil {
				t.Fatalf("reading stored pair: %v", err)
			}
			if !bytes.Equal(stored.Request.Raw, tc.payload) {
				t.Fatalf("stored request raw\nwanted:\n%q\ngot:\n%q", tc.payload, stored.Request.Raw)
			}
			if stored.Request.Method != tc.wantMethod {
				t.Fatalf("stored method\nwanted:\n%q\ngot:\n%q", tc.wantMethod, stored.Request.Method)
			}
			if stored.Request.Path != tc.wantPath {
				t.Fatalf("stored path\nwanted:\n%q\ngot:\n%q", tc.wantPath, stored.Request.Path)
			}
			wantHost := tc.wantHost
			if wantHost == "" {
				wantHost = origin.addr
			}
			if stored.Request.Host != wantHost {
				t.Fatalf("stored host\nwanted:\n%q\ngot:\n%q", wantHost, stored.Request.Host)
			}
			if rawFlag, _ := stored.Metadata["raw"].(bool); !rawFlag {
				t.Fatalf("metadata.raw\nwanted:\ntrue\ngot:\n%#v", stored.Metadata["raw"])
			}
			wantTarget := map[string]any{
				"host": origin.host,
				"port": float64(origin.port),
				"tls":  false,
			}
			if !reflect.DeepEqual(stored.Metadata["target"], wantTarget) {
				t.Fatalf("metadata.target\nwanted:\n%#v\ngot:\n%#v", wantTarget, stored.Metadata["target"])
			}
			if stored.Response.Status != "200 OK" || stored.Response.StatusCode != 200 || stored.Response.ContentType != "text/plain" || stored.Response.Length != "2" {
				t.Fatalf("stored response fields\nwanted:\n200 OK / 200 / text/plain / 2\ngot:\n%q / %d / %q / %q",
					stored.Response.Status, stored.Response.StatusCode, stored.Response.ContentType, stored.Response.Length)
			}

			linked, _, err := h.repository.GetLaunchpadRequests(h.launchpadID, "", nil, "")
			if err != nil {
				t.Fatalf("reading launchpad entries: %v", err)
			}
			if len(linked) != 1 || linked[0].ID != launch.ID {
				t.Fatalf("launchpad entries\nwanted:\n[%s]\ngot:\n%+v", launch.ID, linked)
			}
		})
	}
}

func TestProxy_RawLaunch_HTTPResponses(t *testing.T) {
	t.Parallel()

	t.Run("should decode gzip response for storage and record compression metadata", func(t *testing.T) {
		t.Parallel()
		plain := []byte("hello decoded raw launch world")
		coded := gzipBytes(t, plain)
		origin := newScriptedRawOrigin(t, func(conn net.Conn, got chan<- []byte) {
			br := bufio.NewReader(conn)
			_, _ = br.ReadString('\n')
			_, _ = br.ReadString('\n')
			resp := "HTTP/1.1 100 Continue\r\n\r\n" +
				"HTTP/1.1 200 OK\r\n" +
				"Content-Type: text/plain; charset=utf-8\r\n" +
				"Content-Encoding: gzip\r\n" +
				"Content-Length: " + strconv.Itoa(len(coded)) + "\r\n\r\n"
			_, _ = conn.Write(append([]byte(resp), coded...))
		})
		h := startLaunchHarness(t)

		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte("GET /gz HTTP/1.1\r\nHost: example.com\r\n\r\n"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: origin.host, Port: origin.port},
		})
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
		}

		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		if stored.Response.Status != "200 OK" || stored.Response.StatusCode != 200 || stored.Response.ContentType != "text/plain" {
			t.Fatalf("stored response\ngot: status=%q code=%d ct=%q", stored.Response.Status, stored.Response.StatusCode, stored.Response.ContentType)
		}
		if stored.Response.Length != strconv.Itoa(len(plain)) {
			t.Fatalf("stored length\nwanted:\n%d\ngot:\n%q", len(plain), stored.Response.Length)
		}
		if !strings.HasSuffix(string(stored.Response.Raw), "\r\n\r\n"+string(plain)) {
			t.Fatalf("stored response raw should hold decoded body, got:\n%q", string(stored.Response.Raw))
		}
		if strings.Contains(strings.ToLower(string(stored.Response.Raw)), "content-encoding:") {
			t.Fatalf("stored response raw should strip Content-Encoding, got:\n%q", string(stored.Response.Raw))
		}
		if stored.Metadata["decoded_content_encoding"] != "gzip" {
			t.Fatalf("decoded_content_encoding\nwanted:\ngzip\ngot:\n%#v", stored.Metadata["decoded_content_encoding"])
		}
		if stored.Metadata["wire_content_length"] != float64(len(coded)) {
			t.Fatalf("wire_content_length\nwanted:\n%d\ngot:\n%#v", len(coded), stored.Metadata["wire_content_length"])
		}
	})

	t.Run("should detect HEAD method best-effort so response with Content-Length finishes without waiting for body", func(t *testing.T) {
		t.Parallel()
		origin := newScriptedRawOrigin(t, func(conn net.Conn, got chan<- []byte) {
			buf := make([]byte, 128)
			_, _ = conn.Read(buf)
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\nContent-Length: 4096\r\n\r\n")
			// Keep connection open so we prove HEAD framing stops immediately without waiting for body/EOF.
			time.Sleep(3 * time.Second)
		})
		h := startLaunchHarness(t)

		start := time.Now()
		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte("HEAD /probe HTTP/1.1\r\nHost: example.com\r\n\r\n"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: origin.host, Port: origin.port},
		})
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
		}
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Fatalf("HEAD raw launch took %v, expected immediate completion without body wait", elapsed)
		}
		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		if stored.Request.Method != "HEAD" || stored.Response.StatusCode != 200 || stored.Response.Length != "0" {
			t.Fatalf("stored HEAD pair\nwanted:\nHEAD 200 len=0\ngot:\n%q %d len=%q", stored.Request.Method, stored.Response.StatusCode, stored.Response.Length)
		}
	})

	t.Run("should leave trailing pipelined bytes unread in bufio.Reader for connection reuse", func(t *testing.T) {
		t.Parallel()
		clientConn, serverConn := net.Pipe()
		defer clientConn.Close()
		defer serverConn.Close()

		go func() {
			buf := make([]byte, 32)
			_, _ = serverConn.Read(buf)
			_, _ = io.WriteString(serverConn,
				"HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nfirst"+
					"HTTP/1.1 201 Created\r\nContent-Length: 6\r\n\r\nsecond")
		}()

		br := bufio.NewReader(clientConn)
		bw := bufio.NewWriter(clientConn)
		first, err := exchangeRawLaunch(context.Background(), clientConn, br, bw, []byte("GET /1 HTTP/1.1\r\nHost: x\r\n\r\n"), "GET", nil, rawLaunchIdleSettle)
		if err != nil {
			t.Fatalf("first exchange error: %v", err)
		}
		if first.httpHead == nil || first.httpHead.StatusCode != 200 || string(first.httpBody.Payload()) != "first" || !first.keepAlive {
			t.Fatalf("first exchange\nwanted:\n200 'first' keepAlive=true\ngot:\n%+v", first)
		}

		// Second exchange with empty payload drains the second pipelined response from br.
		second, err := exchangeRawLaunch(context.Background(), clientConn, br, bw, nil, "", nil, rawLaunchIdleSettle)
		if err != nil {
			t.Fatalf("second exchange error: %v", err)
		}
		if second.httpHead == nil || second.httpHead.StatusCode != 201 || string(second.httpBody.Payload()) != "second" || !second.keepAlive {
			t.Fatalf("second exchange\nwanted:\n201 'second' keepAlive=true\ngot:\n%+v", second)
		}
	})
}

func TestProxy_RawLaunch_NonHTTPAndTimeouts(t *testing.T) {
	t.Parallel()

	t.Run("should store non-HTTP binary reply verbatim on EOF", func(t *testing.T) {
		t.Parallel()
		reply := []byte{0x16, 0x03, 0x03, 0x00, 0x04, 'B', 'I', 'N', '!'}
		origin := newScriptedRawOrigin(t, func(conn net.Conn, got chan<- []byte) {
			buf := make([]byte, 5)
			_, _ = io.ReadFull(conn, buf)
			got <- buf
			_, _ = conn.Write(reply)
		})
		h := startLaunchHarness(t)

		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte("HELLO"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: origin.host, Port: origin.port},
		})
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
		}
		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		if !bytes.Equal(stored.Response.Raw, reply) {
			t.Fatalf("stored raw response\nwanted:\n%q\ngot:\n%q", reply, stored.Response.Raw)
		}
		if stored.Response.Status != "" || stored.Response.StatusCode != 0 || stored.Response.Length != strconv.Itoa(len(reply)) {
			t.Fatalf("stored non-HTTP response columns\nwanted:\nstatus='' code=0 len=%d\ngot:\nstatus=%q code=%d len=%q",
				len(reply), stored.Response.Status, stored.Response.StatusCode, stored.Response.Length)
		}
	})

	t.Run("should settle non-HTTP reply after 2-second idle pause on kept-alive socket", func(t *testing.T) {
		t.Parallel()
		reply := []byte("220 fake-smtp ready\r\n")
		holdOpen := make(chan struct{})
		t.Cleanup(func() { close(holdOpen) })
		origin := newScriptedRawOrigin(t, func(conn net.Conn, got chan<- []byte) {
			buf := make([]byte, 4)
			_, _ = io.ReadFull(conn, buf)
			got <- buf
			_, _ = conn.Write(reply)
			<-holdOpen
		})
		h := startLaunchHarness(t)

		start := time.Now()
		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte("EHLO"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: origin.host, Port: origin.port},
		})
		elapsed := time.Since(start)
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
		}
		if elapsed < 1800*time.Millisecond || elapsed > 4500*time.Millisecond {
			t.Fatalf("idle settle duration\nwanted:\n~2s\ngot:\n%v", elapsed)
		}
		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		if !bytes.Equal(stored.Response.Raw, reply) || stored.Response.Status != "" || stored.Response.StatusCode != 0 || stored.Response.ContentType != "" || stored.Response.Length != strconv.Itoa(len(reply)) {
			t.Fatalf("stored non-HTTP reply\nwanted:\n%q status='' code=0 ct='' len=%d\ngot:\n%q status=%q code=%d ct=%q len=%q",
				reply, len(reply), stored.Response.Raw, stored.Response.Status, stored.Response.StatusCode, stored.Response.ContentType, stored.Response.Length)
		}
	})

	t.Run("should preserve all consumed bytes when HTTP/1.x head parse falls back to non-HTTP", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name  string
			reply []byte
		}{
			{
				name:  "malformed status line after HTTP/1. prefix",
				reply: []byte("HTTP/1.1 NOT_A_STATUS\r\nextra-bytes"),
			},
			{
				name:  "malformed header after valid status line",
				reply: []byte("HTTP/1.1 200 OK\r\nBrokenHeaderWithoutColon\r\n\r\ntrailing-payload"),
			},
			{
				name:  "truncated HTTP/1. prefix without newline",
				reply: []byte("HTTP/1"),
			},
			{
				name:  "malformed first chunk-size line preserves offending line and trailing bytes",
				reply: []byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\nNOTHEX\r\ntrailing-bytes"),
			},
			{
				name:  "malformed subsequent chunk-size line preserves prior chunks, offending line, and trailing bytes",
				reply: []byte("HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\nZZZ\r\ntrailing-bytes"),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				origin := newScriptedRawOrigin(t, func(conn net.Conn, got chan<- []byte) {
					buf := make([]byte, 4)
					_, _ = io.ReadFull(conn, buf)
					got <- buf
					_, _ = conn.Write(tc.reply)
				})
				h := startLaunchHarness(t)

				launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
					Raw:         []byte("PING"),
					LaunchpadID: h.launchpadID,
					Mode:        domain.LaunchModeRaw,
					Target:      &domain.LaunchTarget{Host: origin.host, Port: origin.port},
				})
				if err != nil || launch.Status != domain.LaunchCompleted {
					t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
				}
				stored, err := h.repository.GetRequestResponseRow(launch.ID)
				if err != nil {
					t.Fatalf("reading stored pair: %v", err)
				}
				if !bytes.Equal(stored.Response.Raw, tc.reply) {
					t.Fatalf("fallback response raw\nwanted:\n%q\ngot:\n%q", tc.reply, stored.Response.Raw)
				}
				if stored.Response.Status != "" || stored.Response.StatusCode != 0 || stored.Response.ContentType != "" || stored.Response.Length != strconv.Itoa(len(tc.reply)) {
					t.Fatalf("fallback response columns\nwanted:\nstatus='' code=0 ct='' len=%d\ngot:\nstatus=%q code=%d ct=%q len=%q",
						len(tc.reply), stored.Response.Status, stored.Response.StatusCode, stored.Response.ContentType, stored.Response.Length)
				}
			})
		}
	})

	t.Run("should complete immediately with no response stored when read_timeout is 0", func(t *testing.T) {
		t.Parallel()
		holdOpen := make(chan struct{})
		t.Cleanup(func() { close(holdOpen) })
		origin := newScriptedRawOrigin(t, func(conn net.Conn, got chan<- []byte) {
			buf := make([]byte, 7)
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			got <- buf
			<-holdOpen
		})
		h := startLaunchHarness(t)

		zero := time.Duration(0)
		start := time.Now()
		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte("PARTIAL"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: origin.host, Port: origin.port},
			ReadTimeout: &zero,
		})
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
		}
		if elapsed := time.Since(start); elapsed > 1500*time.Millisecond {
			t.Fatalf("write-only raw launch took %v, expected immediate completion", elapsed)
		}
		if gotWire := origin.nextReceived(t); string(gotWire) != "PARTIAL" {
			t.Fatalf("origin wire\nwanted:\nPARTIAL\ngot:\n%q", gotWire)
		}

		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		if !stored.Response.RespondedAt.IsZero() || len(stored.Response.Raw) != 0 {
			t.Fatalf("expected no response stored for read_timeout=0, got RespondedAt=%v Raw=%q", stored.Response.RespondedAt, stored.Response.Raw)
		}
		if _, exists := stored.Metadata["raw_response_timed_out"]; exists {
			t.Fatalf("did not expect raw_response_timed_out for read_timeout=0, got %#v", stored.Metadata["raw_response_timed_out"])
		}
	})

	t.Run("should record raw_response_timed_out with no response stored when positive read_timeout expires with 0 bytes", func(t *testing.T) {
		t.Parallel()
		holdOpen := make(chan struct{})
		t.Cleanup(func() { close(holdOpen) })
		origin := newScriptedRawOrigin(t, func(conn net.Conn, got chan<- []byte) {
			buf := make([]byte, 5)
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			got <- buf
			<-holdOpen
		})
		h := startLaunchHarness(t)

		timeout := 150 * time.Millisecond
		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte("STALL"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: origin.host, Port: origin.port},
			ReadTimeout: &timeout,
		})
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
		}
		if gotWire := origin.nextReceived(t); string(gotWire) != "STALL" {
			t.Fatalf("origin wire\nwanted:\nSTALL\ngot:\n%q", gotWire)
		}

		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		if !stored.Response.RespondedAt.IsZero() || len(stored.Response.Raw) != 0 {
			t.Fatalf("expected no response stored on 0-byte timeout, got RespondedAt=%v Raw=%q", stored.Response.RespondedAt, stored.Response.Raw)
		}
		if timedOut, _ := stored.Metadata["raw_response_timed_out"].(bool); !timedOut {
			t.Fatalf("metadata.raw_response_timed_out\nwanted:\ntrue\ngot:\n%#v", stored.Metadata["raw_response_timed_out"])
		}
	})

	t.Run("should bound non-HTTP reply by positive read_timeout when bytes arrived", func(t *testing.T) {
		t.Parallel()
		holdOpen := make(chan struct{})
		t.Cleanup(func() { close(holdOpen) })
		origin := newScriptedRawOrigin(t, func(conn net.Conn, got chan<- []byte) {
			buf := make([]byte, 4)
			_, _ = io.ReadFull(conn, buf)
			got <- buf
			_, _ = conn.Write([]byte("chunk1"))
			<-holdOpen
		})
		h := startLaunchHarness(t)

		timeout := 200 * time.Millisecond
		start := time.Now()
		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte("FAST"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: origin.host, Port: origin.port},
			ReadTimeout: &timeout,
		})
		elapsed := time.Since(start)
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
		}
		if elapsed > 1200*time.Millisecond {
			t.Fatalf("expected read_timeout 200ms to finish before 2s settle, took %v", elapsed)
		}
		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		if string(stored.Response.Raw) != "chunk1" || stored.Response.Status != "" || stored.Response.StatusCode != 0 || stored.Response.Length != "6" {
			t.Fatalf("stored partial non-HTTP reply\nwanted:\n'chunk1' status='' code=0 len=6\ngot:\n%q status=%q code=%d len=%q",
				stored.Response.Raw, stored.Response.Status, stored.Response.StatusCode, stored.Response.Length)
		}
		if _, exists := stored.Metadata["raw_response_timed_out"]; exists {
			t.Fatalf("did not expect raw_response_timed_out when bytes arrived, got %#v", stored.Metadata["raw_response_timed_out"])
		}
	})
}

func TestProxy_RawLaunch_ProxyBehaviorAndSkippedHooks(t *testing.T) {
	t.Parallel()

	t.Run("should refuse loop targeting proxy listener with 502 proxy error response and upstream_error", func(t *testing.T) {
		t.Parallel()
		h := startLaunchHarness(t)
		proxyPort, err := strconv.Atoi(h.proxy.Port)
		if err != nil {
			t.Fatalf("parsing proxy port: %v", err)
		}

		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte("GET /loop HTTP/1.1\r\nHost: loop.internal\r\n\r\n"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: h.proxy.Addr, Port: proxyPort, TLS: false},
		})
		if err != nil {
			t.Fatalf("LaunchSyncWithOptions() error: %v", err)
		}
		if launch.Status != domain.LaunchFailed || launch.Reason != domain.LaunchReasonUpstreamError {
			t.Fatalf("loop launch\nwanted:\nfailed (upstream_error)\ngot:\n%+v", launch)
		}
		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		if stored.Response.StatusCode != http.StatusBadGateway {
			t.Fatalf("loop response status\nwanted:\n502\ngot:\n%d", stored.Response.StatusCode)
		}
		if proxyErr, _ := stored.Metadata["proxy_error"].(string); !strings.Contains(proxyErr, "loops back") {
			t.Fatalf("metadata.proxy_error\nwanted:\nloops back\ngot:\n%q", proxyErr)
		}
	})

	t.Run("should apply matching waypoint to dial address without mutating payload Host", func(t *testing.T) {
		t.Parallel()
		payload := []byte("GET /wp HTTP/1.1\r\nHost: untouched.internal\r\nX: 1\r\n\r\n")
		origin := newScriptedRawOrigin(t, func(conn net.Conn, got chan<- []byte) {
			buf := make([]byte, len(payload))
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			got <- buf
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		})
		h := startLaunchHarness(t)
		h.proxy.waypointMu.Lock()
		h.proxy.Waypoints["virtual.example:8080"] = origin.addr
		h.proxy.waypointMu.Unlock()

		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         payload,
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: "virtual.example", Port: 8080, TLS: false},
		})
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
		}
		if gotWire := origin.nextReceived(t); !bytes.Equal(gotWire, payload) {
			t.Fatalf("origin wire\nwanted:\n%q\ngot:\n%q", payload, gotWire)
		}
		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		if stored.Metadata["original_host"] != "virtual.example:8080" || stored.Metadata["override_host"] != origin.addr {
			t.Fatalf("waypoint metadata\nwanted:\noriginal_host=virtual.example:8080 override_host=%s\ngot:\noriginal_host=%#v override_host=%#v",
				origin.addr, stored.Metadata["original_host"], stored.Metadata["override_host"])
		}
		if !bytes.Equal(stored.Request.Raw, payload) {
			t.Fatalf("stored raw request should keep original payload, got %q", stored.Request.Raw)
		}
	})

	t.Run("should route through selected upstream proxy and fail closed when unreachable", func(t *testing.T) {
		t.Parallel()
		payload := []byte("GET /via-up HTTP/1.1\r\nHost: origin.internal\r\n\r\n")
		origin := newScriptedRawOrigin(t, func(conn net.Conn, got chan<- []byte) {
			buf := make([]byte, len(payload))
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			got <- buf
			_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok")
		})
		upstream := upstreamtest.NewHTTP(t)
		h := startLaunchHarness(t)
		cfg, err := ReadConfig(h.proxy.ConfigDir)
		if err != nil {
			t.Fatalf("ReadConfig: %v", err)
		}
		for _, entry := range []UpstreamProxyConfig{
			{Name: "corp", URL: upstream.URL("http", "", "")},
			{Name: "broken", URL: "http://127.0.0.1:1"},
		} {
			if err := cfg.AddUpstreamProxy(entry); err != nil {
				t.Fatalf("AddUpstreamProxy(%s): %v", entry.Name, err)
			}
		}
		h.proxy.SelectUpstreamProxy("corp")

		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         payload,
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		})
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("routed launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
		}
		if gotWire := origin.nextReceived(t); !bytes.Equal(gotWire, payload) {
			t.Fatalf("origin wire\nwanted:\n%q\ngot:\n%q", payload, gotWire)
		}
		if targets := upstream.Targets(); len(targets) != 1 || targets[0] != origin.addr {
			t.Fatalf("upstream proxy targets\nwanted:\n[%s]\ngot:\n%v", origin.addr, targets)
		}
		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		if stored.Route == nil || stored.Route.Name != "corp" || stored.Route.Address != upstream.URL("http", "", "") {
			t.Fatalf("stored route snapshot\nwanted:\ncorp %s\ngot:\n%+v", upstream.URL("http", "", ""), stored.Route)
		}

		// Fail closed when upstream proxy is broken/unreachable.
		h.proxy.SelectUpstreamProxy("broken")
		failed, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         payload,
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		})
		if err != nil {
			t.Fatalf("failed launch error: %v", err)
		}
		if failed.Status != domain.LaunchFailed || failed.Reason != domain.LaunchReasonUpstreamError {
			t.Fatalf("broken upstream launch\nwanted:\nfailed (upstream_error)\ngot:\n%+v", failed)
		}
		failedRow, err := h.repository.GetRequestResponseRow(failed.ID)
		if err != nil {
			t.Fatalf("reading failed pair: %v", err)
		}
		if failedRow.Response.StatusCode != http.StatusBadGateway {
			t.Fatalf("broken upstream status\nwanted:\n502\ngot:\n%d", failedRow.Response.StatusCode)
		}
		if failedRow.Route == nil || failedRow.Route.Name != "broken" {
			t.Fatalf("broken upstream route snapshot\nwanted:\nbroken\ngot:\n%+v", failedRow.Route)
		}
	})

	t.Run("should perform origin TLS with SNI, record origin_certificate_error and origin_outdated_tls", func(t *testing.T) {
		t.Parallel()
		// Part A: TLS with custom SNI and self-signed cert error recorded.
		cert := newSelfSigned(t, "front-raw.example", time.Now().Add(24*time.Hour))
		origin := newTLSWireOrigin(t, cert)
		h := startLaunchHarness(t, WithTLS())

		payload := []byte("GET /tls HTTP/1.1\r\nHost: spoofed.internal\r\n\r\n")
		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         payload,
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target: &domain.LaunchTarget{
				Host: origin.host,
				Port: origin.port,
				TLS:  true,
				SNI:  "front-raw.example",
			},
		})
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("tls launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
		}
		gotReq, gotSNI := origin.received(t)
		if gotSNI != "front-raw.example" || gotReq != string(payload) {
			t.Fatalf("origin TLS\nwanted:\nSNI=front-raw.example req=%q\ngot:\nSNI=%q req=%q", payload, gotSNI, gotReq)
		}
		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		if certErr, _ := stored.Metadata["origin_certificate_error"].(string); certErr == "" {
			t.Fatalf("expected origin_certificate_error for self-signed cert, got %#v", stored.Metadata["origin_certificate_error"])
		}

		// Part B: Outdated TLS 1.1 origin records origin_outdated_tls.
		legacyOrigin, _ := newOriginWithTLS(t, &tls.Config{
			MinVersion: tls.VersionTLS11,
			MaxVersion: tls.VersionTLS11,
		})
		legacyHost, legacyPortStr, _ := net.SplitHostPort(legacyOrigin.Listener.Addr().String())
		legacyPort, _ := strconv.Atoi(legacyPortStr)

		legacyLaunch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         []byte("GET /legacy HTTP/1.1\r\nHost: legacy.internal\r\n\r\n"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: legacyHost, Port: legacyPort, TLS: true},
		})
		if err != nil || legacyLaunch.Status != domain.LaunchCompleted {
			t.Fatalf("legacy TLS launch\nwanted:\ncompleted\ngot:\n%+v %v", legacyLaunch, err)
		}
		legacyStored, err := h.repository.GetRequestResponseRow(legacyLaunch.ID)
		if err != nil {
			t.Fatalf("reading legacy stored pair: %v", err)
		}
		if got := legacyStored.Metadata["origin_outdated_tls"]; got != "TLS 1.1" {
			t.Fatalf("origin_outdated_tls\nwanted:\nTLS 1.1\ngot:\n%#v", got)
		}
		if certErr, _ := legacyStored.Metadata["origin_certificate_error"].(string); certErr == "" {
			t.Fatalf("expected origin_certificate_error on legacy self-signed cert, got %#v", legacyStored.Metadata["origin_certificate_error"])
		}
	})

	t.Run("should skip Lua hooks, Checkpoint holds, Marasi pages, and WebSocket hijack", func(t *testing.T) {
		t.Parallel()
		wsUpgrade := []byte("GET /ws HTTP/1.1\r\nHost: marasi\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
		origin := newScriptedRawOrigin(t, func(conn net.Conn, got chan<- []byte) {
			buf := make([]byte, len(wsUpgrade))
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			got <- buf
			_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")
		})
		h := startLaunchHarness(t)
		// Enable global Checkpoint intercept and a Lua workshop that drops everything.
		h.proxy.SetIntercept(true)
		h.workshop(t, `
			function processRequest(request)
				request:set_header("X-Lua-Req", "ran")
				request:drop()
			end
			function processResponse(response)
				response:set_header("X-Lua-Res", "ran")
				response:drop()
			end
		`)

		launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
			Raw:         wsUpgrade,
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: origin.host, Port: origin.port, TLS: false},
		})
		if err != nil || launch.Status != domain.LaunchCompleted {
			t.Fatalf("raw launch with hooks/checkpoint enabled\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
		}
		if gotWire := origin.nextReceived(t); !bytes.Equal(gotWire, wsUpgrade) {
			t.Fatalf("origin should receive exact bytes without Marasi pages or Lua mutation\nwanted:\n%q\ngot:\n%q", wsUpgrade, gotWire)
		}
		stored, err := h.repository.GetRequestResponseRow(launch.ID)
		if err != nil {
			t.Fatalf("reading stored pair: %v", err)
		}
		if stored.Response.StatusCode != http.StatusSwitchingProtocols {
			t.Fatalf("stored 101 status\nwanted:\n101\ngot:\n%d", stored.Response.StatusCode)
		}
		if conn, ok := h.proxy.WebSocketRegistry.GetByRequestID(launch.ID); ok {
			t.Fatalf("raw launch must skip WebSocket hijack, found connection: %+v", conn)
		}
	})

	t.Run("should participate in launch registry, cancellation, and pending-launch delete/unlink guards", func(t *testing.T) {
		t.Parallel()
		connected := make(chan struct{})
		originClosed := make(chan struct{})
		origin := newScriptedRawOrigin(t, func(conn net.Conn, got chan<- []byte) {
			buf := make([]byte, 5)
			if _, err := io.ReadFull(conn, buf); err != nil {
				return
			}
			close(connected)
			// Block reading until proxy cancels and closes socket.
			_, _ = io.Copy(io.Discard, conn)
			close(originClosed)
		})
		h := startLaunchHarness(t)

		launchID, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:         []byte("WAIT!"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: origin.host, Port: origin.port},
		})
		if err != nil {
			t.Fatalf("LaunchWithOptions() error: %v", err)
		}

		select {
		case <-connected:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for raw launch to reach origin")
		}

		// Launch is pending in registry; delete and unlink are refused.
		pending := h.proxy.Launches()
		if len(pending) != 1 || pending[0].ID != launchID || pending[0].Status != domain.LaunchPending {
			t.Fatalf("pending launches\nwanted:\n[%s pending]\ngot:\n%+v", launchID, pending)
		}
		if err := h.proxy.DeleteLaunchpad(h.launchpadID); !errors.Is(err, domain.ErrLaunchPending) {
			t.Fatalf("DeleteLaunchpad while raw launch pending\nwanted:\nErrLaunchPending\ngot:\n%v", err)
		}
		if err := h.proxy.UnlinkRequestFromLaunchpad(launchID, h.launchpadID); !errors.Is(err, domain.ErrLaunchPending) {
			t.Fatalf("UnlinkRequestFromLaunchpad while raw launch pending\nwanted:\nErrLaunchPending\ngot:\n%v", err)
		}

		// Cancel closes origin socket and finishes launch as cancelled with no response stored.
		cancelled, err := h.proxy.CancelLaunch(launchID)
		if err != nil || cancelled.Status != domain.LaunchCancelled {
			t.Fatalf("CancelLaunch\nwanted:\ncancelled\ngot:\n%+v %v", cancelled, err)
		}
		select {
		case <-originClosed:
		case <-time.After(5 * time.Second):
			t.Fatal("expected CancelLaunch to close raw launch origin socket")
		}
		select {
		case final := <-h.finished:
			if final.ID != launchID || final.Status != domain.LaunchCancelled {
				t.Fatalf("final launch event\nwanted:\ncancelled\ngot:\n%+v", final)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for OnLaunchFinished")
		}
		stored, err := h.repository.GetRequestResponseRow(launchID)
		if err != nil {
			t.Fatalf("reading cancelled pair: %v", err)
		}
		if !stored.Response.RespondedAt.IsZero() {
			t.Fatalf("expected no response stored for cancelled raw launch, got RespondedAt=%v", stored.Response.RespondedAt)
		}
	})

	t.Run("should reject invalid raw launch options before creating a launch", func(t *testing.T) {
		t.Parallel()
		h := startLaunchHarness(t)
		neg := -1 * time.Millisecond
		pos := 100 * time.Millisecond

		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:         []byte("abc"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
		}); !errors.Is(err, domain.ErrInvalidLaunchTarget) {
			t.Fatalf("raw launch without target\nwanted:\nErrInvalidLaunchTarget\ngot:\n%v", err)
		}
		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:         []byte("abc"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeRaw,
			Target:      &domain.LaunchTarget{Host: "127.0.0.1", Port: 80},
			ReadTimeout: &neg,
		}); err == nil {
			t.Fatal("expected error for negative ReadTimeout")
		}
		if _, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw:         []byte("GET / HTTP/1.1\r\nHost: example.com\r\n\r\n"),
			LaunchpadID: h.launchpadID,
			Mode:        domain.LaunchModeNormal,
			ReadTimeout: &pos,
		}); err == nil {
			t.Fatal("expected error for ReadTimeout in normal mode")
		}
		if got := h.proxy.Launches(); len(got) != 0 {
			t.Fatalf("expected no pending launches, got %+v", got)
		}
	})
}
