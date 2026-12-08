package scope

import (
	"errors"
	"fmt"
	"regexp/syntax"
	"strings"

	"github.com/tfkr-ae/marasi/domain"
)

// Part names a URL part a rule has a pattern for, as errors name it.
type Part string

// The URL parts a rule has a pattern for.
const (
	PartScheme Part = "scheme"
	PartHost   Part = "host"
	PartPort   Part = "port"
	PartPath   Part = "path"
)

var (
	// ErrInvalidRule means a rule was refused: a pattern does not compile
	// or the action is unknown. It is wrapped by *InvalidRuleError.
	ErrInvalidRule = errors.New("invalid scope rule")
	// ErrOwnerForbids means the rule's owner does not allow the change.
	ErrOwnerForbids = errors.New("the rule's owner forbids this change")
)

// PatternError is a pattern that does not compile.
type PatternError struct {
	// Part is the URL part the pattern is for.
	Part Part
	// Message is Go's message.
	Message string
	// Position is the byte offset in the pattern of the fragment Go
	// names, or -1 when it names none.
	Position int
}

// InvalidRuleError is a refused rule and why.
type InvalidRuleError struct {
	// Action is set when the action is unknown.
	Action   string
	Patterns []PatternError
}

func (e *InvalidRuleError) Error() string {
	var reasons []string
	if e.Action != "" {
		reasons = append(reasons, fmt.Sprintf("unknown action %q: use include or exclude", e.Action))
	}
	for _, p := range e.Patterns {
		reasons = append(reasons, fmt.Sprintf("%s pattern: %s", p.Part, p.Message))
	}
	return "invalid scope rule: " + strings.Join(reasons, "; ")
}

func (e *InvalidRuleError) Unwrap() error { return ErrInvalidRule }

func patternError(part Part, src string, err error) *PatternError {
	position := -1
	var syntaxErr *syntax.Error
	if errors.As(err, &syntaxErr) && syntaxErr.Expr != "" {
		position = strings.Index(src, syntaxErr.Expr)
	}
	return &PatternError{Part: part, Message: err.Error(), Position: position}
}

// ValidatePatterns returns each of rule's patterns that does not compile, in
// the order scheme, host, port, path. It ignores the action.
func ValidatePatterns(rule domain.ScopeRule) []PatternError {
	var errs []PatternError
	for _, part := range []struct {
		name Part
		src  string
	}{
		{PartScheme, rule.Scheme}, {PartHost, rule.Host}, {PartPort, rule.Port}, {PartPath, rule.Path},
	} {
		if _, err := compilePattern(part.name, part.src); err != nil {
			errs = append(errs, *err)
		}
	}
	return errs
}

// Validate refuses a rule that could not be stored: an unknown action or a
// pattern that does not compile.
func Validate(rule domain.ScopeRule) error {
	refusal := &InvalidRuleError{Patterns: ValidatePatterns(rule)}
	if rule.Action != domain.ScopeInclude && rule.Action != domain.ScopeExclude {
		refusal.Action = string(rule.Action)
		if refusal.Action == "" {
			refusal.Action = "(none)"
		}
	}
	if refusal.Action != "" || len(refusal.Patterns) > 0 {
		return refusal
	}
	return nil
}

// Matches reports whether rule, enabled or not, matches parts. A rule
// whose patterns do not compile matches nothing.
func Matches(rule domain.ScopeRule, parts Parts) bool {
	compiled, err := compileRule(rule)
	return err == nil && compiled.matches(parts)
}
