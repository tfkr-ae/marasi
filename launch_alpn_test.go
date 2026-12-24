package marasi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/internal/h1"
	"golang.org/x/net/http2"
)

// TLS extension numbers a ClientHello carries for ALPN and Chrome's two
// application settings (ALPS) extensions.
const (
	alpnExtensionID    = 16
	oldALPSExtensionID = 17513
	newALPSExtensionID = 17613
)

// alpnHello is what one ClientHello offered an frameOrigin.
type alpnHello struct {
	protocols  []string
	extensions []uint16
}

// frameOrigin is a TLS origin that records each ClientHello and answers a
// connection that opens with the HTTP/2 preface with its own SETTINGS frame and
// any PING after it with an acknowledgement, and any other with HTTP/1.1.
type frameOrigin struct {
	host   string
	port   int
	hellos chan alpnHello
}

// h2ClientOpening is a hand-written HTTP/2 client preface with an empty
// SETTINGS frame, and originSettings the SETTINGS frame frameOrigin answers.
var (
	h2ClientOpening = []byte(http2.ClientPreface + "\x00\x00\x00\x04\x00\x00\x00\x00\x00")
	originSettings  = []byte("\x00\x00\x06\x04\x00\x00\x00\x00\x00\x00\x03\x00\x00\x00\x07")
	h2Ping          = []byte("\x00\x00\x08\x06\x00\x00\x00\x00\x00marasi!!")
	h2PingAck       = []byte("\x00\x00\x08\x06\x01\x00\x00\x00\x00marasi!!")
)

func newFrameOrigin(t *testing.T, config *tls.Config) *frameOrigin {
	t.Helper()
	origin := &frameOrigin{hellos: make(chan alpnHello, 8)}
	config.Certificates = []tls.Certificate{newSelfSigned(t, "127.0.0.1", time.Now().Add(time.Hour))}
	config.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		origin.hellos <- alpnHello{protocols: hello.SupportedProtos, extensions: hello.Extensions}
		return nil, nil
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", config)
	if err != nil {
		t.Fatalf("listening for the ALPN origin: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	origin.host, origin.port = splitHostPortInt(t, ln.Addr().String())
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveFrameOrigin(conn)
		}
	}()
	return origin
}

func serveFrameOrigin(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	if start, err := br.Peek(4); err != nil || string(start) != "PRI " {
		for {
			if _, err := h1.ReadRequestHead(br); err != nil {
				return
			}
			if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"); err != nil {
				return
			}
		}
	}
	opening := make([]byte, len(h2ClientOpening))
	if _, err := io.ReadFull(br, opening); err != nil || !bytes.Equal(opening, h2ClientOpening) {
		return
	}
	_, _ = conn.Write(originSettings)
	ping := make([]byte, len(h2Ping))
	for {
		if _, err := io.ReadFull(br, ping); err != nil || !bytes.Equal(ping, h2Ping) {
			return
		}
		_, _ = conn.Write(h2PingAck)
	}
}

func (o *frameOrigin) nextHello(t *testing.T) alpnHello {
	t.Helper()
	select {
	case hello := <-o.hellos:
		return hello
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a ClientHello")
		return alpnHello{}
	}
}

func (o *frameOrigin) target(alpn []string) domain.LaunchTarget {
	return domain.LaunchTarget{Host: o.host, Port: o.port, TLS: true, ALPN: alpn}
}

// launchRaw sends raw to target, or over connection when it is not nil, and
// returns the stored pair.
func launchRaw(t *testing.T, h *launchHarness, raw []byte, target *domain.LaunchTarget, connection *uuid.UUID) *domain.RequestResponseRow {
	t.Helper()
	readTimeout := 300 * time.Millisecond
	launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
		Raw: raw, LaunchpadID: h.launchpadID, Mode: domain.LaunchModeRaw,
		Target: target, ConnectionID: connection, ReadTimeout: &readTimeout,
	})
	if err != nil || launch.Status != domain.LaunchCompleted {
		t.Fatalf("raw launch\nwanted:\ncompleted\ngot:\n%+v %v", launch, err)
	}
	stored, err := h.repository.GetRequestResponseRow(launch.ID)
	if err != nil {
		t.Fatalf("reading stored pair: %v", err)
	}
	return stored
}

// assertALPNMetadata checks the offered list and the origin's choice on a
// stored pair.
func assertALPNMetadata(t *testing.T, metadata map[string]any, offered []any, negotiated string) {
	t.Helper()
	target, _ := metadata["target"].(map[string]any)
	if !reflect.DeepEqual(target["alpn"], offered) || metadata["negotiated_alpn"] != negotiated {
		t.Fatalf("\nwanted:\ntarget.alpn %#v negotiated_alpn %q\ngot:\ntarget.alpn %#v negotiated_alpn %#v", offered, negotiated, target["alpn"], metadata["negotiated_alpn"])
	}
}

func TestProxy_RawLaunch_ALPN(t *testing.T) {
	t.Parallel()

	t.Run("should offer the list and store the origin's HTTP/2 frames as raw bytes", func(t *testing.T) {
		t.Parallel()
		origin := newFrameOrigin(t, &tls.Config{NextProtos: []string{"h2", "http/1.1"}})
		h := startLaunchHarness(t)
		target := origin.target([]string{"h2"})
		stored := launchRaw(t, h, h2ClientOpening, &target, nil)

		if got := origin.nextHello(t).protocols; !slices.Equal(got, []string{"h2"}) {
			t.Fatalf("offered ALPN\nwanted:\n[h2]\ngot:\n%v", got)
		}
		if !bytes.Equal(stored.Response.Raw, originSettings) {
			t.Fatalf("stored response\nwanted:\n%x\ngot:\n%x", originSettings, []byte(stored.Response.Raw))
		}
		if !bytes.Equal(stored.Request.Raw, h2ClientOpening) {
			t.Fatalf("stored request\nwanted:\n%x\ngot:\n%x", h2ClientOpening, []byte(stored.Request.Raw))
		}
		assertALPNMetadata(t, stored.Metadata, []any{"h2"}, "h2")
	})

	t.Run("should offer several protocols in order and record the one the origin chose", func(t *testing.T) {
		t.Parallel()
		origin := newFrameOrigin(t, &tls.Config{NextProtos: []string{"acme/1"}})
		h := startLaunchHarness(t)
		target := origin.target([]string{"h2", "acme/1", "http/1.1"})
		stored := launchRaw(t, h, []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), &target, nil)
		if got := origin.nextHello(t).protocols; !slices.Equal(got, target.ALPN) {
			t.Fatalf("offered ALPN\nwanted:\n%v\ngot:\n%v", target.ALPN, got)
		}
		assertALPNMetadata(t, stored.Metadata, []any{"h2", "acme/1", "http/1.1"}, "acme/1")
	})

	t.Run("should complete and record an empty choice when the origin chooses none", func(t *testing.T) {
		t.Parallel()
		origin := newFrameOrigin(t, &tls.Config{})
		h := startLaunchHarness(t)
		target := origin.target([]string{"h2"})
		stored := launchRaw(t, h, []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), &target, nil)
		if stored.Response.StatusCode != http.StatusOK {
			t.Fatalf("status\nwanted:\n200\ngot:\n%d", stored.Response.StatusCode)
		}
		assertALPNMetadata(t, stored.Metadata, []any{"h2"}, "")
	})

	t.Run("should record the choice when no response is stored", func(t *testing.T) {
		t.Parallel()
		origin := newFrameOrigin(t, &tls.Config{NextProtos: []string{"h2"}})
		h := startLaunchHarness(t)
		target := origin.target([]string{"h2"})
		stored := launchRaw(t, h, h2ClientOpening[:10], &target, nil)
		if len(stored.Response.Raw) != 0 {
			t.Fatalf("stored response\nwanted:\nnone\ngot:\n%x", []byte(stored.Response.Raw))
		}
		assertALPNMetadata(t, stored.Metadata, []any{"h2"}, "h2")
	})

	t.Run("should send no ALPN extension for an empty list", func(t *testing.T) {
		t.Parallel()
		origin := newFrameOrigin(t, &tls.Config{NextProtos: []string{"h2", "http/1.1"}})
		h := startLaunchHarness(t)
		target := origin.target([]string{})
		stored := launchRaw(t, h, []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), &target, nil)
		hello := origin.nextHello(t)
		for _, id := range []uint16{alpnExtensionID, oldALPSExtensionID, newALPSExtensionID} {
			if slices.Contains(hello.extensions, id) {
				t.Fatalf("ClientHello extensions\nwanted:\nno %d\ngot:\n%v", id, hello.extensions)
			}
		}
		assertALPNMetadata(t, stored.Metadata, []any{}, "")
	})

	t.Run("should offer http/1.1 alone and record nothing new without a list", func(t *testing.T) {
		t.Parallel()
		origin := newFrameOrigin(t, &tls.Config{NextProtos: []string{"h2", "http/1.1"}})
		h := startLaunchHarness(t)
		target := origin.target(nil)
		stored := launchRaw(t, h, []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), &target, nil)
		if got := origin.nextHello(t).protocols; !slices.Equal(got, []string{"http/1.1"}) {
			t.Fatalf("offered ALPN\nwanted:\n[http/1.1]\ngot:\n%v", got)
		}
		metadataTarget, _ := stored.Metadata["target"].(map[string]any)
		_, hasList := metadataTarget["alpn"]
		_, hasChoice := stored.Metadata["negotiated_alpn"]
		if hasList || hasChoice {
			t.Fatalf("metadata\nwanted:\nno alpn fields\ngot:\n%#v", stored.Metadata)
		}
	})

	t.Run("should offer the same list on the outdated TLS retry", func(t *testing.T) {
		t.Parallel()
		for _, alpn := range [][]string{{"h2", "acme/1"}, {}} {
			origin := newFrameOrigin(t, &tls.Config{MinVersion: tls.VersionTLS11, MaxVersion: tls.VersionTLS11, NextProtos: []string{"h2"}})
			h := startLaunchHarness(t)
			target := origin.target(alpn)
			stored := launchRaw(t, h, []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), &target, nil)
			for _, attempt := range []string{"first handshake", "retry"} {
				if got := origin.nextHello(t).protocols; !slices.Equal(got, alpn) {
					t.Fatalf("%s offered ALPN\nwanted:\n%v\ngot:\n%v", attempt, alpn, got)
				}
			}
			if got := stored.Metadata["origin_outdated_tls"]; got != "TLS 1.1" {
				t.Fatalf("origin_outdated_tls\nwanted:\nTLS 1.1\ngot:\n%v", got)
			}
		}
	})

	t.Run("should carry the longest list it accepts", func(t *testing.T) {
		t.Parallel()
		origin := newFrameOrigin(t, &tls.Config{NextProtos: []string{"h2"}})
		h := startLaunchHarness(t)
		alpn := slices.Repeat([]string{strings.Repeat("a", 255)}, 127)
		alpn = append(alpn, "h2")
		target := origin.target(alpn)
		stored := launchRaw(t, h, h2ClientOpening, &target, nil)
		if got := origin.nextHello(t).protocols; !slices.Equal(got, alpn) || stored.Metadata["negotiated_alpn"] != "h2" {
			t.Fatalf("\nwanted:\n%d protocols offered and h2 chosen\ngot:\n%d and %v", len(alpn), len(got), stored.Metadata["negotiated_alpn"])
		}
	})

	t.Run("should refuse a list on a normal launch and without TLS", func(t *testing.T) {
		t.Parallel()
		h := startLaunchHarness(t)
		for name, options := range map[string]domain.LaunchOptions{
			"normal launch": {Mode: domain.LaunchModeNormal, Target: &domain.LaunchTarget{Host: "127.0.0.1", TLS: true, ALPN: []string{"h2"}}},
			"no TLS":        {Mode: domain.LaunchModeRaw, Target: &domain.LaunchTarget{Host: "127.0.0.1", ALPN: []string{}}},
		} {
			options.Raw = []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n")
			options.LaunchpadID = h.launchpadID
			if _, err := h.proxy.LaunchWithOptions(options); !errors.Is(err, domain.ErrInvalidLaunchALPN) {
				t.Fatalf("%s\nwanted:\n%v\ngot:\n%v", name, domain.ErrInvalidLaunchALPN, err)
			}
		}
	})
}

func TestProxy_LaunchConnection_ALPN(t *testing.T) {
	t.Parallel()

	open := func(t *testing.T, h *launchHarness, target domain.LaunchTarget) domain.LaunchConnection {
		t.Helper()
		lc, err := h.proxy.OpenLaunchConnection(context.Background(), domain.LaunchConnectionOptions{Target: target})
		if err != nil {
			t.Fatalf("opening launch connection: %v", err)
		}
		return lc
	}
	assertNegotiated := func(t *testing.T, lc domain.LaunchConnection, want string) {
		t.Helper()
		if lc.NegotiatedALPN == nil || *lc.NegotiatedALPN != want {
			t.Fatalf("negotiated ALPN\nwanted:\n%q\ngot:\n%v", want, lc.NegotiatedALPN)
		}
	}

	t.Run("should carry hand-written HTTP/2 frames across raw launches and refuse a normal launch", func(t *testing.T) {
		t.Parallel()
		origin := newFrameOrigin(t, &tls.Config{NextProtos: []string{"h2"}})
		opened := make(chan domain.LaunchConnection, 1)
		closed := make(chan domain.LaunchConnection, 1)
		h := startLaunchHarness(t,
			WithLaunchConnectionOpenedHandler(func(lc domain.LaunchConnection) { opened <- lc }),
			WithLaunchConnectionClosedHandler(func(lc domain.LaunchConnection) { closed <- lc }),
		)
		lc := open(t, h, origin.target([]string{"h2"}))
		assertNegotiated(t, lc, "h2")
		assertNegotiated(t, <-opened, "h2")
		if got := origin.nextHello(t).protocols; !slices.Equal(got, []string{"h2"}) {
			t.Fatalf("offered ALPN\nwanted:\n[h2]\ngot:\n%v", got)
		}

		first := launchRaw(t, h, h2ClientOpening, nil, &lc.ID)
		if !bytes.Equal(first.Response.Raw, originSettings) {
			t.Fatalf("first response\nwanted:\n%x\ngot:\n%x", originSettings, []byte(first.Response.Raw))
		}
		assertALPNMetadata(t, first.Metadata, []any{"h2"}, "h2")

		_, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw: []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), LaunchpadID: h.launchpadID, ConnectionID: &lc.ID,
		})
		if !errors.Is(err, domain.ErrLaunchConnectionProtocolMismatch) {
			t.Fatalf("normal launch\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionProtocolMismatch, err)
		}

		// The refusal wrote nothing and left the connection usable.
		second := launchRaw(t, h, h2Ping, nil, &lc.ID)
		if !bytes.Equal(second.Response.Raw, h2PingAck) {
			t.Fatalf("second response\nwanted:\n%x\ngot:\n%x", h2PingAck, []byte(second.Response.Raw))
		}
		assertALPNMetadata(t, second.Metadata, []any{"h2"}, "h2")

		if _, err := h.proxy.CloseLaunchConnection(lc.ID); err != nil {
			t.Fatalf("closing launch connection: %v", err)
		}
		assertNegotiated(t, <-closed, "h2")
	})

	t.Run("should carry a normal launch when the origin chose HTTP/1.x or none", func(t *testing.T) {
		t.Parallel()
		for _, choice := range []string{"http/1.1", "http/1.0", ""} {
			config := &tls.Config{}
			if choice != "" {
				config.NextProtos = []string{choice}
			}
			origin := newFrameOrigin(t, config)
			h := startLaunchHarness(t)
			lc := open(t, h, origin.target([]string{"h2", "http/1.1", "http/1.0"}))
			assertNegotiated(t, lc, choice)
			launch, err := h.proxy.LaunchSyncWithOptions(context.Background(), domain.LaunchOptions{
				Raw: []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), LaunchpadID: h.launchpadID, ConnectionID: &lc.ID,
			})
			if err != nil || launch.Status != domain.LaunchCompleted {
				t.Fatalf("normal launch over %q\nwanted:\ncompleted\ngot:\n%+v %v", choice, launch, err)
			}
			stored, err := h.repository.GetRequestResponseRow(launch.ID)
			if err != nil {
				t.Fatalf("reading stored pair: %v", err)
			}
			assertALPNMetadata(t, stored.Metadata, []any{"h2", "http/1.1", "http/1.0"}, choice)
		}
	})

	t.Run("should refuse a normal launch when the origin chose another protocol", func(t *testing.T) {
		t.Parallel()
		origin := newFrameOrigin(t, &tls.Config{NextProtos: []string{"acme/1"}})
		h := startLaunchHarness(t)
		lc := open(t, h, origin.target([]string{"acme/1"}))
		_, err := h.proxy.LaunchWithOptions(domain.LaunchOptions{
			Raw: []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"), LaunchpadID: h.launchpadID, ConnectionID: &lc.ID,
		})
		if !errors.Is(err, domain.ErrLaunchConnectionProtocolMismatch) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", domain.ErrLaunchConnectionProtocolMismatch, err)
		}
	})

	t.Run("should offer http/1.1 alone and report no choice without a list", func(t *testing.T) {
		t.Parallel()
		origin := newFrameOrigin(t, &tls.Config{NextProtos: []string{"h2", "http/1.1"}})
		h := startLaunchHarness(t)
		lc := open(t, h, origin.target(nil))
		if got := origin.nextHello(t).protocols; !slices.Equal(got, []string{"http/1.1"}) || lc.NegotiatedALPN != nil {
			t.Fatalf("\nwanted:\n[http/1.1] and no choice\ngot:\n%v %v", got, lc.NegotiatedALPN)
		}
	})
}
