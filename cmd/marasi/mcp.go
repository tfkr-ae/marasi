package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/tfkr-ae/marasi/service"
)

// mcpListTimeout bounds how long a tool list waits for the instance before
// the bridge lists its own tools: a client that gets no list while it starts
// gives up on the server.
const mcpListTimeout = 5 * time.Second

func init() {
	rootCmd.AddCommand(mcpCmd)
}

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Connect an MCP client to an instance over stdio",
	Long: `Serve MCP on stdin and stdout and forward every tool call to one instance,
for an agent that starts its MCP servers as commands. The agent runs this
command itself; add it to the agent's MCP settings, for example:

  claude mcp add marasi -- marasi mcp --instance work
  codex mcp add marasi -- marasi mcp --instance work

--instance and --config-dir choose an instance on this machine, which needs
no password. --remote chooses one at its network address; set its control
password, if it has one, in MARASI_PASSWORD rather than --password, which
other users of this machine can see in the process list.

The instance does not have to be running. This command never starts one,
since that means choosing a project: use service start. Until then it lists
the tools of its own version, and each call returns an error that names the
instance. Calls work once the instance starts, or starts again, without
reconnecting the agent.

Cancelling a call in the agent cancels it on the instance. The command ends
when the agent closes stdin. Only MCP messages go to stdout, so it takes no
--json. It takes no --project-token either: tools that need the token have a
project_token input.

An agent that speaks MCP over HTTP can skip this command and connect to /mcp
on the instance's network address, with the control password as a bearer
token.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if jsonOutput {
			return errors.New("mcp does not support --json")
		}
		if projectToken != "" {
			return fmt.Errorf("mcp does not take %s: pass project_token to each tool", flagSource("project-token"))
		}
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return serveMCPBridge(ctx, endpoint)
	},
}

// serveMCPBridge answers an MCP client on stdin and stdout from the instance
// at target until the client leaves or ctx ends.
func serveMCPBridge(ctx context.Context, target instanceEndpoint) error {
	bridge := mcpBridge{target: target}
	server, err := service.NewMCPBridgeServer(version, bridge.callTool)
	if err != nil {
		return err
	}
	// A middleware also sees calls of tools this build does not have, which
	// a newer instance does.
	server.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, request mcp.Request) (mcp.Result, error) {
			switch request := request.(type) {
			case *mcp.CallToolRequest:
				return bridge.callTool(ctx, request)
			case *mcp.ListToolsRequest:
				if tools, err := bridge.listTools(ctx, request); err == nil {
					return tools, nil
				}
			}
			return next(ctx, method, request)
		}
	})
	// An upload in base64 is longer than the SDK's default line limit; the
	// instance has its own.
	err = server.Run(ctx, &mcp.StdioTransport{MaxLineLength: -1})
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// mcpBridge forwards MCP requests to the instance at target. Each request
// has its own connection, so an instance that stops or restarts leaves
// nothing to repair.
type mcpBridge struct {
	target instanceEndpoint
}

// callTool answers a tool call from the instance. A failure to reach it is a
// result the agent can read.
func (b mcpBridge) callTool(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	params := &mcp.CallToolParams{Name: request.Params.Name}
	if len(request.Params.Arguments) > 0 {
		params.Arguments = request.Params.Arguments
	}
	result, err := forwardMCP(ctx, b.target, func(session *mcp.ClientSession) (*mcp.CallToolResult, error) {
		return session.CallTool(ctx, params)
	})
	var failure *mcpFailure
	if errors.As(err, &failure) {
		return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(failure.body)}}}, nil
	}
	return result, err
}

// listTools returns the instance's tools.
func (b mcpBridge) listTools(ctx context.Context, request *mcp.ListToolsRequest) (*mcp.ListToolsResult, error) {
	ctx, cancel := context.WithTimeout(ctx, mcpListTimeout)
	defer cancel()
	params := &mcp.ListToolsParams{}
	if request.Params != nil {
		params.Cursor = request.Params.Cursor
	}
	return forwardMCP(ctx, b.target, func(session *mcp.ClientSession) (*mcp.ListToolsResult, error) {
		return session.ListTools(ctx, params)
	})
}

// forwardMCP connects to /mcp at target, sends one request with send and
// returns its result. When the instance gave no MCP answer, the error is an
// mcpFailure.
func forwardMCP[Result any](ctx context.Context, target instanceEndpoint, send func(*mcp.ClientSession) (Result, error)) (Result, error) {
	var none Result
	control := target.client()
	defer control.Close()
	transport := &mcpTransport{ctx: ctx, target: target, control: control}
	client := mcp.NewClient(&mcp.Implementation{Name: "marasi mcp", Version: version}, &mcp.ClientOptions{Capabilities: &mcp.ClientCapabilities{}})
	result, err := func() (Result, error) {
		session, err := client.Connect(ctx, &mcp.StreamableClientTransport{
			Endpoint:             "http://marasi/mcp",
			HTTPClient:           &http.Client{Transport: transport},
			DisableStandaloneSSE: true,
			MaxRetries:           -1,
			MaxEventSize:         -1, // a large pair is one event
		}, nil)
		if err != nil {
			return none, err
		}
		defer session.Close()
		return send(session)
	}()
	switch {
	case err == nil:
		return result, nil
	case ctx.Err() != nil:
		return none, ctx.Err()
	case transport.failure != nil:
		return none, transport.failure
	}
	var refusal *jsonrpc.Error
	if !errors.As(err, &refusal) {
		return none, transport.unanswered(err) // the answer broke off
	}
	return none, refusal
}

// mcpFailure is why the instance gave no MCP answer, as a control API error
// body, the shape every tool's refusal has.
type mcpFailure struct {
	body []byte
}

func (f *mcpFailure) Error() string { return string(f.body) }

func newMCPFailure(code, message string) *mcpFailure {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	// Two strings always encode.
	_ = encoder.Encode(struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}{code, message})
	return &mcpFailure{body: bytes.TrimSpace(body.Bytes())}
}

// mcpTransport sends one forwarded request's HTTP requests to the instance.
// Cancelling ctx ends them, whatever protocol version the agent speaks.
type mcpTransport struct {
	ctx     context.Context
	target  instanceEndpoint
	control *service.Client
	failure *mcpFailure // why the last HTTP request got no MCP answer
}

func (t *mcpTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	// The SDK also sends a cancelled call's notifications/cancelled, which
	// the stateless endpoint ignores.
	if err := t.ctx.Err(); err != nil {
		return nil, err
	}
	t.failure = nil
	response, err := t.control.Do(request)
	if err != nil {
		t.failure = t.unanswered(err)
		return nil, err
	}
	if response.StatusCode < http.StatusMultipleChoices {
		return response, nil
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		t.failure = t.unanswered(err)
		return nil, err
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	t.failure = t.refused(response, body)
	return response, nil
}

// unanswered is the failure for a request that got no complete response.
func (t *mcpTransport) unanswered(err error) *mcpFailure {
	var network *net.OpError
	switch {
	case errors.Is(err, service.ErrPasswordRejected):
		return newMCPFailure("unauthorized", t.target.unreachable(err).Error())
	case errors.As(err, &network) && network.Op == "dial":
		return newMCPFailure("instance_not_running", fmt.Sprintf("%v; ask the user to start it, then call again", t.target.unreachable(err)))
	}
	return newMCPFailure("connection_lost", fmt.Sprintf("%s stopped answering before the call finished, and may have carried it out: check before you repeat it (%v)", t.instance(), err))
}

// refused is the failure for an HTTP error, or nil when body is an MCP
// message, which the SDK reads.
func (t *mcpTransport) refused(response *http.Response, body []byte) *mcpFailure {
	var message struct {
		JSONRPC string `json:"jsonrpc"`
		Error   any    `json:"error"`
	}
	if json.Unmarshal(body, &message) == nil && message.JSONRPC != "" {
		return nil
	}
	if response.StatusCode == http.StatusNotFound {
		return newMCPFailure("mcp_not_supported", t.instance()+" has no MCP server; it needs a newer version of Marasi")
	}
	if code, _ := message.Error.(string); code != "" {
		return &mcpFailure{body: bytes.TrimSpace(body)}
	}
	return newMCPFailure("unexpected_response", fmt.Sprintf("%s answered %s", t.instance(), response.Status))
}

// instance names the target in messages.
func (t *mcpTransport) instance() string {
	if t.target.remote() {
		return "the instance at " + t.target.label
	}
	return "instance " + t.target.label
}
