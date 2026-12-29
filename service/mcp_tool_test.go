package service

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
)

// selfEncoding encodes itself, so its fields do not tell its JSON.
type selfEncoding struct{ Value int }

func (selfEncoding) MarshalJSON() ([]byte, error) { return []byte(`"self"`), nil }

func TestMCPToolSchemas(t *testing.T) {
	t.Parallel()

	type input struct {
		Raw       []byte          `json:"raw" jsonschema:"bytes"`
		Any       json.RawMessage `json:"any,omitempty" jsonschema:"anything"`
		Direction string          `json:"direction,omitempty" enum:"up,down" jsonschema:"way"`
		Kinds     []string        `json:"kinds,omitempty" enum:"a,b" jsonschema:"kinds"`
	}
	type item struct {
		ID uuid.UUID `json:"id"`
	}
	type output struct {
		Items []item           `json:"items"`
		At    *time.Time       `json:"at"`
		Meta  map[string]any   `json:"meta"`
		Any   *json.RawMessage `json:"any,omitempty"`
	}
	tool := routeTool[input, output](toolSpec{name: "probe", route: "POST /probe", effect: toolReads, description: "Probe."})
	if err := tool.build(); err != nil {
		t.Fatal(err)
	}

	t.Run("should describe types by the JSON they encode to", func(t *testing.T) {
		for got, want := range map[any]string{
			tool.published.InputSchema: `{"type":"object","properties":{
				"raw":{"type":["null","string"],"description":"bytes","contentEncoding":"base64"},
				"any":{"description":"anything"},
				"direction":{"type":"string","description":"way","enum":["up","down"]},
				"kinds":{"type":["null","array"],"description":"kinds","items":{"type":"string","enum":["a","b"]}}},
				"required":["raw"],"additionalProperties":false}`,
			tool.published.OutputSchema: `{"type":"object","properties":{
				"items":{"type":["null","array"],"items":{"type":"object","properties":{"id":{"type":"string","format":"uuid"}},"required":["id"]}},
				"at":{"type":["null","string"],"format":"date-time"},
				"meta":{"type":"object","additionalProperties":{"description":"any JSON value"}},
				"any":{"description":"any JSON value"}},
				"required":["items","at","meta"]}`,
		} {
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatal(err)
			}
			if !sameJSON(t, encoded, []byte(want)) {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, encoded)
			}
		}
	})

	t.Run("should check results more strictly than the published schema", func(t *testing.T) {
		if err := tool.checkOutput(json.RawMessage(`{"items":null,"at":null,"meta":{"a":1}}`)); err != nil {
			t.Fatalf("\nwanted:\na valid result\ngot:\n%v", err)
		}
		for _, result := range []string{`{"items":null,"at":null,"meta":{},"new":1}`, `{"items":[{"id":"x","new":1}],"at":null,"meta":{}}`, `{"items":null,"at":null}`} {
			if err := tool.checkOutput(json.RawMessage(result)); err == nil {
				t.Fatalf("\nwanted:\n%s refused\ngot:\naccepted", result)
			}
		}
	})
}

func TestMCPToolDeclarations(t *testing.T) {
	t.Parallel()

	type undescribed struct {
		Name string `json:"name"`
	}
	valid := toolSpec{name: "probe", route: "GET /probe/{id}", effect: toolReads, description: "Probe."}
	change := func(edit func(*toolSpec)) toolSpec {
		spec := valid
		edit(&spec)
		return spec
	}
	tests := []struct {
		name string
		tool *mcpTool
		want string
	}{
		{"should refuse a name that is not a command path", routeTool[probeInput, probeOutput](change(func(s *toolSpec) { s.name = "Probe-it" })), "lowercase"},
		{"should refuse a missing effect", routeTool[probeInput, probeOutput](change(func(s *toolSpec) { s.effect = 0 })), "effect is missing"},
		{"should refuse a missing description", routeTool[probeInput, probeOutput](change(func(s *toolSpec) { s.description = "" })), "description is missing"},
		{"should refuse a GET that changes something", routeTool[probeInput, probeOutput](change(func(s *toolSpec) { s.effect = toolChanges })), "GET"},
		{"should refuse a change without a project token or a reason", routeTool[probeInput, probeOutput](change(func(s *toolSpec) { s.route, s.effect = "POST /probe/{id}", toolChanges })), "project_token"},
		{"should refuse a path wildcard with no input", routeTool[noInput, probeOutput](valid), "[id]"},
		{"should refuse an input with no description", routeTool[undescribed, probeOutput](change(func(s *toolSpec) { s.route = "GET /probe" })), "describes it"},
		{"should refuse an output that is not an object", routeTool[probeInput, []string](valid), "resultField"},
		{"should refuse a type that encodes itself", routeTool[probeInput, struct {
			Self selfEncoding `json:"self"`
		}](valid), "typeSchema"},
		{"should refuse a tool with no route and no function", routeTool[noInput, probeOutput](change(func(s *toolSpec) { s.route = "" })), "no route"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := test.tool.build(); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("\nwanted:\nan error with %q\ngot:\n%v", test.want, err)
			}
		})
	}

	t.Run("should refuse two tools with one name", func(t *testing.T) {
		_, err := buildMCPTools([]*mcpTool{routeTool[probeInput, probeOutput](valid), routeTool[probeInput, probeOutput](valid)})
		if err == nil || !strings.Contains(err.Error(), "declared twice") {
			t.Fatalf("\nwanted:\ndeclared twice\ngot:\n%v", err)
		}
	})

	t.Run("should use the schema a type declares", func(t *testing.T) {
		schema, err := schemaFor(reflect.TypeFor[declaredKind]())
		if err != nil || len(schema.Enum) != 2 {
			t.Fatalf("\nwanted:\nthe values one and two\ngot:\n%v %v", schema, err)
		}
	})
}

func TestMCPSitemapLevelsInput(t *testing.T) {
	t.Parallel()

	t.Run("should take every field of the route's body", func(t *testing.T) {
		tool, route := jsonFields(reflect.TypeFor[trafficSitemapLevelsInput]()), jsonFields(reflect.TypeFor[sitemapLevelsRequest]())
		tool = slices.DeleteFunc(tool, func(name string) bool { return name == "project_token" })
		if !slices.Equal(tool, route) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", route, tool)
		}
	})
}

// jsonFields returns the paths of t's JSON fields, with those of the structs
// in it, sorted.
func jsonFields(t reflect.Type) []string {
	var fields []string
	for _, field := range reflect.VisibleFields(t) {
		if field.Anonymous {
			continue
		}
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		fields = append(fields, name)
		kind := field.Type
		if kind.Kind() == reflect.Pointer {
			kind = kind.Elem()
		}
		if kind.Kind() == reflect.Struct {
			for _, inner := range jsonFields(kind) {
				fields = append(fields, name+"."+inner)
			}
		}
	}
	slices.Sort(fields)
	return fields
}

func TestMCPToolEffects(t *testing.T) {
	t.Parallel()

	tools, err := builtMCPTools()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"armory_run_start", "armory_run_resume", "launchpad_launch", "stream_inject", "websocket_inject"} {
		t.Run("should mark "+name+" destructive, since what it sends can change the target", func(t *testing.T) {
			i := slices.IndexFunc(tools, func(tool *mcpTool) bool { return tool.name == name })
			if i < 0 {
				t.Fatalf("\nwanted:\n%s declared\ngot:\nno such tool", name)
			}
			if hint := tools[i].published.Annotations.DestructiveHint; hint == nil || !*hint {
				t.Fatalf("\nwanted:\ndestructive\ngot:\n%+v", tools[i].published.Annotations)
			}
		})
	}
}

// declaredKind is a string with a closed set of values.
type declaredKind string

var _ = typeSchema[declaredKind](&jsonschema.Schema{Type: "string", Enum: []any{"one", "two"}})
