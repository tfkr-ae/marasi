package domain

import (
	"context"

	"github.com/google/uuid"
)

// ProjectRepository provides access to project-level identity and snapshot
// operations on an open project database.
type ProjectRepository interface {
	// GetProjectID returns the project's persistent UUIDv7 identifier.
	GetProjectID() (uuid.UUID, error)
	// SnapshotTo writes a single-transaction consistent copy of the open
	// project database to destination using VACUUM INTO. destination must not
	// already exist.
	SnapshotTo(ctx context.Context, destination string) error
}
