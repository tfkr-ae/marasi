package domain

import "errors"

// ErrWaypointAlreadyExists means a waypoint already uses the hostname.
var ErrWaypointAlreadyExists = errors.New("waypoint already exists")

// ErrNoWaypointForHostname means no waypoint uses the hostname.
var ErrNoWaypointForHostname = errors.New("hostname has no waypoint configured")

// ErrInvalidWaypoint means a waypoint entry or hosts text failed validation.
var ErrInvalidWaypoint = errors.New("invalid waypoint")

// WaypointRepository defines the interface for managing Waypoints, which are
// hosts-style dial destination mappings stored per project.
type WaypointRepository interface {
	// GetWaypoints retrieves all active configured waypoints from the repository.
	GetWaypoints() ([]*Waypoint, error)

	// GetWaypointText retrieves the project's stored hosts-style waypoints text.
	GetWaypointText() (string, error)

	// SetWaypointText validates and replaces the project's stored hosts-style
	// waypoints text, reporting whether the stored text changed.
	SetWaypointText(text string) (bool, error)

	// CreateWaypoint appends a waypoint without replacing an existing match key.
	CreateWaypoint(hostname string, override string) error

	// UpdateWaypoint changes an existing waypoint in place (splitting it off a
	// multi-host line when needed) and reports whether the override changed.
	UpdateWaypoint(hostname string, override string) (bool, error)

	// DeleteWaypoint removes the waypoint associated with the specified hostname.
	// It returns an error if no waypoint is configured for that hostname.
	DeleteWaypoint(hostname string) error
}

// Waypoint represents one active hosts-style dial override rule.
// Both Hostname and Override may omit ":port"; Hostname preserves the casing
// typed in the project's hosts text.
type Waypoint struct {
	Hostname string // Original host or host:port to match on incoming requests.
	Override string // Alternate host, IP, or host:port to dial instead.
}
