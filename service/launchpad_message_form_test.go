package service

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

// joinedMessageForm is the GET /traffic/{id}/request/joined response read
// with a form.
type joinedMessageForm struct {
	Raw     []byte `json:"raw"`
	Framing string `json:"framing"`
}

// joined gets the pair's joined request with query, retrying while its
// request direction is still open, and fails on any other status but 200.
func (f *streamCheckpointFixture) joined(t *testing.T, pair, query string) joinedMessageForm {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		status, answer := f.send(t, http.MethodGet, "/traffic/"+pair+"/request/joined"+query, "")
		if status == http.StatusOK {
			var joined joinedMessageForm
			if err := json.Unmarshal([]byte(answer), &joined); err != nil {
				t.Fatal(err)
			}
			return joined
		}
		if status != http.StatusConflict || time.Now().After(deadline) {
			t.Fatalf("the joined request\nwanted:\n200\ngot:\n%d %s", status, answer)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTrafficRequestMessageForm(t *testing.T) {
	t.Parallel()

	f := newStreamCheckpointFixture(t)
	f.addEchoSchema(t)
	frame := grpcFrame([]byte("\x0a\x03a@b"))
	response := <-f.call(t, bytes.NewReader(frame), int64(len(frame)))
	if response == nil {
		t.Fatal("no response")
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	pair := f.pairOf(t).String()

	t.Run("should print each request message in its named form, unescaped, with the framing", func(t *testing.T) {
		joined := f.joined(t, pair, "?form=named")
		if !strings.HasSuffix(string(joined.Raw), "\r\n\r\n--- message named ---\nname: \"a@b\"\n") || joined.Framing != "grpc" {
			t.Fatalf("\nwanted:\na named message and framing grpc\ngot:\n%q %q", joined.Framing, joined.Raw)
		}
	})

	t.Run("should print the protobuf text form when the form is protoscope", func(t *testing.T) {
		joined := f.joined(t, pair, "?form=protoscope")
		if !strings.HasSuffix(string(joined.Raw), "\r\n\r\n--- message ---\n1:LEN {\"a@b\"}\n") || joined.Framing != "grpc" {
			t.Fatalf("\nwanted:\na protoscope message and framing grpc\ngot:\n%q %q", joined.Framing, joined.Raw)
		}
	})

	t.Run("should print the joined bytes without a form", func(t *testing.T) {
		joined := f.joined(t, pair, "")
		if !bytes.HasSuffix(joined.Raw, frame) || joined.Framing != "" {
			t.Fatalf("\nwanted:\nthe envelope as sent and no framing\ngot:\n%q %q", joined.Framing, joined.Raw)
		}
	})

	t.Run("should refuse with invalid_traffic_request a form that is neither named nor protoscope", func(t *testing.T) {
		status, answer := f.send(t, http.MethodGet, "/traffic/"+pair+"/request/joined?form=typed", "")
		if status != http.StatusBadRequest || !strings.Contains(answer, `"error":"invalid_traffic_request"`) {
			t.Fatalf("\nwanted:\n400 invalid_traffic_request\ngot:\n%d %s", status, answer)
		}
	})
}

func TestLaunchMessageForm(t *testing.T) {
	t.Parallel()

	f := newStreamCheckpointFixture(t)
	f.addEchoSchema(t)
	status, answer := f.post(t, "/launchpad", `{"name":"pad"}`)
	if status != http.StatusOK {
		t.Fatalf("creating the launchpad\nwanted:\n200\ngot:\n%d %s", status, answer)
	}
	var launchpad struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(answer), &launchpad); err != nil {
		t.Fatal(err)
	}
	launch := func(t *testing.T, raw, framing string) (int, string) {
		t.Helper()
		body, _ := json.Marshal(map[string]string{"raw": base64.StdEncoding.EncodeToString([]byte(raw)), "scheme": "http", "framing": framing})
		return f.post(t, "/launchpad/"+launchpad.ID+"/launch", string(body))
	}
	origin, err := url.Parse(f.origin)
	if err != nil {
		t.Fatal(err)
	}

	// The refusals run first, so the pairs stored at the end are the
	// launches that were accepted, and nothing else.
	t.Run("should refuse a named message whose method no schema defines", func(t *testing.T) {
		status, answer := launch(t, f.namedHead(t, "/test.Nope/Call")+"--- message named ---\nname: \"x\"\n", "grpc")
		assertRefusal(t, status, answer, "invalid_launchpad_request", "message 1 (line 6 column 1): no protobuf schema")
	})

	t.Run("should refuse a message that does not encode with its line and column", func(t *testing.T) {
		status, answer := launch(t, f.namedHead(t, "/test.Echo/PingPong")+"--- message named ---\nnope: 1\n", "grpc")
		assertRefusal(t, status, answer, "invalid_launchpad_request", "message 1: line 7 column 1")
	})

	t.Run("should refuse a framing Marasi does not encode", func(t *testing.T) {
		status, answer := launch(t, f.namedHead(t, "/test.Echo/PingPong")+"--- message ---\n1:LEN {\"hi\"}\n", "sse")
		assertRefusal(t, status, answer, "invalid_launchpad_request", `"sse"`)
	})

	t.Run("should encode a named message against the schema for the launch's path", func(t *testing.T) {
		if status, answer := launch(t, f.namedHead(t, "/test.Echo/PingPong")+"--- message named ---\nname: \"x\\\\y\"\n", "grpc"); status != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", status, answer)
		}
		if got, want := f.receive(t), []byte("\x0a\x03x\\y"); !bytes.Equal(got, want) {
			t.Fatalf("the origin's message\nwanted:\n%q\ngot:\n%q", want, got)
		}
	})

	t.Run("should encode a protoscope message", func(t *testing.T) {
		if status, answer := launch(t, f.namedHead(t, "/test.Echo/PingPong")+"--- message ---\n1:LEN {\"hi\"}\n", "grpc"); status != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", status, answer)
		}
		if got, want := f.receive(t), []byte("\x0a\x02hi"); !bytes.Equal(got, want) {
			t.Fatalf("the origin's message\nwanted:\n%q\ngot:\n%q", want, got)
		}
	})

	t.Run("should send a launch without a framing as raw bytes", func(t *testing.T) {
		frame := grpcFrame([]byte("\x0a\x02ok"))
		if status, answer := launch(t, f.namedHead(t, "/test.Echo/PingPong")+string(frame), ""); status != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d %s", status, answer)
		}
		if got, want := f.receive(t), []byte("\x0a\x02ok"); !bytes.Equal(got, want) {
			t.Fatalf("the origin's message\nwanted:\n%q\ngot:\n%q", want, got)
		}
	})

	t.Run("should have sent nothing for a refused launch", func(t *testing.T) {
		paths := f.storedPaths(t, origin.Host, 3)
		if len(paths) != 3 || slices.Contains(paths, "/test.Nope/Call") {
			t.Fatalf("stored launches\nwanted:\nthe 3 accepted\ngot:\n%v", paths)
		}
	})
}
