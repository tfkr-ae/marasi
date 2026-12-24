// Package scope is the open project's scope (GLOSSARY Scope): its stored
// rules, default policy and switch, a compiled snapshot the proxy decides
// each request against, and the one write path every change goes through
// (docs/adr/2026-12-08-scope-is-stored-data-not-a-lua-extension.md).
package scope

import (
	"net"
	"net/http"
	"net/url"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"

	"github.com/tfkr-ae/marasi/domain"
)

// Parts are the parts of a URL a scope rule matches. Scheme and Host are
// lower case, Host has no port, Port is the effective port, and Path is the
// URL path, "/" when empty, never the query string.
type Parts struct {
	Scheme string
	Host   string
	Port   string
	Path   string
}

// PartsOfURL gives the parts of u.
func PartsOfURL(u *url.URL) Parts {
	return partsOf(u, "")
}

// PartsOfRequest gives the parts of req as the proxy sees it: its host is
// where the request goes, which inside a tunnel is the tunnel's origin and
// not its Host field (docs/adr/2026-11-19-requests-inside-a-tunnel-go-to-the-tunnels-origin.md).
func PartsOfRequest(req *http.Request) Parts {
	if req == nil || req.URL == nil {
		return Parts{Path: "/"}
	}
	return partsOf(req.URL, req.Host)
}

func partsOf(u *url.URL, fallbackHost string) Parts {
	authority := u.Host
	if authority == "" {
		authority = fallbackHost
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme == "" {
		scheme = "http"
	}
	host, port := authority, ""
	if h, p, err := net.SplitHostPort(authority); err == nil {
		host, port = h, p
	} else {
		host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	}
	if port == "" {
		switch scheme {
		case "https", "wss":
			port = "443"
		default:
			port = "80"
		}
	}
	path := u.Path
	if path == "" && u.Opaque != "" {
		path = u.Opaque
	}
	if path == "" {
		path = "/"
	}
	return Parts{Scheme: scheme, Host: strings.ToLower(host), Port: port, Path: path}
}

// Decision is where a request falls and which rule decided it.
type Decision struct {
	InScope bool
	// Rule is the deciding rule: the lowest id among the matching enabled
	// excludes, otherwise among the matching enabled includes. It is nil
	// when the default policy decided or the switch is off.
	Rule *domain.ScopeRule
}

// pattern is one compiled part pattern. Literal checks run before the
// regexp, so a rule whose literal part cannot match costs a string compare.
type pattern struct {
	any      bool
	complete bool   // the pattern is the literal prefix and nothing else
	prefix   string // every match starts with prefix
	suffix   string // every match ends with suffix
	re       *regexp.Regexp
}

func (p *pattern) match(s string) bool {
	switch {
	case p.any:
		return true
	case p.complete:
		return s == p.prefix
	case !strings.HasPrefix(s, p.prefix) || !strings.HasSuffix(s, p.suffix):
		return false
	}
	return p.re.MatchString(s)
}

// compiledRule is a rule with its patterns compiled, host first because it
// rules out the most.
type compiledRule struct {
	rule                     domain.ScopeRule
	host, path, port, scheme pattern
}

func (r *compiledRule) matches(parts Parts) bool {
	return r.host.match(parts.Host) && r.path.match(parts.Path) && r.port.match(parts.Port) && r.scheme.match(parts.Scheme)
}

// snapshot is the compiled, read-only scope. It is replaced, never changed.
type snapshot struct {
	rules    []domain.ScopeRule // every rule by id, as listed
	settings domain.ScopeSettings
	excludes []compiledRule // enabled excludes by id
	includes []compiledRule // enabled includes by id
}

func compile(rules []domain.ScopeRule, settings domain.ScopeSettings) (*snapshot, error) {
	sorted := slices.Clone(rules)
	slices.SortFunc(sorted, func(a, b domain.ScopeRule) int { return compareID(a.ID, b.ID) })
	snap := &snapshot{rules: sorted, settings: settings}
	for _, rule := range sorted {
		if !rule.Enabled {
			continue
		}
		compiled, err := compileRule(rule)
		if err != nil {
			return nil, err
		}
		if rule.Action == domain.ScopeExclude {
			snap.excludes = append(snap.excludes, compiled)
		} else {
			snap.includes = append(snap.includes, compiled)
		}
	}
	return snap, nil
}

func compareID(a, b int64) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

func (snap *snapshot) decide(parts Parts) Decision {
	if !snap.settings.Enabled {
		return Decision{InScope: true}
	}
	return snap.match(parts)
}

// match is the rules' answer whether or not the switch is on.
func (snap *snapshot) match(parts Parts) Decision {
	for i := range snap.excludes {
		if snap.excludes[i].matches(parts) {
			rule := snap.excludes[i].rule
			return Decision{InScope: false, Rule: &rule}
		}
	}
	for i := range snap.includes {
		if snap.includes[i].matches(parts) {
			rule := snap.includes[i].rule
			return Decision{InScope: true, Rule: &rule}
		}
	}
	return Decision{InScope: snap.settings.Default != domain.ScopeOut}
}

func compileRule(rule domain.ScopeRule) (compiledRule, error) {
	compiled := compiledRule{rule: rule}
	for _, part := range []struct {
		name Part
		src  string
		dst  *pattern
	}{
		{PartHost, rule.Host, &compiled.host},
		{PartPath, rule.Path, &compiled.path},
		{PartPort, rule.Port, &compiled.port},
		{PartScheme, rule.Scheme, &compiled.scheme},
	} {
		p, perr := compilePattern(part.name, part.src)
		if perr != nil {
			return compiledRule{}, &InvalidRuleError{Patterns: []PatternError{*perr}}
		}
		*part.dst = p
	}
	return compiled, nil
}

// compilePattern compiles src to match the whole of a part.
func compilePattern(part Part, src string) (pattern, *PatternError) {
	if src == "" {
		return pattern{any: true}, nil
	}
	tree, err := syntax.Parse(src, syntax.Perl)
	if err != nil {
		return pattern{}, patternError(part, src, err)
	}
	re, err := regexp.Compile(`^(?:` + src + `)$`)
	if err != nil {
		return pattern{}, patternError(part, src, err)
	}
	p := pattern{re: re}
	p.prefix, p.suffix, p.complete = literals(tree.Simplify())
	return p, nil
}

// literals gives the literal text every match of tree starts and ends with,
// and whether tree is that literal alone.
func literals(tree *syntax.Regexp) (prefix, suffix string, complete bool) {
	subs := []*syntax.Regexp{tree}
	if tree.Op == syntax.OpConcat {
		subs = tree.Sub
	}
	subs = slices.DeleteFunc(slices.Clone(subs), func(sub *syntax.Regexp) bool {
		return sub.Op == syntax.OpBeginText || sub.Op == syntax.OpEndText || sub.Op == syntax.OpEmptyMatch
	})
	literal := func(sub *syntax.Regexp) (string, bool) {
		if sub.Op != syntax.OpLiteral || sub.Flags&syntax.FoldCase != 0 {
			return "", false
		}
		return string(sub.Rune), true
	}
	var head []string
	i := 0
	for ; i < len(subs); i++ {
		text, ok := literal(subs[i])
		if !ok {
			break
		}
		head = append(head, text)
	}
	if i == len(subs) {
		whole := strings.Join(head, "")
		return whole, whole, true
	}
	var tail []string
	for j := len(subs) - 1; j > i; j-- {
		text, ok := literal(subs[j])
		if !ok {
			break
		}
		tail = append([]string{text}, tail...)
	}
	return strings.Join(head, ""), strings.Join(tail, ""), false
}

// ParseCheckURL reads input as a scope check does: trimmed, and taken as
// https when it names no scheme
// (docs/adr/2026-10-06-scope-check-prefixes-a-missing-scheme.md).
func ParseCheckURL(input string) (*url.URL, bool) {
	input = strings.TrimSpace(input)
	if input == "" {
		return nil, false
	}
	// head is the scheme or the authority. A "://" further on is part of the
	// path or query.
	head, rest := input, ""
	if i := strings.IndexAny(input, "/?#"); i >= 0 {
		head, rest = input[:i], input[i:]
	}
	// Only an input with no scheme is read as https: one that names a
	// scheme and fails to parse stays unparseable.
	if !strings.HasSuffix(head, ":") || !strings.HasPrefix(rest, "//") {
		if parsed, err := url.Parse(input); err == nil && parsed.Scheme != "" && !endsInPort(head) {
			return parsed, true
		}
		input = "https://" + input
	}
	parsed, err := url.Parse(input)
	if err != nil {
		return nil, false
	}
	return parsed, true
}

// endsInPort reports whether a port follows the first colon of head.
// url.Parse reads the host of "example.com:443" as a scheme, which the port
// tells apart from a real one such as "mailto:a@example.com".
func endsInPort(head string) bool {
	_, port, _ := strings.Cut(head, ":")
	_, err := strconv.ParseUint(port, 10, 16)
	return err == nil
}
