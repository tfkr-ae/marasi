package protoschema

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/bufbuild/protocompile"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
)

// ErrInvalidProtoFiles means .proto files do not compile. Its message
// carries the file, line and column of the error, or the import not found.
var ErrInvalidProtoFiles = errors.New("invalid .proto files")

// CompileProtoFiles compiles .proto files, keyed by the relative path
// imports name them by, into a serialized FileDescriptorSet that carries
// every file they import. The well-known types (google/protobuf/...) are
// available without being supplied. Only the compiled definitions come
// out; the source is not kept.
func CompileProtoFiles(ctx context.Context, files map[string]string) ([]byte, error) {
	if len(files) == 0 {
		return nil, fmt.Errorf("%w: no files", ErrInvalidProtoFiles)
	}
	compiler := protocompile.Compiler{
		Resolver: protocompile.WithStandardImports(&protocompile.SourceResolver{
			Accessor: protocompile.SourceAccessorFromMap(files),
		}),
		SourceInfoMode: protocompile.SourceInfoNone,
	}
	compiled, err := compiler.Compile(ctx, slices.Sorted(maps.Keys(files))...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidProtoFiles, err)
	}
	var set descriptorpb.FileDescriptorSet
	seen := map[string]bool{}
	var add func(file protoreflect.FileDescriptor)
	add = func(file protoreflect.FileDescriptor) {
		if seen[file.Path()] {
			return
		}
		seen[file.Path()] = true
		imports := file.Imports()
		for i := range imports.Len() {
			add(imports.Get(i).FileDescriptor)
		}
		set.File = append(set.File, protodesc.ToFileDescriptorProto(file))
	}
	for _, file := range compiled {
		add(file)
	}
	return proto.MarshalOptions{Deterministic: true}.Marshal(&set)
}
