package domain

import (
	"context"
	"errors"

	"github.com/google/uuid"
)

// ErrLaunchpadNotFound means no launchpad has the requested id.
var ErrLaunchpadNotFound = errors.New("launchpad not found")

// ErrLaunchpadAlreadyLinked means the request is already a member of the launchpad.
var ErrLaunchpadAlreadyLinked = errors.New("request already linked to launchpad")

// ErrLaunchpadNotLinked means the request is not a member of the launchpad.
var ErrLaunchpadNotLinked = errors.New("request not linked to launchpad")

// ErrInvalidPlacement means a move names an entry to place the moved entries
// before that is not an entry of the target launchpad, or is itself moved.
var ErrInvalidPlacement = errors.New("invalid placement")

// LaunchpadRepository defines the interface for managing Launchpads, which are collections of saved requests.
// It provides methods for creating, retrieving, updating, and deleting launchpads,
// as well as managing the requests associated with them.
type LaunchpadRepository interface {
	// GetLaunchpads retrieves all launchpads configured in the application,
	// each with its entry count, newest entry's status code, and distinct hosts.
	// It returns a slice of Launchpad pointers.
	GetLaunchpads() ([]*Launchpad, error)
	// GetLaunchpad returns the launchpad identified by id, with its entry
	// count, newest entry's status code, and distinct hosts.
	// It returns ErrLaunchpadNotFound if the launchpad does not exist.
	GetLaunchpad(id uuid.UUID) (*Launchpad, error)

	// CreateLaunchpad creates a new launchpad with the given name and description.
	// It returns the UUID of the newly created launchpad.
	CreateLaunchpad(name string, description string) (uuid.UUID, error)

	// UpdateLaunchpad updates the name and description of an existing launchpad identified by its UUID.
	// It returns an error if the launchpad does not exist.
	UpdateLaunchpad(launchpadID uuid.UUID, name, description *string) error

	// DeleteLaunchpad removes a launchpad identified by its UUID.
	// It returns an error if the launchpad does not exist. It does not
	// check for pending launches; Proxy.DeleteLaunchpad does (docs/adr/2026-10-18-a-pending-launchs-pair-stays-in-its-launchpad.md).
	DeleteLaunchpad(launchpadID uuid.UUID) error

	// GetLaunchpadRequests retrieves traffic summaries for requests linked
	// to a launchpad, each with its EntryName, that match a traffic query and are not hidden by a
	// content-type exclusion, in the AIP-132 orderBy order (see
	// TrafficQuery.OrderBy). An empty orderBy lists them in entry order. An
	// empty query matches every linked request. complete reports, for each
	// background job the answer depends on, whether it had finished, as
	// TrafficPage.Complete does. An invalid query, exclusion or orderBy
	// returns a *QueryError.
	GetLaunchpadRequests(id uuid.UUID, query string, exclusion []string, orderBy string) (items []*RequestResponseSummary, complete map[JobName]bool, err error)

	// GetLaunchpadRequestsContext is GetLaunchpadRequests for a read that
	// stops when ctx ends.
	GetLaunchpadRequestsContext(ctx context.Context, id uuid.UUID, query string, exclusion []string, orderBy string) (items []*RequestResponseSummary, complete map[JobName]bool, err error)

	// SearchLaunchpadEntries runs query over every launchpad's entries in one
	// read and returns the matching pair ids per launchpad id, in each
	// launchpad's entry order. Launchpads without a match are absent, and a
	// pair linked to several launchpads appears under each. An empty query
	// matches every entry. An invalid query returns a *QueryError positioned
	// in query as typed.
	SearchLaunchpadEntries(query string) (map[uuid.UUID][]uuid.UUID, error)

	// SearchLaunchpadEntriesContext is SearchLaunchpadEntries for a read that
	// stops when ctx ends.
	SearchLaunchpadEntriesContext(ctx context.Context, query string) (map[uuid.UUID][]uuid.UUID, error)

	// LinkRequestToLaunchpad makes a request the launchpad's last entry.
	// The entry's name starts as the pair's path with its query.
	// It returns ErrLaunchpadAlreadyLinked, and leaves the entry in its
	// place, if the request is already an entry, and an error if either the
	// request or the launchpad does not exist.
	LinkRequestToLaunchpad(requestID uuid.UUID, launchpadID uuid.UUID) error

	// UnlinkRequestFromLaunchpad removes a request from a launchpad. It
	// returns ErrLaunchpadNotLinked if the request is not linked to it.
	// It does not check for pending launches;
	// Proxy.UnlinkRequestFromLaunchpad does (docs/adr/2026-10-18-a-pending-launchs-pair-stays-in-its-launchpad.md).
	UnlinkRequestFromLaunchpad(requestID uuid.UUID, launchpadID uuid.UUID) error

	// RenameLaunchpadEntry sets the name of the pair's entry in one
	// launchpad and leaves its name in any other launchpad alone. An empty
	// name clears it. It returns ErrLaunchpadNotLinked if the pair is not an
	// entry of the launchpad, or the launchpad does not exist.
	RenameLaunchpadEntry(launchpadID, requestID uuid.UUID, name string) error

	// MoveLaunchpadEntries moves entries in one transaction (docs/adr/2026-10-18-launchpad-entry-order-is-a-fractional-key-on-the-link.md) and
	// returns the moved pair ids, deduplicated, in their new entry order.
	// Only the moved entries change place, and they keep their names. Moved to another launchpad, the
	// pairs leave the source; a move never copies. It refuses the whole
	// move, and changes nothing, with ErrLaunchpadNotFound if the source or
	// the target launchpad does not exist, ErrLaunchpadNotLinked if a pair
	// is not an entry of the source, ErrLaunchpadAlreadyLinked if another
	// target already holds a pair, and ErrInvalidPlacement if BeforeID is
	// not an entry of the target or is one of the moved pairs. It leaves
	// the pairs' metadata, launchpad_id included, unchanged (docs/adr/2026-10-18-a-pending-launchs-pair-stays-in-its-launchpad.md). It
	// does not check for pending launches; Proxy.MoveLaunchpadEntries does.
	MoveLaunchpadEntries(move LaunchpadMove) ([]uuid.UUID, error)
}

// LaunchpadMove moves entries of a source launchpad to a place in a target
// launchpad, which may be the source. The moved entries keep their entry
// order relative to each other, whatever the order of RequestIDs; a
// repeated id counts once.
type LaunchpadMove struct {
	SourceID   uuid.UUID   // Launchpad the entries are in.
	TargetID   uuid.UUID   // Launchpad the entries move to; may equal SourceID.
	RequestIDs []uuid.UUID // Pair ids of the entries to move.
	// BeforeID is the entry of the target to place the moved entries
	// before. uuid.Nil places them after the target's last entry.
	BeforeID uuid.UUID
}

// Launchpad represents a collection of saved requests, allowing users to group and organize them.
type Launchpad struct {
	ID          uuid.UUID // Unique identifier for the launchpad.
	Name        string    // The name of the launchpad.
	Description string    // A brief description of the launchpad's purpose.

	// EntryCount is the number of request/response pairs linked to the launchpad.
	EntryCount int
	// LastStatusCode is the response status code of the newest entry by
	// capture, whatever its place in entry order. It is nil when the launchpad
	// has no entries or its newest entry has no response (in flight,
	// cancelled, or failed before any answer). A launch that cannot reach its
	// origin gets the proxy's own 502, so its status is 502.
	LastStatusCode *int
	// Hosts holds the distinct lowercased non-empty request hosts across the
	// launchpad's linked pairs, ordered by entry count descending, tie-broken
	// by newest entry by capture descending, then alphabetically. Empty
	// launchpads (or launchpads whose entries have empty hosts) have an empty
	// slice.
	Hosts []string
}
