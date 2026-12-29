package service

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sync"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tfkr-ae/marasi/skills"
)

// mcpPath is where the control listener serves MCP.
const mcpPath = "/mcp"

// mcpMaxRequestBytes fits the files of a rig in base64, with room for the call
// around it, and so any smaller upload, such as an archive, an artifact or an
// attachment. The control API has no limit for a wordlist or a report
// template: base64 leaves about 27 MiB for one here, which their tools say.
const mcpMaxRequestBytes = maxPackageFilesJSONBytes + 1<<20

// mcpExchange is the HTTP request a tool call arrived in.
type mcpExchange struct {
	request *http.Request
	// closeConnection asks for Connection: close on the response.
	closeConnection atomic.Bool
}

type mcpExchangeKey struct{}

// newMCPServer returns a server of version that lists tools and answers each
// with its handler.
func newMCPServer(version string, tools []*mcpTool, handler func(*mcpTool) mcp.ToolHandler) *mcp.Server {
	server := mcp.NewServer(&mcp.Implementation{Name: "marasi", Title: "Marasi", Version: version}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{Tools: &mcp.ToolCapabilities{}},
		Instructions: skills.ServerInstructions,
	})
	for _, tool := range tools {
		server.AddTool(tool.published, handler(tool))
	}
	return server
}

// NewMCPBridgeServer returns an MCP server that presents itself as /mcp does
// and lists this build's tools, but answers every call with call. It needs no
// instance.
func NewMCPBridgeServer(version string, call mcp.ToolHandler) (*mcp.Server, error) {
	tools, err := builtMCPTools()
	if err != nil {
		return nil, fmt.Errorf("building MCP tools: %w", err)
	}
	return newMCPServer(version, tools, func(*mcpTool) mcp.ToolHandler { return call }), nil
}

// mcpHandler serves the tools that build returns over MCP. They are built on
// the first request, so an instance no agent uses does not pay for them.
//
// The handler is stateless, which 2026-07-28 needs over HTTP, and also
// answers the older versions that start with a handshake.
func (s *Server) mcpHandler(build func() ([]*mcpTool, error)) http.Handler {
	server := sync.OnceValues(func() (*mcp.Server, error) {
		tools, err := build()
		if err != nil {
			return nil, err
		}
		return newMCPServer(s.version, tools, func(tool *mcpTool) mcp.ToolHandler {
			return func(ctx context.Context, request *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return s.callMCPTool(ctx, tool, request)
			}
		}), nil
	})
	handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server {
		server, _ := server()
		return server
	}, &mcp.StreamableHTTPOptions{
		Stateless:                    true,
		PropagateRequestCancellation: true,
		// The control listener checks Host itself, and with a password set
		// accepts hostnames this check would refuse, such as those of a
		// local reverse proxy.
		DisableLocalhostProtection: true,
		MaxRequestBodyBytes:        mcpMaxRequestBytes,
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := server(); err != nil {
			fmt.Fprintf(os.Stderr, "building MCP tools: %v\n", err)
			writeErrorCode(w, r, http.StatusInternalServerError, "internal_server_error")
			return
		}
		exchange := &mcpExchange{request: r}
		handler.ServeHTTP(&mcpResponseWriter{ResponseWriter: w, exchange: exchange}, r.WithContext(context.WithValue(r.Context(), mcpExchangeKey{}, exchange)))
	})
}

// mcpResponseWriter copies a control API handler's Connection: close to the
// MCP response. The SDK writes from its own goroutines, so the header is set
// here, as the response starts, and not by the tool call.
type mcpResponseWriter struct {
	http.ResponseWriter
	exchange *mcpExchange
	started  bool
}

// Unwrap lets http.ResponseController reach the connection's writer.
func (w *mcpResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *mcpResponseWriter) start() {
	if w.started {
		return
	}
	w.started = true
	if w.exchange.closeConnection.Load() {
		w.Header().Set("Connection", "close")
	}
}

func (w *mcpResponseWriter) WriteHeader(status int) {
	w.start()
	w.ResponseWriter.WriteHeader(status)
}

func (w *mcpResponseWriter) Write(data []byte) (int, error) {
	w.start()
	return w.ResponseWriter.Write(data)
}
