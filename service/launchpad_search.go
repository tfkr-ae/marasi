package service

import (
	"context"

	"github.com/tfkr-ae/marasi/domain"
)

// searchLaunchpads runs a traffic query over every launchpad's entries in one
// query and returns the matching request ids per launchpad id, in each
// launchpad's entry order. Launchpads without a match are absent. An invalid
// query returns a *domain.QueryError positioned in query as the researcher
// typed it.
func searchLaunchpads(ctx context.Context, launchpads domain.LaunchpadRepository, query string) (launchpadMatches, error) {
	found, err := launchpads.SearchLaunchpadEntriesContext(ctx, query)
	if err != nil {
		return nil, err
	}
	matches := make(launchpadMatches, len(found))
	for launchpadID, ids := range found {
		matches[launchpadID.String()] = ids
	}
	return matches, nil
}
