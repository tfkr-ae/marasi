package service

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

type scriptedH2Origin struct {
	host       string
	port       int
	accepts    atomic.Int32
	streams    chan uint32
	holdStream chan struct{}
	goAwayNow  chan struct{}
	connsMu    sync.Mutex
	conns      []net.Conn
}

func startScriptedH2Origin(t *testing.T, useTLS bool, alpn []string) *scriptedH2Origin {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening scripted h2 origin: %v", err)
	}
	if useTLS {
		cert := selfSignedServiceCert(t)
		ln = tls.NewListener(ln, &tls.Config{
			Certificates: []tls.Certificate{cert},
			NextProtos:   alpn,
		})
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
	origin := &scriptedH2Origin{
		host:       host,
		port:       port,
		streams:    make(chan uint32, 16),
		holdStream: make(chan struct{}),
		goAwayNow:  make(chan struct{}),
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			origin.accepts.Add(1)
			origin.connsMu.Lock()
			origin.conns = append(origin.conns, conn)
			origin.connsMu.Unlock()
			go origin.serve(conn)
		}
	}()
	return origin
}

func (o *scriptedH2Origin) serve(conn net.Conn) {
	defer conn.Close()
	if tlsConn, ok := conn.(*tls.Conn); ok {
		if err := tlsConn.Handshake(); err != nil {
			return
		}
	}
	preface := make([]byte, len(http2.ClientPreface))
	if _, err := io.ReadFull(conn, preface); err != nil || string(preface) != http2.ClientPreface {
		return
	}
	var wmu sync.Mutex
	framer := http2.NewFramer(conn, conn)
	framer.AllowIllegalWrites = true
	framer.ReadMetaHeaders = hpack.NewDecoder(4096, nil)

	writeFrame := func(fn func(*http2.Framer) error) error {
		wmu.Lock()
		defer wmu.Unlock()
		return fn(framer)
	}
	if err := writeFrame(func(f *http2.Framer) error { return f.WriteSettings() }); err != nil {
		return
	}
	go func() {
		<-o.goAwayNow
		_ = writeFrame(func(f *http2.Framer) error {
			return f.WriteGoAway(0, http2.ErrCodeNo, []byte("idle-bye"))
		})
	}()

	for {
		frame, err := framer.ReadFrame()
		if err != nil {
			return
		}
		switch f := frame.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = writeFrame(func(fr *http2.Framer) error { return fr.WriteSettingsAck() })
			}
		case *http2.MetaHeadersFrame:
			streamID := f.StreamID
			o.streams <- streamID
			go func(id uint32) {
				<-o.holdStream
				var buf []byte
				wmu.Lock()
				var block strings.Builder
				enc := hpack.NewEncoder(&block)
				_ = enc.WriteField(hpack.HeaderField{Name: ":status", Value: "200"})
				_ = enc.WriteField(hpack.HeaderField{Name: "content-type", Value: "text/plain"})
				buf = []byte(block.String())
				_ = framer.WriteHeaders(http2.HeadersFrameParam{
					StreamID:      id,
					BlockFragment: buf,
					EndHeaders:    true,
					EndStream:     false,
				})
				_ = framer.WriteData(id, true, []byte("stream-"+strconv.FormatUint(uint64(id), 10)))
				wmu.Unlock()
			}(streamID)
		}
	}
}

func selfSignedServiceCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generating key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"front.example"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("creating cert: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestLaunchConnectionH2ControlAPI(t *testing.T) {
	t.Parallel()

	launchpadID := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645904")

	t.Run("should open TLS h2 and plain h2c connections, reuse streams sequentially, and enforce busy/mismatch/closed", func(t *testing.T) {
		t.Parallel()
		tlsOrigin := startScriptedH2Origin(t, true, []string{"h2"})
		h2cOrigin := startScriptedH2Origin(t, false, nil)
		nonH2Origin := startScriptedH2Origin(t, true, []string{"http/1.1"})
		rawHost, rawPort := startScriptedTCPOrigin(t, func(conn net.Conn) {
			_, _ = io.Copy(io.Discard, conn)
		})

		server, _ := newLaunchConnectionServer(t, launchpadID)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		// Unsupported protocol -> 400 invalid_launch_connection_request.
		badProto := requestLaunchpad(server, http.MethodPost, "/launch/connection",
			`{"host":"`+h2cOrigin.host+`","port":`+strconv.Itoa(h2cOrigin.port)+`,"tls":false,"protocol":"h3"}`)
		if badProto.Code != http.StatusBadRequest || !strings.Contains(badProto.Body.String(), `"error":"invalid_launch_connection_request"`) {
			t.Fatalf("\nwanted:\n400 invalid_launch_connection_request\ngot:\n%d %s", badProto.Code, badProto.Body.String())
		}

		// Non-h2 TLS origin -> 502 upstream_error (no fallback).
		nonH2Resp := requestLaunchpad(server, http.MethodPost, "/launch/connection",
			`{"host":"`+nonH2Origin.host+`","port":`+strconv.Itoa(nonH2Origin.port)+`,"tls":true,"protocol":"h2"}`)
		if nonH2Resp.Code != http.StatusBadGateway || !strings.Contains(nonH2Resp.Body.String(), `"error":"upstream_error"`) {
			t.Fatalf("\nwanted:\n502 upstream_error\ngot:\n%d %s", nonH2Resp.Code, nonH2Resp.Body.String())
		}

		// Open TLS h2 connection.
		openTLS := requestLaunchpad(server, http.MethodPost, "/launch/connection",
			`{"host":"`+tlsOrigin.host+`","port":`+strconv.Itoa(tlsOrigin.port)+`,"tls":true,"sni":"front.example","protocol":"h2","name":"tls-h2"}`)
		if openTLS.Code != http.StatusOK || !strings.Contains(openTLS.Body.String(), `"protocol":"h2"`) {
			t.Fatalf("open TLS h2: %d %s", openTLS.Code, openTLS.Body.String())
		}
		var tlsRec struct {
			ID       uuid.UUID `json:"id"`
			Protocol string    `json:"protocol"`
		}
		if err := json.Unmarshal(openTLS.Body.Bytes(), &tlsRec); err != nil || tlsRec.Protocol != "h2" {
			t.Fatalf("unexpected openTLS record: %s err=%v", openTLS.Body.String(), err)
		}
		if ev := nextEvent(subscriber, 5*time.Second); !strings.HasPrefix(ev, "launch.connection.opened ") || !strings.Contains(ev, `"protocol":"h2"`) {
			t.Fatalf("wanted launch.connection.opened with protocol h2, got %s", ev)
		}

		// Open default connection to verify HTTP/2 on default connection is refused with 400.
		openDef := requestLaunchpad(server, http.MethodPost, "/launch/connection",
			`{"host":"`+rawHost+`","port":`+strconv.Itoa(rawPort)+`,"tls":false}`)
		if openDef.Code != http.StatusOK {
			t.Fatalf("open default: %d %s", openDef.Code, openDef.Body.String())
		}
		var defRec struct {
			ID uuid.UUID `json:"id"`
		}
		_ = json.Unmarshal(openDef.Body.Bytes(), &defRec)
		nextEvent(subscriber, 5*time.Second)

		h2Raw := base64.StdEncoding.EncodeToString([]byte("GET /step HTTP/2\r\n:authority: tenant.internal\r\n\r\n"))
		h1Raw := base64.StdEncoding.EncodeToString([]byte("GET /step HTTP/1.1\r\nHost: tenant.internal\r\n\r\n"))

		// Protocol mismatches -> 400 invalid_launchpad_request.
		assertControlRefusal(t, requestLaunchpad(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+h1Raw+`","mode":"raw","connection_id":"`+tlsRec.ID.String()+`"}`),
			http.StatusBadRequest, "invalid_launchpad_request")
		assertControlRefusal(t, requestLaunchpad(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+h1Raw+`","mode":"normal","connection_id":"`+tlsRec.ID.String()+`"}`),
			http.StatusBadRequest, "invalid_launchpad_request")
		assertControlRefusal(t, requestLaunchpad(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+h2Raw+`","mode":"normal","connection_id":"`+defRec.ID.String()+`"}`),
			http.StatusBadRequest, "invalid_launchpad_request")

		// Launch 1 on TLS h2 connection (held until we check 409 connection_busy).
		l1 := startLaunch(t, server, launchpadID,
			`{"raw":"`+h2Raw+`","connection_id":"`+tlsRec.ID.String()+`"}`)
		if gotID := <-tlsOrigin.streams; gotID != 1 {
			t.Fatalf("first TLS stream ID\nwanted:\n1\ngot:\n%d", gotID)
		}

		// Concurrent launch on busy h2 connection -> 409 connection_busy.
		assertControlRefusal(t, requestLaunchpad(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+h2Raw+`","connection_id":"`+tlsRec.ID.String()+`"}`),
			http.StatusConflict, "connection_busy")

		// Release stream 1 and launch stream 3 on the same connection.
		close(tlsOrigin.holdStream)
		waitForLaunchCompleted(t, server, l1)

		l2 := startLaunch(t, server, launchpadID,
			`{"raw":"`+h2Raw+`","connection_id":"`+tlsRec.ID.String()+`"}`)
		if gotID := <-tlsOrigin.streams; gotID != 3 {
			t.Fatalf("second TLS stream ID\nwanted:\n3\ngot:\n%d", gotID)
		}
		waitForLaunchCompleted(t, server, l2)
		if got := tlsOrigin.accepts.Load(); got != 1 {
			t.Fatalf("expected 1 accepted TLS socket, got %d", got)
		}

		// Plain h2c open and sequential reuse across streams 1 and 3.
		close(h2cOrigin.holdStream)
		openH2C := requestLaunchpad(server, http.MethodPost, "/launch/connection",
			`{"host":"`+h2cOrigin.host+`","port":`+strconv.Itoa(h2cOrigin.port)+`,"tls":false,"protocol":"h2"}`)
		if openH2C.Code != http.StatusOK || !strings.Contains(openH2C.Body.String(), `"protocol":"h2"`) {
			t.Fatalf("open h2c: %d %s", openH2C.Code, openH2C.Body.String())
		}
		var h2cRec struct {
			ID uuid.UUID `json:"id"`
		}
		_ = json.Unmarshal(openH2C.Body.Bytes(), &h2cRec)

		hl1 := startLaunch(t, server, launchpadID,
			`{"raw":"`+h2Raw+`","connection_id":"`+h2cRec.ID.String()+`"}`)
		if gotID := <-h2cOrigin.streams; gotID != 1 {
			t.Fatalf("first h2c stream ID\nwanted:\n1\ngot:\n%d", gotID)
		}
		waitForLaunchCompleted(t, server, hl1)

		hl2 := startLaunch(t, server, launchpadID,
			`{"raw":"`+h2Raw+`","connection_id":"`+h2cRec.ID.String()+`"}`)
		if gotID := <-h2cOrigin.streams; gotID != 3 {
			t.Fatalf("second h2c stream ID\nwanted:\n3\ngot:\n%d", gotID)
		}
		waitForLaunchCompleted(t, server, hl2)
		if got := h2cOrigin.accepts.Load(); got != 1 {
			t.Fatalf("expected 1 accepted h2c socket, got %d", got)
		}
	})

	t.Run("should emit launch.connection.closed SSE on idle GOAWAY, cancel, and project switch", func(t *testing.T) {
		t.Parallel()
		goawayOrigin := startScriptedH2Origin(t, false, nil)
		cancelOrigin := startScriptedH2Origin(t, false, nil)

		server, _ := newLaunchConnectionServer(t, launchpadID)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		// 1. Idle GOAWAY -> origin_closed SSE.
		openGA := requestLaunchpad(server, http.MethodPost, "/launch/connection",
			`{"host":"`+goawayOrigin.host+`","port":`+strconv.Itoa(goawayOrigin.port)+`,"tls":false,"protocol":"h2"}`)
		if openGA.Code != http.StatusOK {
			t.Fatalf("open goaway conn: %d %s", openGA.Code, openGA.Body.String())
		}
		var gaRec struct {
			ID uuid.UUID `json:"id"`
		}
		_ = json.Unmarshal(openGA.Body.Bytes(), &gaRec)
		close(goawayOrigin.goAwayNow)
		waitForConnectionClosedEvent(t, subscriber, gaRec.ID, "origin_closed")

		// 2. Cancel in-flight launch -> cancelled SSE.
		openCancel := requestLaunchpad(server, http.MethodPost, "/launch/connection",
			`{"host":"`+cancelOrigin.host+`","port":`+strconv.Itoa(cancelOrigin.port)+`,"tls":false,"protocol":"h2"}`)
		if openCancel.Code != http.StatusOK {
			t.Fatalf("open cancel conn: %d %s", openCancel.Code, openCancel.Body.String())
		}
		var cancelRec struct {
			ID uuid.UUID `json:"id"`
		}
		_ = json.Unmarshal(openCancel.Body.Bytes(), &cancelRec)
		h2Raw := base64.StdEncoding.EncodeToString([]byte("GET /slow HTTP/2\r\n:authority: slow.internal\r\n\r\n"))
		launchID := startLaunch(t, server, launchpadID,
			`{"raw":"`+h2Raw+`","connection_id":"`+cancelRec.ID.String()+`"}`)
		<-cancelOrigin.streams

		if resp := requestLaunchpad(server, http.MethodPost, "/launch/"+launchID.String()+"/cancel", ""); resp.Code != http.StatusOK {
			t.Fatalf("cancel launch: %d %s", resp.Code, resp.Body.String())
		}
		waitForConnectionClosedEvent(t, subscriber, cancelRec.ID, "cancelled")

		// Launching again on cancelled connection -> 409 connection_closed.
		assertControlRefusal(t, requestLaunchpad(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch",
			`{"raw":"`+h2Raw+`","connection_id":"`+cancelRec.ID.String()+`"}`),
			http.StatusConflict, "connection_closed")

		// 3. Project switch -> interrupted SSE.
		switchOrigin := startScriptedH2Origin(t, false, nil)
		switchServer, lifecycle, dir, _ := newProjectOpenServer(t)
		proxy := lifecycle.proxy
		if err := proxy.WithOptions(
			marasi.WithLaunchConnectionOpenedHandler(switchServer.HandleLaunchConnectionOpened),
			marasi.WithLaunchConnectionClosedHandler(switchServer.HandleLaunchConnectionClosed),
			marasi.WithBasePipeline(),
		); err != nil {
			t.Fatalf("WithOptions: %v", err)
		}
		ln, err := proxy.GetListener("127.0.0.1", "0")
		if err != nil {
			t.Fatalf("GetListener: %v", err)
		}
		serveDone := make(chan error, 1)
		go func() { serveDone <- proxy.Serve(ln) }()
		t.Cleanup(func() {
			_ = proxy.CloseTransport()
			<-serveDone
		})
		switchSub := switchServer.events.subscribe()
		defer switchServer.events.unsubscribe(switchSub)

		openSW := requestLaunchpad(switchServer, http.MethodPost, "/launch/connection",
			`{"host":"`+switchOrigin.host+`","port":`+strconv.Itoa(switchOrigin.port)+`,"tls":false,"protocol":"h2"}`)
		if openSW.Code != http.StatusOK {
			t.Fatalf("open switch conn: %d %s", openSW.Code, openSW.Body.String())
		}
		var swRec struct {
			ID uuid.UUID `json:"id"`
		}
		_ = json.Unmarshal(openSW.Body.Bytes(), &swRec)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := lifecycle.Open(ctx, canonicalProjectPath(t, filepath.Join(dir, "next-h2.marasi"))); err != nil {
			t.Fatalf("lifecycle.Open: %v", err)
		}
		waitForConnectionClosedEvent(t, switchSub, swRec.ID, "interrupted")
	})
}

func waitForConnectionClosedEvent(t *testing.T, subscriber *eventSubscriber, connID uuid.UUID, reason string) {
	t.Helper()
	wantReason := `"reason":"` + reason + `"`
	for range 40 {
		ev := nextEvent(subscriber, 5*time.Second)
		if ev == "" {
			break
		}
		if strings.HasPrefix(ev, "launch.connection.closed ") && strings.Contains(ev, connID.String()) && strings.Contains(ev, wantReason) {
			return
		}
	}
	t.Fatalf("did not observe launch.connection.closed (%s) for %s", reason, connID)
}
