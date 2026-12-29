package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tfkr-ae/marasi/skills"
)

// mcpVersions are the protocol generations agents speak: one with no
// handshake, and one that starts with initialize.
var mcpVersions = []string{"2026-07-28", "2025-06-18"}

// connectBridge runs marasi mcp with env and args, and connects an MCP client
// of version to its stdin and stdout.
func connectBridge(t *testing.T, version, binary string, env []string, args ...string) *mcp.ClientSession {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, &mcp.CommandTransport{
		Command:       marasiEnvCommand(binary, env, append(args, "mcp")...),
		MaxLineLength: -1,
	}, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatalf("connecting to marasi mcp: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if got := session.InitializeResult().ProtocolVersion; got != version {
		t.Fatalf("\nwanted:\nprotocol version %s\ngot:\n%s", version, got)
	}
	return session
}

// callBridge calls a tool and returns its result and text. The deadline only
// ends a hung call; a large one is slow on a busy machine.
func callBridge(t *testing.T, session *mcp.ClientSession, name string, arguments any) (*mcp.CallToolResult, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		t.Fatalf("calling %s: %v", name, err)
	}
	if len(result.Content) != 1 {
		t.Fatalf("\nwanted:\n1 content block\ngot:\n%d", len(result.Content))
	}
	return result, result.Content[0].(*mcp.TextContent).Text
}

// refuseBridge calls service_status, which must fail with code, and returns
// the message.
func refuseBridge(t *testing.T, session *mcp.ClientSession, code string) string {
	t.Helper()
	result, text := callBridge(t, session, "service_status", nil)
	var body struct{ Error, Message string }
	if err := json.Unmarshal([]byte(text), &body); err != nil || !result.IsError || body.Error != code {
		t.Fatalf("\nwanted:\nan error result with %s\ngot:\nisError %v, %s", code, result.IsError, text)
	}
	return body.Message
}

// bridgeInstance calls service_status, which must succeed, and returns the
// name of the instance that answered.
func bridgeInstance(t *testing.T, session *mcp.ClientSession) string {
	t.Helper()
	result, text := callBridge(t, session, "service_status", nil)
	var status struct{ Instance string }
	if err := json.Unmarshal([]byte(text), &status); err != nil || result.IsError {
		t.Fatalf("\nwanted:\na service status\ngot:\nisError %v, %s", result.IsError, text)
	}
	return status.Instance
}

func bridgeToolNames(t *testing.T, session *mcp.ClientSession) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("listing tools: %v", err)
	}
	var names []string
	for _, tool := range list.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestMCPBridge(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	instance := startRemoteInstance(t, binary)

	routes := []struct {
		name string
		env  []string
		args []string
	}{
		{"the socket", nil, []string{"--config-dir", instance.configDir, "--instance", "work"}},
		{"the socket named by the environment", []string{"MARASI_CONFIG_DIR=" + instance.configDir, "MARASI_INSTANCE=work"}, nil},
		{"--remote with MARASI_PASSWORD", []string{"MARASI_PASSWORD=" + instance.password}, []string{"--config-dir", instance.cliDir, "--remote", instance.url}},
		{"--remote with --password", nil, []string{"--config-dir", instance.cliDir, "--remote", instance.url, "--password", instance.password}},
	}
	for _, version := range mcpVersions {
		for _, route := range routes {
			t.Run("should list and call tools for a "+version+" client over "+route.name, func(t *testing.T) {
				session := connectBridge(t, version, binary, route.env, route.args...)
				if got := session.InitializeResult().Instructions; got != skills.ServerInstructions {
					t.Fatalf("\nwanted:\nthe server instructions\ngot:\n%q", got)
				}
				if names := bridgeToolNames(t, session); !slices.Contains(names, "service_status") {
					t.Fatalf("\nwanted:\nservice_status listed\ngot:\n%v", names)
				}
				if got := bridgeInstance(t, session); got != "work" {
					t.Fatalf("\nwanted:\nwork\ngot:\n%s", got)
				}
			})
		}
	}
}

func TestMCPBridgeLifecycle(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	own := connectBridge(t, mcpVersions[0], binary, nil, "--config-dir", serviceConfigDir(t))
	ownTools := bridgeToolNames(t, own)

	for _, version := range mcpVersions {
		for _, remote := range []bool{false, true} {
			name, stopped := "the socket", "instance work is not running"
			if remote {
				name, stopped = "--remote", "no instance answers at http://127.0.0.1:"
			}
			t.Run("should outlive the instance for a "+version+" client over "+name, func(t *testing.T) {
				t.Parallel()
				configDir := serviceConfigDir(t)
				address := "127.0.0.1:" + freePortOutsideEphemeralRange(t, "127.0.0.1")
				args := []string{"--config-dir", configDir, "--instance", "work"}
				if remote {
					args = []string{"--config-dir", t.TempDir(), "--remote", "http://" + address}
				}
				session := connectBridge(t, version, binary, []string{"MARASI_PASSWORD=" + testControlPassword}, args...)
				down := func() {
					t.Helper()
					if message := refuseBridge(t, session, "instance_not_running"); !strings.Contains(message, stopped) {
						t.Fatalf("\nwanted:\n%s\ngot:\n%s", stopped, message)
					}
					if names := bridgeToolNames(t, session); !slices.Equal(names, ownTools) || len(names) == 0 {
						t.Fatalf("\nwanted:\nthe bridge's own tools %v\ngot:\n%v", ownTools, names)
					}
				}

				down()
				if left, _ := filepath.Glob(filepath.Join(configDir, "instances", "*")); len(left) != 0 {
					t.Fatalf("\nwanted:\nno instance started\ngot:\n%v", left)
				}
				for range 2 {
					startControlAddressInstance(t, binary, configDir, "work", address)
					if got := bridgeInstance(t, session); got != "work" {
						t.Fatalf("\nwanted:\nwork\ngot:\n%s", got)
					}
					if _, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work", "service", "stop"); err != nil {
						t.Fatalf("stopping work: %v %s", err, stderr)
					}
					down()
				}
			})
		}
	}
}

// startMCPStandIn serves handler as instance work, for what a real instance
// cannot be made to do, and returns the arguments that select it.
func startMCPStandIn(t *testing.T, handler http.HandlerFunc) []string {
	t.Helper()
	configDir := serviceConfigDir(t)
	socketPath, lockPath, err := instanceResourcePaths(configDir, "work")
	if err != nil {
		t.Fatal(err)
	}
	listener, lock, err := claimInstance(socketPath, lockPath)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		_ = server.Close()
		_ = releaseInstance(listener, socketPath, lock)
	})
	return []string{"--config-dir", configDir, "--instance", "work"}
}

// mcpToolHandler serves /mcp with one tool, probe.
func mcpToolHandler(call mcp.ToolHandler) http.HandlerFunc {
	server := mcp.NewServer(&mcp.Implementation{Name: "stand-in", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "probe", InputSchema: json.RawMessage(`{"type":"object"}`)}, call)
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true, DisableLocalhostProtection: true, MaxRequestBodyBytes: -1})
	return handler.ServeHTTP
}

// receiveWithin returns what channel receives, and fails after 30 seconds.
func receiveWithin[T any](t *testing.T, channel <-chan T, what string) T {
	t.Helper()
	select {
	case value := <-channel:
		return value
	case <-time.After(30 * time.Second):
		t.Fatalf("\nwanted:\n%s\ngot:\nnothing in 30s", what)
	}
	panic("unreachable")
}

// waitRelay passes TCP connections on to an instance and watches the one that
// carries an events_wait.
type waitRelay struct {
	url   string
	sent  chan struct{} // the call has gone to the instance
	ended chan struct{} // the instance closed the call's connection
}

// startWaitRelay relays to the instance at address. When the client closes
// its side, the relay closes only that half, and the instance closes the
// other once its handler has returned. That shows from outside that a wait
// has ended.
func startWaitRelay(t *testing.T, address string) *waitRelay {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	relay := &waitRelay{url: "http://" + listener.Addr().String(), sent: make(chan struct{}, 1), ended: make(chan struct{}, 1)}
	ctx, stop := context.WithCancel(context.Background())
	var connections sync.WaitGroup
	t.Cleanup(func() {
		stop()
		_ = listener.Close()
		connections.Wait()
	})
	pass := func(client net.Conn) {
		defer client.Close()
		instance, err := net.Dial("tcp", address)
		if err != nil {
			return // the client sees its connection close
		}
		defer instance.Close()
		defer context.AfterFunc(ctx, func() { client.Close(); instance.Close() })()
		waits := make(chan bool, 1)
		go func() {
			var seen []byte
			found := false
			buffer := make([]byte, 32<<10)
			for {
				n, err := client.Read(buffer)
				if n > 0 {
					if _, err := instance.Write(buffer[:n]); err != nil {
						break
					}
					if seen = append(seen, buffer[:n]...); !found && bytes.Contains(seen, []byte(`"name":"events_wait"`)) {
						found = true
						relay.sent <- struct{}{}
					}
				}
				if err != nil {
					break
				}
			}
			waits <- found
			_ = instance.(*net.TCPConn).CloseWrite()
		}()
		_, _ = io.Copy(client, instance)
		client.Close()
		if <-waits && ctx.Err() == nil {
			relay.ended <- struct{}{}
		}
	}
	connections.Go(func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Go(func() { pass(client) })
		}
	})
	return relay
}

func TestMCPBridgeForwarding(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)

	for _, version := range mcpVersions {
		t.Run("should end the instance's request when a "+version+" client cancels a call", func(t *testing.T) {
			entered, ended := make(chan struct{}), make(chan struct{})
			args := startMCPStandIn(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.Header.Get("Mcp-Method"), "tools/call") {
					// The server notices a client that leaves only once it has
					// read the body.
					_, _ = io.Copy(io.Discard, r.Body)
					close(entered)
					<-r.Context().Done()
					close(ended)
					return
				}
				mcpToolHandler(nil)(w, r)
			})
			session := connectBridge(t, version, binary, nil, args...)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "probe"})
				done <- err
			}()
			for _, step := range []struct {
				name string
				wait <-chan struct{}
				then func()
			}{{"the call to reach the instance", entered, cancel}, {"the instance's request to end", ended, func() {}}} {
				select {
				case <-step.wait:
					step.then()
				case <-time.After(30 * time.Second):
					t.Fatalf("\nwanted:\n%s\ngot:\nnothing in 30s", step.name)
				}
			}
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", context.Canceled, err)
			}
		})
	}

	for _, version := range mcpVersions {
		t.Run("should end an events_wait on a real instance when a "+version+" client cancels it", func(t *testing.T) {
			instance := startRemoteInstance(t, binary)
			relay := startWaitRelay(t, strings.TrimPrefix(instance.url, "http://"))
			session := connectBridge(t, version, binary, []string{"MARASI_PASSWORD=" + instance.password}, "--config-dir", instance.cliDir, "--remote", relay.url)
			_, text := callBridge(t, session, "events_cursor", nil)
			var cursor struct{ After string }
			if err := json.Unmarshal([]byte(text), &cursor); err != nil || cursor.After == "" {
				t.Fatalf("\nwanted:\na cursor\ngot:\n%s", text)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "events_wait", Arguments: map[string]any{
					"after": cursor.After, "types": []string{"checkpoint.held"}, "timeout_ms": 300_000,
				}})
				done <- err
			}()
			receiveWithin(t, relay.sent, "the wait to reach the instance")
			// Another call answers meanwhile, so the wait has had time to
			// start, and is still going.
			bridgeInstance(t, session)
			select {
			case <-relay.ended:
				t.Fatal("\nwanted:\nthe instance waiting\ngot:\nended before the client cancelled")
			case err := <-done:
				t.Fatalf("\nwanted:\nthe call waiting\ngot:\nended before the client cancelled, %v", err)
			default:
			}
			cancel()
			if err := receiveWithin(t, done, "the call to end"); !errors.Is(err, context.Canceled) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", context.Canceled, err)
			}
			receiveWithin(t, relay.ended, "the instance's wait to end")
			if got := bridgeInstance(t, session); got != "work" {
				t.Fatalf("\nwanted:\nthe bridge to go on with work\ngot:\n%s", got)
			}
		})
	}

	t.Run("should forward tools this build does not have, exact numbers and results over the SDK's size limits", func(t *testing.T) {
		large := strings.Repeat("a", mcp.DefaultMaxEventSize+1)
		args := startMCPStandIn(t, mcpToolHandler(func(_ context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(request.Params.Arguments, &fields); err != nil {
				return nil, err
			}
			if string(fields["content"]) != `"`+large+`"` {
				return nil, errors.New("content did not arrive whole")
			}
			delete(fields, "content")
			return &mcp.CallToolResult{StructuredContent: fields, Content: []mcp.Content{&mcp.TextContent{Text: large}}}, nil
		}))
		session := connectBridge(t, mcpVersions[0], binary, nil, args...)
		if names := bridgeToolNames(t, session); !slices.Equal(names, []string{"probe"}) {
			t.Fatalf("\nwanted:\nonly the instance's tool, probe\ngot:\n%v", names)
		}
		result, text := callBridge(t, session, "probe", json.RawMessage(`{"content":"`+large+`","id":9007199254740993,"unset":null}`))
		got, err := json.Marshal(result.StructuredContent)
		if err != nil {
			t.Fatal(err)
		}
		if want := `{"id":9007199254740993,"unset":null}`; string(got) != want || text != large {
			t.Fatalf("\nwanted:\n%s with %d bytes of text\ngot:\n%s with %d", want, len(large), got, len(text))
		}
	})

	t.Run("should say why the instance gave no answer", func(t *testing.T) {
		respond := func(status int, body string) http.HandlerFunc {
			return func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, body)
			}
		}
		drop := func(headers bool) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Mcp-Method") != "tools/call" {
					mcpToolHandler(nil)(w, r)
					return
				}
				if headers {
					w.Header().Set("Content-Type", "text/event-stream")
					_ = http.NewResponseController(w).Flush()
				}
				panic(http.ErrAbortHandler)
			}
		}
		for _, test := range []struct {
			name    string
			handler http.HandlerFunc
			code    string
			message string
		}{
			{"a version without MCP", respond(http.StatusNotFound, "404 page not found"), "mcp_not_supported", "instance work has no MCP server"},
			{"a control API refusal", respond(http.StatusInternalServerError, `{"error":"internal_server_error","message":"broken"}`), "internal_server_error", "broken"},
			{"another HTTP error", respond(http.StatusBadGateway, "<html>"), "unexpected_response", "instance work answered 502 Bad Gateway"},
			{"a connection lost before the answer", drop(false), "connection_lost", "instance work stopped answering"},
			{"a connection lost during the answer", drop(true), "connection_lost", "instance work stopped answering"},
		} {
			session := connectBridge(t, mcpVersions[0], binary, nil, startMCPStandIn(t, test.handler)...)
			if message := refuseBridge(t, session, test.code); !strings.Contains(message, test.message) {
				t.Fatalf("%s:\nwanted:\n%s\ngot:\n%s", test.name, test.message, message)
			}
		}
	})

	t.Run("should refuse calls, but still list tools, when the control password is wrong or missing", func(t *testing.T) {
		instance := startRemoteInstance(t, binary)
		for _, test := range []struct{ password, want string }{
			{"wrong", "check --password or MARASI_PASSWORD"},
			{"", "set MARASI_PASSWORD"},
		} {
			session := connectBridge(t, mcpVersions[0], binary, []string{"MARASI_PASSWORD=" + test.password}, "--config-dir", instance.cliDir, "--remote", instance.url)
			if message := refuseBridge(t, session, "unauthorized"); !strings.Contains(message, test.want) {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", test.want, message)
			}
			if len(bridgeToolNames(t, session)) == 0 {
				t.Fatal("\nwanted:\nthe bridge's own tools\ngot:\nnone")
			}
		}
	})

	t.Run("should pass on an unknown tool as the instance's protocol error", func(t *testing.T) {
		session := connectBridge(t, mcpVersions[0], binary, nil, startMCPStandIn(t, mcpToolHandler(nil))...)
		_, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "service_status"})
		var refusal *jsonrpc.Error
		if !errors.As(err, &refusal) || refusal.Code != jsonrpc.CodeInvalidParams || !strings.Contains(err.Error(), "service_status") {
			t.Fatalf("\nwanted:\ninvalid params naming service_status\ngot:\n%v", err)
		}
	})
}

func TestMCPBridgeCommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)

	t.Run("should write only protocol messages to stdout and exit when stdin closes", func(t *testing.T) {
		command := marasiEnvCommand(binary, nil, "--config-dir", serviceConfigDir(t), "mcp")
		stdin, err := command.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := command.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		command.Stderr = &stderr
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		timeout := time.AfterFunc(30*time.Second, func() { _ = command.Process.Kill() })
		defer timeout.Stop()
		lines := bufio.NewScanner(stdout)
		lines.Buffer(nil, 64<<20)
		for id, request := range []string{
			`{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`,
			`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"service_status","arguments":{}}}`,
			`{"jsonrpc":"2.0","id":3,"method":"no/such/method"}`,
		} {
			if _, err := io.WriteString(stdin, request+"\n"); err != nil {
				t.Fatal(err)
			}
			if !lines.Scan() {
				t.Fatalf("\nwanted:\nan answer to %s\ngot:\nend of output, %v, stderr %q", request, lines.Err(), stderr.String())
			}
			var answer struct {
				JSONRPC string `json:"jsonrpc"`
				ID      *int   `json:"id"`
			}
			if err := json.Unmarshal(lines.Bytes(), &answer); err != nil || answer.JSONRPC != "2.0" || answer.ID == nil || *answer.ID != id {
				t.Fatalf("\nwanted:\nthe answer to request %d\ngot:\n%s", id, lines.Text())
			}
		}
		stdin.Close()
		if lines.Scan() {
			t.Fatalf("\nwanted:\nno more output\ngot:\n%s", lines.Text())
		}
		if err := command.Wait(); err != nil || stderr.Len() != 0 {
			t.Fatalf("\nwanted:\nexit 0 and empty stderr\ngot:\n%v %q", err, stderr.String())
		}
	})

	t.Run("should refuse options it cannot honour", func(t *testing.T) {
		stdout, stderr, err := runMarasiEnv(binary, nil, "mcp", "--json")
		assertJSONCommandError(t, stdout, stderr, err, "mcp does not support --json")
		stdout, stderr, err = runMarasiEnv(binary, []string{"MARASI_PROJECT_TOKEN=run.1"}, "mcp")
		if err == nil || stdout != "" || !strings.Contains(stderr, "mcp does not take MARASI_PROJECT_TOKEN: pass project_token to each tool") {
			t.Fatalf("\nwanted:\na refusal of MARASI_PROJECT_TOKEN on stderr\ngot:\nstdout %q stderr %q error %v", stdout, stderr, err)
		}
	})

	t.Run("should explain itself in --help", func(t *testing.T) {
		stdout, _, err := runMarasiEnv(binary, nil, "mcp", "--help")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"stdin and stdout", "--instance", "--remote", "MARASI_PASSWORD", "never starts one", "Cancelling a call"} {
			if !strings.Contains(stdout, want) {
				t.Fatalf("\nwanted:\nhelp that mentions %s\ngot:\n%s", want, stdout)
			}
		}
	})
}
