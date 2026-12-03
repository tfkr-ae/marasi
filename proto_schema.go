package marasi

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/protoschema"
	"github.com/tfkr-ae/marasi/stream"
)

// ErrProtoSchemaRepoNotFound means no project is open to hold protobuf
// schemas.
var ErrProtoSchemaRepoNotFound = errors.New("protobuf schema repository not found")

// ProtoSchemaChange is how adding or removing a schema changed the set.
type ProtoSchemaChange string

const (
	ProtoSchemaAdded    ProtoSchemaChange = "added"
	ProtoSchemaReplaced ProtoSchemaChange = "replaced"
	ProtoSchemaRemoved  ProtoSchemaChange = "removed"
)

// protoSchemas is the open project's protobuf schemas, indexed by the
// method each request path names. Reads load the index without a lock, so
// a stream message read always sees the current schemas; changes are
// serialized by mu and replace the index whole.
type protoSchemas struct {
	mu    sync.Mutex
	index atomic.Pointer[protoschema.Index]
}

var _ stream.Schemas = (*protoSchemas)(nil)

// MessageType is the message type of direction of the method path names,
// from the current index.
func (s *protoSchemas) MessageType(path, direction string) (protoreflect.MessageDescriptor, *dynamicpb.Types, bool) {
	return s.index.Load().MessageType(path, direction)
}

// ProtoSchemas is the open project's protobuf schemas, which match a
// stream message through its pair's path (stream.TextSubject.Schemas).
func (proxy *Proxy) ProtoSchemas() stream.Schemas {
	return &proxy.protoSchemas
}

// ProtoSchemaIndex is the open project's protobuf schemas as they are now.
func (proxy *Proxy) ProtoSchemaIndex() *protoschema.Index {
	return proxy.protoSchemas.index.Load()
}

// loadProtoSchemas indexes the schemas stored in repo, or none when repo
// holds no schemas. A stored schema that no longer compiles is skipped
// with a log, so one bad row does not hide the rest.
func (proxy *Proxy) loadProtoSchemas(repo domain.ProtoSchemaRepository) {
	proxy.protoSchemas.mu.Lock()
	defer proxy.protoSchemas.mu.Unlock()
	var schemas []*protoschema.Schema
	if repo != nil {
		stored, err := repo.ListProtoSchemas()
		if err != nil {
			proxy.Logger.Error("loading protobuf schemas", "error", err)
		}
		for _, row := range stored {
			schema, err := protoschema.Compile(row.Name, protoschema.SourceKind(row.Kind), row.Origin, row.DescriptorSet, row.AddedAt)
			if err != nil {
				proxy.Logger.Error("loading protobuf schema", "name", row.Name, "error", err)
				continue
			}
			schemas = append(schemas, schema)
		}
	}
	proxy.protoSchemas.index.Store(protoschema.NewIndex(schemas))
}

// AddProtoSchema compiles descriptorSet into the schema name and stores it
// in the open project, replacing the schema of that name. A schema that
// defines a method another schema defines is refused with a
// *protoschema.ClashError.
func (proxy *Proxy) AddProtoSchema(name string, kind protoschema.SourceKind, origin string, descriptorSet []byte) (*protoschema.Schema, ProtoSchemaChange, error) {
	if proxy.ProtoSchemaRepo == nil {
		return nil, "", ErrProtoSchemaRepoNotFound
	}
	schema, err := protoschema.Compile(name, kind, origin, descriptorSet, time.Now().UTC())
	if err != nil {
		return nil, "", err
	}
	proxy.protoSchemas.mu.Lock()
	defer proxy.protoSchemas.mu.Unlock()
	index := proxy.protoSchemas.index.Load()
	if err := index.Clash(schema); err != nil {
		return nil, "", err
	}
	change := ProtoSchemaAdded
	if _, ok := index.Schema(name); ok {
		change = ProtoSchemaReplaced
	}
	err = proxy.ProtoSchemaRepo.PutProtoSchema(domain.ProtoSchema{
		Name: name, Kind: string(kind), Origin: origin, DescriptorSet: schema.DescriptorSet, AddedAt: schema.AddedAt,
	})
	if err != nil {
		return nil, "", fmt.Errorf("adding protobuf schema: %w", err)
	}
	proxy.protoSchemas.index.Store(index.With(schema))
	return schema, change, nil
}

// RemoveProtoSchema removes the schema named name from the open project,
// or fails with domain.ErrProtoSchemaNotFound.
func (proxy *Proxy) RemoveProtoSchema(name string) error {
	if proxy.ProtoSchemaRepo == nil {
		return ErrProtoSchemaRepoNotFound
	}
	proxy.protoSchemas.mu.Lock()
	defer proxy.protoSchemas.mu.Unlock()
	if err := proxy.ProtoSchemaRepo.DeleteProtoSchema(name); err != nil {
		return err
	}
	proxy.protoSchemas.index.Store(proxy.protoSchemas.index.Load().Without(name))
	return nil
}
