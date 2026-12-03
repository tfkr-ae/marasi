package domain

import (
	"errors"
	"time"
)

// ErrProtoSchemaNotFound means no protobuf schema has the name asked for.
var ErrProtoSchemaNotFound = errors.New("protobuf schema not found")

// ProtoSchemaSource is how a protobuf schema was added.
type ProtoSchemaSource string

const (
	// ProtoSchemaFromProto is a schema compiled from .proto files.
	ProtoSchemaFromProto ProtoSchemaSource = "proto"
	// ProtoSchemaFromDescriptorSet is a schema read from a descriptor set.
	ProtoSchemaFromDescriptorSet ProtoSchemaSource = "descriptor-set"
	// ProtoSchemaFromReflection is a schema fetched from an origin's
	// reflection service.
	ProtoSchemaFromReflection ProtoSchemaSource = "reflection"
)

// ProtoSchema is a stored protobuf schema (GLOSSARY): its compiled
// definitions and where they came from. The .proto source is not kept
// (docs/adr/2026-12-03-protobuf-schemas-decode-by-name-per-project.md).
type ProtoSchema struct {
	Name string
	// Kind is how it was added.
	Kind ProtoSchemaSource
	// Origin is the origin a reflection fetch read it from, "" otherwise.
	Origin string
	// DescriptorSet is the compiled definitions, a serialized
	// google.protobuf.FileDescriptorSet that carries every file it imports.
	DescriptorSet []byte
	AddedAt       time.Time
}

// ProtoSchemaRepository stores the open project's protobuf schemas.
type ProtoSchemaRepository interface {
	// ListProtoSchemas is every schema, sorted by name.
	ListProtoSchemas() ([]ProtoSchema, error)
	// PutProtoSchema stores schema, replacing the one of its name.
	PutProtoSchema(schema ProtoSchema) error
	// DeleteProtoSchema removes the schema named name, or fails with
	// ErrProtoSchemaNotFound.
	DeleteProtoSchema(name string) error
}
