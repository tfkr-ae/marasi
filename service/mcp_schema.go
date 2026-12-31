package service

import (
	"encoding"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/google/uuid"
)

// inputPlace is the part of the route's request a tool input goes to.
type inputPlace string

const (
	inPath   inputPlace = "path"
	inQuery  inputPlace = "query"
	inBody   inputPlace = "body"
	inHeader inputPlace = "header"
	// inWholeBody makes the input's value the request body, for a route
	// whose body is free-form.
	inWholeBody inputPlace = "whole-body"
	// inBase64Body makes the bytes a base64Content input decodes to the
	// request body.
	inBase64Body inputPlace = "base64-body"
	// inTool keeps the input out of the request; a custom tool reads it.
	inTool inputPlace = "tool"
)

// tokenHeaders are the inputs that every route takes as a header.
var tokenHeaders = map[string]string{
	"project_token": projectTokenHeader,
	"rig_token":     extensionTokenHeader,
	"if_match":      "If-Match",
}

// toolInput is one input of a tool and where it goes.
type toolInput struct {
	name   string
	place  inputPlace
	header string // the header name when place is inHeader
	rest   bool   // a {name...} wildcard, whose slashes are kept
	enum   []any
}

var wildcardPattern = regexp.MustCompile(`\{([a-z_]+)(\.\.\.)?\}`)

// toolInputs maps the fields of the struct type t to the parts of a request
// to method and path. A field named as a path wildcard goes to the path, and
// project_token, rig_token and if_match to their headers. Any other goes to
// the query of a GET or DELETE, and to the JSON body of the rest. An `in`
// tag overrides that: "path", "query", "body", "header:Name", "whole-body",
// "base64-body" or "tool". An `enum` tag lists the accepted values, joined with commas.
func toolInputs(t reflect.Type, method, path string) ([]toolInput, error) {
	wildcards := map[string]bool{} // name to whether it matches the rest of the path
	for _, match := range wildcardPattern.FindAllStringSubmatch(path, -1) {
		wildcards[match[1]] = match[2] != ""
	}
	var inputs []toolInput
	for _, field := range reflect.VisibleFields(t) {
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if field.Anonymous || !field.IsExported() || name == "-" {
			continue
		}
		if name == "" {
			return nil, fmt.Errorf("the input field %s needs a json tag", field.Name)
		}
		input := toolInput{name: name, place: inBody}
		rest, wildcard := wildcards[name]
		place, header, _ := strings.Cut(field.Tag.Get("in"), ":")
		switch {
		case place != "":
			input.place, input.header = inputPlace(place), header
		case wildcard:
			input.place = inPath
		case tokenHeaders[name] != "":
			input.place, input.header = inHeader, tokenHeaders[name]
		case method == http.MethodGet || method == http.MethodDelete:
			input.place = inQuery
		case method == "":
			input.place = inTool
		}
		switch input.place {
		case inPath:
			if !wildcard {
				return nil, fmt.Errorf("the route has no {%s} for the input %s", name, name)
			}
			input.rest = rest
			delete(wildcards, name)
		case inHeader:
			if input.header == "" {
				return nil, fmt.Errorf("the input %s needs a header name", name)
			}
		case inQuery, inBody, inWholeBody, inBase64Body, inTool:
		default:
			return nil, fmt.Errorf("the input %s has an unknown place %q", name, input.place)
		}
		if values := field.Tag.Get("enum"); values != "" {
			for value := range strings.SplitSeq(values, ",") {
				input.enum = append(input.enum, value)
			}
		}
		inputs = append(inputs, input)
	}
	if len(wildcards) > 0 {
		return nil, fmt.Errorf("the route's %v have no input", slices.Sorted(maps.Keys(wildcards)))
	}
	return inputs, nil
}

// applyEnum limits property, or its items when it is a list, to the values
// of the enum tag.
func (i toolInput) applyEnum(property *jsonschema.Schema) {
	switch {
	case i.enum == nil:
	case property.Items != nil:
		property.Items.Enum = i.enum
	case slices.Contains(property.Types, "null"):
		property.Enum = append(slices.Clone(i.enum), nil)
	default:
		property.Enum = i.enum
	}
}

// anyJSONDescription marks a field that holds any JSON value. Without a
// description its schema would encode as true, and the TypeScript SDK
// refuses a whole tool list over one property schema that is not an object.
const anyJSONDescription = "any JSON value"

// mcpTypeSchemas are the schemas of types whose JSON their Go kind does not
// tell.
var mcpTypeSchemas = map[reflect.Type]*jsonschema.Schema{
	reflect.TypeFor[uuid.UUID]():       {Type: "string", Format: "uuid"},
	reflect.TypeFor[time.Time]():       {Type: "string", Format: "date-time"},
	reflect.TypeFor[[]byte]():          {Types: []string{"null", "string"}, ContentEncoding: "base64"},
	reflect.TypeFor[json.RawMessage](): {Description: anyJSONDescription},
	reflect.TypeFor[any]():             {Description: anyJSONDescription},
}

// typeSchema declares the schema of T, a type with its own JSON encoding or
// a string type with a closed set of values. Call it from a package
// variable, as declareTool is.
func typeSchema[T any](schema *jsonschema.Schema) *jsonschema.Schema {
	mcpTypeSchemas[reflect.TypeFor[T]()] = schema
	return schema
}

// enumSchema returns the schema of a string type that holds only values.
func enumSchema[T ~string](values ...T) *jsonschema.Schema {
	schema := &jsonschema.Schema{Type: "string"}
	for _, value := range values {
		schema.Enum = append(schema.Enum, string(value))
	}
	return schema
}

// schemaFor returns the schema of t's JSON encoding. Its objects accept only
// the fields t has.
func schemaFor(t reflect.Type) (*jsonschema.Schema, error) {
	if err := checkEncoding(t, map[reflect.Type]bool{}); err != nil {
		return nil, err
	}
	schema, err := jsonschema.ForType(t, &jsonschema.ForOptions{TypeSchemas: mcpTypeSchemas})
	if err != nil {
		return nil, err
	}
	walkSchema(schema, func(s *jsonschema.Schema) {
		// A pointer to any JSON value comes out as null alone.
		if len(s.Types) == 1 && s.Types[0] == "null" {
			s.Types = nil
		}
		// A pointer to a type with a closed set of values does not list null.
		if s.Enum != nil && slices.Contains(s.Types, "null") && !slices.Contains(s.Enum, nil) {
			s.Enum = append(slices.Clone(s.Enum), nil)
		}
	})
	return schema, nil
}

// checkEncoding refuses a type in t that encodes itself and has no declared
// schema, since a schema derived from its fields would be wrong.
func checkEncoding(t reflect.Type, seen map[reflect.Type]bool) error {
	if mcpTypeSchemas[t] != nil || seen[t] {
		return nil
	}
	seen[t] = true
	if t.Kind() == reflect.Pointer {
		return checkEncoding(t.Elem(), seen)
	}
	pointer := reflect.PointerTo(t)
	if pointer.Implements(reflect.TypeFor[json.Marshaler]()) || pointer.Implements(reflect.TypeFor[encoding.TextMarshaler]()) {
		return fmt.Errorf("%s encodes itself, so declare its schema with typeSchema", t)
	}
	switch t.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		return checkEncoding(t.Elem(), seen)
	case reflect.Struct:
		for _, field := range reflect.VisibleFields(t) {
			if !field.IsExported() || field.Anonymous || field.Tag.Get("json") == "-" {
				continue
			}
			if err := checkEncoding(field.Type, seen); err != nil {
				return err
			}
		}
	}
	return nil
}

// openObjects lets every object in schema hold fields it does not name. A
// response can gain a field without a new API level (APILevel), and a client
// that still holds the tool list of an older build must accept it.
func openObjects(schema *jsonschema.Schema) {
	walkSchema(schema, func(s *jsonschema.Schema) {
		if s.Properties != nil || s.Type == "object" {
			if s.AdditionalProperties != nil && s.AdditionalProperties.Not != nil {
				s.AdditionalProperties = nil
			}
		}
	})
}

// walkSchema calls visit on schema and every schema derived from a Go type
// inside it.
func walkSchema(schema *jsonschema.Schema, visit func(*jsonschema.Schema)) {
	if schema == nil {
		return
	}
	visit(schema)
	for _, property := range schema.Properties {
		walkSchema(property, visit)
	}
	walkSchema(schema.Items, visit)
	walkSchema(schema.AdditionalProperties, visit)
	for _, branch := range schema.AnyOf {
		walkSchema(branch, visit)
	}
}
