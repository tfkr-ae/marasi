package marasi

import (
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/tfkr-ae/marasi/armory"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/scope"
)

// The limits of one CheckArmoryRunScope. A client checks a run as the tester
// edits it, so an answer in time is worth more than a whole one.
const (
	// armoryScopeRequestLimit is how many requests are worked out.
	armoryScopeRequestLimit = 100_000
	// armoryScopeTimeLimit is how long that may take.
	armoryScopeTimeLimit = time.Second
	// armoryScopeExampleLimit is how many out-of-scope URLs are named.
	armoryScopeExampleLimit = 5
)

// ArmoryScopeGap is why a check of a run's URLs did not cover all of them.
type ArmoryScopeGap string

const (
	// ArmoryScopeRequestLimit means the run makes too many requests to check.
	ArmoryScopeRequestLimit ArmoryScopeGap = "request_limit"
	// ArmoryScopeTimeLimit means the check ran out of time.
	ArmoryScopeTimeLimit ArmoryScopeGap = "time_limit"
	// ArmoryScopeWordlistError means a wordlist could not be read.
	ArmoryScopeWordlistError ArmoryScopeGap = "wordlist_error"
	// ArmoryScopeTemplateError means the template gave no request that could
	// be read, or stopped rendering.
	ArmoryScopeTemplateError ArmoryScopeGap = "template_error"
)

// ArmoryScopeCheck says which URLs an Armory run requests are out of the open
// project's scope. A run is never held back by scope (GLOSSARY Out of scope),
// so this is for a client to warn with before the run starts.
//
// URLs are counted once each and without their query string, which scope
// never matches.
type ArmoryScopeCheck struct {
	// ScopeEnabled is the scope switch. The rest is the rules' own answer
	// even while it is off, as a scope check gives
	// (docs/adr/2026-10-06-scope-check-tests-rules-when-compass-is-disabled.md).
	ScopeEnabled bool
	// Gap is empty when every URL was checked.
	Gap ArmoryScopeGap
	// CheckedURLs and OutOfScopeURLs count the URLs that were checked, and
	// those of them that are out of scope.
	CheckedURLs, OutOfScopeURLs int
	// Examples are the first out-of-scope URLs, in the run's order.
	Examples []ArmoryOutOfScopeURL
}

// ArmoryOutOfScopeURL is a URL out of scope, with the scope rule that decided
// it, or nil when the default policy did.
type ArmoryOutOfScopeURL struct {
	URL  string
	Rule *domain.ScopeRule
}

// errArmoryScopeLimit stops a check at armoryScopeRequestLimit.
var errArmoryScopeLimit = errors.New("armory scope check request limit reached")

// CheckArmoryRunScope works out the URLs run requests, from its template
// snapshot, attack type and wordlists, and checks each against the open
// project's scope. It sends nothing, and run need not be saved. It returns an
// error only when there is no Armory or ctx is done; anything else that keeps
// it from checking every URL is the check's Gap.
func (proxy *Proxy) CheckArmoryRunScope(ctx context.Context, run *domain.ArmoryRun) (ArmoryScopeCheck, error) {
	service, err := proxy.GetArmory()
	if err != nil {
		return ArmoryScopeCheck{}, err
	}
	rules := proxy.Scope
	if rules == nil {
		rules = scope.NewMemory()
	}
	check := ArmoryScopeCheck{ScopeEnabled: rules.State().Settings.Enabled}
	limited, cancel := context.WithTimeout(ctx, armoryScopeTimeLimit)
	defer cancel()

	// Parts are kept as their hash: a payload can be long and there can be
	// armoryScopeRequestLimit of them.
	seen := make(map[[sha256.Size]byte]struct{})
	requests := 0
	err = service.ForEachHead(limited, run, func(head string) error {
		if requests == armoryScopeRequestLimit {
			return errArmoryScopeLimit
		}
		requests++
		request, err := readRawRequest(head, run.UseHTTPS)
		if err != nil {
			// SendArmoryRequest refuses it too, so it is never sent.
			return nil
		}
		parts := scope.PartsOfRequest(request.view)
		key := sha256.Sum256([]byte(parts.Scheme + "\n" + parts.Host + "\n" + parts.Port + "\n" + parts.Path))
		if _, ok := seen[key]; ok {
			return nil
		}
		seen[key] = struct{}{}
		decision := rules.Check(parts)
		if decision.InScope {
			return nil
		}
		check.OutOfScopeURLs++
		if len(check.Examples) < armoryScopeExampleLimit {
			target := *request.view.URL
			target.RawQuery, target.ForceQuery = "", false
			check.Examples = append(check.Examples, ArmoryOutOfScopeURL{URL: target.String(), Rule: decision.Rule})
		}
		return nil
	})
	check.CheckedURLs = len(seen)
	switch {
	case ctx.Err() != nil:
		return ArmoryScopeCheck{}, ctx.Err()
	case errors.Is(err, errArmoryScopeLimit):
		check.Gap = ArmoryScopeRequestLimit
	case errors.Is(err, context.DeadlineExceeded):
		check.Gap = ArmoryScopeTimeLimit
	case errors.Is(err, armory.ErrTemplateFailed):
		check.Gap = ArmoryScopeTemplateError
	case err != nil:
		check.Gap = ArmoryScopeWordlistError
	case len(seen) == 0 && requests > 0:
		check.Gap = ArmoryScopeTemplateError
	}
	return check, nil
}
