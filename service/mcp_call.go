package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"runtime/debug"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/net/http/httpguts"
)

// toolCall is one call of a tool.
type toolCall struct {
	server *Server
	tool   *mcpTool
	// arguments holds each input as the agent sent it. A missing input has
	// no entry, and null is an entry.
	arguments map[string]json.RawMessage
	exchange  *mcpExchange
}

// toolRefusal is an error the agent reads: the control API's error body.
type toolRefusal struct {
	body json.RawMessage
}

func (r *toolRefusal) Error() string { return string(r.body) }

// refuseTool returns a refusal in the control API's shape, for a tool that
// refuses a call itself.
func refuseTool(code, message string) *toolRefusal {
	return &toolRefusal{body: EncodeRefusal(code, message)}
}

// EncodeRefusal returns the control API's error body for code and message.
// marasi mcp also answers with it, for a call that reached no instance.
func EncodeRefusal(code, message string) json.RawMessage {
	body, err := encodeToolJSON(controlRefusalBody{Error: code, Message: message})
	if err != nil {
		return json.RawMessage(`{"error":"internal_server_error"}`)
	}
	return body
}

// callMCPTool answers one tools/call. Every failure is a result the agent
// can read, except when the client has left.
func (s *Server) callMCPTool(ctx context.Context, tool *mcpTool, request *mcp.CallToolRequest) (result *mcp.CallToolResult, err error) {
	exchange, ok := ctx.Value(mcpExchangeKey{}).(*mcpExchange)
	if !ok {
		return nil, errors.New("the tool call did not arrive over HTTP")
	}
	// The SDK ends ctx when the client leaves only for 2026-07-28, so the
	// HTTP request's own context is the base, with ctx ending it too.
	callCtx, cancel := context.WithCancel(exchange.request.Context())
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	// The SDK runs a call outside net/http, whose recover would otherwise
	// keep a panicking handler from ending the instance.
	defer func() {
		if recovered := recover(); recovered != nil {
			fmt.Fprintf(os.Stderr, "tool %s panicked: %v\n%s", tool.name, recovered, debug.Stack())
			result, err = refusalResult(refuseTool("internal_server_error", "the tool failed unexpectedly; the instance log has the details")), nil
		}
	}()

	content, err := s.runMCPTool(callCtx, tool, request.Params.Arguments, exchange)
	if callCtx.Err() != nil {
		return nil, callCtx.Err() // the client left; nobody reads the answer
	}
	if err != nil {
		var refusal *toolRefusal
		if !errors.As(err, &refusal) {
			refusal = refuseTool("internal_server_error", err.Error())
		}
		return refusalResult(refusal), nil
	}
	return &mcp.CallToolResult{
		StructuredContent: content,
		Content:           []mcp.Content{&mcp.TextContent{Text: string(content)}},
	}, nil
}

// refusalResult holds the error body as text only: a client that checks
// structured content against outputSchema does so for an error too.
func refusalResult(refusal *toolRefusal) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(refusal.body)}}}
}

func (s *Server) runMCPTool(ctx context.Context, tool *mcpTool, arguments json.RawMessage, exchange *mcpExchange) (json.RawMessage, error) {
	call := &toolCall{server: s, tool: tool, arguments: map[string]json.RawMessage{}, exchange: exchange}
	if len(arguments) > 0 {
		if err := json.Unmarshal(arguments, &call.arguments); err != nil {
			return nil, refuseTool("invalid_arguments", "the arguments must be a JSON object")
		}
	}
	if err := tool.validate(call.arguments, arguments); err != nil {
		return nil, err
	}
	if tool.run != nil {
		output, err := tool.run(ctx, call)
		if err != nil {
			return nil, err
		}
		return encodeToolJSON(output)
	}
	request, err := call.request()
	if err != nil {
		return nil, err
	}
	response, err := call.send(ctx, request)
	if err != nil {
		return nil, err
	}
	return tool.routeResult(response)
}

// validate checks arguments against the tool's input schema.
func (t *mcpTool) validate(arguments map[string]json.RawMessage, raw json.RawMessage) error {
	value := any(map[string]any{})
	if len(arguments) > 0 {
		if err := json.Unmarshal(raw, &value); err != nil {
			return refuseTool("invalid_arguments", err.Error())
		}
	}
	err := t.checkInput.Validate(value)
	if err == nil {
		return nil
	}
	if mistake := t.inputMistake("", t.input, value); mistake != "" {
		return refuseTool("invalid_arguments", mistake)
	}
	return refuseTool("invalid_arguments", err.Error())
}

// inputMistake says what is wrong with value, the input at path, or returns
// "" when nothing is. The schema package visits an object in map order and
// names only what it met first; this always gives the same answer, and one
// that is enough to correct the call: unknown and missing fields come first
// and together, then the first bad value in declared order.
func (t *mcpTool) inputMistake(path string, schema *jsonschema.Schema, value any) string {
	kind := "string"
	switch value := value.(type) {
	case map[string]any:
		kind = "object"
		if schema.Properties != nil {
			return t.fieldMistake(path, schema, value)
		}
		if schema.AdditionalProperties != nil {
			for _, name := range slices.Sorted(maps.Keys(value)) {
				if mistake := t.inputMistake(joinInputPath(path, name), schema.AdditionalProperties, value[name]); mistake != "" {
					return mistake
				}
			}
		}
	case []any:
		kind = "array"
		if schema.Items != nil {
			for i, item := range value {
				if mistake := t.inputMistake(fmt.Sprintf("%s[%d]", path, i), schema.Items, item); mistake != "" {
					return mistake
				}
			}
		}
	}
	for _, option := range schema.AnyOf {
		if option.Type == kind {
			return t.inputMistake(path, option, value)
		}
	}
	resolved, err := schema.Resolve(nil)
	if err == nil {
		err = resolved.Validate(value)
	}
	if err == nil {
		return ""
	}
	return path + ": " + strings.TrimPrefix(err.Error(), "validating root: ")
}

// fieldMistake is inputMistake for an object with named fields. A missing
// field is named with its description, since that says where to get it.
func (t *mcpTool) fieldMistake(path string, schema *jsonschema.Schema, fields map[string]any) string {
	names := schema.PropertyOrder
	if len(names) == 0 {
		names = slices.Sorted(maps.Keys(schema.Properties))
	}
	var unknown, mistakes []string
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		if schema.Properties[name] == nil && schema.AdditionalProperties != nil {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		owner, one, many := t.name, "is not an input of", "are not inputs of"
		if path != "" {
			owner, one, many = path, "is not a field of", "are not fields of"
		}
		if len(unknown) > 1 {
			one = many
		}
		takes := strings.Join(names, ", ")
		if takes == "" {
			takes = "none"
		}
		mistakes = append(mistakes, fmt.Sprintf("%s %s %s, which takes %s", strings.Join(unknown, " and "), one, owner, takes))
	}
	for _, name := range schema.Required {
		if _, ok := fields[name]; !ok {
			mistake := joinInputPath(path, name) + " is required"
			if description := schema.Properties[name].Description; description != "" {
				mistake += ": " + description
			}
			mistakes = append(mistakes, mistake)
		}
	}
	if len(mistakes) > 0 {
		return strings.Join(mistakes, "; ")
	}
	for _, name := range names {
		if value, ok := fields[name]; ok {
			if mistake := t.inputMistake(joinInputPath(path, name), schema.Properties[name], value); mistake != "" {
				return mistake
			}
		}
	}
	return ""
}

func joinInputPath(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// checkOutput reports how result differs from the declared output type. The
// published schema also accepts fields the type does not have; this does not.
func (t *mcpTool) checkOutput(result json.RawMessage) error {
	var value any
	if err := json.Unmarshal(result, &value); err != nil {
		return err
	}
	return t.output.Validate(value)
}

// routeResult is the result for a route's successful response: its JSON, or
// {} for an empty one.
func (t *mcpTool) routeResult(response *controlResponse) (json.RawMessage, error) {
	body := bytes.TrimSpace(response.body.Bytes())
	if t.resultField != "" {
		return encodeToolJSON(map[string]json.RawMessage{t.resultField: body})
	}
	if len(body) == 0 {
		return json.RawMessage("{}"), nil
	}
	if body[0] != '{' || !json.Valid(body) {
		return nil, fmt.Errorf("%s answered with something other than a JSON object", t.route)
	}
	return body, nil
}

// decode reads the arguments into input.
func (c *toolCall) decode(input any) error {
	encoded, err := json.Marshal(c.arguments)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(encoded, input); err != nil {
		return refuseTool("invalid_arguments", err.Error())
	}
	return nil
}

// controlRequest is a control API request a tool makes. A custom tool can
// change the one toolCall.request returns, or build its own.
type controlRequest struct {
	method string
	url    string // path and query, already escaped
	header http.Header
	body   []byte // nil for none
}

// request builds the request to the tool's route from the arguments. A body
// is sent when the input type has body fields, and holds each one the agent
// sent, byte for byte: leaving out a field, null and an empty list mean
// different things to a route.
func (c *toolCall) request() (*controlRequest, error) {
	method, path, _ := strings.Cut(c.tool.route, " ")
	request := &controlRequest{method: method, header: http.Header{}}
	query := url.Values{}
	var fields bytes.Buffer
	hasFields, isFile := false, false
	for _, input := range c.tool.inputs {
		hasFields = hasFields || input.place == inBody
		raw, sent := c.arguments[input.name]
		if !sent {
			continue
		}
		switch input.place {
		case inPath:
			segment, err := pathArgument(input, raw)
			if err != nil {
				return nil, err
			}
			placeholder := "{" + input.name + "}"
			if input.rest {
				placeholder = "{" + input.name + "...}"
			}
			path = strings.Replace(path, placeholder, segment, 1)
		case inQuery:
			values, err := argumentStrings(raw)
			if err != nil {
				return nil, err
			}
			for _, value := range values {
				query.Add(input.name, value)
			}
		case inHeader:
			values, err := argumentStrings(raw)
			if err != nil {
				return nil, err
			}
			for _, value := range values {
				// net/http checks this for a request that comes over a connection.
				if !httpguts.ValidHeaderFieldValue(value) {
					return nil, refuseTool("invalid_arguments", input.name+" cannot hold a line break or another control character")
				}
				request.header.Add(input.header, value)
			}
		case inBody:
			name, err := json.Marshal(input.name)
			if err != nil {
				return nil, err
			}
			if fields.Len() > 0 {
				fields.WriteByte(',')
			}
			fields.Write(name)
			fields.WriteByte(':')
			fields.Write(raw)
		case inWholeBody:
			request.body = raw
		case inBase64Body:
			var content base64Content
			if err := json.Unmarshal(raw, &content); err != nil {
				return nil, refuseTool("invalid_arguments", input.name+" must be standard base64: "+err.Error())
			}
			request.body, isFile = content, true
		}
	}
	if hasFields {
		request.body = append(append([]byte{'{'}, fields.Bytes()...), '}')
	}
	// A file with no type is the route's to default, and is not JSON.
	if request.body != nil && !isFile && request.header.Get("Content-Type") == "" {
		request.header.Set("Content-Type", "application/json")
	}
	request.url = path
	if len(query) > 0 {
		request.url += "?" + query.Encode()
	}
	return request, nil
}

// pathArgument escapes a path input. It refuses an empty, "." or ".."
// segment, which would reach another route.
func pathArgument(input toolInput, raw json.RawMessage) (string, error) {
	values, err := argumentStrings(raw)
	if err != nil {
		return "", err
	}
	value := strings.Join(values, "")
	segments := []string{value}
	if input.rest {
		segments = strings.Split(value, "/")
	}
	for i, segment := range segments {
		if segment == "" || segment == "." || segment == ".." {
			return "", refuseTool("invalid_arguments", fmt.Sprintf("%s cannot be %q", input.name, value))
		}
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/"), nil
}

// argumentStrings returns the text of a string, number or boolean, of each
// item of a list, and nothing for null.
func argumentStrings(raw json.RawMessage) ([]string, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	items, list := value.([]any)
	if !list {
		items = []any{value}
	}
	var values []string
	for _, item := range items {
		switch item := item.(type) {
		case nil:
		case string, json.Number, bool:
			values = append(values, fmt.Sprint(item))
		default:
			return nil, fmt.Errorf("a path, query or header input must be text, a number or a boolean, not %T", item)
		}
	}
	return values, nil
}

// toolRequestKey marks the context of a control API request a tool makes.
type toolRequestKey struct{}

// fromTool reports whether a tool made r, a control API request.
func fromTool(r *http.Request) bool {
	made, _ := r.Context().Value(toolRequestKey{}).(bool)
	return made
}

// send serves request from the control API in-process, as this client: ctx
// carries what a handler uses to tell the socket from the network address.
// A refusal comes back as a toolRefusal. The response is held in memory.
func (c *toolCall) send(ctx context.Context, request *controlRequest) (*controlResponse, error) {
	return c.stream(ctx, request, nil)
}

// stream is send with the body of a successful response written to `to` as
// the handler produces it, unless `to` is nil. The handler's writes fail once
// ctx ends.
func (c *toolCall) stream(ctx context.Context, request *controlRequest, to io.Writer) (*controlResponse, error) {
	var body io.Reader = http.NoBody
	if request.body != nil {
		body = bytes.NewReader(request.body)
	}
	r, err := http.NewRequestWithContext(context.WithValue(ctx, toolRequestKey{}, true), request.method, request.url, body)
	if err != nil {
		return nil, err
	}
	if request.header != nil {
		r.Header = request.header
	}
	r.Host = c.exchange.request.Host
	r.RemoteAddr = c.exchange.request.RemoteAddr
	r.RequestURI = request.url
	response := &controlResponse{header: http.Header{}, ctx: ctx, to: to}
	c.server.ServeHTTP(response, r)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.EqualFold(response.header.Get("Connection"), "close") {
		c.exchange.closeConnection.Store(true)
	}
	if response.status >= http.StatusMultipleChoices {
		return nil, response.refusal()
	}
	return response, nil
}

// sendToolBody calls the tool's route with body as its JSON body, for a tool
// whose name stands for a field of it.
func sendToolBody[Out any](ctx context.Context, call *toolCall, body any) (Out, error) {
	var none Out
	request, err := call.request()
	if err != nil {
		return none, err
	}
	if request.body, err = encodeToolJSON(body); err != nil {
		return none, err
	}
	request.header.Set("Content-Type", "application/json")
	return sendToolRequest[Out](ctx, call, request)
}

// sendToolRequest sends request and decodes the answer.
func sendToolRequest[Out any](ctx context.Context, call *toolCall, request *controlRequest) (Out, error) {
	var out Out
	response, err := call.send(ctx, request)
	if err != nil {
		return out, err
	}
	err = json.Unmarshal(response.body.Bytes(), &out)
	return out, err
}

// controlResponse records a control API response. A successful body goes to
// `to` instead of body when that is set.
type controlResponse struct {
	header http.Header
	status int
	body   bytes.Buffer
	ctx    context.Context
	to     io.Writer
}

func (r *controlResponse) Header() http.Header { return r.header }

func (r *controlResponse) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}

func (r *controlResponse) Write(data []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	if r.to == nil || r.status >= http.StatusMultipleChoices {
		return r.body.Write(data)
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.to.Write(data)
}

// refusal is the response's error body, or one made from its status when it
// has none, as a 405 has.
func (r *controlResponse) refusal() *toolRefusal {
	body := bytes.TrimSpace(r.body.Bytes())
	if len(body) > 0 && body[0] == '{' && json.Valid(body) {
		return &toolRefusal{body: body}
	}
	text := http.StatusText(r.status)
	return refuseTool(strings.ReplaceAll(strings.ToLower(text), " ", "_"), strings.TrimSpace(text+" "+string(body)))
}

// encodeToolJSON encodes value as the control API does, with <, > and &
// unescaped.
func encodeToolJSON(value any) (json.RawMessage, error) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, fmt.Errorf("encoding the tool result: %w", err)
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}
