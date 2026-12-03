package db

import (
	"fmt"
	"time"

	"github.com/tfkr-ae/marasi/domain"
)

var _ domain.ProtoSchemaRepository = (*Repository)(nil)

// dbProtoSchema is a protobuf schema as stored.
type dbProtoSchema struct {
	Name          string                   `db:"name"`
	Kind          domain.ProtoSchemaSource `db:"kind"`
	Origin        string                   `db:"origin"`
	DescriptorSet []byte                   `db:"descriptor_set"`
	AddedAt       time.Time                `db:"added_at"`
}

// ListProtoSchemas is every protobuf schema, sorted by name.
func (repo *Repository) ListProtoSchemas() ([]domain.ProtoSchema, error) {
	var rows []dbProtoSchema
	if err := repo.reader.Select(&rows, `SELECT name, kind, origin, descriptor_set, added_at FROM proto_schema ORDER BY name`); err != nil {
		return nil, fmt.Errorf("listing protobuf schemas: %w", err)
	}
	schemas := make([]domain.ProtoSchema, len(rows))
	for i, row := range rows {
		schemas[i] = domain.ProtoSchema(row)
	}
	return schemas, nil
}

// PutProtoSchema stores schema, replacing the one of its name.
func (repo *Repository) PutProtoSchema(schema domain.ProtoSchema) error {
	_, err := repo.writer.Exec(`INSERT INTO proto_schema (name, kind, origin, descriptor_set, added_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET kind = excluded.kind, origin = excluded.origin,
			descriptor_set = excluded.descriptor_set, added_at = excluded.added_at`,
		schema.Name, schema.Kind, schema.Origin, schema.DescriptorSet, schema.AddedAt.UTC())
	if err != nil {
		return fmt.Errorf("storing protobuf schema %s: %w", schema.Name, err)
	}
	return nil
}

// DeleteProtoSchema removes the protobuf schema named name.
func (repo *Repository) DeleteProtoSchema(name string) error {
	result, err := repo.writer.Exec(`DELETE FROM proto_schema WHERE name = ?`, name)
	if err != nil {
		return fmt.Errorf("deleting protobuf schema %s: %w", name, err)
	}
	if n, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("checking protobuf schema deletion %s: %w", name, err)
	} else if n == 0 {
		return domain.ErrProtoSchemaNotFound
	}
	return nil
}
