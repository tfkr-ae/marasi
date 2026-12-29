package service

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/skills"
)

// mcpProbePath serves the tools a test declares, so it never adds to the
// tools /mcp serves.
const mcpProbePath = "/mcp-probe"

// newMCPProbe returns a server that also serves pattern with handler, and
// tools at mcpProbePath.
func newMCPProbe(t *testing.T, pattern string, handler http.HandlerFunc, tools ...*mcpTool) (*Server, []*mcpTool) {
	t.Helper()
	server := newTestServer(&marasi.Proxy{}, func() {})
	server.mux.HandleFunc(pattern, handler)
	built, err := buildMCPTools(tools)
	if err != nil {
		t.Fatalf("building tools: %v", err)
	}
	server.mux.Handle(mcpProbePath, server.mcpHandler(func() ([]*mcpTool, error) { return built, nil }))
	return server, built
}

// connectMCPProbe serves handler at route and connects a client to tools.
func connectMCPProbe(t *testing.T, pattern string, handler http.HandlerFunc, tools ...*mcpTool) *mcpTestClient {
	t.Helper()
	server, built := newMCPProbe(t, pattern, handler, tools...)
	service := httptest.NewServer(server)
	t.Cleanup(service.Close)
	return connectMCP(t, service.URL+mcpProbePath, service.Client(), mcpVersionStateless, built)
}

// startMCPNetworkAddress gives server a network address on loopback.
func startMCPNetworkAddress(t *testing.T, server *Server, password string) string {
	t.Helper()
	control := server.EnableControlAddress(password, nil, io.Discard)
	host, port := "127.0.0.1", uint16(0)
	status, err := control.Start(context.Background(), ListenerSettings{Address: &host, Port: &port}, ControlAccess{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = control.Shutdown(context.Background()) })
	return "http://" + *status.ControlListener
}

// bearerTransport sends the control password with every request.
type bearerTransport struct{ password string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.password)
	return http.DefaultTransport.RoundTrip(r)
}

func unixHTTPClient(t *testing.T, socketPath string) *http.Client {
	t.Helper()
	transport := &http.Transport{DisableCompression: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
	}}
	t.Cleanup(transport.CloseIdleConnections)
	return &http.Client{Transport: transport}
}

// rawMCPCall is the tools/call an agent of version sends, for a test that
// needs its exact bytes or its connection.
func rawMCPCall(t *testing.T, ctx context.Context, endpoint, version, name, arguments string) *http.Request {
	t.Helper()
	meta := ""
	if version == mcpVersionStateless {
		meta = fmt.Sprintf(`"_meta":{"io.modelcontextprotocol/protocolVersion":%q,"io.modelcontextprotocol/clientInfo":{"name":"test","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}},`, version)
	}
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{%s"name":%q,"arguments":%s}}`, meta, name, arguments)
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept", "application/json, text/event-stream")
	request.Header.Set("Mcp-Protocol-Version", version)
	if version == mcpVersionStateless {
		request.Header.Set("Mcp-Method", "tools/call")
		request.Header.Set("Mcp-Name", name)
	}
	return request
}

type probeInput struct {
	ID string `json:"id" jsonschema:"probe id"`
}

type probeOutput struct {
	Network bool `json:"network"`
}

func TestMCPProtocol(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	const password = "a long control password"
	network := startMCPNetworkAddress(t, server, password)
	socket := startUnixControlServer(t, server)
	tools, err := builtMCPTools()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("should list and call tools for both protocol versions, on the socket and the network address", func(t *testing.T) {
		for _, version := range []string{mcpVersionStateless, mcpVersionHandshake} {
			for endpoint, httpClient := range map[string]*http.Client{
				"http://marasi" + mcpPath: unixHTTPClient(t, socket),
				network + mcpPath:         {Transport: bearerTransport{password}},
			} {
				client := connectMCP(t, endpoint, httpClient, version, tools)
				if got := client.session.InitializeResult().Instructions; got != skills.ServerInstructions {
					t.Fatalf("\nwanted:\nthe server instructions with %s at %s\ngot:\n%q", version, endpoint, got)
				}
				list, err := client.session.ListTools(context.Background(), nil)
				if err != nil {
					t.Fatalf("listing tools with %s at %s: %v", version, endpoint, err)
				}
				if len(list.Tools) != len(tools) {
					t.Fatalf("\nwanted:\n%d tools\ngot:\n%d", len(tools), len(list.Tools))
				}
				if status := mcpCall[serviceStatusBody](t, client, "service_status", nil); status.API != APILevel || status.ProjectToken == "" {
					t.Fatalf("\nwanted:\nAPI %d and a project token\ngot:\n%v", APILevel, status)
				}
			}
		}
	})

	t.Run("should ask clients to load the starting tools upfront", func(t *testing.T) {
		list, err := connectMCP(t, "http://marasi"+mcpPath, unixHTTPClient(t, socket), mcpVersionStateless, tools).session.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		var upfront []string
		for _, tool := range list.Tools {
			if tool.Meta["anthropic/alwaysLoad"] == true {
				upfront = append(upfront, tool.Name)
			}
		}
		if want := []string{"guide", "service_status", "traffic_get", "traffic_list"}; !slices.Equal(upfront, want) {
			t.Fatalf("\nwanted:\n%v loaded upfront\ngot:\n%v", want, upfront)
		}
	})
}

func TestMCPAccess(t *testing.T) {
	t.Parallel()

	status := func(t *testing.T, base string, change func(*http.Request)) (int, string) {
		t.Helper()
		request := rawMCPCall(t, context.Background(), base+mcpPath, mcpVersionStateless, "service_status", "{}")
		change(request)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return response.StatusCode, string(body)
	}
	const password = "a long control password"
	guarded := startMCPNetworkAddress(t, newTestServer(&marasi.Proxy{}, func() {}), password)
	open := startMCPNetworkAddress(t, newTestServer(&marasi.Proxy{}, func() {}), "")

	tests := []struct {
		name   string
		base   string
		change func(*http.Request)
		status int
		code   string
	}{
		{"should refuse a client without the control password", guarded, func(*http.Request) {}, http.StatusUnauthorized, "unauthorized"},
		{"should refuse a page's Origin when no password is set", open, func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, http.StatusForbidden, "origin_not_allowed"},
		{"should refuse a rebound Host when no password is set", open, func(r *http.Request) { r.Host = "evil.example" }, http.StatusMisdirectedRequest, "host_mismatch"},
		{"should accept a proxied hostname with the password, which the SDK's own Host check refuses", guarded, func(r *http.Request) {
			r.Host = "marasi.example"
			r.Header.Set("Authorization", "Bearer "+password)
		}, http.StatusOK, "project_token"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, body := status(t, test.base, test.change)
			if got != test.status || !strings.Contains(body, test.code) {
				t.Fatalf("\nwanted:\n%d %s\ngot:\n%d %s", test.status, test.code, got, body)
			}
		})
	}
}

func TestMCPRequestContext(t *testing.T) {
	t.Parallel()

	probe := routeTool[probeInput, probeOutput](toolSpec{name: "probe", route: "GET /probe/{id}", effect: toolReads, description: "Probe."})

	t.Run("should let a handler tell a socket client from a network one", func(t *testing.T) {
		server, tools := newMCPProbe(t, "GET /probe/{id}", func(w http.ResponseWriter, r *http.Request) {
			_, network := r.Context().Value(networkConnKey{}).(*networkConn)
			writeJSON(w, r, http.StatusOK, probeOutput{Network: network})
		}, probe)
		socket := connectMCP(t, "http://marasi"+mcpProbePath, unixHTTPClient(t, startUnixControlServer(t, server)), mcpVersionStateless, tools)
		network := connectMCP(t, startMCPNetworkAddress(t, server, "")+mcpProbePath, http.DefaultClient, mcpVersionHandshake, tools)
		if got := mcpCall[probeOutput](t, socket, "probe", probeInput{ID: "1"}); got.Network {
			t.Fatal("\nwanted:\na socket client\ngot:\na network client")
		}
		if got := mcpCall[probeOutput](t, network, "probe", probeInput{ID: "1"}); !got.Network {
			t.Fatal("\nwanted:\na network client\ngot:\na socket client")
		}
	})

	for _, version := range []string{mcpVersionStateless, mcpVersionHandshake} {
		t.Run("should cancel the handler when a client of "+version+" leaves", func(t *testing.T) {
			entered, cancelled := make(chan struct{}), make(chan struct{})
			// Ends the handler when it is not cancelled, so the test fails
			// rather than hangs.
			ended := make(chan struct{})
			server, _ := newMCPProbe(t, "GET /probe/{id}", func(w http.ResponseWriter, r *http.Request) {
				close(entered)
				select {
				case <-r.Context().Done():
					close(cancelled)
				case <-ended:
				}
			}, probe)
			service := httptest.NewServer(server)
			defer service.Close()
			defer close(ended)
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			request := rawMCPCall(t, ctx, service.URL+mcpProbePath, version, "probe", `{"id":"1"}`)
			done := make(chan struct{})
			go func() {
				defer close(done)
				if response, err := service.Client().Do(request); err == nil {
					_, _ = io.Copy(io.Discard, response.Body)
					response.Body.Close()
				}
			}()
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("\nwanted:\nthe handler to run\ngot:\nno call")
			}
			leave()
			<-done
			select {
			case <-cancelled:
			case <-time.After(10 * time.Second):
				t.Fatal("\nwanted:\nthe handler's context cancelled\ngot:\nstill running")
			}
		})
	}

	t.Run("should close the connection when the handler asks to", func(t *testing.T) {
		server, _ := newMCPProbe(t, "GET /probe/{id}", func(w http.ResponseWriter, r *http.Request) {
			if r.PathValue("id") == "close" {
				w.Header().Set("Connection", "close")
			}
			writeJSON(w, r, http.StatusOK, probeOutput{})
		}, probe)
		service := httptest.NewServer(server)
		defer service.Close()
		for _, version := range []string{mcpVersionStateless, mcpVersionHandshake} {
			for id, want := range map[string]bool{"keep": false, "close": true} {
				response, err := service.Client().Do(rawMCPCall(t, context.Background(), service.URL+mcpProbePath, version, "probe", fmt.Sprintf(`{"id":%q}`, id)))
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(response.Body)
				response.Body.Close()
				if response.Close != want || !strings.Contains(string(body), `"network":false`) {
					t.Fatalf("\nwanted:\nclose %v with the result\ngot:\nclose %v, %s", want, response.Close, body)
				}
			}
		}
	})

	t.Run("should survive a handler that panics", func(t *testing.T) {
		client := connectMCPProbe(t, "GET /probe/{id}", func(http.ResponseWriter, *http.Request) { panic("probe") }, probe)
		client.refuse(t, "probe", probeInput{ID: "1"}, "internal_server_error")
		client.refuse(t, "probe", probeInput{ID: "1"}, "internal_server_error")
	})
}

// echoedRequest is what a probe route received.
type echoedRequest struct {
	Path        string   `json:"path"`
	Query       string   `json:"query"`
	Tokens      []string `json:"tokens"`
	ContentType string   `json:"content_type"`
	Body        string   `json:"body"`
}

func echoRequest(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	writeJSON(w, r, http.StatusOK, echoedRequest{
		Path:        r.URL.Path,
		Query:       r.URL.RawQuery,
		Tokens:      []string{r.Header.Get(projectTokenHeader), r.Header.Get(extensionTokenHeader), r.Header.Get("If-Match")},
		ContentType: r.Header.Get("Content-Type"),
		Body:        string(body),
	})
}

func TestMCPInputBecomesRequest(t *testing.T) {
	t.Parallel()

	type updateInput struct {
		ID         string   `json:"id" jsonschema:"probe id"`
		TestCaseID *string  `json:"test_case_id,omitempty" jsonschema:"null unlinks"`
		ALPN       []string `json:"alpn,omitempty" jsonschema:"protocols"`
		Ratio      float64  `json:"ratio,omitempty" jsonschema:"ratio"`
		Text       string   `json:"text,omitempty" jsonschema:"text"`
		DryRun     bool     `json:"dry_run,omitempty" in:"query" jsonschema:"dry run"`
		RigToken   string   `json:"rig_token,omitempty" jsonschema:"rig token"`
		IfMatch    int64    `json:"if_match,omitempty" jsonschema:"revision"`
		requiredProjectToken
	}
	update := toolSpec{name: "probe_update", route: "POST /probe/{id}", effect: toolChanges, description: "Update."}

	t.Run("should pass each body field on exactly as sent", func(t *testing.T) {
		server, _ := newMCPProbe(t, "POST /probe/{id}", echoRequest, routeTool[updateInput, echoedRequest](update))
		service := httptest.NewServer(server)
		defer service.Close()
		for arguments, want := range map[string]string{
			``:                                    `{}`,
			`,"test_case_id":null,"alpn":[]`:      `{"test_case_id":null,"alpn":[]}`,
			`,"alpn":null`:                        `{"alpn":null}`,
			`,"ratio":1.50,"text":"<a&b> \u00e9"`: `{"ratio":1.50,"text":"<a&b> \u00e9"}`,
		} {
			response, err := service.Client().Do(rawMCPCall(t, context.Background(), service.URL+mcpProbePath, mcpVersionStateless, "probe_update", `{"id":"1","project_token":"t"`+arguments+`}`))
			if err != nil {
				t.Fatal(err)
			}
			got := decodeRawMCPResult[echoedRequest](t, response)
			if got.Body != want || got.ContentType != "application/json" {
				t.Fatalf("\nwanted:\napplication/json %s\ngot:\n%s %s", want, got.ContentType, got.Body)
			}
		}
	})

	t.Run("should place path, query and header inputs", func(t *testing.T) {
		client := connectMCPProbe(t, "POST /probe/{id}", echoRequest, routeTool[updateInput, echoedRequest](update))
		got := mcpCall[echoedRequest](t, client, "probe_update", map[string]any{
			"id": "a/b %?#", "dry_run": true, "project_token": "run.1", "rig_token": "rig", "if_match": 9007199254740993,
		})
		if got.Path != "/probe/a/b %?#" || got.Query != "dry_run=true" || !slices.Equal(got.Tokens, []string{"run.1", "rig", "9007199254740993"}) || got.Body != "{}" {
			t.Fatalf("\nwanted:\nthe escaped id, dry_run=true, three tokens and {}\ngot:\n%+v", got)
		}
	})

	t.Run("should keep the slashes of a rest wildcard and refuse a path that reaches another route", func(t *testing.T) {
		type fileInput struct {
			Path string `json:"path" jsonschema:"file path"`
		}
		client := connectMCPProbe(t, "GET /probe/{path...}", echoRequest, routeTool[fileInput, echoedRequest](toolSpec{
			name: "probe_file", route: "GET /probe/{path...}", effect: toolReads, description: "Read a file.",
		}))
		if got := mcpCall[echoedRequest](t, client, "probe_file", fileInput{Path: "ui/a b.js"}); got.Path != "/probe/ui/a b.js" || got.ContentType != "" || got.Body != "" {
			t.Fatalf("\nwanted:\n/probe/ui/a b.js with no body\ngot:\n%+v", got)
		}
		for _, path := range []string{"", "..", "ui/../../service/stop", "ui//a"} {
			client.refuse(t, "probe_file", fileInput{Path: path}, "invalid_arguments")
		}
	})

	t.Run("should send a free-form body from its own input, and wrap an answer that is not an object", func(t *testing.T) {
		type callInput struct {
			ID    string          `json:"id" jsonschema:"probe id"`
			Input json.RawMessage `json:"input,omitempty" in:"whole-body" jsonschema:"any JSON value"`
		}
		type callOutput struct {
			Result json.RawMessage `json:"result"`
		}
		client := connectMCPProbe(t, "POST /probe/{id}", func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(body)
		}, routeTool[callInput, callOutput](toolSpec{
			name: "probe_call", route: "POST /probe/{id}", effect: toolReads, resultField: "result", description: "Call.",
		}))
		for _, input := range []string{`{"id":"clash"}`, `[1,2]`, `"text"`, `null`, `false`} {
			got := mcpCall[callOutput](t, client, "probe_call", map[string]any{"id": "1", "input": json.RawMessage(input)})
			// Decoding null into a RawMessage field keeps the bytes null.
			if string(got.Result) != input {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", input, got.Result)
			}
		}
	})

	t.Run("should send a DELETE body when an input asks for one", func(t *testing.T) {
		type deleteInput struct {
			Host string `json:"host" in:"body" jsonschema:"host"`
			requiredProjectToken
		}
		client := connectMCPProbe(t, "DELETE /probe", echoRequest, routeTool[deleteInput, echoedRequest](toolSpec{
			name: "probe_delete", route: "DELETE /probe", effect: toolDestroys, description: "Delete.",
		}))
		got := mcpCall[echoedRequest](t, client, "probe_delete", map[string]any{"host": "a", "project_token": "t"})
		if got.Body != `{"host":"a"}` || got.Query != "" {
			t.Fatalf("\nwanted:\n{\"host\":\"a\"}\ngot:\n%+v", got)
		}
	})
}

// decodeRawMCPResult reads the structured content of a tools/call response
// that arrived as one server-sent event.
func decodeRawMCPResult[T any](t *testing.T, response *http.Response) T {
	t.Helper()
	defer response.Body.Close()
	scanner := bufio.NewScanner(response.Body)
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok {
			continue
		}
		var message struct {
			Result struct {
				StructuredContent T    `json:"structuredContent"`
				IsError           bool `json:"isError"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(data), &message); err != nil || message.Result.IsError {
			t.Fatalf("\nwanted:\na successful result\ngot:\n%v %s", err, data)
		}
		return message.Result.StructuredContent
	}
	t.Fatalf("\nwanted:\nan event\ngot:\n%d %v", response.StatusCode, scanner.Err())
	panic("unreachable")
}

func TestMCPResults(t *testing.T) {
	t.Parallel()

	spec := toolSpec{name: "probe", route: "GET /probe/{id}", effect: toolReads, description: "Probe."}

	t.Run("should answer {} for an empty 204", func(t *testing.T) {
		client := connectMCPProbe(t, "GET /probe/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }, routeTool[probeInput, struct{}](spec))
		if got := client.call(t, "probe", probeInput{ID: "1"}); string(got) != "{}" {
			t.Fatalf("\nwanted:\n{}\ngot:\n%s", got)
		}
	})

	t.Run("should pass a refusal's whole body on, and make one for a bare status", func(t *testing.T) {
		client := connectMCPProbe(t, "GET /probe/{id}", func(w http.ResponseWriter, r *http.Request) {
			if r.PathValue("id") == "bare" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			writeJSON(w, r, http.StatusBadRequest, invalidQuery{Error: "invalid_query", Message: "bad <q>", Position: 7})
		}, routeTool[probeInput, probeOutput](spec))
		client.refuse(t, "probe", probeInput{ID: "bare"}, "method_not_allowed")
		text := mcpText(t, client.callTool(t, "probe", probeInput{ID: "1"}))
		if want := `{"error":"invalid_query","message":"bad <q>","position":7}`; text != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, text)
		}
	})

	t.Run("should say what a missing input is for, and refuse unknown and mistyped ones", func(t *testing.T) {
		client := connectMCPProbe(t, "GET /probe/{id}", echoRequest, routeTool[probeInput, echoedRequest](spec))
		if message := client.refuse(t, "probe", nil, "invalid_arguments"); message != "id is required: probe id" {
			t.Fatalf("\nwanted:\nid is required: probe id\ngot:\n%s", message)
		}
		client.refuse(t, "probe", map[string]any{"id": "1", "extra": 1}, "invalid_arguments")
		client.refuse(t, "probe", map[string]any{"id": 1}, "invalid_arguments")
	})

	t.Run("should answer the same mistakes the same way every time", func(t *testing.T) {
		type target struct {
			Host string `json:"host" jsonschema:"host"`
			Port int    `json:"port,omitempty" jsonschema:"port"`
			TLS  bool   `json:"tls,omitempty" jsonschema:"tls"`
		}
		type mistakenInput struct {
			ID     string            `json:"id" jsonschema:"probe id"`
			Zone   int               `json:"zone,omitempty" jsonschema:"zone"`
			Area   int               `json:"area,omitempty" jsonschema:"area"`
			Target *target           `json:"target,omitempty" jsonschema:"target"`
			Names  map[string]string `json:"names,omitempty" jsonschema:"names"`
		}
		client := connectMCPProbe(t, "GET /probe/{id}", echoRequest, routeTool[mistakenInput, echoedRequest](spec))
		for _, test := range []struct{ arguments, want string }{
			{`{"beta":1,"zone":"x","alpha":2,"area":"y"}`, `alpha and beta are not inputs of probe, which takes id, zone, area, target, names; id is required: probe id`},
			{`{"id":"1","area":"y","zone":"x"}`, `zone: type: x has type "string", want "integer"`},
			{`{"id":"1","target":{"tls":1,"port":"x","host":2}}`, `target.host: type: 2 has type "integer", want "string"`},
			{`{"id":"1","target":{"sni":"a","addr":"b"}}`, `addr and sni are not fields of target, which takes host, port, tls; target.host is required: host`},
			{`{"id":"1","names":{"b":1,"a":2}}`, `names.a: type: 2 has type "integer", want "string"`},
		} {
			for range 20 {
				if message := client.refuse(t, "probe", json.RawMessage(test.arguments), "invalid_arguments"); message != test.want {
					t.Fatalf("\nwanted:\n%s\ngot:\n%s", test.want, message)
				}
			}
		}
	})

	t.Run("should let a custom tool change the request, keep inputs to itself and refuse", func(t *testing.T) {
		type uploadInput struct {
			ID      string `json:"id" jsonschema:"probe id"`
			Content []byte `json:"content" in:"tool" jsonschema:"content in base64"`
			requiredProjectToken
		}
		client := connectMCPProbe(t, "POST /probe/{id}", echoRequest, customTool(toolSpec{
			name: "probe_upload", route: "POST /probe/{id}", effect: toolChanges, description: "Upload.",
		}, func(ctx context.Context, call *toolCall, input uploadInput) (echoedRequest, error) {
			var echoed echoedRequest
			if len(input.Content) == 0 {
				return echoed, refuseTool("empty_content", "content is empty")
			}
			request, err := call.request()
			if err != nil {
				return echoed, err
			}
			request.body = input.Content
			response, err := call.send(ctx, request)
			if err != nil {
				return echoed, err
			}
			return echoed, json.Unmarshal(response.body.Bytes(), &echoed)
		}))
		got := mcpCall[echoedRequest](t, client, "probe_upload", map[string]any{"id": "1", "project_token": "t", "content": []byte("raw <bytes>")})
		if got.Body != "raw <bytes>" || got.Tokens[0] != "t" {
			t.Fatalf("\nwanted:\nthe decoded content and the token\ngot:\n%+v", got)
		}
		client.refuse(t, "probe_upload", map[string]any{"id": "1", "project_token": "t", "content": ""}, "empty_content")
	})

	t.Run("should leave the room for a file that wordlist_add and report_template_add promise", func(t *testing.T) {
		room := base64.StdEncoding.DecodedLen(mcpMaxRequestBytes)
		if room < 27<<20 || room >= 28<<20 {
			t.Fatalf("\nwanted:\nabout 27 MiB, as their descriptions say\ngot:\n%d bytes", room)
		}
	})

	t.Run("should accept the largest upload in base64", func(t *testing.T) {
		type uploadInput struct {
			Content string `json:"content" jsonschema:"content"`
			requiredProjectToken
		}
		type size struct {
			Size int `json:"size"`
		}
		client := connectMCPProbe(t, "POST /probe", func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			writeJSON(w, r, http.StatusOK, size{len(body)})
		}, routeTool[uploadInput, size](toolSpec{name: "probe_upload", route: "POST /probe", effect: toolChanges, description: "Upload."}))
		largest := slices.Max([]int{
			maxPackageFilesJSONBytes,
			base64.StdEncoding.EncodedLen(domain.MaxExtensionArchiveUploadBytes),
			base64.StdEncoding.EncodedLen(domain.DefaultDocumentMaxAttachmentBytes),
			base64.StdEncoding.EncodedLen(maxArtifactSize),
		})
		got := mcpCall[size](t, client, "probe_upload", map[string]any{"project_token": "t", "content": strings.Repeat("A", largest)})
		if got.Size < largest {
			t.Fatalf("\nwanted:\nat least %d bytes\ngot:\n%d", largest, got.Size)
		}
	})
}
