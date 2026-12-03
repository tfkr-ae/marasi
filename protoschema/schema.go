// Package protoschema holds a project's protobuf schemas (GLOSSARY) as
// compiled definitions, and finds the message types of the method a pair's
// path names. See
// docs/adr/2026-12-03-protobuf-schemas-decode-by-name-per-project.md.
package protoschema

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	// The well-known types register their files, so a descriptor set that
	// imports them without carrying them still resolves.
	_ "google.golang.org/protobuf/types/known/anypb"
	_ "google.golang.org/protobuf/types/known/apipb"
	_ "google.golang.org/protobuf/types/known/durationpb"
	_ "google.golang.org/protobuf/types/known/emptypb"
	_ "google.golang.org/protobuf/types/known/fieldmaskpb"
	_ "google.golang.org/protobuf/types/known/sourcecontextpb"
	_ "google.golang.org/protobuf/types/known/structpb"
	_ "google.golang.org/protobuf/types/known/timestamppb"
	_ "google.golang.org/protobuf/types/known/typepb"
	_ "google.golang.org/protobuf/types/known/wrapperspb"
)

// SourceKind is how a schema was added.
type SourceKind string

const (
	// SourceProto is a schema compiled from .proto files.
	SourceProto SourceKind = "proto"
	// SourceDescriptorSet is a schema read from a descriptor set.
	SourceDescriptorSet SourceKind = "descriptor-set"
	// SourceReflection is a schema fetched from an origin's reflection
	// service.
	SourceReflection SourceKind = "reflection"
)

// ErrInvalidDescriptorSet means the bytes are not a descriptor set whose
// files resolve.
var ErrInvalidDescriptorSet = errors.New("invalid descriptor set")

// wellKnownPrefix is the path of the well-known types' files, which a
// descriptor set may import without carrying.
const wellKnownPrefix = "google/protobuf/"

// Schema is one compiled protobuf schema.
type Schema struct {
	Name string
	Kind SourceKind
	// Origin is the origin a reflection schema was fetched from, "" for
	// the other kinds.
	Origin  string
	AddedAt time.Time
	// DescriptorSet is the compiled definitions, a serialized
	// FileDescriptorSet that carries every file it imports.
	DescriptorSet []byte

	files *protoregistry.Files
	types *dynamicpb.Types
}

// Method is an RPC method of a schema.
type Method struct {
	// Path is the request path that names it, /package.Service/Method.
	Path            string
	Name            string
	Input           protoreflect.MessageDescriptor
	Output          protoreflect.MessageDescriptor
	ClientStreaming bool
	ServerStreaming bool
}

// Service is a service of a schema and its methods, in declaration order.
type Service struct {
	Name    string
	Methods []Method
}

// Compile reads descriptorSet into a schema. Files it imports from
// google/protobuf/ without carrying them are taken from the well-known
// types and added to the stored definitions, so they stand alone.
func Compile(name string, kind SourceKind, origin string, descriptorSet []byte, addedAt time.Time) (*Schema, error) {
	var set descriptorpb.FileDescriptorSet
	if err := proto.Unmarshal(descriptorSet, &set); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidDescriptorSet, err)
	}
	if len(set.GetFile()) == 0 {
		return nil, fmt.Errorf("%w: it holds no files", ErrInvalidDescriptorSet)
	}
	own := make(map[string]bool, len(set.GetFile()))
	for _, file := range set.GetFile() {
		own[file.GetName()] = true
	}
	for i := 0; i < len(set.File); i++ {
		for _, dependency := range set.File[i].GetDependency() {
			if own[dependency] || !strings.HasPrefix(dependency, wellKnownPrefix) {
				continue
			}
			known, err := protoregistry.GlobalFiles.FindFileByPath(dependency)
			if err != nil {
				continue
			}
			own[dependency] = true
			set.File = append(set.File, protodesc.ToFileDescriptorProto(known))
		}
	}
	files, err := protodesc.NewFiles(&set)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidDescriptorSet, err)
	}
	stored, err := proto.MarshalOptions{Deterministic: true}.Marshal(&set)
	if err != nil {
		return nil, fmt.Errorf("encoding descriptor set: %w", err)
	}
	return &Schema{
		Name: name, Kind: kind, Origin: origin, AddedAt: addedAt, DescriptorSet: stored,
		files: files, types: dynamicpb.NewTypes(files),
	}, nil
}

// Services is the schema's services, sorted by full name, each with its
// methods in declaration order.
func (s *Schema) Services() []Service {
	var services []Service
	s.files.RangeFiles(func(file protoreflect.FileDescriptor) bool {
		for i := range file.Services().Len() {
			sd := file.Services().Get(i)
			service := Service{Name: string(sd.FullName())}
			for j := range sd.Methods().Len() {
				md := sd.Methods().Get(j)
				service.Methods = append(service.Methods, Method{
					Path: "/" + string(sd.FullName()) + "/" + string(md.Name()), Name: string(md.Name()),
					Input: md.Input(), Output: md.Output(),
					ClientStreaming: md.IsStreamingClient(), ServerStreaming: md.IsStreamingServer(),
				})
			}
			services = append(services, service)
		}
		return true
	})
	slices.SortFunc(services, func(a, b Service) int { return strings.Compare(a.Name, b.Name) })
	return services
}

// Methods is every method of the schema, by service and then declaration.
func (s *Schema) Methods() []Method {
	var methods []Method
	for _, service := range s.Services() {
		methods = append(methods, service.Methods...)
	}
	return methods
}

// Messages is the full name of every message type the schema defines,
// nested ones included, sorted. Map entry types and the well-known types
// are left out.
func (s *Schema) Messages() []string {
	var names []string
	var add func(messages protoreflect.MessageDescriptors)
	add = func(messages protoreflect.MessageDescriptors) {
		for i := range messages.Len() {
			md := messages.Get(i)
			if !md.IsMapEntry() {
				names = append(names, string(md.FullName()))
			}
			add(md.Messages())
		}
	}
	s.files.RangeFiles(func(file protoreflect.FileDescriptor) bool {
		if !strings.HasPrefix(file.Path(), wellKnownPrefix) {
			add(file.Messages())
		}
		return true
	})
	slices.Sort(names)
	return names
}

// Types resolves the schema's extensions.
func (s *Schema) Types() *dynamicpb.Types {
	return s.types
}

// ClashError refuses a schema that defines methods another schema already
// defines.
type ClashError struct {
	// Schema is the other schema.
	Schema string
	// Methods are the paths both define, sorted.
	Methods []string
}

func (e *ClashError) Error() string {
	return fmt.Sprintf("schema %q already defines %s", e.Schema, strings.Join(e.Methods, ", "))
}
