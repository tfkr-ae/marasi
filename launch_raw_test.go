package marasi

import (
	"bufio"
	"io"
	"net"
	"strings"
	"testing"
)

// wireOrigin is an origin that records each request exactly as it arrived,
// head and body, and answers it with a short 200.
type wireOrigin struct {
	addr     string
	requests chan string
}

func newWireOrigin(t *testing.T) *wireOrigin {
	t.Helper()
	l := listenLoopback(t)
	origin := &wireOrigin{addr: l.Addr().String(), requests: make(chan string, 8)}
	serveConns(l, origin.serve)
	return origin
}

func (origin *wireOrigin) serve(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	for {
		got, err := readWireRequest(br)
		if err != nil {
			return
		}
		origin.requests <- got
		if _, err := io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"); err != nil {
			return
		}
	}
}

// received waits for the next request the origin read.
func (origin *wireOrigin) received(t *testing.T) string {
	t.Helper()
	return awaitValue(t, origin.requests, "timed out waiting for the origin")
}

// launchOnH1Engine launches raw through a proxy on the engine and returns
// what the origin received.
func launchOnH1Engine(t *testing.T, origin *wireOrigin, raw string) string {
	t.Helper()
	h := startLaunchHarness(t)
	if _, err := h.proxy.Launch(raw, h.launchpadID.String(), false); err != nil {
		t.Fatalf("Launch() returned unexpected error: %v", err)
	}
	got := origin.received(t)
	if launch := h.waitFinished(t); launch.Status != "completed" {
		t.Fatalf("\nwanted:\ncompleted launch\ngot:\n%+v", launch)
	}
	return got
}

func TestH1Engine_LaunchIsSentRaw(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string // %s is the origin's host
		want string
	}{
		{
			name: "unusual case, order and whitespace reach the origin as typed",
			raw:  "GET /search?q=a|b HTTP/1.1\r\nzz-Last-First: 1\r\nhOsT: %s\r\naccept:   */*  \r\nX-dup: one\r\nx-DUP: two\r\n\r\n",
			want: "GET /search?q=a|b HTTP/1.1\r\nzz-Last-First: 1\r\nhOsT: %s\r\naccept:   */*  \r\nX-dup: one\r\nx-DUP: two\r\n\r\n",
		},
		{
			name: "a path a URL parser would re-escape is sent as typed",
			raw:  "GET /a|b/%7e/c'd HTTP/1.1\r\nHost: %s\r\n\r\n",
			want: "GET /a|b/%7e/c'd HTTP/1.1\r\nHost: %s\r\n\r\n",
		},
		{
			name: "an edited body gets its length on the Content-Length line it had",
			raw:  "POST /form HTTP/1.1\r\nHost: %s\r\ncontent-LENGTH:  999 \r\nX-After: 1\r\n\r\nname=edited",
			want: "POST /form HTTP/1.1\r\nHost: %s\r\ncontent-LENGTH:  11 \r\nX-After: 1\r\n\r\nname=edited",
		},
		{
			name: "a body typed without a Content-Length gets one at the end of the head",
			raw:  "POST /form HTTP/1.1\r\nHost: %s\r\nX-Last: 1\r\n\r\nabc",
			want: "POST /form HTTP/1.1\r\nHost: %s\r\nX-Last: 1\r\nContent-Length: 3\r\n\r\nabc",
		},
		{
			name: "a chunked launch gets no Content-Length",
			raw:  "POST /upload HTTP/1.1\r\nHost: %s\r\ntransfer-encoding: chunked\r\n\r\n3;ext=1\r\nabc\r\n0\r\nx-Trailer: t\r\n\r\n",
			want: "POST /upload HTTP/1.1\r\nHost: %s\r\ntransfer-encoding: chunked\r\n\r\n3;ext=1\r\nabc\r\n0\r\nx-Trailer: t\r\n\r\n",
		},
		{
			name: "a multipart body keeps its CRLFs and bare LFs",
			raw:  "POST /upload HTTP/1.1\r\nHost: %s\r\nContent-Type: multipart/form-data; boundary=XyZ\r\nContent-Length: 1\r\n\r\n--XyZ\r\nContent-Disposition: form-data; name=\"f\"\r\n\r\nline one\nline two\r\n--XyZ--\r\n",
			want: "POST /upload HTTP/1.1\r\nHost: %s\r\nContent-Type: multipart/form-data; boundary=XyZ\r\nContent-Length: 79\r\n\r\n--XyZ\r\nContent-Disposition: form-data; name=\"f\"\r\n\r\nline one\nline two\r\n--XyZ--\r\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			origin := newWireOrigin(t)
			got := launchOnH1Engine(t, origin, strings.Replace(tt.raw, "%s", origin.addr, 1))
			if want := strings.Replace(tt.want, "%s", origin.addr, 1); got != want {
				t.Fatalf("the origin received\nwanted:\n%q\ngot:\n%q", want, got)
			}
		})
	}
}
