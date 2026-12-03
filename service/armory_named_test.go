package service

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	armorymanager "github.com/tfkr-ae/marasi/armory"
	"github.com/tfkr-ae/marasi/wordlist"
)

// taggerFile defines test.Tagger/Tag, whose request type has no field
// name, beside echoFile's test.Echo/PingPong.
const taggerFile = `
name: "tagger.proto" package: "test" syntax: "proto3"
message_type { name: "Label" field { name: "label" number: 1 label: LABEL_OPTIONAL type: TYPE_STRING json_name: "label" } }
service { name: "Tagger" method { name: "Tag" input_type: ".test.Label" output_type: ".test.Label" } }
`

// withArmory gives the fixture's proxy an Armory manager that sends
// through the proxy to the origin and reads named messages against the
// project's schemas, with the wordlist words holding words.
func (f *streamCheckpointFixture) withArmory(t *testing.T, words ...string) {
	t.Helper()
	configDir := t.TempDir()
	wordlists, err := wordlist.NewManager(configDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "wordlists", "words.txt"), []byte(strings.Join(words, "\n")+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manager, err := armorymanager.NewManager(f.proxy.ArmoryRepo, wordlists, f.proxy.SendArmoryRequest)
	if err != nil {
		t.Fatal(err)
	}
	manager.SetProtoSchemas(f.proxy.ProtoSchemas())
	f.proxy.Armory = manager
	t.Cleanup(manager.Shutdown)
}

// runNamed runs a harpoon attack with the words wordlist on raw, a
// grpc template, and returns the failed attempts' payloads and errors once
// the run completes.
func (f *streamCheckpointFixture) runNamed(t *testing.T, raw string) map[string]string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"name": "Named", "raw_template": raw, "framing": "grpc"})
	status, answer := f.post(t, "/armory/template", string(body))
	if status != http.StatusOK {
		t.Fatalf("saving the template\nwanted:\n200\ngot:\n%d %s", status, answer)
	}
	var template armoryTemplate
	if err := json.Unmarshal([]byte(answer), &template); err != nil {
		t.Fatal(err)
	}
	body, _ = json.Marshal(map[string]any{"template_id": template.ID, "attack_type": "harpoon", "wordlists": []string{"words.txt"}, "max_concurrent": 1, "use_https": false})
	status, answer = f.post(t, "/armory/run", string(body))
	if status != http.StatusOK {
		t.Fatalf("creating the run\nwanted:\n200\ngot:\n%d %s", status, answer)
	}
	var run armoryRun
	if err := json.Unmarshal([]byte(answer), &run); err != nil {
		t.Fatal(err)
	}
	if status, answer := f.post(t, "/armory/run/"+run.ID.String()+"/start", ""); status != http.StatusOK {
		t.Fatalf("starting the run\nwanted:\n200\ngot:\n%d %s", status, answer)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, answer := f.send(t, http.MethodGet, "/armory/run/"+run.ID.String(), "")
		if err := json.Unmarshal([]byte(answer), &run); err != nil {
			t.Fatal(err)
		}
		if run.Status == "complete" {
			break
		}
		if run.Status != "in_progress" || time.Now().After(deadline) {
			t.Fatalf("the run\nwanted:\ncomplete\ngot:\n%s", answer)
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, answer = f.send(t, http.MethodGet, "/armory/run/"+run.ID.String()+"/failed-attempts", "")
	var attempts failedAttemptsBody
	if err := json.Unmarshal([]byte(answer), &attempts); err != nil {
		t.Fatal(err)
	}
	failed := map[string]string{}
	for _, attempt := range attempts.Items {
		failed[attempt.Payloads[0].Value] = attempt.Error
	}
	return failed
}

// namedHead is the head of a template for the fixture's origin with path.
func (f *streamCheckpointFixture) namedHead(t *testing.T, path string) string {
	t.Helper()
	origin, err := url.Parse(f.origin)
	if err != nil {
		t.Fatal(err)
	}
	return "POST " + path + " HTTP/2\r\n:authority: " + origin.Host + "\r\ncontent-type: application/grpc\r\nte: trailers\r\n\r\n"
}

func TestArmoryNamedMessages(t *testing.T) {
	t.Parallel()

	t.Run("should encode each request against the schema for its rendered path, and record one with no schema or a field the type lacks", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		if status, body := f.post(t, "/proto/schema", fmt.Sprintf(`{"name":"echo","descriptor_set":%q}`, descriptorSet(t, echoFile, taggerFile))); status != http.StatusOK {
			t.Fatalf("adding the schema\nwanted:\n200\ngot:\n%d %s", status, body)
		}
		f.withArmory(t, "test.Echo/PingPong", "test.Tagger/Tag", "test.Nope/Call")

		failed := f.runNamed(t, f.namedHead(t, "/@@test.Echo/PingPong@@")+"--- message named ---\nname: \"x\"\n")

		if got, want := f.receive(t), []byte("\x0a\x01x"); !bytes.Equal(got, want) {
			t.Fatalf("the origin's message\nwanted:\n%x\ngot:\n%x", want, got)
		}
		if len(failed) != 2 {
			t.Fatalf("failed attempts\nwanted:\n2\ngot:\n%v", failed)
		}
		if got := failed["test.Tagger/Tag"]; !strings.Contains(got, "message 1: line 7 column 1") {
			t.Fatalf("the Tag attempt\nwanted:\nnaming message 1, line 7 column 1\ngot:\n%q", got)
		}
		if got := failed["test.Nope/Call"]; !strings.Contains(got, "message 1 (line 6 column 1)") || !strings.Contains(got, "no protobuf schema") {
			t.Fatalf("the Nope attempt\nwanted:\nnaming message 1, line 6 column 1 and no schema\ngot:\n%q", got)
		}
	})

	t.Run("should escape a payload inside a quoted string, and record one put outside a string that breaks the message", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		f.addEchoSchema(t)
		f.withArmory(t, `say "hi" \ bye`)

		failed := f.runNamed(t, f.namedHead(t, "/test.Echo/PingPong")+"--- message named ---\nname: \"@@x@@\"\n")

		if got, want := f.receive(t), []byte("\x0a\x0esay \"hi\" \\ bye"); !bytes.Equal(got, want) || len(failed) != 0 {
			t.Fatalf("the origin's message\nwanted:\n%q, no failed attempt\ngot:\n%q %v", want, got, failed)
		}

		failed = f.runNamed(t, f.namedHead(t, "/test.Echo/PingPong")+"--- message named ---\nname: @@\"x\"@@\n")
		if got := failed[`say "hi" \ bye`]; !strings.Contains(got, "message 1: line 7 column") {
			t.Fatalf("a payload that breaks the message\nwanted:\na failed attempt naming message 1 and line 7\ngot:\n%v", failed)
		}
	})

	t.Run("should refuse to save a named template whose method no schema defines", func(t *testing.T) {
		f := newStreamCheckpointFixture(t)
		f.withArmory(t, "x")
		body, _ := json.Marshal(map[string]string{"name": "Named", "raw_template": f.namedHead(t, "/test.Echo/PingPong") + "--- message named ---\nname: \"@@x@@\"\n", "framing": "grpc"})
		status, answer := f.post(t, "/armory/template", string(body))
		assertRefusal(t, status, answer, "invalid_armory_request", "no protobuf schema")
	})
}

func TestArmoryTemplateFromPairNamed(t *testing.T) {
	t.Parallel()

	f := newStreamCheckpointFixture(t)
	f.addEchoSchema(t)
	f.withArmory(t, "x")
	frame := grpcFrame([]byte("\x0a\x02hi"))
	response := <-f.call(t, bytes.NewReader(frame), int64(len(frame)))
	if response == nil {
		t.Fatal("no response")
	}
	_, _ = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	pair := f.pairOf(t)

	create := func(t *testing.T, body string) armoryTemplate {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			status, answer := f.post(t, "/armory/template/from-pair/"+pair.String(), body)
			if status == http.StatusOK {
				var template armoryTemplate
				if err := json.Unmarshal([]byte(answer), &template); err != nil {
					t.Fatal(err)
				}
				return template
			}
			if status != http.StatusConflict || time.Now().After(deadline) {
				t.Fatalf("\nwanted:\n200\ngot:\n%d %s", status, answer)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	t.Run("should write each message in its named form when a schema matches", func(t *testing.T) {
		template := create(t, "")
		if !strings.HasSuffix(template.RawTemplate, "\r\n\r\n--- message named ---\nname: \"hi\"\n") || template.Framing != "grpc" {
			t.Fatalf("\nwanted:\na named message\ngot:\n%q %q", template.Framing, template.RawTemplate)
		}
	})

	t.Run("should write the protobuf text form when the form is protoscope", func(t *testing.T) {
		template := create(t, `{"form":"protoscope"}`)
		if !strings.HasSuffix(template.RawTemplate, "\r\n\r\n--- message ---\n1:LEN {\"hi\"}\n") {
			t.Fatalf("\nwanted:\na protoscope message\ngot:\n%q", template.RawTemplate)
		}
	})

	t.Run("should refuse a form that is neither named nor protoscope", func(t *testing.T) {
		status, answer := f.post(t, "/armory/template/from-pair/"+pair.String(), `{"form":"typed"}`)
		if status != http.StatusBadRequest {
			t.Fatalf("\nwanted:\n400\ngot:\n%d %s", status, answer)
		}
	})
}
