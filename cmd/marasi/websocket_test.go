package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestWebSocketListCommand(t *testing.T) {
	const (
		newID    = "01938032-1b17-7243-b035-e6a9f4645904"
		oldID    = "0193802f-f0e7-73d9-a764-06d21e367809"
		longPath = "/12345678901234567890123456789012345678901234567890"
		body     = `{"items":[{"id":"` + newID + `","request_id":"pair-new","state":"error","transport":"ws","host":"example.com","path":"` + longPath + `","message_count":42},{"id":"` + oldID + `","request_id":"pair-old","state":"closed","transport":"wss","host":"other.test","path":"/short","message_count":0}],"next_cursor":"` + oldID + `"}` + "\n"
	)
	t.Run("should request a page and print rows in API order with a truncated path", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		stdout, stderr, err := executeRoot(t, "--config-dir", configDir, "--instance", "work", "websocket", "list", "--limit", "2", "--cursor", newID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		got := sent.snapshot()
		if got.Method != http.MethodGet || got.Path != "/websocket" || got.RawQuery != "cursor="+newID+"&limit=2" || got.Body != "" {
			t.Fatalf("\nwanted:\nGET /websocket?cursor=%s&limit=2 without a body\ngot:\n%s %s?%s body %q", newID, got.Method, got.Path, got.RawQuery, got.Body)
		}
		header := "ID                                    REQUEST ID  STATE   TRANSPORT  HOST         PATH                                      MESSAGES\n"
		want := header +
			newID + "  pair-new    error   ws         example.com  /123456789012345678901234567890123456...  42\n" +
			oldID + "  pair-old    closed  wss        other.test   /short                                    0\n" +
			header
		if stdout != want || stderr != "next_cursor="+oldID+"\n" {
			t.Fatalf("\nwanted:\nstdout %q\nstderr %q\ngot:\nstdout %q\nstderr %q", want, "next_cursor="+oldID+"\n", stdout, stderr)
		}
	})

	t.Run("should send limit 200 by default and print nothing for an empty list", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, `{"items":[],"next_cursor":null}`+"\n")
		stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "list")
		if err != nil || stdout != "" || stderr != "" {
			t.Fatalf("\nwanted:\nempty stdout and stderr with no error\ngot:\nstdout %q\nstderr %q\nerror %v", stdout, stderr, err)
		}
		got := sent.snapshot()
		if got.Method != http.MethodGet || got.Path != "/websocket" || got.RawQuery != "limit=200" {
			t.Fatalf("\nwanted:\nGET /websocket?limit=200\ngot:\n%s %s?%s", got.Method, got.Path, got.RawQuery)
		}
	})

	for _, position := range []string{"before", "after"} {
		t.Run("should pass the API body through with --json "+position+" the subcommand", func(t *testing.T) {
			configDir := serviceConfigDir(t)
			startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
			args := []string{"--config-dir", configDir, "--instance", "work"}
			if position == "before" {
				args = append(args, "--json")
			}
			args = append(args, "websocket", "list")
			if position == "after" {
				args = append(args, "--json")
			}
			stdout, stderr, err := runMarasi(buildMarasi(t), args...)
			if err != nil || stdout != body || stderr != "" {
				t.Fatalf("\nwanted:\nstdout %q and empty stderr with no error\ngot:\nstdout %q\nstderr %q\nerror %v", body, stdout, stderr, err)
			}
		})
	}

	t.Run("should name the missing instance", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		stdout, stderr, err := executeRoot(t, "--config-dir", configDir, "--instance", "work", "websocket", "list")
		if err == nil || !strings.Contains(err.Error(), "instance work is not running") || stdout != "" || !strings.Contains(stderr, "instance work is not running") {
			t.Fatalf("\nwanted:\nmissing instance error on stderr\ngot:\nstdout %q\nstderr %q\nerror %v", stdout, stderr, err)
		}
	})

	t.Run("should use the listing operation for API errors", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusBadRequest, `{"error":"bad_request"}`)
		stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "list", "--json")
		assertJSONCommandError(t, stdout, stderr, err, "listing websocket connections: bad_request")
	})

	t.Run("should reject extra arguments and unsupported flags before dialing", func(t *testing.T) {
		for _, args := range [][]string{{"list", "extra"}, {"list", "--project", "elsewhere"}, {"list", "-l", "2"}} {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
			commandArgs := append([]string{"--config-dir", configDir, "--instance", "work", "websocket"}, args...)
			_, _, err := executeRoot(t, commandArgs...)
			if err == nil || len(sent.requests()) != 0 {
				t.Fatalf("\nwanted:\nargument error without API request\ngot:\nerror %v requests %+v", err, sent.requests())
			}
		}
	})
}

func TestWebSocketInjectCommand(t *testing.T) {
	t.Parallel()

	const id = "0193802f-f0e7-73d9-a764-06d21e367809"
	const body = `{"id":"0193802f-f0e7-73d9-a764-06d21e367810","connection_id":"` + id + `","payload":""}` + "\n"
	binary := buildMarasi(t)
	baseArgs := func(configDir string) []string {
		return []string{"--config-dir", configDir, "--instance", "work", "websocket", "inject", id}
	}

	t.Run("should send an empty frame with character-device stdin", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		args := append(baseArgs(configDir), "--direction", "client", "--opcode", "9")
		stdout, stderr, err := runMarasi(binary, args...)
		if err != nil || stdout != "" || stderr != "websocket "+id+" injected\n" {
			t.Fatalf("\nwanted:\nempty stdout and injection on stderr\ngot:\n%q %q %v", stdout, stderr, err)
		}
		got := sent.snapshot()
		if got.Method != http.MethodPost || got.Path != "/websocket/"+id+"/inject" || got.Body != `{"direction":"client","opcode":9,"payload":""}` || got.ContentType != "application/json" || len(sent.requests()) != 1 {
			t.Fatalf("\nwanted:\nPOST inject empty frame once\ngot:\n%+v", got)
		}
	})

	t.Run("should not block reading an open terminal", func(t *testing.T) {
		if runtime.GOOS != "darwin" {
			t.Skip("uses the macOS script command to allocate a terminal")
		}
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		stdin, keepOpen, err := os.Pipe()
		if err != nil {
			t.Fatalf("creating open terminal input: %v", err)
		}
		t.Cleanup(func() { stdin.Close(); keepOpen.Close() })
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		t.Cleanup(cancel)
		args := append([]string{"-q", "/dev/null", binary}, append(baseArgs(configDir), "--direction", "client", "--opcode", "9")...)
		command := exec.CommandContext(ctx, "script", args...)
		command.Stdin = stdin
		var terminal bytes.Buffer
		command.Stdout = &terminal
		command.Stderr = &terminal
		err = command.Run()
		if ctx.Err() != nil || err != nil {
			t.Fatalf("\nwanted:\ninjection to complete while terminal stays open\ngot:\n%q %v %v", terminal.String(), err, ctx.Err())
		}
		if got := sent.snapshot(); got.Method != http.MethodPost || got.Path != "/websocket/"+id+"/inject" || got.Body != `{"direction":"client","opcode":9,"payload":""}` {
			t.Fatalf("\nwanted:\nPOST empty frame from open terminal\ngot:\n%+v", got)
		}
	})

	t.Run("should base64-encode piped bytes and pass the JSON response through", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		args := append(baseArgs(configDir), "--direction", "server", "--opcode", "2", "--json")
		command := exec.Command(binary, args...)
		command.Stdin = bytes.NewReader([]byte{0, 1, 255})
		var stdout, stderr bytes.Buffer
		command.Stdout, command.Stderr = &stdout, &stderr
		if err := command.Run(); err != nil || stdout.String() != body || stderr.String() != "" {
			t.Fatalf("\nwanted:\nAPI body on stdout with empty stderr\ngot:\n%q %q %v", stdout.String(), stderr.String(), err)
		}
		if got := sent.snapshot(); got.Body != `{"direction":"server","opcode":2,"payload":"AAH/"}` {
			t.Fatalf("\nwanted:\nbase64 piped bytes\ngot:\n%+v", got)
		}
	})

	t.Run("should prefer file bytes to piped bytes", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		file := filepath.Join(t.TempDir(), "frame.bin")
		if err := os.WriteFile(file, []byte("from file"), 0o600); err != nil {
			t.Fatalf("writing frame file: %v", err)
		}
		args := append([]string{"--json"}, append(baseArgs(configDir), "--direction", "client", "--opcode", "1", "--file", file)...)
		command := exec.Command(binary, args...)
		command.Stdin = bytes.NewReader([]byte("from pipe"))
		var stdout, stderr bytes.Buffer
		command.Stdout, command.Stderr = &stdout, &stderr
		if err := command.Run(); err != nil || stdout.String() != body || stderr.String() != "" {
			t.Fatalf("\nwanted:\nAPI body on stdout with empty stderr\ngot:\n%q %q %v", stdout.String(), stderr.String(), err)
		}
		if got := sent.snapshot(); got.Body != `{"direction":"client","opcode":1,"payload":"ZnJvbSBmaWxl"}` {
			t.Fatalf("\nwanted:\nbase64 file bytes\ngot:\n%+v", got)
		}
	})

	t.Run("should send compress never only when asked", func(t *testing.T) {
		for _, test := range []struct {
			flags []string
			want  string
		}{
			{flags: []string{"--compress", "never"}, want: `{"direction":"client","opcode":1,"payload":"","compress":"never"}`},
			{flags: []string{"--compress", "auto"}, want: `{"direction":"client","opcode":1,"payload":"","compress":"auto"}`},
		} {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
			args := append(baseArgs(configDir), append([]string{"--direction", "client", "--opcode", "1"}, test.flags...)...)
			if _, _, err := runMarasi(binary, args...); err != nil {
				t.Fatalf("injecting with %v: %v", test.flags, err)
			}
			if got := sent.snapshot(); got.Body != test.want {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", test.want, got.Body)
			}
		}
	})

	t.Run("should reject missing or bad flags before dialing", func(t *testing.T) {
		for _, flags := range [][]string{{"--direction", "client", "--opcode", "1", "--compress", "sometimes"}, {}, {"--direction", "client"}, {"--opcode", "1"}, {"--direction", "other", "--opcode", "1"}, {"--direction", "client", "--opcode", "-1"}, {"--direction", "client", "--opcode", "16"}, {"--direction", "client", "--opcode", "bad"}} {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
			args := append(baseArgs(configDir), flags...)
			stdout, _, err := runMarasi(binary, args...)
			if err == nil || stdout != "" || len(sent.requests()) != 0 {
				t.Fatalf("\nwanted:\nflag error before dialing for %v\ngot:\nstdout %q error %v requests %+v", flags, stdout, err, sent.requests())
			}
		}
	})

	t.Run("should use the injection operation for JSON API errors", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusConflict, `{"error":"websocket_not_open"}`)
		args := append(baseArgs(configDir), "--direction", "client", "--opcode", "1", "--json")
		stdout, stderr, err := runMarasi(binary, args...)
		assertJSONCommandError(t, stdout, stderr, err, "injecting websocket message: websocket_not_open")
	})

	t.Run("should name an unreachable instance", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		args := append(baseArgs(configDir), "--direction", "client", "--opcode", "1")
		stdout, stderr, err := runMarasi(binary, args...)
		if err == nil || stdout != "" || !strings.Contains(stderr, "instance work is not running") {
			t.Fatalf("\nwanted:\nmissing instance error\ngot:\n%q %q %v", stdout, stderr, err)
		}
	})
}

func TestWebSocketCloseCommand(t *testing.T) {
	t.Parallel()

	const id = "0193802f-f0e7-73d9-a764-06d21e367809"
	const body = `{"id":"` + id + `","state":"closed","close_code":1000}` + "\n"
	binary := buildMarasi(t)

	for _, test := range []struct {
		name  string
		flags []string
		body  string
		json  bool
	}{
		{name: "should omit flags and print success on stderr", body: `{}`},
		{name: "should send an explicit zero code", flags: []string{"--code", "0"}, body: `{"code":0}`},
		{name: "should send a code without local validation", flags: []string{"--code", "1005"}, body: `{"code":1005}`},
		{name: "should send a reason only", flags: []string{"--reason", "done"}, body: `{"reason":"done"}`},
		{name: "should send both flags and pass through JSON", flags: []string{"--code", "3001", "--reason", "bye", "--json"}, body: `{"code":3001,"reason":"bye"}`, json: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
			args := append([]string{"--config-dir", configDir, "--instance", "work", "websocket", "close", id}, test.flags...)
			stdout, stderr, err := runMarasi(binary, args...)
			wantStdout, wantStderr := "", "websocket "+id+" closed\n"
			if test.json {
				wantStdout, wantStderr = body, ""
			}
			if err != nil || stdout != wantStdout || stderr != wantStderr {
				t.Fatalf("\nwanted:\nstdout %q stderr %q and no error\ngot:\nstdout %q stderr %q error %v", wantStdout, wantStderr, stdout, stderr, err)
			}
			got := sent.snapshot()
			if got.Method != http.MethodPost || got.Path != "/websocket/"+id+"/close" || got.Body != test.body || got.ContentType != "application/json" || len(sent.requests()) != 1 {
				t.Fatalf("\nwanted:\nPOST close with %s\ngot:\n%+v", test.body, got)
			}
		})
	}

	t.Run("should allow --json before the command", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		stdout, stderr, err := runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "websocket", "close", id)
		if err != nil || stdout != body || stderr != "" {
			t.Fatalf("\nwanted:\nunchanged API body on stdout\ngot:\n%q %q %v", stdout, stderr, err)
		}
	})

	t.Run("should report API failures with the close operation", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusConflict, `{"error":"websocket_not_open"}`)
		stdout, stderr, err := runMarasi(binary, "--json", "--config-dir", configDir, "--instance", "work", "websocket", "close", id)
		assertJSONCommandError(t, stdout, stderr, err, "closing websocket connection: websocket_not_open")
	})

	t.Run("should name a missing instance", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "websocket", "close", id)
		if err == nil || stdout != "" || !strings.Contains(stderr, "instance work is not running") {
			t.Fatalf("\nwanted:\nmissing instance on stderr\ngot:\n%q %q %v", stdout, stderr, err)
		}
	})
}

func TestWebSocketGetCommands(t *testing.T) {
	const (
		connectionID = "0193802f-f0e7-73d9-a764-06d21e367809"
		requestID    = "0193802f-f0e7-73d9-a764-06d21e36780a"
		body         = `{"id":"0193802f-f0e7-73d9-a764-06d21e367809","request_id":"0193802f-f0e7-73d9-a764-06d21e36780a","state":"open","transport":"wss","host":"example.com","path":"/chat?room=1","started_at":"2026-01-02T03:04:05Z","closed_at":null,"close_code":0,"close_reason":"","deflate":null,"removed_extensions":[],"message_count":7}` + "\n"
		wantHuman    = "id: " + connectionID + "\n" +
			"request_id: " + requestID + "\n" +
			"state: open\n" +
			"transport: wss\n" +
			"host: example.com\n" +
			"path: /chat?room=1\n" +
			"started_at: 2026-01-02T03:04:05Z\n" +
			"closed_at: null\n" +
			"close_code: 0\n" +
			"close_reason: \n" +
			"deflate: null\n" +
			"removed_extensions: \n" +
			"message_count: 7\n"
	)

	t.Run("websocket get prints negotiated deflate and removed extensions", func(t *testing.T) {
		const deflateBody = `{"id":"0193802f-f0e7-73d9-a764-06d21e367809","request_id":"0193802f-f0e7-73d9-a764-06d21e36780a","state":"open","transport":"ws","host":"example.com","path":"/chat","started_at":"2026-01-02T03:04:05Z","closed_at":null,"close_code":0,"close_reason":"","deflate":{"server_no_context_takeover":true,"client_no_context_takeover":false,"server_max_window_bits":12,"client_max_window_bits":15},"removed_extensions":["x-webkit-deflate-frame","foo"],"message_count":12}` + "\n"
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, deflateBody)

		stdout, stderr, err := executeRoot(t, "--config-dir", configDir, "--instance", "work", "websocket", "get", connectionID)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		want := "deflate: server_no_context_takeover=true client_no_context_takeover=false server_max_window_bits=12 client_max_window_bits=15\n" +
			"removed_extensions: x-webkit-deflate-frame, foo\n" +
			"message_count: 12\n"
		if !strings.HasSuffix(stdout, "close_reason: \n"+want) || stderr != "" {
			t.Fatalf("\nwanted:\nstdout ending %q\ngot:\nstdout %q\nstderr %q", want, stdout, stderr)
		}
	})

	for _, test := range []struct {
		name string
		args []string
		path string
	}{
		{name: "websocket get", args: []string{"websocket", "get", connectionID}, path: "/websocket/" + connectionID},
		{name: "traffic websocket", args: []string{"traffic", "websocket", requestID}, path: "/traffic/" + requestID + "/websocket"},
	} {
		t.Run(test.name+" prints the connection fields", func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

			args := append([]string{"--config-dir", configDir, "--instance", "work"}, test.args...)
			stdout, stderr, err := executeRoot(t, args...)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			got := sent.snapshot()
			if got.Method != http.MethodGet || got.Path != test.path || got.Body != "" {
				t.Fatalf("\nwanted:\nGET %s with no body\ngot:\n%s %s with body %q", test.path, got.Method, got.Path, got.Body)
			}
			if stdout != wantHuman || stderr != "" {
				t.Fatalf("\nwanted:\nstdout %q\nstderr %q\ngot:\nstdout %q\nstderr %q", wantHuman, "", stdout, stderr)
			}
		})
	}

	for _, test := range []struct {
		name string
		args []string
		path string
	}{
		{name: "websocket get with --json before the command", args: []string{"--json", "websocket", "get", connectionID}, path: "/websocket/" + connectionID},
		{name: "traffic websocket with --json after the command", args: []string{"traffic", "websocket", requestID, "--json"}, path: "/traffic/" + requestID + "/websocket"},
	} {
		t.Run(test.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

			args := append([]string{"--config-dir", configDir, "--instance", "work"}, test.args...)
			stdout, stderr, err := runMarasi(buildMarasi(t), args...)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			got := sent.snapshot()
			if got.Method != http.MethodGet || got.Path != test.path {
				t.Fatalf("\nwanted:\nGET %s\ngot:\n%s %s", test.path, got.Method, got.Path)
			}
			if stdout != body || stderr != "" {
				t.Fatalf("\nwanted:\nstdout %q\nstderr empty\ngot:\nstdout %q\nstderr %q", body, stdout, stderr)
			}
		})
	}

	t.Run("should name the missing instance", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		stdout, stderr, err := executeRoot(t, "--config-dir", configDir, "--instance", "work", "websocket", "get", connectionID)
		if err == nil || !strings.Contains(err.Error(), "instance work is not running") {
			t.Fatalf("\nwanted:\nerror naming instance work\ngot:\n%v", err)
		}
		if stdout != "" || !strings.Contains(stderr, "instance work is not running") {
			t.Fatalf("\nwanted:\nno stdout and instance named on stderr\ngot:\nstdout %q\nstderr %q", stdout, stderr)
		}
	})

	t.Run("should reject a request-id flag and extra traffic arguments before dialing", func(t *testing.T) {
		for _, args := range [][]string{
			{"websocket", "get", connectionID, "--request-id", requestID},
			{"traffic", "websocket", requestID, "extra"},
		} {
			t.Run(strings.Join(args, " "), func(t *testing.T) {
				configDir := serviceConfigDir(t)
				sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
				commandArgs := append([]string{"--config-dir", configDir, "--instance", "work"}, args...)
				stdout, stderr, err := executeRoot(t, commandArgs...)
				if err == nil {
					t.Fatal("\nwanted:\nargument error\ngot:\nnil")
				}
				if len(sent.requests()) != 0 {
					t.Fatalf("\nwanted:\nno control API request\ngot:\n%+v", sent.requests())
				}
				if stdout != "" || !strings.Contains(stderr, err.Error()) {
					t.Fatalf("\nwanted:\nno stdout and %q on stderr\ngot:\nstdout %q\nstderr %q", err, stdout, stderr)
				}
			})
		}
	})

	t.Run("should use operation-specific control API errors", func(t *testing.T) {
		for _, test := range []struct {
			name string
			args []string
			want string
		}{
			{name: "connection get", args: []string{"websocket", "get", connectionID}, want: "getting websocket connection: not_found"},
			{name: "traffic lookup", args: []string{"traffic", "websocket", requestID}, want: "getting traffic websocket: not_found"},
		} {
			t.Run(test.name, func(t *testing.T) {
				configDir := serviceConfigDir(t)
				startCannedControlAPI(t, configDir, "work", http.StatusNotFound, `{"error":"not_found"}`)
				args := append([]string{"--config-dir", configDir, "--instance", "work"}, test.args...)
				stdout, stderr, err := executeRoot(t, args...)
				if err == nil || err.Error() != test.want {
					t.Fatalf("\nwanted:\n%q\ngot:\n%v", test.want, err)
				}
				if stdout != "" || !strings.Contains(stderr, test.want) {
					t.Fatalf("\nwanted:\nno stdout and %q on stderr\ngot:\nstdout %q\nstderr %q", test.want, stdout, stderr)
				}
			})
		}
	})
}

func TestWebSocketMessagesCommand(t *testing.T) {
	const (
		connectionID = "0193802f-f0e7-73d9-a764-06d21e367809"
		cursor       = "0193802f-f0e7-73d9-a764-06d21e36780a"
		firstID      = "0193802f-f0e7-73d9-a764-06d21e36780c"
		secondID     = "0193802f-f0e7-73d9-a764-06d21e36780b"
	)
	longText := strings.Repeat("é", 81)
	body := `{"items":[{"id":"` + firstID + `","direction":"client","opcode":1,"payload":"` + base64.StdEncoding.EncodeToString([]byte(longText)) + `"},{"id":"` + secondID + `","direction":"server","opcode":9,"payload":""}],"next_cursor":"` + secondID + `"}` + "\n"

	t.Run("should request a page and print oldest message first", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "messages", connectionID, "--limit", "2", "--cursor", cursor)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		got := sent.snapshot()
		if got.Method != http.MethodGet || got.Path != "/websocket/"+connectionID+"/message" || got.RawQuery != "cursor="+cursor+"&limit=2" || got.Body != "" {
			t.Fatalf("\nwanted:\nGET /websocket/%s/message?cursor=%s&limit=2, no body\ngot:\n%s %s?%s body %q", connectionID, cursor, got.Method, got.Path, got.RawQuery, got.Body)
		}
		header := "ID                                    DIRECTION  OPCODE  PREVIEW\n"
		want := header +
			secondID + "  server     9       binary 0 bytes\n" +
			firstID + "  client     1       " + strings.Repeat("é", 80) + "\n" +
			header
		if stdout != want || stderr != "next_cursor="+secondID+"\n" {
			t.Fatalf("\nwanted:\nstdout %q\nstderr %q\ngot:\nstdout %q\nstderr %q", want, "next_cursor="+secondID+"\n", stdout, stderr)
		}
	})

	t.Run("should preview invalid text bytes as binary and send the default limit", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, `{"items":[{"id":"`+firstID+`","direction":"client","opcode":1,"payload":"/w=="}],"next_cursor":null}`+"\n")
		stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "messages", connectionID)
		header := "ID                                    DIRECTION  OPCODE  PREVIEW\n"
		if err != nil || stdout != header+firstID+"  client     1       binary 1 bytes\n"+header || stderr != "" {
			t.Fatalf("\nwanted:\nbinary 1 byte preview and empty stderr\ngot:\nstdout %q stderr %q error %v", stdout, stderr, err)
		}
		if got := sent.snapshot(); got.RawQuery != "limit=200" {
			t.Fatalf("\nwanted:\nlimit=200\ngot:\n%s", got.RawQuery)
		}
	})

	t.Run("should keep control characters inside one text preview row", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, `{"items":[{"id":"`+firstID+`","direction":"client","opcode":1,"payload":"`+base64.StdEncoding.EncodeToString([]byte("hello\tthere\nworld"))+`"}],"next_cursor":null}`+"\n")
		stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "messages", connectionID)
		header := "ID                                    DIRECTION  OPCODE  PREVIEW\n"
		if err != nil || stderr != "" || stdout != header+firstID+`  client     1       hello\tthere\nworld`+"\n"+header {
			t.Fatalf("\nwanted:\none row with escaped tab and newline\ngot:\nstdout %q stderr %q error %v", stdout, stderr, err)
		}
	})

	t.Run("should reject a connection id that is not a uuid before building the message path", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusBadRequest, `{"error":"bad_request"}`)
		_, stderr, err := executeRoot(t, "--config-dir", configDir, "--instance", "work", "websocket", "messages", connectionID+"#")
		if err == nil || !strings.Contains(stderr, `invalid uuid "`+connectionID+`#"`) {
			t.Fatalf("\nwanted:\ninvalid uuid\ngot:\nstderr %q error %v", stderr, err)
		}
		if got := sent.snapshot(); got.Path != "" {
			t.Fatalf("\nwanted:\nno request\ngot:\n%s", got.Path)
		}
	})

	for _, position := range []string{"before", "after"} {
		t.Run("should pass the API body through with --json "+position+" the subcommand", func(t *testing.T) {
			configDir := serviceConfigDir(t)
			startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
			args := []string{"--config-dir", configDir, "--instance", "work"}
			if position == "before" {
				args = append(args, "--json")
			}
			args = append(args, "websocket", "messages", connectionID)
			if position == "after" {
				args = append(args, "--json")
			}
			stdout, stderr, err := runMarasi(buildMarasi(t), args...)
			if err != nil || stdout != body || stderr != "" {
				t.Fatalf("\nwanted:\nstdout %q and empty stderr\ngot:\nstdout %q stderr %q error %v", body, stdout, stderr, err)
			}
		})
	}

	t.Run("should use listing websocket messages for API errors", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusBadRequest, `{"error":"bad_request"}`)
		stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "messages", connectionID, "--json")
		assertJSONCommandError(t, stdout, stderr, err, "listing websocket messages: bad_request")
	})

	t.Run("should name a missing instance", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		stdout, stderr, err := executeRoot(t, "--config-dir", configDir, "--instance", "work", "websocket", "messages", connectionID)
		if err == nil || !strings.Contains(err.Error(), "instance work is not running") || stdout != "" || !strings.Contains(stderr, "instance work is not running") {
			t.Fatalf("\nwanted:\nmissing instance named on stderr\ngot:\nstdout %q stderr %q error %v", stdout, stderr, err)
		}
	})

	t.Run("should pass --query and -q to the API and print index notice when incomplete", func(t *testing.T) {
		incompleteBody := `{"items":[{"id":"` + firstID + `","direction":"client","opcode":1,"payload":"` + base64.StdEncoding.EncodeToString([]byte("hello")) + `"}],"next_cursor":"` + firstID + `","index":{"complete":false}}` + "\n"
		for _, flag := range []string{"-q", "--query"} {
			t.Run(flag, func(t *testing.T) {
				configDir := serviceConfigDir(t)
				sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, incompleteBody)
				stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "messages", connectionID, flag, `opcode = "text" AND "hello"`)
				if err != nil {
					t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
				}
				got := sent.snapshot()
				if got.Method != http.MethodGet || got.Path != "/websocket/"+connectionID+"/message" {
					t.Fatalf("\nwanted:\nGET /websocket/%s/message\ngot:\n%s %s", connectionID, got.Method, got.Path)
				}
				if !strings.Contains(got.RawQuery, "q=opcode+%3D+%22text%22+AND+%22hello%22") {
					t.Fatalf("\nwanted:\nquery parameter q in %q", got.RawQuery)
				}
				header := "ID                                    DIRECTION  OPCODE  PREVIEW\n"
				wantStdout := header + firstID + "  client     1       hello\n" + header
				wantStderr := "next_cursor=" + firstID + "\nnotice: the message index is still building; text results may be incomplete\n"
				if stdout != wantStdout || stderr != wantStderr {
					t.Fatalf("\nwanted:\nstdout %q\nstderr %q\ngot:\nstdout %q\nstderr %q", wantStdout, wantStderr, stdout, stderr)
				}
			})
		}
	})

	t.Run("should print no index notice when index.complete is true", func(t *testing.T) {
		completeBody := `{"items":[],"next_cursor":null,"index":{"complete":true}}` + "\n"
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, completeBody)
		stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "messages", connectionID, "-q", `direction = "client"`)
		if err != nil || stdout != "" || stderr != "" {
			t.Fatalf("\nwanted:\nempty stdout and stderr with no error\ngot:\nstdout %q stderr %q error %v", stdout, stderr, err)
		}
	})

	t.Run("should report invalid_query with position", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusBadRequest, `{"error":"invalid_query","message":"unknown opcode \"bogus\"","position":10}`)
		stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "messages", connectionID, "-q", `opcode = "bogus"`)
		want := `listing websocket messages: invalid_query: unknown opcode "bogus" at position 10`
		if err == nil || stdout != "" || !strings.Contains(stderr, want) {
			t.Fatalf("\nwanted:\nexit 1 with %q\ngot:\nstdout %q stderr %q error %v", want, stdout, stderr, err)
		}
	})

	t.Run("should send payload_prefix and render truncated previews using full payload_size", func(t *testing.T) {
		// Cut a multi-byte UTF-8 rune ("hié" = 4 bytes) at 3 bytes to prove mid-rune trim works.
		cutUTF8 := base64.StdEncoding.EncodeToString([]byte("hié")[:3])
		prefixedBody := `{"items":[` +
			`{"id":"` + firstID + `","direction":"client","opcode":1,"payload":"` + cutUTF8 + `","payload_size":1048576,"payload_truncated":true},` +
			`{"id":"` + secondID + `","direction":"server","opcode":2,"payload":"AAEC","payload_size":2048,"payload_truncated":true},` +
			`{"id":"` + cursor + `","direction":"client","opcode":1,"payload":"","payload_size":512,"payload_truncated":true}` +
			`],"next_cursor":null}` + "\n"
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, prefixedBody)
		stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "messages", connectionID, "--payload-prefix", "3")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v stderr=%q", err, stderr)
		}
		if got := sent.snapshot(); got.RawQuery != "limit=200&payload_prefix=3" {
			t.Fatalf("\nwanted:\nlimit=200&payload_prefix=3\ngot:\n%s", got.RawQuery)
		}
		header := "ID                                    DIRECTION  OPCODE  PREVIEW\n"
		want := header +
			cursor + "  client     1       text 512 bytes\n" +
			secondID + "  server     2       binary 2048 bytes\n" +
			firstID + "  client     1       hi... (1048576 bytes)\n" +
			header
		if stdout != want || stderr != "" {
			t.Fatalf("\nwanted:\nstdout %q\nstderr empty\ngot:\nstdout %q\nstderr %q", want, stdout, stderr)
		}
	})

	t.Run("should reject invalid --payload-prefix before dialing", func(t *testing.T) {
		for _, bad := range []string{"-1", "abc", "1.5", ""} {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
			_, _, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "messages", connectionID, "--payload-prefix", bad)
			if err == nil || len(sent.requests()) != 0 {
				t.Fatalf("bad=%q\nwanted:\nflag error before dialing\ngot:\nerr=%v requests=%+v", bad, err, sent.requests())
			}
		}
	})
}

func TestWebSocketMessageCommand(t *testing.T) {
	const (
		connectionID = "0193802f-f0e7-73d9-a764-06d21e367809"
		requestID    = "0193802f-f0e7-73d9-a764-06d21e36780a"
		messageID    = "0193802f-f0e7-73d9-a764-06d21e36780c"
	)
	textBody := `{"id":"` + messageID + `","connection_id":"` + connectionID + `","request_id":"` + requestID + `","direction":"server","opcode":1,"frame_count":2,"compressed":true,"payload":"` + base64.StdEncoding.EncodeToString([]byte("hello\nworld")) + `","is_binary":false,"created_at":"2026-01-02T03:04:05Z","metadata":{"tag":"full"}}` + "\n"
	binaryBody := `{"id":"` + messageID + `","connection_id":"` + connectionID + `","request_id":"` + requestID + `","direction":"client","opcode":2,"frame_count":1,"compressed":false,"payload":"AAEC","is_binary":true,"created_at":"2026-01-02T03:04:05Z","metadata":{}}` + "\n"

	t.Run("should print one text message in human form", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, textBody)
		stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "message", connectionID, messageID)
		if err != nil || stderr != "" {
			t.Fatalf("\nwanted:\nno error and empty stderr\ngot:\nerr=%v stderr=%q", err, stderr)
		}
		if got := sent.snapshot(); got.Method != http.MethodGet || got.Path != "/websocket/"+connectionID+"/message/"+messageID {
			t.Fatalf("\nwanted:\nGET /websocket/%s/message/%s\ngot:\n%s %s", connectionID, messageID, got.Method, got.Path)
		}
		want := "id: " + messageID + "\n" +
			"connection_id: " + connectionID + "\n" +
			"request_id: " + requestID + "\n" +
			"direction: server\n" +
			"opcode: 1\n" +
			"frame_count: 2\n" +
			"compressed: true\n" +
			"is_binary: false\n" +
			"created_at: 2026-01-02T03:04:05Z\n" +
			"metadata: {\"tag\":\"full\"}\n" +
			"payload: hello\\nworld\n"
		if stdout != want {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", want, stdout)
		}
	})

	t.Run("should print binary payload size in human form", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, binaryBody)
		stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "message", connectionID, messageID)
		if err != nil || stderr != "" || !strings.HasSuffix(stdout, "payload: binary 3 bytes (--json gives them base64)\n") {
			t.Fatalf("\nwanted:\nbinary 3 bytes summary\ngot:\nstdout=%q stderr=%q err=%v", stdout, stderr, err)
		}
	})

	t.Run("should pass raw JSON through with --json", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, textBody)
		stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "message", connectionID, messageID, "--json")
		if err != nil || stdout != textBody || stderr != "" {
			t.Fatalf("\nwanted:\n%q\ngot:\nstdout=%q stderr=%q err=%v", textBody, stdout, stderr, err)
		}
	})

	t.Run("should reject invalid UUIDs before dialing and report not_found", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		sent := startCannedControlAPI(t, configDir, "work", http.StatusNotFound, `{"error":"not_found"}`)
		_, _, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "message", "bad", messageID)
		if err == nil || len(sent.requests()) != 0 {
			t.Fatalf("\nwanted:\ninvalid uuid before dialing\ngot:\nerr=%v requests=%+v", err, sent.requests())
		}
		stdout, stderr, err := runMarasi(buildMarasi(t), "--config-dir", configDir, "--instance", "work", "websocket", "message", connectionID, messageID, "--json")
		assertJSONCommandError(t, stdout, stderr, err, "getting websocket message: not_found")
	})
}
