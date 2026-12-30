package domain

import (
	"fmt"
	"slices"
	"strings"
)

// TrafficSource is where a pair was sent from (GLOSSARY Source). It comes
// from how the pair was sent and never changes: linking a captured pair to a
// launchpad does not make it SourceLaunchpad, and a pair stays SourceArmory
// after its run is deleted.
type TrafficSource string

const (
	// SourceCaptured is ordinary captured traffic. A source exclusion cannot
	// name it.
	SourceCaptured TrafficSource = ""
	// SourceArmory is a pair an Armory run sent.
	SourceArmory TrafficSource = "armory"
	// SourceLaunchpad is a pair a launch sent.
	SourceLaunchpad TrafficSource = "launchpad"
)

// TrafficSources are the sources a source exclusion can name, sorted.
var TrafficSources = []TrafficSource{SourceArmory, SourceLaunchpad}

// NormalizeSourceExclusion checks each value of a source exclusion and
// returns the sources it names, sorted and without repeats. A value that is
// not one of TrafficSources returns a *QueryError naming it. A nil or empty
// exclusion returns nil.
func NormalizeSourceExclusion(values []string) ([]TrafficSource, error) {
	var sources []TrafficSource
	for _, value := range values {
		source := TrafficSource(value)
		if !slices.Contains(TrafficSources, source) {
			names := make([]string, len(TrafficSources))
			for i, known := range TrafficSources {
				names[i] = string(known)
			}
			return nil, &QueryError{Message: fmt.Sprintf("invalid source exclusion %q: want %s", value, strings.Join(names, " or "))}
		}
		sources = append(sources, source)
	}
	slices.Sort(sources)
	return slices.Compact(sources), nil
}
