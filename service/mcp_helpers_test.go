package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The two protocol generations /mcp serves: one with no handshake, and one
// that starts with initialize.
const (
	mcpVersionStateless = "2026-07-28"
	mcpVersionHandshake = "2025-06-18"
)

// mcpTestClient is an MCP client connected to a real service, as an agent
// would be.
type mcpTestClient struct {
	session *mcp.ClientSession
	// tools checks results more strictly than the published schemas do.
	tools map[string]*mcpTool
}

// newMCPTestClient serves server and connects a client to its /mcp.
func newMCPTestClient(t *testing.T, server *Server) *mcpTestClient {
	t.Helper()
	service := httptest.NewServer(server)
	t.Cleanup(service.Close)
	tools, err := builtMCPTools()
	if err != nil {
		t.Fatalf("building tools: %v", err)
	}
	return connectMCP(t, service.URL+mcpPath, service.Client(), mcpVersionStateless, tools)
}

// connectMCP connects an MCP client of version to endpoint, which serves
// tools.
func connectMCP(t *testing.T, endpoint string, httpClient *http.Client, version string, tools []*mcpTool) *mcpTestClient {
	t.Helper()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	session, err := client.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             endpoint,
		HTTPClient:           httpClient,
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, &mcp.ClientSessionOptions{ProtocolVersion: version})
	if err != nil {
		t.Fatalf("connecting MCP client: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	if got := session.InitializeResult().ProtocolVersion; got != version {
		t.Fatalf("\nwanted:\nprotocol version %s\ngot:\n%s", version, got)
	}
	byName := make(map[string]*mcpTool, len(tools))
	for _, tool := range tools {
		byName[tool.name] = tool
	}
	return &mcpTestClient{session: session, tools: byName}
}

// call calls a tool that must succeed, checks its result against the tool's
// output schema, and returns the result's JSON. arguments is any value that
// encodes to a JSON object, or a json.RawMessage to control the exact bytes.
func (c *mcpTestClient) call(t *testing.T, name string, arguments any) json.RawMessage {
	t.Helper()
	result := c.callTool(t, name, arguments)
	if result.IsError {
		t.Fatalf("\nwanted:\n%s to succeed\ngot:\n%s", name, mcpText(t, result))
	}
	structured, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatalf("encoding %s result: %v", name, err)
	}
	tool, ok := c.tools[name]
	if !ok {
		t.Fatalf("\nwanted:\na declared tool %s\ngot:\nnone", name)
	}
	if err := tool.checkOutput(structured); err != nil {
		t.Fatalf("\nwanted:\n%s result matching its outputSchema\ngot:\n%v\n%s", name, err, structured)
	}
	if text := mcpText(t, result); !sameJSON(t, []byte(text), structured) {
		t.Fatalf("\nwanted:\n%s text equal to its structured content %s\ngot:\n%s", name, structured, text)
	}
	return structured
}

// mcpCall is call with the result decoded into T.
func mcpCall[T any](t *testing.T, client *mcpTestClient, name string, arguments any) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(client.call(t, name, arguments), &value); err != nil {
		t.Fatalf("decoding %s result: %v", name, err)
	}
	return value
}

// refuse calls a tool that must be refused with code, and returns the error
// body's message.
func (c *mcpTestClient) refuse(t *testing.T, name string, arguments any, code string) string {
	t.Helper()
	result := c.callTool(t, name, arguments)
	text := mcpText(t, result)
	var body controlRefusalBody
	if err := json.Unmarshal([]byte(text), &body); err != nil {
		t.Fatalf("decoding %s refusal %q: %v", name, text, err)
	}
	if !result.IsError || body.Error != code || result.StructuredContent != nil {
		t.Fatalf("\nwanted:\n%s refused with %s, as text only\ngot:\nisError %v, structured %v, %s", name, code, result.IsError, result.StructuredContent, text)
	}
	return body.Message
}

func (c *mcpTestClient) callTool(t *testing.T, name string, arguments any) *mcp.CallToolResult {
	t.Helper()
	result, err := c.session.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: arguments})
	if err != nil {
		t.Fatalf("calling %s: %v", name, err)
	}
	return result
}

func mcpText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if len(result.Content) != 1 {
		t.Fatalf("\nwanted:\n1 content block\ngot:\n%d", len(result.Content))
	}
	text, ok := result.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("\nwanted:\ntext content\ngot:\n%T", result.Content[0])
	}
	return text.Text
}

// sameJSON reports whether a and b hold the same JSON value, whatever their
// key order.
func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	return bytes.Equal(canonicalJSON(t, a), canonicalJSON(t, b))
}

func canonicalJSON(t *testing.T, data []byte) []byte {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("decoding %s: %v", data, err)
	}
	canonical, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return canonical
}
