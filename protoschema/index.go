package protoschema

import (
	"slices"
	"strings"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/tfkr-ae/marasi/domain"
)

// Index is a project's schemas and the method each request path names. It
// is not changed once built; a change to the schema set builds a new one.
// A nil Index has no schemas.
type Index struct {
	schemas []*Schema
	methods map[string]indexedMethod
}

// indexedMethod is a method and the schema that defines it.
type indexedMethod struct {
	method Method
	schema *Schema
}

// NewIndex indexes schemas, which define no method twice.
func NewIndex(schemas []*Schema) *Index {
	index := &Index{schemas: slices.Clone(schemas), methods: make(map[string]indexedMethod)}
	for _, schema := range schemas {
		for _, method := range schema.Methods() {
			index.methods[method.Path] = indexedMethod{method: method, schema: schema}
		}
	}
	return index
}

// Schemas is the indexed schemas, sorted by name.
func (ix *Index) Schemas() []*Schema {
	if ix == nil {
		return nil
	}
	schemas := slices.Clone(ix.schemas)
	slices.SortFunc(schemas, func(a, b *Schema) int { return strings.Compare(a.Name, b.Name) })
	return schemas
}

// Schema is the schema named name.
func (ix *Index) Schema(name string) (*Schema, bool) {
	if ix == nil {
		return nil, false
	}
	for _, schema := range ix.schemas {
		if schema.Name == name {
			return schema, true
		}
	}
	return nil, false
}

// MessageType is the message type of a message in direction ("request" or
// "response") of the method path names, the method's input or output type,
// with the types that resolve its schema's extensions. It reports false
// when no schema defines the method.
func (ix *Index) MessageType(path, direction string) (protoreflect.MessageDescriptor, *dynamicpb.Types, bool) {
	if ix == nil {
		return nil, nil, false
	}
	found, ok := ix.methods[path]
	if !ok {
		return nil, nil, false
	}
	if direction == domain.StreamDirectionResponse {
		return found.method.Output, found.schema.types, true
	}
	return found.method.Input, found.schema.types, true
}

// Clash is the error refusing schema when another schema, not one of the
// same name that it replaces, already defines one of its methods; nil
// otherwise. It names the first such schema by name and the methods both
// define.
func (ix *Index) Clash(schema *Schema) error {
	if ix == nil {
		return nil
	}
	clashes := make(map[string][]string)
	for _, method := range schema.Methods() {
		found, ok := ix.methods[method.Path]
		if !ok || found.schema.Name == schema.Name {
			continue
		}
		clashes[found.schema.Name] = append(clashes[found.schema.Name], method.Path)
	}
	for _, other := range ix.Schemas() {
		if methods, ok := clashes[other.Name]; ok {
			slices.Sort(methods)
			return &ClashError{Schema: other.Name, Methods: methods}
		}
	}
	return nil
}

// With is the index with schema added, replacing the one of its name.
func (ix *Index) With(schema *Schema) *Index {
	return NewIndex(append(ix.without(schema.Name), schema))
}

// Without is the index without the schema named name.
func (ix *Index) Without(name string) *Index {
	return NewIndex(ix.without(name))
}

func (ix *Index) without(name string) []*Schema {
	if ix == nil {
		return nil
	}
	var schemas []*Schema
	for _, schema := range ix.schemas {
		if schema.Name != name {
			schemas = append(schemas, schema)
		}
	}
	return schemas
}
