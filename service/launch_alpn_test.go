package service

import (
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestLaunchALPNControlAPI(t *testing.T) {
	t.Parallel()

	launchpadID := uuid.MustParse("01938032-1b17-7243-b035-e6a9f4645904")
	raw := base64.StdEncoding.EncodeToString([]byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"))

	// newOrigin starts an HTTPS origin and returns its host, port and the
	// lists its clients offered.
	newOrigin := func(t *testing.T, protocols ...string) (string, int, <-chan []string) {
		t.Helper()
		offered := make(chan []string, 4)
		origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") }))
		origin.EnableHTTP2 = true
		origin.TLS = &tls.Config{
			NextProtos: protocols,
			GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
				offered <- hello.SupportedProtos
				return nil, nil
			},
		}
		origin.StartTLS()
		t.Cleanup(origin.Close)
		host, port := splitOriginAddr(t, origin.Listener.Addr().String())
		return host, port, offered
	}

	t.Run("should open a connection with a list and show the choice on its record and events", func(t *testing.T) {
		t.Parallel()
		host, port, offered := newOrigin(t, "h2")
		server, _ := newLaunchConnectionServer(t, launchpadID)
		subscriber := server.events.subscribe()
		defer server.events.unsubscribe(subscriber)

		opened := requestControlAPI(server, http.MethodPost, "/launch/connection", fmt.Sprintf(`{"host":%q,"port":%d,"tls":true,"alpn":["h2"]}`, host, port))
		const want = `"alpn":["h2"],"negotiated_alpn":"h2"`
		if opened.Code != http.StatusOK || !strings.Contains(opened.Body.String(), want) {
			t.Fatalf("\nwanted:\n200 with %s\ngot:\n%d %s", want, opened.Code, opened.Body.String())
		}
		if got := <-offered; len(got) != 1 || got[0] != "h2" {
			t.Fatalf("offered ALPN\nwanted:\n[h2]\ngot:\n%v", got)
		}
		if event := nextEvent(subscriber, 5*time.Second); !strings.HasPrefix(event, "launch.connection.opened ") || !strings.Contains(event, want) {
			t.Fatalf("\nwanted:\nlaunch.connection.opened with %s\ngot:\n%s", want, event)
		}

		id := decodeRecordID(t, opened)
		refused := requestControlAPI(server, http.MethodPost, "/launchpad/"+launchpadID.String()+"/launch", fmt.Sprintf(`{"raw":%q,"connection_id":%q}`, raw, id))
		assertControlRefusal(t, refused, http.StatusBadRequest, "invalid_launchpad_request")
		if !strings.Contains(refused.Body.String(), "launch connection protocol mismatch") {
			t.Fatalf("\nwanted:\na protocol mismatch\ngot:\n%s", refused.Body.String())
		}

		requestControlAPI(server, http.MethodPost, "/launch/connection/"+id+"/close", "")
		if event := nextEvent(subscriber, 5*time.Second); !strings.HasPrefix(event, "launch.connection.closed ") || !strings.Contains(event, want) {
			t.Fatalf("\nwanted:\nlaunch.connection.closed with %s\ngot:\n%s", want, event)
		}
	})

	t.Run("should send no extension for [] and leave both fields out for null or no list", func(t *testing.T) {
		t.Parallel()
		for field, want := range map[string]string{
			`,"alpn":[]`:   `"alpn":[],"negotiated_alpn":""`,
			`,"alpn":null`: "",
			"":             "",
		} {
			host, port, offered := newOrigin(t, "http/1.1")
			server, _ := newLaunchConnectionServer(t, launchpadID)
			opened := requestControlAPI(server, http.MethodPost, "/launch/connection", fmt.Sprintf(`{"host":%q,"port":%d,"tls":true%s}`, host, port, field))
			body := opened.Body.String()
			if opened.Code != http.StatusOK || !strings.Contains(body, want) || want == "" && strings.Contains(body, "alpn") {
				t.Fatalf("%q\nwanted:\n200 with %q\ngot:\n%d %s", field, want, opened.Code, body)
			}
			if got := <-offered; (len(got) == 0) != (want != "") {
				t.Fatalf("%q offered ALPN\ngot:\n%v", field, got)
			}
		}
	})

	t.Run("should refuse a list where it cannot apply with a message", func(t *testing.T) {
		t.Parallel()
		server, _ := newLaunchConnectionServer(t, launchpadID)
		launchPath := "/launchpad/" + launchpadID.String() + "/launch"
		for _, tc := range []struct{ path, body, code, message string }{
			{launchPath, `{"mode":"raw","raw":"","target":{"host":"127.0.0.1","alpn":["h2"]}}`, "invalid_launchpad_request", "requires tls"},
			{launchPath, `{"raw":"` + raw + `","target":{"host":"127.0.0.1","tls":true,"alpn":["h2"]}}`, "invalid_launchpad_request", "only valid for raw launches"},
			{launchPath, `{"mode":"raw","raw":"","connection_id":"` + uuid.NewString() + `","target":{"host":"127.0.0.1","tls":true,"alpn":["h2"]}}`, "invalid_launchpad_request", "connection_id"},
			{launchPath, `{"mode":"raw","raw":"","target":{"host":"127.0.0.1","tls":true,"alpn":[""]}}`, "invalid_launchpad_request", "empty"},
			{"/launch/connection", `{"host":"127.0.0.1","alpn":["h2"]}`, "invalid_launch_connection_request", "requires tls"},
			{"/launch/connection", `{"host":"127.0.0.1","tls":true,"protocol":"h2","alpn":["h2"]}`, "invalid_launch_connection_request", "protocol"},
			{"/launch/connection", `{"host":"127.0.0.1","tls":true,"alpn":["h 2"]}`, "invalid_launch_connection_request", "printable ASCII"},
		} {
			response := requestControlAPI(server, http.MethodPost, tc.path, tc.body)
			assertControlRefusal(t, response, http.StatusBadRequest, tc.code)
			if !strings.Contains(response.Body.String(), tc.message) {
				t.Fatalf("%s\nwanted:\n%q\ngot:\n%s", tc.body, tc.message, response.Body.String())
			}
		}
	})
}

func splitOriginAddr(t *testing.T, addr string) (string, int) {
	t.Helper()
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("splitting origin address: %v", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("parsing origin port: %v", err)
	}
	return host, port
}

func decodeRecordID(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	var record struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &record); err != nil || record.ID == "" {
		t.Fatalf("decoding launch connection record: %v %s", err, response.Body.String())
	}
	return record.ID
}
