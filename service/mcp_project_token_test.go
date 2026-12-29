package service

import (
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
)

// TestMCPProjectToken checks the token of every tool that takes one, so a new
// tool cannot accept a token and ignore it.
func TestMCPProjectToken(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	tools, err := builtMCPTools()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("should refuse a stale token on every tool that takes one, and a missing one on every tool that changes the project", func(t *testing.T) {
		required := 0
		for _, tool := range tools {
			if tool.input.Properties["project_token"] == nil {
				continue
			}
			arguments := map[string]any{}
			for _, name := range tool.input.Required {
				arguments[name] = exampleArgument(tool.input.Properties[name])
			}
			for name, value := range projectTokenArguments[tool.name] {
				arguments[name] = value
			}
			if _, ok := arguments["project_token"]; ok {
				required++
				delete(arguments, "project_token")
				if message := client.refuse(t, tool.name, arguments, "invalid_arguments"); !strings.HasPrefix(message, "project_token is required") {
					t.Fatalf("\nwanted:\n%s to require project_token\ngot:\n%s", tool.name, message)
				}
			}
			arguments["project_token"] = "stale.0"
			client.refuse(t, tool.name, arguments, "project_changed")
		}
		if required == 0 {
			t.Fatal("\nwanted:\ntools that require project_token\ngot:\nnone")
		}
	})
}

// projectTokenArguments are the arguments of tools that check more than their
// schema says before they call their route.
var projectTokenArguments = map[string]map[string]any{
	"rig_install":     {"package_id": "tfkr/any"},
	"rig_library_add": {"installation_id": uuid.New()},
}

// exampleArgument returns a value that schema accepts.
func exampleArgument(schema *jsonschema.Schema) any {
	if len(schema.Enum) > 0 {
		return schema.Enum[0]
	}
	kind := schema.Type
	for _, other := range schema.Types {
		if other != "null" {
			kind = other
		}
	}
	switch {
	case schema.Format == "uuid":
		return uuid.New()
	case kind == "array":
		return []any{}
	case kind == "integer" || kind == "number":
		return 1
	case kind == "boolean":
		return true
	case kind == "object":
		return map[string]any{}
	}
	return "eA=="
}
