package domain

import (
	"errors"
	"net/url"
	"strings"

	"github.com/google/uuid"
)

// SitemapRulesVersion is the version of the rules SitemapPath follows. A
// project whose sitemap was built under another version rebuilds it as the
// sitemap background job (docs/adr/2026-10-14-sitemap-is-stored-by-node-and-content-type.md).
const SitemapRulesVersion = 1

// MaxSitemapPage is the most children one sitemap read returns.
const MaxSitemapPage = 500

// ErrSitemapNodeNotFound means no sitemap node has the requested name.
var ErrSitemapNodeNotFound = errors.New("sitemap node not found")

// ErrInvalidSitemapLevels means a sitemap levels read is malformed: it has
// no nodes or too many, an unknown scope, or the matching scope without a
// selection.
var ErrInvalidSitemapLevels = errors.New("invalid sitemap levels read")

// SitemapNode is one node on a pair's path through the sitemap.
type SitemapNode struct {
	// Name is the node's canonical path, such as
	// https://api.x.com/users/{int}/orders. It is the value of the sitemap
	// query field.
	Name string
	// Segment is the last part of Name: the origin for a top-level node,
	// otherwise one escaped path segment or placeholder.
	Segment string
}

// SitemapChild is a child of a sitemap node, with counts over its subtree.
type SitemapChild struct {
	Name    string `json:"name"`
	Segment string `json:"segment"`
	// Pairs and Errors count the pairs, and the pairs with a 5xx response,
	// in the node's subtree, leaving out the read's exclusions.
	Pairs       int64 `json:"pairs"`
	Errors      int64 `json:"errors"`
	HasChildren bool  `json:"has_children"`
}

// SitemapQuery reads one page of a sitemap node's children (docs/adr/2026-10-14-sitemap-is-stored-by-node-and-content-type.md).
//
// Without Query it reads the stored all-traffic sitemap, leaving out the
// content types in Exclusion and the sources in SourceExclusion. With Query it is in query mode: it counts
// exactly the pairs that match Query.Text, are not hidden by
// Query's exclusions, and have an id at or below Query.AsOf (docs/adr/2026-10-14-query-selections-stop-at-as-of.md). In
// query mode Exclusion and SourceExclusion must be empty.
type SitemapQuery struct {
	Node            string          // the node's name; "" for the origins
	Exclusion       []string        // all-traffic mode only
	SourceExclusion []string        // all-traffic mode only
	Query           *SelectionQuery // query mode when set
	Cursor          string          // continues a previous page; "" for the first
	Limit           int             // capped at MaxSitemapPage
}

// SitemapPage is one page of a sitemap node's children, by pair count,
// highest first.
type SitemapPage struct {
	Children []SitemapChild
	// NextCursor continues after the last child. Nil at the end.
	NextCursor *string
	// Complete reports whether the sitemap job had finished. Keyed by
	// JobSitemap. Pairs the job has not reached are not counted.
	Complete map[JobName]bool
}

// SitemapScope is which children a sitemap levels read lists.
type SitemapScope string

const (
	// SitemapScopeAll lists every child with pairs in all traffic, by its
	// all-traffic pair count. It is the default.
	SitemapScopeAll SitemapScope = "all"
	// SitemapScopeMatching lists only the children with pairs the selection
	// matches, by their matching pair count, as query mode does.
	SitemapScopeMatching SitemapScope = "matching"
)

// MaxSitemapLevels is the most nodes one sitemap levels read takes.
const MaxSitemapLevels = 64

// SitemapLevelsQuery reads one page of the children of each of several
// sitemap nodes in one call, such as every level a client has open. With a
// Selection, the matching pairs are resolved once for the whole call.
type SitemapLevelsQuery struct {
	Nodes []string // node names; "" for the origins
	// Scope chooses the children listed; "" is SitemapScopeAll.
	// SitemapScopeMatching needs a Selection.
	Scope SitemapScope
	// Exclusion and SourceExclusion are left out of the all-traffic Pairs
	// and Errors.
	Exclusion       []string
	SourceExclusion []string
	// Selection, when set, gives each child its Matching and MatchingErrors
	// counts: the pairs that match Selection.Text, are not hidden by
	// Selection's exclusions, and have an id at or below Selection.AsOf
	// (docs/adr/2026-10-14-query-selections-stop-at-as-of.md).
	Selection *SelectionQuery
	// Cursors continue a node's earlier page, keyed by node name. A cursor
	// belongs to the scope it came from. ListSitemapChildren takes a
	// matching-scope cursor in query mode and an all-scope cursor without a
	// query.
	Cursors map[string]string
	Limit   int // per node, capped at MaxSitemapPage
}

// SitemapLevelChild is a child in a sitemap levels read.
type SitemapLevelChild struct {
	// SitemapChild holds the all-traffic Pairs and Errors, leaving out the
	// read's exclusions. HasChildren is over all traffic in the all scope,
	// and over the matching pairs in the matching scope.
	SitemapChild
	// Matching and MatchingErrors count the subtree's pairs, and those with
	// a 5xx response, that the selection matches. Nil without a selection.
	Matching       *int64 `json:"matching"`
	MatchingErrors *int64 `json:"matching_errors"`
	// InScope is the node's scope status (GLOSSARY Scope status) under the
	// live scope, judged on the node's own URL. The service sets it; a
	// repository read leaves it false.
	InScope bool `json:"in_scope"`
}

// SitemapLevel is one page of one node's children in a sitemap levels read,
// by the scope's pair count, highest first.
type SitemapLevel struct {
	Node     string
	Children []SitemapLevelChild
	// NextCursor continues after the last child. Nil at the end.
	NextCursor *string
	// Missing reports that no node has the name Node, for example because
	// its pairs were deleted.
	Missing bool
}

// SitemapLevels is the answer to a SitemapLevelsQuery: one level per node,
// in the order of its Nodes.
type SitemapLevels struct {
	Levels []SitemapLevel
	// Complete reports whether the background jobs the counts depend on had
	// finished: the sitemap job, and the search index jobs when the
	// selection has a text term, and the traffic_source job when a source
	// is left out.
	Complete map[JobName]bool
}

// braceEscaper escapes literal braces so no segment collides with a
// placeholder. Allocated once instead of per path.
var braceEscaper = strings.NewReplacer("{", "%7B", "}", "%7D")

// SitemapPath returns the sitemap nodes from a pair's origin down to its leaf,
// from the pair's stored scheme, host and path (docs/adr/2026-10-14-sitemap-is-stored-by-node-and-content-type.md). Capture, the
// sitemap job and tests all use it, so they build the same tree.
//
//   - The origin is scheme://host, lowercased, keeping any port.
//   - The path loses its query and splits on / in its escaped form, so an
//     escaped slash stays inside its segment. Empty segments are dropped.
//   - A segment that unescapes to a UUID, to decimal digits, or to hex of 32,
//     40 or 64 characters collapses to {uuid}, {int} or {hash}.
//   - A literal { or } is escaped, so no segment collides with a placeholder.
func SitemapPath(scheme, host, path string) []SitemapNode {
	origin := sitemapOrigin(scheme, host)
	escaped := sitemapEscapedPath(path)
	// Count non-empty segments to size nodes in one allocation.
	segCount := 0
	for rest := escaped; len(rest) > 0; {
		var seg string
		seg, rest, _ = strings.Cut(rest, "/")
		if seg != "" {
			segCount++
		}
	}
	nodes := make([]SitemapNode, 1, 1+segCount)
	nodes[0] = SitemapNode{Name: origin, Segment: origin}
	if segCount == 0 {
		return nodes
	}
	var b strings.Builder
	b.Grow(len(origin) + len(escaped) + 8)
	b.WriteString(origin)
	for rest := escaped; len(rest) > 0; {
		var seg string
		seg, rest, _ = strings.Cut(rest, "/")
		if seg == "" {
			continue
		}
		seg = placeholder(seg)
		b.WriteByte('/')
		b.WriteString(seg)
		nodes = append(nodes, SitemapNode{Name: b.String(), Segment: seg})
	}
	return nodes
}

// SitemapLeaf returns the name of a pair's leaf node in the sitemap.
func SitemapLeaf(scheme, host, path string) string {
	origin := sitemapOrigin(scheme, host)
	escaped := sitemapEscapedPath(path)
	if escaped == "" || escaped == "/" {
		return origin
	}
	var b strings.Builder
	b.Grow(len(origin) + len(escaped) + 8)
	b.WriteString(origin)
	for rest := escaped; len(rest) > 0; {
		var seg string
		seg, rest, _ = strings.Cut(rest, "/")
		if seg == "" {
			continue
		}
		b.WriteByte('/')
		b.WriteString(placeholder(seg))
	}
	return b.String()
}

// sitemapOrigin formats scheme://host in ASCII lowercase in one allocation.
func sitemapOrigin(scheme, host string) string {
	var b strings.Builder
	b.Grow(len(scheme) + 3 + len(host))
	writeLowerASCII(&b, scheme)
	b.WriteString("://")
	writeLowerASCII(&b, host)
	return b.String()
}

func writeLowerASCII(b *strings.Builder, s string) {
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			// Fall back to full Unicode ToLower only if non-ASCII exists.
			for j := i; j < len(s); j++ {
				if s[j] >= 0x80 {
					b.WriteString(strings.ToLower(s[i:]))
					return
				}
			}
			for j := i; j < len(s); j++ {
				ch := s[j]
				if ch >= 'A' && ch <= 'Z' {
					ch += 'a' - 'A'
				}
				b.WriteByte(ch)
			}
			return
		}
		if c >= 0x80 {
			b.WriteString(strings.ToLower(s[i:]))
			return
		}
		b.WriteByte(c)
	}
}

// safePathByte marks ASCII bytes that url.URL.EscapedPath leaves untouched,
// excluding '%' (which requires unescape/re-escape validation) and '{'/'}'
// (which sitemap escapes so segments never collide with placeholders).
var safePathByte = func() [256]bool {
	var t [256]bool
	for c := 'a'; c <= 'z'; c++ {
		t[c] = true
	}
	for c := 'A'; c <= 'Z'; c++ {
		t[c] = true
	}
	for c := '0'; c <= '9'; c++ {
		t[c] = true
	}
	// RFC 3986 pchar (minus '%') plus '/' — matches net/url's shouldEscape(_, encodePath).
	for _, c := range []byte("-._~/$&+,:=@!") {
		t[c] = true
	}
	return t
}()

// isSafeUnescapedPath reports whether path contains only bytes that
// braceEscaper + url.PathUnescape + url.URL.EscapedPath leave unchanged.
func isSafeUnescapedPath(path string) bool {
	for i := range len(path) {
		if !safePathByte[path[i]] {
			return false
		}
	}
	return true
}

// sitemapEscapedPath returns path stripped of its query string and normalised
// in escaped form, matching the brace-escaping and url.URL.EscapedPath rules.
func sitemapEscapedPath(path string) string {
	if q := strings.IndexByte(path, '?'); q >= 0 {
		path = path[:q]
	}
	if isSafeUnescapedPath(path) {
		return path
	}
	if strings.ContainsAny(path, "{}") {
		path = braceEscaper.Replace(path)
	}
	u := url.URL{Path: path}
	if decoded, err := url.PathUnescape(path); err == nil {
		// EscapedPath keeps the stored escaping when it is valid, so %2F
		// stays escaped and does not split.
		u = url.URL{Path: decoded, RawPath: path}
	}
	return u.EscapedPath()
}

// placeholder returns the placeholder an escaped segment collapses to, or the
// segment itself.
func placeholder(segment string) string {
	value := segment
	if strings.IndexByte(segment, '%') >= 0 {
		if unescaped, err := url.PathUnescape(segment); err == nil {
			value = unescaped
		}
	}
	switch {
	case len(value) == 36 && isUUID(value):
		return "{uuid}"
	case allBytes(value, isDigit):
		return "{int}"
	case (len(value) == 32 || len(value) == 40 || len(value) == 64) && allBytes(value, isHexDigit):
		return "{hash}"
	}
	return segment
}

func isUUID(value string) bool {
	// Standard 36-char canonical UUID: 8-4-4-4-12 hex digits.
	if len(value) == 36 && value[8] == '-' && value[13] == '-' && value[18] == '-' && value[23] == '-' {
		for i := range 36 {
			if i == 8 || i == 13 || i == 18 || i == 23 {
				continue
			}
			if !isHexDigit(value[i]) {
				return false
			}
		}
		return true
	}
	_, err := uuid.Parse(value)
	return err == nil
}

func allBytes(value string, ok func(byte) bool) bool {
	if value == "" {
		return false
	}
	for i := range len(value) {
		if !ok(value[i]) {
			return false
		}
	}
	return true
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isHexDigit(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}
