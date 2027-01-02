package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestArmoryCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	templateID := "0193802f-f0e7-73d9-a764-06d21e367809"
	runID := "01938032-1b17-7243-b035-e6a9f4645904"
	rawFile := filepath.Join(t.TempDir(), "request.raw")
	if err := os.WriteFile(rawFile, []byte("GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	template := `{"id":"` + templateID + `","name":"Login","description":"Try variants","raw_template":"GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n"}` + "\n"
	run := `{"id":"` + runID + `","template_id":"` + templateID + `","template_snapshot":"GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n","use_https":false,"wordlists":["users","passwords"],"status":"draft","attack_type":"tandem","max_concurrent":4,"created_at":"2026-01-02T03:04:05Z","started_at":null,"finished_at":null,"progress":{"entries":2,"failed_attempts":1}}` + "\n"
	failedAttempts := `{"items":[{"id":"` + templateID + `","run_id":"` + runID + `","payloads":[{"position":0,"value":"abc"},{"position":1,"value":"a\nb"}],"error":"message 1: line 7 column 10: bad","created_at":"2026-01-02T03:04:05Z"}]}` + "\n"

	outOfScope := `{"scope_enabled":true,"complete":false,"incomplete_reason":"time_limit","checked_urls":9,"out_of_scope":{"count":2,"examples":[{"url":"https://a.test/","rule":{"id":4,"action":"exclude","owner":"project"}},{"url":"https://b.test/","rule":null}]}}`
	outOfScopeHuman := "scope_enabled: true\ncomplete: false\nincomplete_reason: time_limit\nchecked_urls: 9\nout_of_scope: 2\nout_of_scope_url: https://a.test/ (rule 4, exclude, project)\nout_of_scope_url: https://b.test/\n"

	for _, test := range []struct {
		name       string
		args       []string
		response   string
		method     string
		path       string
		query      string
		body       string
		wantStdout string
		wantStderr string
	}{
		{name: "template list", args: []string{"armory", "template", "list"}, response: `{"items":[{"id":"` + templateID + `","name":"Login","description":"Try variants"}]}` + "\n", method: http.MethodGet, path: "/armory/template", wantStdout: "id: " + templateID + "\nname: Login\n"},
		{name: "template get", args: []string{"armory", "template", "get", templateID}, response: template, method: http.MethodGet, path: "/armory/template/" + templateID, wantStdout: "id: " + templateID + "\nname: Login\ndescription: Try variants\nGET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n"},
		{name: "template create", args: []string{"armory", "template", "create", "--name", "Login", "--description", "Try variants", "--raw-file", rawFile}, response: template, method: http.MethodPost, path: "/armory/template", body: `{"name":"Login","description":"Try variants","raw_template":"GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n"}`, wantStderr: "armory template " + templateID + " created successfully\n"},
		{name: "template create from a pair", args: []string{"armory", "template", "create", "--from-pair", runID}, response: template, method: http.MethodPost, path: "/armory/template/from-pair/" + runID, wantStderr: "armory template " + templateID + " created successfully\n"},
		{name: "template create from a pair in the protobuf text form", args: []string{"armory", "template", "create", "--from-pair", runID, "--form", "protoscope"}, response: template, method: http.MethodPost, path: "/armory/template/from-pair/" + runID, body: `{"form":"protoscope"}`, wantStderr: "armory template " + templateID + " created successfully\n"},
		{name: "template update", args: []string{"armory", "template", "update", templateID, "--description", ""}, response: template, method: http.MethodPost, path: "/armory/template/" + templateID, body: `{"description":""}`, wantStderr: "armory template " + templateID + " updated successfully\n"},
		{name: "template list with framing", args: []string{"armory", "template", "list"}, response: `{"items":[{"id":"` + templateID + `","name":"Say","description":"","framing":"grpc"}]}` + "\n", method: http.MethodGet, path: "/armory/template", wantStdout: "id: " + templateID + "\nname: Say\nframing: grpc\n"},
		{name: "template get with framing", args: []string{"armory", "template", "get", templateID}, response: `{"id":"` + templateID + `","name":"Say","description":"","raw_template":"POST / HTTP/2\r\n\r\n--- message ---\n","framing":"grpc"}` + "\n", method: http.MethodGet, path: "/armory/template/" + templateID, wantStdout: "id: " + templateID + "\nname: Say\ndescription: \nframing: grpc\nPOST / HTTP/2\r\n\r\n--- message ---\n"},
		{name: "template create with framing", args: []string{"armory", "template", "create", "--name", "Login", "--raw-file", rawFile, "--framing", "grpc"}, response: template, method: http.MethodPost, path: "/armory/template", body: `{"name":"Login","raw_template":"GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n","framing":"grpc"}`, wantStderr: "armory template " + templateID + " created successfully\n"},
		{name: "template update clearing framing", args: []string{"armory", "template", "update", templateID, "--framing", ""}, response: template, method: http.MethodPost, path: "/armory/template/" + templateID, body: `{"framing":""}`, wantStderr: "armory template " + templateID + " updated successfully\n"},
		{name: "template delete", args: []string{"armory", "template", "delete", templateID}, response: `{"id":"` + templateID + `"}` + "\n", method: http.MethodDelete, path: "/armory/template/" + templateID, wantStderr: "armory template " + templateID + " deleted successfully\n"},
		{name: "run list", args: []string{"armory", "run", "list", "--template", templateID}, response: `{"items":[` + strings.TrimSpace(run) + `]}` + "\n", method: http.MethodGet, path: "/armory/template/" + templateID + "/run", wantStdout: armoryRunHuman(runID, templateID)},
		{name: "project run list", args: []string{"armory", "run", "list"}, response: `{"items":[` + strings.TrimSpace(run) + `]}` + "\n", method: http.MethodGet, path: "/armory/run", wantStdout: armoryRunHuman(runID, templateID)},
		{name: "project run list by status", args: []string{"armory", "run", "list", "--status", "in_progress", "--status", "draft,failed"}, response: `{"items":[]}` + "\n", method: http.MethodGet, path: "/armory/run", query: "status=in_progress&status=draft%2Cfailed"},
		{name: "run get", args: []string{"armory", "run", "get", runID}, response: run, method: http.MethodGet, path: "/armory/run/" + runID, wantStdout: armoryRunHuman(runID, templateID)},
		{name: "run create", args: []string{"armory", "run", "create", "--template", templateID, "--attack-type", "tandem", "--wordlist", "users", "--wordlist", "passwords", "--http", "--max-concurrent", "4"}, response: run, method: http.MethodPost, path: "/armory/run", body: `{"template_id":"` + templateID + `","attack_type":"tandem","wordlists":["users","passwords"],"use_https":false,"max_concurrent":4}`, wantStderr: "armory run " + runID + " created successfully\n"},
		{name: "run create per-position harpoon", args: []string{"armory", "run", "create", "--template", templateID, "--attack-type", "harpoon", "--wordlist", "users", "--wordlist", "passwords", "--http"}, response: run, method: http.MethodPost, path: "/armory/run", body: `{"template_id":"` + templateID + `","attack_type":"harpoon","wordlists":["users","passwords"],"use_https":false}`, wantStderr: "armory run " + runID + " created successfully\n"},
		{name: "run validate", args: []string{"armory", "run", "validate", "--raw-file", rawFile, "--attack-type", "harpoon"}, response: "{\"status\":\"ok\"}\n", method: http.MethodPost, path: "/armory/run/validate", body: `{"raw_template":"GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n","attack_type":"harpoon","wordlists":[]}`, wantStdout: "status: ok\n"},
		{name: "run validate per-position harpoon", args: []string{"armory", "run", "validate", "--raw-file", rawFile, "--attack-type", "harpoon", "--wordlist", "users", "--wordlist", "passwords"}, response: "{\"status\":\"ok\"}\n", method: http.MethodPost, path: "/armory/run/validate", body: `{"raw_template":"GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n","attack_type":"harpoon","wordlists":["users","passwords"]}`, wantStdout: "status: ok\n"},
		{name: "run validate with grpc framing", args: []string{"armory", "run", "validate", "--raw-file", rawFile, "--framing", "grpc", "--attack-type", "harpoon"}, response: "{\"status\":\"ok\"}\n", method: http.MethodPost, path: "/armory/run/validate", body: `{"raw_template":"GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n","framing":"grpc","attack_type":"harpoon","wordlists":[]}`, wantStdout: "status: ok\n"},
		{name: "run validate with grpc-web framing", args: []string{"armory", "run", "validate", "--raw-file", rawFile, "--framing", "grpc-web", "--attack-type", "harpoon"}, response: "{\"status\":\"ok\"}\n", method: http.MethodPost, path: "/armory/run/validate", body: `{"raw_template":"GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n","framing":"grpc-web","attack_type":"harpoon","wordlists":[]}`, wantStdout: "status: ok\n"},
		{name: "run validate with connect framing", args: []string{"armory", "run", "validate", "--raw-file", rawFile, "--framing", "connect", "--attack-type", "harpoon"}, response: "{\"status\":\"ok\"}\n", method: http.MethodPost, path: "/armory/run/validate", body: `{"raw_template":"GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n","framing":"connect","attack_type":"harpoon","wordlists":[]}`, wantStdout: "status: ok\n"},
		{name: "run validate with empty framing", args: []string{"armory", "run", "validate", "--raw-file", rawFile, "--framing", "", "--attack-type", "harpoon"}, response: "{\"status\":\"ok\"}\n", method: http.MethodPost, path: "/armory/run/validate", body: `{"raw_template":"GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n","framing":"","attack_type":"harpoon","wordlists":[]}`, wantStdout: "status: ok\n"},
		{name: "run validate with a scope answer", args: []string{"armory", "run", "validate", "--raw-file", rawFile, "--attack-type", "harpoon"}, response: `{"status":"ok","scope":` + outOfScope + "}\n", method: http.MethodPost, path: "/armory/run/validate", body: `{"raw_template":"GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n","attack_type":"harpoon","wordlists":[]}`, wantStdout: "status: ok\n" + outOfScopeHuman},
		{name: "run scope", args: []string{"armory", "run", "scope", runID}, response: outOfScope + "\n", method: http.MethodGet, path: "/armory/run/" + runID + "/scope", wantStdout: outOfScopeHuman},
		{name: "run pause", args: []string{"armory", "run", "pause", runID}, response: run, method: http.MethodPost, path: "/armory/run/" + runID + "/pause", wantStderr: "armory run " + runID + " paused successfully\n"},
		{name: "run resume", args: []string{"armory", "run", "resume", runID}, response: run, method: http.MethodPost, path: "/armory/run/" + runID + "/resume", wantStderr: "armory run " + runID + " resumed successfully\n"},
		{name: "run cancel", args: []string{"armory", "run", "cancel", runID}, response: run, method: http.MethodPost, path: "/armory/run/" + runID + "/cancel", wantStderr: "armory run " + runID + " cancelled successfully\n"},
		{name: "run delete", args: []string{"armory", "run", "delete", runID}, response: `{"id":"` + runID + `"}` + "\n", method: http.MethodDelete, path: "/armory/run/" + runID, wantStderr: "armory run " + runID + " deleted successfully\n"},
		{name: "run failed attempts", args: []string{"armory", "run", "failed-attempts", runID}, response: failedAttempts, method: http.MethodGet, path: "/armory/run/" + runID + "/failed-attempts", wantStdout: "id: " + templateID + "\npayloads: 0=\"abc\", 1=\"a\\nb\"\nerror: message 1: line 7 column 10: bad\ncreated_at: 2026-01-02T03:04:05Z\n"},
		{name: "run traffic", args: []string{"armory", "run", "traffic", runID, "--limit", "10", "--cursor", templateID}, response: `{"items":[{"id":"` + templateID + `","method":"GET","host":"example.com","path":"/login","status_code":200,"length":"12"}],"next_cursor":"` + runID + `","index":{"complete":false}}` + "\n", method: http.MethodGet, path: "/armory/run/" + runID + "/traffic", query: "cursor=" + templateID + "&limit=10", wantStdout: "#  ID                                    METHOD  HOST         PATH    STATUS  LENGTH  PROTOCOL\n" +
			"0  " + templateID + "  GET     example.com  /login  200     12      \n" +
			"#  ID                                    METHOD  HOST         PATH    STATUS  LENGTH  PROTOCOL\n"},
	} {
		t.Run("should encode "+test.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, test.response)
			args := append([]string{"--config-dir", configDir, "--instance", "work"}, test.args...)
			stdout, stderr, err := runMarasi(binary, args...)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			got := sent.snapshot()
			if got.Method != test.method || got.Path != test.path || got.RawQuery != test.query || got.Body != test.body {
				t.Fatalf("\nwanted:\n%s %s?%s body %q\ngot:\n%s %s?%s body %q", test.method, test.path, test.query, test.body, got.Method, got.Path, got.RawQuery, got.Body)
			}
			if test.body != "" && got.ContentType != "application/json" {
				t.Fatalf("\nwanted:\napplication/json\ngot:\n%s", got.ContentType)
			}
			if stdout != test.wantStdout {
				t.Fatalf("\nwanted stdout:\n%q\ngot:\n%q", test.wantStdout, stdout)
			}
			if test.name == "run traffic" {
				test.wantStderr = "next_cursor=" + runID + "\nnotice: the traffic index is still building; text results may be incomplete\n"
			}
			if stderr != test.wantStderr {
				t.Fatalf("\nwanted stderr:\n%q\ngot:\n%q", test.wantStderr, stderr)
			}
		})
	}
}

func TestArmoryCommandOptions(t *testing.T) {
	binary := buildMarasi(t)
	templateID := "0193802f-f0e7-73d9-a764-06d21e367809"

	t.Run("should accept attack type regardless of case", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, `{"id":"x"}`)
		if _, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "create", "--template", templateID, "--attack-type", "Harpoon"); err != nil {
			t.Fatal(err)
		}
		if got := sent.snapshot().Body; got != `{"template_id":"`+templateID+`","attack_type":"harpoon","wordlists":[]}` {
			t.Fatalf("\nwanted:\ncanonical attack type\ngot:\n%s", got)
		}
	})

	t.Run("should validate piped stdin", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, "{\"status\":\"ok\"}\n")
		var stdout, stderr bytes.Buffer
		command := exec.Command(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "validate", "--attack-type", "harpoon", "--json")
		command.Stdin = strings.NewReader("GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n")
		command.Stdout = &stdout
		command.Stderr = &stderr
		err := command.Run()
		if err != nil || stdout.String() != "{\"status\":\"ok\"}\n" || stderr.String() != "" {
			t.Fatalf("\nwanted:\nJSON response on stdout\ngot:\nstdout %q, stderr %q, error %v", stdout.String(), stderr.String(), err)
		}
		want := `{"raw_template":"GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n","attack_type":"harpoon","wordlists":[]}`
		if got := sent.snapshot().Body; got != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})

	t.Run("should pass control bodies through and normalize errors in JSON mode", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		body := " {\n  \"items\": []\n} "
		startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "template", "list", "--json")
		if err != nil || stdout != body || stderr != "" {
			t.Fatalf("\nwanted:\nbyte-for-byte JSON body\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}

		missingDir := serviceConfigDir(t)
		stdout, stderr, err = runMarasi(binary, "--config-dir", missingDir, "--instance", "work", "armory", "template", "list", "--json")
		assertJSONCommandError(t, stdout, stderr, err, "instance work is not running")

		errorDir := serviceConfigDir(t)
		startCannedControlAPI(t, errorDir, "work", http.StatusBadRequest, `{"error":"invalid_armory_request"}`)
		stdout, stderr, err = runMarasi(binary, "--config-dir", errorDir, "--instance", "work", "armory", "template", "create", "--name", "Login", "--json")
		assertJSONCommandError(t, stdout, stderr, err, "creating Armory template: invalid_armory_request")
	})

	t.Run("should mention paused runs in run list and cancel help", func(t *testing.T) {
		for _, args := range [][]string{{"armory", "run", "list", "--help"}, {"armory", "run", "cancel", "--help"}} {
			stdout, _, err := runMarasi(binary, args...)
			if err != nil || !strings.Contains(stdout, "paused") {
				t.Fatalf("\nwanted:\nhelp mentioning paused for %v\ngot:\n%q, error %v", args, stdout, err)
			}
		}
	})

	t.Run("should refuse an invalid framing on armory run validate before contacting the service", func(t *testing.T) {
		rawFile := filepath.Join(t.TempDir(), "request.raw")
		if err := os.WriteFile(rawFile, []byte("GET /@@ HTTP/1.1\r\nHost: example.com\r\n\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"http1", "h2", "sse", "ndjson", "bogus"} {
			configDir := serviceConfigDir(t)
			stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "validate", "--raw-file", rawFile, "--attack-type", "harpoon", "--framing", bad)
			if err == nil || stdout != "" || !strings.Contains(stderr, `--framing must be grpc, grpc-web, or connect, not "`+bad+`"`) {
				t.Fatalf("\nwanted:\nrefusal for --framing %q\ngot:\nstdout %q, stderr %q, error %v", bad, stdout, stderr, err)
			}
		}
		stdout, _, err := runMarasi(binary, "armory", "run", "validate", "--help")
		if err != nil || !strings.Contains(stdout, "--framing") {
			t.Fatalf("\nwanted:\nvalidate help mentioning --framing\ngot:\n%q, error %v", stdout, err)
		}
	})

	t.Run("should mention harpoon per-position wordlists in run create and validate help", func(t *testing.T) {
		for _, args := range [][]string{{"armory", "run", "create", "--help"}, {"armory", "run", "validate", "--help"}} {
			stdout, _, err := runMarasi(binary, args...)
			if err != nil || !strings.Contains(stdout, "harpoon accepts one shared wordlist or one per position") {
				t.Fatalf("\nwanted:\nhelp mentioning harpoon per-position wordlists for %v\ngot:\n%q, error %v", args, stdout, err)
			}
		}
	})

	t.Run("should print why an Armory run was refused", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusBadRequest, `{"error":"invalid_armory_request","message":"harpoon requires either one wordlist or one wordlist per template position"}`)
		stdout, stderr, err := executeRoot(t, "--config-dir", configDir, "--instance", "work", "armory", "run", "create", "--template", "01937d13-9632-75b1-9e73-c5129b06fa8c", "--attack-type", "harpoon", "--wordlist", "a.txt", "--wordlist", "b.txt")
		if err == nil || stdout != "" {
			t.Fatalf("\nwanted:\nan error and no stdout\ngot:\nerror %v, stdout %q", err, stdout)
		}
		want := "creating Armory run: invalid_armory_request: harpoon requires either one wordlist or one wordlist per template position"
		if !strings.Contains(stderr, want) {
			t.Fatalf("\nwanted stderr containing:\n%s\ngot:\n%s", want, stderr)
		}
	})
}

func TestArmoryRunStartScopeWarning(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	runID := "01938032-1b17-7243-b035-e6a9f4645904"
	run := `{"id":"` + runID + `","status":"in_progress"}` + "\n"
	started := "armory run " + runID + " started successfully\n"
	some := `"out_of_scope":{"count":7,"examples":[{"url":"https://a.test/?","rule":null},{"url":"https://b.test/","rule":null}]}}`
	none := `"out_of_scope":{"count":0,"examples":[]}}`
	for _, test := range []struct {
		name        string
		scopeStatus int
		scope       string
		want        string
	}{
		{"not warn when every URL is in scope", http.StatusOK, `{"scope_enabled":true,"complete":true,"checked_urls":3,` + none, ""},
		{"not warn while scope is off", http.StatusOK, `{"scope_enabled":false,"complete":false,"incomplete_reason":"time_limit","checked_urls":9,` + some, ""},
		{"warn of URLs out of scope", http.StatusOK, `{"scope_enabled":true,"complete":true,"checked_urls":9,` + some, "7 of the 9 URLs checked for this run are out of scope: https://a.test/?, https://b.test/, ..."},
		{"warn of a partial check", http.StatusOK, `{"scope_enabled":true,"complete":false,"incomplete_reason":"request_limit","checked_urls":9,` + none, "0 of the 9 URLs checked for this run are out of scope (not every URL was checked: request_limit)"},
		{"warn when the instance cannot check the run", http.StatusNotFound, `{"error":"not_found"}`, "the run was not checked against the scope: "},
	} {
		t.Run("should "+test.name+" and start the run", func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPIHandler(t, configDir, "work", func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/scope") {
					w.WriteHeader(test.scopeStatus)
					io.WriteString(w, test.scope)
					return
				}
				io.WriteString(w, run)
			})
			stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "start", runID)
			if err != nil || stdout != "" || !strings.HasSuffix(stderr, started) {
				t.Fatalf("\nwanted:\na started run\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
			}
			if got := strings.TrimSuffix(stderr, started); test.want == "" && got != "" || !strings.HasPrefix(got, "warning: "+test.want) && test.want != "" {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q", test.want, got)
			}
			if got := sent.snapshot(); got.Method != http.MethodPost || got.Path != "/armory/run/"+runID+"/start" {
				t.Fatalf("\nwanted:\nthe start after the check\ngot:\n%s %s", got.Method, got.Path)
			}

			stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "start", runID, "--json")
			if err != nil || stderr != "" {
				t.Fatalf("\nwanted:\nno stderr\ngot:\nstderr %q, error %v", stderr, err)
			}
			if test.want == "" {
				if stdout != run {
					t.Fatalf("\nwanted:\n%s\ngot:\n%s", run, stdout)
				}
				return
			}
			var body struct{ ID, Status, Warning string }
			if err := json.Unmarshal([]byte(stdout), &body); err != nil || body.ID != runID || body.Status != "in_progress" || !strings.HasPrefix(body.Warning, test.want) {
				t.Fatalf("\nwanted:\nthe run with warning %q\ngot:\n%s, error %v", test.want, stdout, err)
			}
		})
	}

	t.Run("should only print the start's error for a run that does not exist", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusNotFound, `{"error":"not_found"}`)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "start", runID)
		if err == nil || stdout != "" || strings.Contains(stderr, "warning") || !strings.Contains(stderr, "starting Armory run") {
			t.Fatalf("\nwanted:\nthe start error alone\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
	})
}

func armoryRunHuman(runID, templateID string) string {
	return "id: " + runID + "\ntemplate_id: " + templateID + "\nstatus: draft\nattack_type: tandem\nuse_https: false\nmax_concurrent: 4\nwordlists: users, passwords\ncreated_at: 2026-01-02T03:04:05Z\nstarted_at: \nfinished_at: \nentries: 2\nfailed_attempts: 1\n"
}

func TestArmoryCommandLifecycle(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("service process fixture uses Unix control sockets")
	}
	requestStarted := make(chan struct{})
	signalStarted := sync.OnceFunc(func() { close(requestStarted) })
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		signalStarted()
		select {
		case <-time.After(200 * time.Millisecond):
			w.WriteHeader(http.StatusNoContent)
		case <-request.Context().Done():
		}
	}))
	defer target.Close()

	binary := buildMarasi(t)
	configDir := serviceConfigDir(t)
	if err := os.MkdirAll(filepath.Join(configDir, "wordlists"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "wordlists", "users.txt"), []byte(strings.Repeat("alice\n", 100)), 0o600); err != nil {
		t.Fatal(err)
	}
	rawFile := filepath.Join(t.TempDir(), "request.raw")
	raw := "GET /@@fallback@@ HTTP/1.1\r\nHost: " + strings.TrimPrefix(target.URL, "http://") + "\r\n\r\n"
	if err := os.WriteFile(rawFile, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop") })
	if _, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "start", "--project-name", "armory-cli", "--port", "0"); err != nil {
		t.Fatalf("starting service: %v", err)
	}

	templateBody, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "--json", "armory", "template", "create", "--name", "Lifecycle", "--raw-file", rawFile)
	if err != nil {
		t.Fatalf("creating template: %v", err)
	}
	var template struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(templateBody), &template); err != nil || template.ID == "" {
		t.Fatalf("decoding template response %q: %v", templateBody, err)
	}
	runBody, runStderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "--json", "armory", "run", "create", "--template", template.ID, "--attack-type", "harpoon", "--wordlist", "users.txt", "--http")
	if err != nil {
		t.Fatalf("creating run: stdout %q, stderr %q, error %v", runBody, runStderr, err)
	}
	var run struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(runBody), &run); err != nil || run.ID == "" || run.Status != "draft" {
		t.Fatalf("decoding run response %q: %v", runBody, err)
	}
	if _, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "start", run.ID); err != nil {
		t.Fatalf("starting run: %v", err)
	}
	select {
	case <-requestStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Armory request")
	}
	var traffic, cursor string
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		traffic, cursor, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "traffic", run.ID)
		if err == nil && strings.Contains(traffic, "GET") {
			break
		}
	}
	if err != nil || !strings.Contains(traffic, "GET") || cursor != "" {
		t.Fatalf("listing run traffic: stdout %q, stderr %q, error %v", traffic, cursor, err)
	}
	if _, _, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "cancel", run.ID); err != nil {
		t.Fatalf("cancelling run: %v", err)
	}

	t.Run("should validate raw and message-form templates according to --framing", func(t *testing.T) {
		goodGRPC := filepath.Join(t.TempDir(), "grpc-good.raw")
		badGRPC := filepath.Join(t.TempDir(), "grpc-bad.raw")
		if err := os.WriteFile(goodGRPC, []byte("POST /test.Echo/Say HTTP/2\r\n:authority: example.com\r\ncontent-type: application/grpc\r\n\r\n--- message ---\n1:LEN {\"@@a@@\"}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(badGRPC, []byte("POST /test.Echo/Say HTTP/2\r\n:authority: example.com\r\ncontent-type: application/grpc\r\n\r\n--- message ---\n1:VARINT notanumber@@1@@\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Omitting --framing keeps raw-text validation for plain HTTP/1.1.
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "validate", "--raw-file", rawFile, "--attack-type", "harpoon", "--wordlist", "users.txt", "--http")
		if err != nil || !strings.Contains(stdout, "status: ok") {
			t.Fatalf("\nwanted:\nstatus ok for plain HTTP/1.1 without --framing\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}

		// Valid message-form gRPC template passes with --framing grpc.
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "validate", "--raw-file", goodGRPC, "--framing", "grpc", "--attack-type", "harpoon", "--wordlist", "users.txt")
		if err != nil || !strings.Contains(stdout, "status: ok") {
			t.Fatalf("\nwanted:\nstatus ok for valid gRPC template with --framing grpc\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}

		// Broken message-form body is caught only when --framing grpc is passed.
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "validate", "--raw-file", badGRPC, "--attack-type", "harpoon", "--wordlist", "users.txt")
		if err != nil || !strings.Contains(stdout, "status: ok") {
			t.Fatalf("\nwanted:\nraw-text pass without --framing\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "validate", "--raw-file", badGRPC, "--framing", "grpc", "--attack-type", "harpoon", "--wordlist", "users.txt")
		if err == nil || stdout != "" || !strings.Contains(stderr, "invalid_armory_request") || !strings.Contains(stderr, "line 6") {
			t.Fatalf("\nwanted:\nrefusal naming line 6 with --framing grpc\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}

		// Plain HTTP/1.1 template with mismatched --framing grpc is refused.
		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "validate", "--raw-file", rawFile, "--framing", "grpc", "--attack-type", "harpoon", "--wordlist", "users.txt", "--http")
		if err == nil || stdout != "" || !strings.Contains(stderr, "invalid_armory_request") {
			t.Fatalf("\nwanted:\nrefusal for mismatched content type with --framing grpc\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
	})

	t.Run("should validate and create a per-position harpoon run against a two-position template", func(t *testing.T) {
		if err := os.WriteFile(filepath.Join(configDir, "wordlists", "roles.txt"), []byte("admin\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		twoPosFile := filepath.Join(t.TempDir(), "twopos.raw")
		twoPosRaw := "GET /@@user@@?role=@@member@@ HTTP/1.1\r\nHost: " + strings.TrimPrefix(target.URL, "http://") + "\r\n\r\n"
		if err := os.WriteFile(twoPosFile, []byte(twoPosRaw), 0o600); err != nil {
			t.Fatal(err)
		}

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "validate", "--raw-file", twoPosFile, "--attack-type", "harpoon", "--wordlist", "users.txt", "--wordlist", "roles.txt", "--http")
		if err != nil || !strings.Contains(stdout, "status: ok") {
			t.Fatalf("\nwanted:\nstatus ok for per-position harpoon\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "validate", "--raw-file", twoPosFile, "--attack-type", "harpoon", "--wordlist", "users.txt", "--wordlist", "", "--http")
		if err == nil || stdout != "" || !strings.Contains(stderr, "wordlist name must not be empty") {
			t.Fatalf("\nwanted:\nempty wordlist name refusal\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}

		stdout, stderr, err = runMarasi(binary, "--config-dir", configDir, "--instance", "work", "armory", "run", "validate", "--raw-file", twoPosFile, "--attack-type", "harpoon", "--wordlist", "users.txt", "--wordlist", "roles.txt", "--wordlist", "extra.txt", "--http")
		if err == nil || stdout != "" || !strings.Contains(stderr, "harpoon requires either one wordlist or one wordlist per template position") {
			t.Fatalf("\nwanted:\ncount mismatch refusal\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
	})
}
