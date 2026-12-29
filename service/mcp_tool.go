package service

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// toolEffect is what a tool does to the instance, its project, the machine or
// a target.
type toolEffect int

const (
	_ toolEffect = iota
	// toolReads changes nothing, whatever the route's method.
	toolReads
	// toolChanges adds or updates, and loses nothing that was there.
	toolChanges
	// toolDestroys deletes, overwrites or ends something, or sends traffic
	// that can do so at a target.
	toolDestroys
)

// toolSpec declares an MCP tool beside the route it calls
// (docs/adr/2026-12-29-the-mcp-server-mirrors-the-control-api-and-leaves-code-mode-to-the-harness.md).
type toolSpec struct {
	// name is the CLI command path with underscores.
	name string
	// route is the method and full path of the route, such as
	// "GET /traffic/{id}". A custom tool that stands for no route leaves it
	// empty and says why in noRoute.
	route   string
	noRoute string
	effect  toolEffect
	// description starts with the words an agent would search for.
	description string
	// alwaysLoad asks a client that searches for tools to load this one
	// upfront.
	alwaysLoad bool
	// noProjectToken says why a tool that changes something does not require
	// project_token.
	noProjectToken string
	// resultField wraps the route's JSON in an object with this one field,
	// for a route whose answer is not always an object. The output type is
	// that object.
	resultField string
}

// requiredProjectToken is embedded in the input of a tool that changes the
// open project.
type requiredProjectToken struct {
	ProjectToken string `json:"project_token" jsonschema:"project_token from service_status; the call fails with project_changed if another project is open"`
}

// optionalProjectToken is embedded in the input of a tool that reads the
// open project.
type optionalProjectToken struct {
	ProjectToken string `json:"project_token,omitempty" jsonschema:"project_token from service_status; fails with project_changed if another project is open"`
}

// noInput is the input of a tool that takes none.
type noInput struct{}

// customToolFunc runs a tool that does more than call its route. A
// toolRefusal it returns, such as one from toolCall.send, reaches the agent
// unchanged.
type customToolFunc[In, Out any] func(ctx context.Context, call *toolCall, input In) (Out, error)

// mcpTool is a declared tool. Its schemas are built on first use, so
// declaring tools costs a CLI command nothing.
type mcpTool struct {
	toolSpec
	inputType  reflect.Type
	outputType reflect.Type
	run        func(ctx context.Context, call *toolCall) (any, error) // nil calls route

	inputs []toolInput
	input  *jsonschema.Schema
	// checkInput and output accept exactly the declared fields. The
	// published output schema allows more, see openObjects.
	checkInput *jsonschema.Resolved
	output     *jsonschema.Resolved
	published  *mcp.Tool
}

// declaredMCPTools holds every tool, in declaration order.
var declaredMCPTools []*mcpTool

// declareTool adds tool to the ones /mcp serves. Call it from a package
// variable beside the route: var _ = declareTool(routeTool[In, Out](...)).
func declareTool(tool *mcpTool) *mcpTool {
	declaredMCPTools = append(declaredMCPTools, tool)
	return tool
}

// routeTool returns a tool that calls its route. In's fields become the
// request, as toolInputs describes, and Out is the type the route answers
// with.
func routeTool[In, Out any](spec toolSpec) *mcpTool {
	return &mcpTool{toolSpec: spec, inputType: reflect.TypeFor[In](), outputType: reflect.TypeFor[Out]()}
}

// customTool returns a tool that runs run.
func customTool[In, Out any](spec toolSpec, run customToolFunc[In, Out]) *mcpTool {
	tool := routeTool[In, Out](spec)
	tool.run = func(ctx context.Context, call *toolCall) (any, error) {
		var input In
		if err := call.decode(&input); err != nil {
			return nil, err
		}
		return run(ctx, call, input)
	}
	return tool
}

// builtMCPTools returns every declared tool with its schemas, by name.
var builtMCPTools = sync.OnceValues(func() ([]*mcpTool, error) {
	return buildMCPTools(declaredMCPTools)
})

// buildMCPTools builds tools and returns them by name. The error names every
// tool that is declared wrongly.
func buildMCPTools(tools []*mcpTool) ([]*mcpTool, error) {
	tools = slices.Clone(tools)
	slices.SortFunc(tools, func(a, b *mcpTool) int { return cmp.Compare(a.name, b.name) })
	var errs []error
	for i, tool := range tools {
		if i > 0 && tools[i-1].name == tool.name {
			errs = append(errs, fmt.Errorf("tool %s is declared twice", tool.name))
			continue
		}
		if err := tool.build(); err != nil {
			errs = append(errs, fmt.Errorf("building tool %s: %w", tool.name, err))
		}
	}
	return tools, errors.Join(errs...)
}

var toolNamePattern = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)

// build checks the declaration and fills in the schemas.
func (t *mcpTool) build() error {
	if !toolNamePattern.MatchString(t.name) {
		return errors.New("the name must be lowercase words joined with underscores")
	}
	if t.description == "" {
		return errors.New("the description is missing")
	}
	if t.effect < toolReads || t.effect > toolDestroys {
		return errors.New("the effect is missing")
	}
	method, path, routed := strings.Cut(t.route, " ")
	switch {
	case t.route == "" && (t.run == nil || t.noRoute == ""):
		return errors.New("a tool with no route needs a custom function and a reason in noRoute")
	case t.route != "" && (!routed || !strings.HasPrefix(path, "/")):
		return fmt.Errorf("the route %q must be a method and a path", t.route)
	case method == "GET" && t.run == nil && t.effect != toolReads:
		return errors.New("a GET route changes nothing, so its tool reads")
	}
	var err error
	if t.input, err = schemaFor(t.inputType); err != nil {
		return fmt.Errorf("building the input schema: %w", err)
	}
	if t.input.Type != "object" {
		return errors.New("the input type must be a struct")
	}
	if t.inputs, err = toolInputs(t.inputType, method, path); err != nil {
		return err
	}
	for _, input := range t.inputs {
		property := t.input.Properties[input.name]
		if property == nil || property.Description == "" {
			return fmt.Errorf("the input %s needs a jsonschema tag that describes it", input.name)
		}
		input.applyEnum(property)
	}
	if t.effect != toolReads && t.noProjectToken == "" && !slices.Contains(t.input.Required, "project_token") {
		return errors.New("a tool that changes something requires project_token, or says why not in noProjectToken")
	}
	if t.checkInput, err = t.input.Resolve(nil); err != nil {
		return fmt.Errorf("resolving the input schema: %w", err)
	}
	output, err := schemaFor(t.outputType)
	if err != nil {
		return fmt.Errorf("building the output schema: %w", err)
	}
	if output.Type != "object" {
		return errors.New("the output type must encode to an object; use resultField for another value")
	}
	if t.output, err = output.Resolve(nil); err != nil {
		return fmt.Errorf("resolving the output schema: %w", err)
	}
	published := output.CloneSchemas()
	openObjects(published)
	t.published = &mcp.Tool{
		Name:         t.name,
		Description:  t.description,
		InputSchema:  t.input,
		OutputSchema: published,
		Annotations:  &mcp.ToolAnnotations{ReadOnlyHint: t.effect == toolReads},
	}
	if t.effect != toolReads {
		destructive := t.effect == toolDestroys
		t.published.Annotations.DestructiveHint = &destructive
	}
	if t.alwaysLoad {
		t.published.Meta = mcp.Meta{"anthropic/alwaysLoad": true}
	}
	return nil
}
