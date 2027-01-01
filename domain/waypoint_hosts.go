package domain

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

const (
	// RFC 1035 hostname length bounds.
	maxWaypointHostLength  = 253
	maxWaypointLabelLength = 63
)

// WaypointLineError describes one validation error on a 1-based line of
// hosts-style waypoint text.
type WaypointLineError struct {
	Line    int    `json:"line"`
	Message string `json:"message"`
}

// WaypointValidationError aggregates one or more line-numbered validation
// errors from parsing or compiling hosts-style waypoint text.
type WaypointValidationError struct {
	Errors []WaypointLineError
}

func (e *WaypointValidationError) Error() string {
	if e == nil || len(e.Errors) == 0 {
		return ErrInvalidWaypoint.Error()
	}
	parts := make([]string, len(e.Errors))
	for i, item := range e.Errors {
		if item.Line > 0 {
			parts[i] = fmt.Sprintf("line %d: %s", item.Line, item.Message)
		} else {
			parts[i] = item.Message
		}
	}
	return strings.Join(parts, "; ")
}

func (e *WaypointValidationError) Unwrap() error {
	return ErrInvalidWaypoint
}

// WaypointEndpoint is a parsed host or host:port token from hosts-style
// waypoint text.
type WaypointEndpoint struct {
	// Raw is the token as typed.
	Raw string
	// Host is the canonical lowercase hostname or normalized IP literal (no brackets).
	Host string
	// Port is the optional decimal port string ("1".."65535"), or "" when omitted.
	Port string
}

// Key returns the canonical case-insensitive match key for e: "host" without a
// port, or net.JoinHostPort(host, port) with a port.
func (e WaypointEndpoint) Key() string {
	if e.Port == "" {
		return e.Host
	}
	return net.JoinHostPort(e.Host, e.Port)
}

// formatHostMaybePort formats host with port (using brackets for IPv6 when
// port is non-empty). When port is empty, bare host is returned.
func formatHostMaybePort(host, port string) string {
	if port == "" {
		return host
	}
	return net.JoinHostPort(host, port)
}

// NormalizeWaypointText converts CRLF and bare CR line endings to LF.
func NormalizeWaypointText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	return strings.ReplaceAll(text, "\r", "\n")
}

// ValidateWaypointEndpoint validates raw as a waypoint endpoint for field
// ("hostname" or "override"), returning a single-line *WaypointValidationError
// on failure so all single-entry surfaces format errors identically.
func ValidateWaypointEndpoint(field, raw string) (WaypointEndpoint, error) {
	ep, err := ParseWaypointEndpoint(raw)
	if err != nil {
		return WaypointEndpoint{}, &WaypointValidationError{Errors: []WaypointLineError{{
			Line:    1,
			Message: fmt.Sprintf("invalid %s %q: %s", field, raw, err.Error()),
		}}}
	}
	return ep, nil
}

// ParseWaypointEndpoint parses and validates one host or host:port token.
// It accepts hostnames, IPv4 addresses, bare IPv6 addresses without a port,
// and bracketed [ipv6]:port (or [ipv6]) forms. Schemes, paths, wildcards,
// whitespace, and ports outside 1..65535 are rejected.
func ParseWaypointEndpoint(raw string) (WaypointEndpoint, error) {
	if raw == "" {
		return WaypointEndpoint{}, errors.New("empty host")
	}
	if strings.Contains(raw, "://") {
		return WaypointEndpoint{}, fmt.Errorf("scheme is not allowed in %q", raw)
	}
	if strings.ContainsAny(raw, "/\\?#@*") {
		return WaypointEndpoint{}, fmt.Errorf("invalid characters in %q", raw)
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] <= 0x20 || raw[i] == 0x7f {
			return WaypointEndpoint{}, fmt.Errorf("invalid characters in %q", raw)
		}
	}

	// Bracketed IPv6 literal, with optional :port.
	if strings.HasPrefix(raw, "[") {
		closeIdx := strings.IndexByte(raw, ']')
		if closeIdx < 0 {
			return WaypointEndpoint{}, fmt.Errorf("unclosed IPv6 bracket in %q", raw)
		}
		inner := raw[1:closeIdx]
		addr, err := netip.ParseAddr(inner)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return WaypointEndpoint{}, fmt.Errorf("invalid IPv6 address in %q", raw)
		}
		rest := raw[closeIdx+1:]
		if rest == "" {
			return WaypointEndpoint{Raw: raw, Host: addr.String()}, nil
		}
		if !strings.HasPrefix(rest, ":") {
			return WaypointEndpoint{}, fmt.Errorf("unexpected trailing text in %q", raw)
		}
		port, err := parseWaypointPort(rest[1:])
		if err != nil {
			return WaypointEndpoint{}, fmt.Errorf("parsing port in %q: %w", raw, err)
		}
		return WaypointEndpoint{Raw: raw, Host: addr.String(), Port: port}, nil
	}

	if strings.ContainsAny(raw, "[]") {
		return WaypointEndpoint{}, fmt.Errorf("invalid brackets in %q", raw)
	}

	colonCount := strings.Count(raw, ":")
	switch {
	case colonCount > 1:
		// Bare IPv6 address (no port allowed without brackets).
		addr, err := netip.ParseAddr(raw)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return WaypointEndpoint{}, fmt.Errorf("invalid IPv6 address %q", raw)
		}
		return WaypointEndpoint{Raw: raw, Host: addr.String()}, nil

	case colonCount == 1:
		hostPart, portPart, _ := strings.Cut(raw, ":")
		canonicalHost, err := parseWaypointHost(hostPart)
		if err != nil {
			return WaypointEndpoint{}, fmt.Errorf("parsing host in %q: %w", raw, err)
		}
		port, err := parseWaypointPort(portPart)
		if err != nil {
			return WaypointEndpoint{}, fmt.Errorf("parsing port in %q: %w", raw, err)
		}
		return WaypointEndpoint{Raw: raw, Host: canonicalHost, Port: port}, nil

	default:
		canonicalHost, err := parseWaypointHost(raw)
		if err != nil {
			return WaypointEndpoint{}, fmt.Errorf("parsing host %q: %w", raw, err)
		}
		return WaypointEndpoint{Raw: raw, Host: canonicalHost}, nil
	}
}

func parseWaypointPort(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("port is empty")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return "", errors.New("port must be a number from 1 to 65535")
		}
	}
	port, err := strconv.Atoi(raw)
	if err != nil || port < 1 || port > 65535 {
		return "", errors.New("port must be between 1 and 65535")
	}
	return strconv.Itoa(port), nil
}

func parseWaypointHost(raw string) (string, error) {
	if raw == "" {
		return "", errors.New("host is empty")
	}
	if addr, err := netip.ParseAddr(raw); err == nil {
		if addr.Is4() {
			return addr.String(), nil
		}
		return "", errors.New("invalid IPv4 address")
	}
	// Reject malformed numeric-only addresses like "127.0.0.999" or "999".
	allDigitsAndDots := true
	for i := 0; i < len(raw); i++ {
		if (raw[i] < '0' || raw[i] > '9') && raw[i] != '.' {
			allDigitsAndDots = false
			break
		}
	}
	if allDigitsAndDots {
		return "", errors.New("invalid IPv4 address")
	}
	if len(raw) > maxWaypointHostLength {
		return "", fmt.Errorf("hostname exceeds %d characters", maxWaypointHostLength)
	}
	labels := strings.Split(raw, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > maxWaypointLabelLength {
			return "", errors.New("invalid hostname label")
		}
		if !isASCIIAlnum(label[0]) || !isASCIIAlnum(label[len(label)-1]) {
			return "", errors.New("hostname labels must start and end with a letter or digit")
		}
		for i := 1; i < len(label)-1; i++ {
			c := label[i]
			if !isASCIIAlnum(c) && c != '-' && c != '_' {
				return "", errors.New("hostname contains invalid character")
			}
		}
	}
	return strings.ToLower(raw), nil
}

func isASCIIAlnum(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

type parsedRule struct {
	line         int
	hostname     WaypointEndpoint
	override     WaypointEndpoint
	canonicalKey string
}

type waypointNode struct {
	host string
	port string
}

// WaypointSnapshot is an immutable, validated, compiled view of a project's
// hosts-style waypoints text. It is safe for concurrent read-only use.
type WaypointSnapshot struct {
	text       string
	items      []*Waypoint
	byExact    map[string]parsedRule
	byHostOnly map[string]parsedRule
}

// EmptyWaypointSnapshot returns an empty valid WaypointSnapshot.
func EmptyWaypointSnapshot() *WaypointSnapshot {
	return &WaypointSnapshot{
		byExact:    map[string]parsedRule{},
		byHostOnly: map[string]parsedRule{},
	}
}

// Text returns the normalized hosts-style waypoints text verbatim.
func (s *WaypointSnapshot) Text() string {
	if s == nil {
		return ""
	}
	return s.text
}

// Items returns a fresh copy of the active waypoints sorted by hostname.
func (s *WaypointSnapshot) Items() []*Waypoint {
	if s == nil || len(s.items) == 0 {
		return []*Waypoint{}
	}
	out := make([]*Waypoint, len(s.items))
	for i, item := range s.items {
		cp := *item
		out[i] = &cp
	}
	return out
}

// Map returns a map of typed hostname to typed override for callers that
// inspect the flat map view.
func (s *WaypointSnapshot) Map() map[string]string {
	if s == nil || len(s.items) == 0 {
		return map[string]string{}
	}
	out := make(map[string]string, len(s.items))
	for _, item := range s.items {
		out[item.Hostname] = item.Override
	}
	return out
}

// Resolve looks up hostOrHostPort case-insensitively across the snapshot,
// applying exact-port-beats-host-only precedence at every hop and following
// multi-hop alias chains to their final destination.
//
// When hostOrHostPort includes a port, any hop whose override omits a port
// preserves the current port, and the result is returned in host:port form.
// When hostOrHostPort omits a port, the result omits a port unless a matched
// override specifies one.
func (s *WaypointSnapshot) Resolve(hostOrHostPort string) (string, bool) {
	if s == nil || (len(s.byExact) == 0 && len(s.byHostOnly) == 0) {
		return "", false
	}
	ep, err := ParseWaypointEndpoint(strings.TrimSpace(hostOrHostPort))
	if err != nil {
		return "", false
	}
	curHost := ep.Host
	curPort := ep.Port
	maxHops := len(s.byExact) + len(s.byHostOnly) + 1
	hops := 0
	for hops <= maxHops {
		rule, ok := s.lookupHop(curHost, curPort)
		if !ok {
			if hops == 0 {
				return "", false
			}
			return formatHostMaybePort(curHost, curPort), true
		}
		hops++
		curHost = rule.override.Host
		if rule.override.Port != "" {
			curPort = rule.override.Port
		}
	}
	return "", false
}

func (s *WaypointSnapshot) lookupHop(canonicalHost, port string) (parsedRule, bool) {
	if port != "" {
		if rule, ok := s.byExact[net.JoinHostPort(canonicalHost, port)]; ok {
			return rule, true
		}
	}
	if rule, ok := s.byHostOnly[canonicalHost]; ok {
		return rule, true
	}
	return parsedRule{}, false
}

// CompileWaypoints parses, validates, and compiles hosts-style waypoints text
// into an immutable WaypointSnapshot. Line endings are normalized to LF.
// Malformed lines, duplicate active match keys (case-insensitive), self-loops,
// and multi-hop cycles return a *WaypointValidationError with 1-based line
// numbers.
func CompileWaypoints(text string) (*WaypointSnapshot, error) {
	normalized := NormalizeWaypointText(text)
	lines := strings.Split(normalized, "\n")

	var lineErrors []WaypointLineError
	var rules []parsedRule
	seen := make(map[string]int) // canonical key -> first 1-based line number
	byExact := make(map[string]parsedRule)
	byHostOnly := make(map[string]parsedRule)

	for i, line := range lines {
		lineNum := i + 1
		tokens := splitHostsCodeTokens(line)
		if len(tokens) == 0 {
			continue
		}
		if len(tokens) < 2 {
			lineErrors = append(lineErrors, WaypointLineError{
				Line:    lineNum,
				Message: fmt.Sprintf("expected \"<override> <hostname> [hostname...]\", got only %q", tokens[0].text),
			})
			continue
		}
		overrideEP, err := ParseWaypointEndpoint(tokens[0].text)
		if err != nil {
			lineErrors = append(lineErrors, WaypointLineError{
				Line:    lineNum,
				Message: fmt.Sprintf("invalid override %q: %s", tokens[0].text, err.Error()),
			})
			continue
		}
		for _, tok := range tokens[1:] {
			hostEP, err := ParseWaypointEndpoint(tok.text)
			if err != nil {
				lineErrors = append(lineErrors, WaypointLineError{
					Line:    lineNum,
					Message: fmt.Sprintf("invalid hostname %q: %s", tok.text, err.Error()),
				})
				continue
			}
			key := hostEP.Key()
			if firstLine, dup := seen[key]; dup {
				if firstLine == lineNum {
					lineErrors = append(lineErrors, WaypointLineError{
						Line:    lineNum,
						Message: fmt.Sprintf("duplicate waypoint %q on line %d", tok.text, lineNum),
					})
				} else {
					lineErrors = append(lineErrors, WaypointLineError{
						Line:    lineNum,
						Message: fmt.Sprintf("duplicate waypoint %q (first defined on line %d)", tok.text, firstLine),
					})
				}
				continue
			}
			seen[key] = lineNum
			rule := parsedRule{
				line:         lineNum,
				hostname:     hostEP,
				override:     overrideEP,
				canonicalKey: key,
			}
			rules = append(rules, rule)
			if hostEP.Port != "" {
				byExact[key] = rule
			} else {
				byHostOnly[key] = rule
			}
		}
	}

	if len(lineErrors) > 0 {
		return nil, &WaypointValidationError{Errors: lineErrors}
	}

	snap := &WaypointSnapshot{
		text:       normalized,
		byExact:    byExact,
		byHostOnly: byHostOnly,
	}

	// Cycle and self-loop detection. Checking chains starting from every active
	// rule's match key is necessary and sufficient to detect any cycle reachable
	// for any incoming host or host:port.
	if cycleErrs := detectWaypointCycles(snap, rules); len(cycleErrs) > 0 {
		return nil, &WaypointValidationError{Errors: cycleErrs}
	}

	items := make([]*Waypoint, len(rules))
	for i, rule := range rules {
		items[i] = &Waypoint{
			Hostname: rule.hostname.Raw,
			Override: rule.override.Raw,
		}
	}
	slices.SortFunc(items, func(a, b *Waypoint) int {
		if c := strings.Compare(strings.ToLower(a.Hostname), strings.ToLower(b.Hostname)); c != 0 {
			return c
		}
		return strings.Compare(a.Hostname, b.Hostname)
	})
	snap.items = items
	return snap, nil
}

func detectWaypointCycles(snap *WaypointSnapshot, rules []parsedRule) []WaypointLineError {
	var errs []WaypointLineError
	reported := make(map[string]bool)

	for _, start := range rules {
		cur := waypointNode{host: start.hostname.Host, port: start.hostname.Port}
		visitedAt := make(map[waypointNode]int)
		var path []waypointNode
		var ruleLines []int

		for {
			if idx, seen := visitedAt[cur]; seen {
				cycleNodes := append(slices.Clone(path[idx:]), cur)
				cycleLines := uniqueSortedInts(ruleLines[idx:])
				sig := canonicalCycleSignature(cycleNodes)
				if !reported[sig] {
					reported[sig] = true
					chainNames := make([]string, len(cycleNodes))
					for i, n := range cycleNodes {
						chainNames[i] = formatHostMaybePort(n.host, n.port)
					}
					reportLine := cycleLines[len(cycleLines)-1]
					var msg string
					if len(cycleNodes) == 2 && cycleNodes[0] == cycleNodes[1] {
						msg = fmt.Sprintf("waypoint self-loop detected: %s -> %s", chainNames[0], chainNames[1])
					} else if len(cycleLines) == 1 {
						msg = fmt.Sprintf("waypoint cycle detected: %s", strings.Join(chainNames, " -> "))
					} else {
						lineStrs := make([]string, len(cycleLines))
						for i, ln := range cycleLines {
							lineStrs[i] = strconv.Itoa(ln)
						}
						msg = fmt.Sprintf("waypoint cycle detected: %s (lines %s)", strings.Join(chainNames, " -> "), strings.Join(lineStrs, ", "))
					}
					errs = append(errs, WaypointLineError{Line: reportLine, Message: msg})
				}
				break
			}
			rule, ok := snap.lookupHop(cur.host, cur.port)
			if !ok {
				break
			}
			visitedAt[cur] = len(path)
			path = append(path, cur)
			ruleLines = append(ruleLines, rule.line)

			nextPort := cur.port
			if rule.override.Port != "" {
				nextPort = rule.override.Port
			}
			cur = waypointNode{host: rule.override.Host, port: nextPort}
		}
	}

	slices.SortFunc(errs, func(a, b WaypointLineError) int {
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		return strings.Compare(a.Message, b.Message)
	})
	return errs
}

func canonicalCycleSignature(cycle []waypointNode) string {
	if len(cycle) <= 1 {
		return ""
	}
	// Exclude the closing duplicate node and rotate so the lexicographically
	// smallest node is first, ensuring the same cycle discovered from different
	// starting rules produces the same signature.
	ring := make([]string, len(cycle)-1)
	for i := 0; i < len(cycle)-1; i++ {
		ring[i] = formatHostMaybePort(cycle[i].host, cycle[i].port)
	}
	best := 0
	for i := 1; i < len(ring); i++ {
		if ring[i] < ring[best] {
			best = i
		}
	}
	rotated := append(slices.Clone(ring[best:]), ring[:best]...)
	return strings.Join(rotated, "->")
}

func uniqueSortedInts(vals []int) []int {
	cp := slices.Clone(vals)
	slices.Sort(cp)
	return slices.Compact(cp)
}

type lineToken struct {
	text  string
	start int
	end   int
}

// splitHostsCodeTokens strips any '#' comment from line and splits the active
// portion on ASCII space and tab characters, returning exact byte spans.
func splitHostsCodeTokens(line string) []lineToken {
	code := line
	if hash := strings.IndexByte(code, '#'); hash >= 0 {
		code = code[:hash]
	}
	var tokens []lineToken
	i := 0
	for i < len(code) {
		for i < len(code) && (code[i] == ' ' || code[i] == '\t') {
			i++
		}
		if i >= len(code) {
			break
		}
		start := i
		for i < len(code) && code[i] != ' ' && code[i] != '\t' {
			i++
		}
		tokens = append(tokens, lineToken{text: code[start:i], start: start, end: i})
	}
	return tokens
}

// findWaypointHostToken locates the active line and host token index matching
// targetKey (case-insensitive), returning the line index, override token,
// host tokens slice, and matched host index.
func findWaypointHostToken(lines []string, targetKey string) (lineIdx int, overrideTok lineToken, hostTokens []lineToken, matchIdx int, found bool) {
	for i, line := range lines {
		tokens := splitHostsCodeTokens(line)
		if len(tokens) < 2 {
			continue
		}
		hosts := tokens[1:]
		for j, tok := range hosts {
			ep, parseErr := ParseWaypointEndpoint(tok.text)
			if parseErr == nil && ep.Key() == targetKey {
				return i, tokens[0], hosts, j, true
			}
		}
	}
	return -1, lineToken{}, nil, -1, false
}

// AddWaypointToText surgically appends "<override> <hostname>" to hosts text,
// rejecting invalid endpoints, case-insensitive duplicate keys, and cycles.
func AddWaypointToText(text, hostname, override string) (string, error) {
	hostname = strings.TrimSpace(hostname)
	override = strings.TrimSpace(override)
	hostEP, err := ValidateWaypointEndpoint("hostname", hostname)
	if err != nil {
		return "", err
	}
	if _, err := ValidateWaypointEndpoint("override", override); err != nil {
		return "", err
	}

	normalized := NormalizeWaypointText(text)
	snap, err := CompileWaypoints(normalized)
	if err != nil {
		return "", err
	}
	if hasMatchKey(snap, hostEP) {
		return "", ErrWaypointAlreadyExists
	}

	entry := override + " " + hostname
	var updated string
	switch {
	case normalized == "":
		updated = entry
	case strings.HasSuffix(normalized, "\n"):
		updated = normalized + entry + "\n"
	default:
		updated = normalized + "\n" + entry
	}
	if _, err := CompileWaypoints(updated); err != nil {
		return "", err
	}
	return updated, nil
}

// UpdateWaypointInText surgically updates the override for hostname
// (case-insensitive) in hosts text, preserving comments, blank lines, and
// sibling hosts. When hostname shares a multi-host line, it is split onto its
// own line immediately following the shared line. It reports whether the
// override changed.
func UpdateWaypointInText(text, hostname, override string) (string, bool, error) {
	hostname = strings.TrimSpace(hostname)
	override = strings.TrimSpace(override)
	hostEP, err := ValidateWaypointEndpoint("hostname", hostname)
	if err != nil {
		return "", false, err
	}
	if _, err := ValidateWaypointEndpoint("override", override); err != nil {
		return "", false, err
	}

	normalized := NormalizeWaypointText(text)
	if _, err := CompileWaypoints(normalized); err != nil {
		return "", false, err
	}

	lines := strings.Split(normalized, "\n")
	i, overrideTok, hostTokens, matchIdx, found := findWaypointHostToken(lines, hostEP.Key())
	if !found {
		return "", false, ErrNoWaypointForHostname
	}
	if overrideTok.text == override {
		return normalized, false, nil
	}
	line := lines[i]
	if len(hostTokens) == 1 {
		lines[i] = line[:overrideTok.start] + override + line[overrideTok.end:]
	} else {
		indent := line[:overrideTok.start]
		matchedRaw := hostTokens[matchIdx].text
		lines[i] = removeHostTokenFromLine(line, hostTokens, matchIdx)
		lines = slices.Insert(lines, i+1, indent+override+" "+matchedRaw)
	}
	updated := strings.Join(lines, "\n")
	if _, err := CompileWaypoints(updated); err != nil {
		return "", false, err
	}
	return updated, true, nil
}

// RemoveWaypointFromText surgically removes hostname (case-insensitive) from
// hosts text. If it is the sole host on its line, the entire line is removed;
// otherwise only that host token is removed from the multi-host line, keeping
// sibling hosts and any inline comment intact.
func RemoveWaypointFromText(text, hostname string) (string, error) {
	hostname = strings.TrimSpace(hostname)
	hostEP, err := ValidateWaypointEndpoint("hostname", hostname)
	if err != nil {
		return "", err
	}

	normalized := NormalizeWaypointText(text)
	if _, err := CompileWaypoints(normalized); err != nil {
		return "", err
	}

	hasTrailingNewline := strings.HasSuffix(normalized, "\n")
	body := normalized
	if hasTrailingNewline {
		body = strings.TrimSuffix(normalized, "\n")
	}
	if body == "" {
		return "", ErrNoWaypointForHostname
	}
	lines := strings.Split(body, "\n")
	i, _, hostTokens, matchIdx, found := findWaypointHostToken(lines, hostEP.Key())
	if !found {
		return "", ErrNoWaypointForHostname
	}
	if len(hostTokens) == 1 {
		lines = slices.Delete(lines, i, i+1)
	} else {
		lines[i] = removeHostTokenFromLine(lines[i], hostTokens, matchIdx)
	}
	if len(lines) == 0 {
		return "", nil
	}
	updated := strings.Join(lines, "\n")
	if hasTrailingNewline {
		updated += "\n"
	}
	return updated, nil
}

func removeHostTokenFromLine(line string, hostTokens []lineToken, matchIdx int) string {
	tok := hostTokens[matchIdx]
	if matchIdx == 0 {
		// Keep the separator between override and the first remaining host token.
		next := hostTokens[1]
		return line[:tok.start] + line[next.start:]
	}
	// Remove the separator preceding this host token together with the token.
	prev := hostTokens[matchIdx-1]
	return line[:prev.end] + line[tok.end:]
}

func hasMatchKey(snap *WaypointSnapshot, ep WaypointEndpoint) bool {
	key := ep.Key()
	if ep.Port != "" {
		_, ok := snap.byExact[key]
		return ok
	}
	_, ok := snap.byHostOnly[key]
	return ok
}
