package db

import (
	"regexp/syntax"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// This file finds the trigrams a regex match must contain, by the method of
// Google Code Search (Russ Cox, "Regular Expression Matching with a Trigram
// Index", 2012). The parsed pattern is walked bottom up. Each node gets a
// regexInfo: whether it can match the empty string, its exact set of
// matches when that set is small, or else sets of strings every match
// starts and ends with, and a trigram query every match satisfies.
//
// The trigram query only selects candidates, which the pattern then
// settles, so it must never leave out a real match. Every step below
// keeps that property: a set may only grow, a query may only weaken.
//
// The search index folds case (tokenize = 'trigram case_sensitive 0'),
// applying the same fold to the indexed text and to the query, so a
// trigram matches text that holds exactly its characters, in any case.
// Go matches a (?i) literal against every character of its fold orbit
// (unicode.SimpleFold), and FTS5's fold differs from Go's outside ASCII:
// FTS5 may not fold ſ to s, or the Kelvin sign to k. So a (?i) literal is
// spelled out as the set of its orbit's characters, each of which the
// index matches exactly, and the query never relies on FTS5 folding a
// character Go treats as equal.

const (
	// trigramMaxExact is the most exact strings a node keeps before it
	// turns them into a trigram query and prefix and suffix sets.
	trigramMaxExact = 7
	// trigramMaxSet is the most prefixes or suffixes a node keeps.
	trigramMaxSet = 20
	// trigramMaxClass is the largest character class spelled out as an
	// exact set. A larger class is any character.
	trigramMaxClass = 8
	// trigramMaxClassRunes bounds the characters classInfo spells out: once
	// it holds more, it treats the class as any character. Under (?i) a class of
	// trigramMaxClass letters holds each letter in both cases, and k and s
	// each fold one more character, the Kelvin sign and ſ, so a class that
	// folds down to trigramMaxClass characters can hold this many.
	trigramMaxClassRunes = 2*trigramMaxClass + 2
	// trigramMaxQueryTrigrams bounds the trigrams in a query, so a pattern
	// that compiles to a large program cannot make a large FTS5 query.
	trigramMaxQueryTrigrams = 2048
	// trigramsPerString is the most trigrams one literal string adds to an
	// AND; see stringSet.query.
	trigramsPerString = 4
)

type trigramOp int

const (
	// trigramRequiresNothing matches every text: it requires nothing.
	trigramRequiresNothing trigramOp = iota
	// trigramNone matches no text.
	trigramNone
	// trigramAnd matches text that has every trigram and matches every sub.
	trigramAnd
	// trigramOr matches text that has any trigram or matches any sub.
	trigramOr
)

// trigramQuery is a boolean query of trigrams.
type trigramQuery struct {
	op       trigramOp
	trigrams []string
	subs     []*trigramQuery
}

var (
	requiresNoTrigrams = &trigramQuery{op: trigramRequiresNothing}
	noneTrigrams       = &trigramQuery{op: trigramNone}
)

// regexpTrigramQuery returns the trigram query every match of the parsed
// pattern satisfies.
func regexpTrigramQuery(re *syntax.Regexp) *trigramQuery {
	info := analyzeRegexp(re.Simplify())
	info.demote()
	return info.match.bounded(trigramMaxQueryTrigrams)
}

// and returns the query that matches what both q and r match.
func (q *trigramQuery) and(r *trigramQuery) *trigramQuery {
	return q.combine(trigramAnd, r)
}

// or returns the query that matches what q or r matches.
func (q *trigramQuery) or(r *trigramQuery) *trigramQuery {
	return q.combine(trigramOr, r)
}

func (q *trigramQuery) combine(op trigramOp, r *trigramQuery) *trigramQuery {
	// identity is the query that leaves the other unchanged under op, and
	// absorbing the one that decides the result.
	identity, absorbing := trigramRequiresNothing, trigramNone
	if op == trigramOr {
		identity, absorbing = trigramNone, trigramRequiresNothing
	}
	switch {
	case q.op == absorbing || r.op == absorbing:
		if absorbing == trigramRequiresNothing {
			return requiresNoTrigrams
		}
		return noneTrigrams
	case q.op == identity:
		return r
	case r.op == identity:
		return q
	}
	out := &trigramQuery{op: op}
	for _, part := range []*trigramQuery{q, r} {
		if part.op == op || len(part.trigrams)+len(part.subs) == 1 {
			// A one-part query is the same under either op.
			out.trigrams = append(out.trigrams, part.trigrams...)
			out.subs = append(out.subs, part.subs...)
		} else {
			out.subs = append(out.subs, part)
		}
	}
	slices.Sort(out.trigrams)
	out.trigrams = slices.Compact(out.trigrams)
	// A sub the same as another, or one whose result a trigram of out
	// already decides, adds nothing: under AND, x AND (x OR y) is x; under
	// OR, x OR (x AND y) is x.
	seen := make(map[string]bool, len(out.subs))
	subs := out.subs[:0]
	for _, sub := range out.subs {
		key := sub.String()
		if seen[key] || slices.ContainsFunc(sub.trigrams, func(t string) bool {
			_, found := slices.BinarySearch(out.trigrams, t)
			return found
		}) {
			continue
		}
		seen[key] = true
		subs = append(subs, sub)
	}
	out.subs = subs
	return out
}

// size returns the number of trigrams in q.
func (q *trigramQuery) size() int {
	n := len(q.trigrams)
	for _, sub := range q.subs {
		n += sub.size()
	}
	return n
}

// bounded returns q weakened to at most limit trigrams. Leaving out a part
// of an AND weakens it, and an OR too large to keep becomes trigramRequiresNothing, so
// the result matches at least what q matches.
func (q *trigramQuery) bounded(limit int) *trigramQuery {
	if q.size() <= limit {
		return q
	}
	switch q.op {
	case trigramOr:
		return requiresNoTrigrams
	case trigramAnd:
		out := &trigramQuery{op: trigramAnd}
		for _, sub := range q.subs {
			if sub = sub.bounded(limit); sub.op != trigramRequiresNothing && sub.size() <= limit {
				out.subs = append(out.subs, sub)
				limit -= sub.size()
			}
		}
		out.trigrams = q.trigrams[:min(len(q.trigrams), limit)]
		if len(out.trigrams)+len(out.subs) == 0 {
			return requiresNoTrigrams
		}
		return out
	}
	return q
}

// String returns q as an FTS5 query expression: each trigram a quoted
// phrase, joined by AND and OR.
func (q *trigramQuery) String() string {
	switch q.op {
	case trigramRequiresNothing:
		return "+"
	case trigramNone:
		return "-"
	}
	op := " AND "
	if q.op == trigramOr {
		op = " OR "
	}
	parts := make([]string, 0, len(q.trigrams)+len(q.subs))
	for _, trigram := range q.trigrams {
		parts = append(parts, `"`+strings.ReplaceAll(trigram, `"`, `""`)+`"`)
	}
	for _, sub := range q.subs {
		parts = append(parts, "("+sub.String()+")")
	}
	return strings.Join(parts, op)
}

// stringSet is a set of strings, kept sorted and without duplicates by
// clean.
type stringSet []string

func (s stringSet) clean() stringSet {
	slices.Sort(s)
	return slices.Compact(s)
}

// cross returns every string of s followed by every string of t.
func (s stringSet) cross(t stringSet) stringSet {
	out := make(stringSet, 0, len(s)*len(t))
	for _, a := range s {
		for _, b := range t {
			out = append(out, a+b)
		}
	}
	return out.clean()
}

func (s stringSet) union(t stringSet) stringSet {
	return append(slices.Clone(s), t...).clean()
}

// minLen returns the length in characters of the shortest string of s.
func (s stringSet) minLen() int {
	if len(s) == 0 {
		return 0
	}
	n := utf8.RuneCountInString(s[0])
	for _, str := range s[1:] {
		n = min(n, utf8.RuneCountInString(str))
	}
	return n
}

// query returns the query a text containing one string of s satisfies: an
// OR across the strings of the AND of some of each one's trigrams. A string
// shorter than a trigram makes it trigramRequiresNothing.
//
// FTS5 reads the whole posting list of every trigram in an AND, and the
// trigrams of a common literal are each in most bodies: all ten of
// "@example.com" took 106 ms over 100k pairs where two took 17 ms, for the
// same matches. So a string contributes at most trigramsPerString trigrams,
// spread from its first to its last. Fewer trigrams only weaken the query.
func (s stringSet) query() *trigramQuery {
	if len(s) == 0 || s.minLen() < minTextTermLength {
		return requiresNoTrigrams
	}
	q := noneTrigrams
	for _, str := range s {
		trigrams := termTrigrams(str)
		if n := len(trigrams); n > trigramsPerString {
			spread := make([]string, trigramsPerString)
			for i := range spread {
				spread[i] = trigrams[i*(n-1)/(trigramsPerString-1)]
			}
			trigrams = spread
		}
		q = q.or(&trigramQuery{op: trigramAnd, trigrams: slices.Compact(slices.Sorted(slices.Values(trigrams)))})
	}
	return q
}

// trim returns s with each string cut to its first (or, for a suffix set,
// last) n characters.
func (s stringSet) trim(n int, suffix bool) stringSet {
	out := make(stringSet, len(s))
	for i, str := range s {
		runes := []rune(str)
		if len(runes) > n {
			if suffix {
				runes = runes[len(runes)-n:]
			} else {
				runes = runes[:n]
			}
		}
		out[i] = string(runes)
	}
	return out.clean()
}

// regexInfo is what a regex node tells about its matches.
type regexInfo struct {
	// canEmpty means the node can match the empty string.
	canEmpty bool
	// exact, when exactKnown, is every string the node matches.
	exact      stringSet
	exactKnown bool
	// prefix and suffix, when exact is not known, hold strings that every
	// match starts and ends with.
	prefix, suffix stringSet
	// match is a query every match satisfies.
	match *trigramQuery
}

func emptyInfo() regexInfo {
	return regexInfo{canEmpty: true, exact: stringSet{""}, exactKnown: true, match: requiresNoTrigrams}
}

func anyCharInfo() regexInfo {
	return regexInfo{prefix: stringSet{""}, suffix: stringSet{""}, match: requiresNoTrigrams}
}

func anyMatchInfo() regexInfo {
	return regexInfo{canEmpty: true, prefix: stringSet{""}, suffix: stringSet{""}, match: requiresNoTrigrams}
}

// charsInfo is a node that matches one of chars.
func charsInfo(chars []rune) regexInfo {
	set := make(stringSet, 0, len(chars))
	for _, c := range chars {
		if c == 0 {
			// Index text holds no NUL, and a NUL cannot go into an FTS5
			// query, so the class is any character.
			return anyCharInfo()
		}
		if c < utf8.RuneSelf {
			// FTS5 folds ASCII case as Go does.
			c = unicode.ToLower(c)
		}
		set = append(set, string(c))
	}
	set = set.clean()
	if len(set) > trigramMaxClass {
		return anyCharInfo()
	}
	return regexInfo{exact: set, exactKnown: true, match: requiresNoTrigrams}
}

// classInfo is a character class, given as ranges.
func classInfo(ranges []rune) regexInfo {
	var chars []rune
	for i := 0; i+1 < len(ranges); i += 2 {
		for c := ranges[i]; c <= ranges[i+1]; c++ {
			if len(chars) > trigramMaxClassRunes {
				return anyCharInfo()
			}
			chars = append(chars, c)
		}
	}
	return charsInfo(chars)
}

// literalInfo is one literal character, and with foldCase each character
// of its fold orbit.
func literalInfo(c rune, foldCase bool) regexInfo {
	chars := []rune{c}
	if foldCase {
		for f := unicode.SimpleFold(c); f != c; f = unicode.SimpleFold(f) {
			chars = append(chars, f)
		}
	}
	return charsInfo(chars)
}

// demote turns an exact set into prefix and suffix sets and the query that
// one of its strings is in the text.
func (info *regexInfo) demote() {
	if !info.exactKnown {
		return
	}
	info.match = info.match.and(info.exact.query())
	info.prefix = slices.Clone(info.exact)
	info.suffix = slices.Clone(info.exact)
	info.exact, info.exactKnown = nil, false
	info.simplifySets()
}

// simplify keeps the exact set small, and the prefix and suffix sets short.
func (info *regexInfo) simplify() {
	if info.exactKnown {
		info.exact = info.exact.clean()
		if len(info.exact) > trigramMaxExact {
			info.demote()
		}
		return
	}
	info.simplifySets()
}

// simplifySets adds the trigrams of the prefix and suffix strings to the
// query, then cuts them to the two characters that can still form a
// trigram with what comes before or after.
func (info *regexInfo) simplifySets() {
	for _, suffix := range []bool{false, true} {
		set := &info.prefix
		if suffix {
			set = &info.suffix
		}
		*set = set.clean()
		info.match = info.match.and(set.query())
		*set = set.trim(minTextTermLength-1, suffix)
		if len(*set) > trigramMaxSet {
			*set = set.trim(1, suffix)
		}
		if len(*set) > trigramMaxSet {
			*set = stringSet{""}
		}
	}
}

func concatInfo(x, y regexInfo) regexInfo {
	if x.exactKnown && y.exactKnown && len(x.exact)*len(y.exact) <= trigramMaxExact {
		xy := regexInfo{
			canEmpty:   x.canEmpty && y.canEmpty,
			exact:      x.exact.cross(y.exact),
			exactKnown: true,
			match:      x.match.and(y.match),
		}
		xy.simplify()
		return xy
	}
	x.demote()
	y.demote()
	xy := regexInfo{canEmpty: x.canEmpty && y.canEmpty, match: x.match.and(y.match)}
	xy.prefix = x.prefix
	if x.canEmpty {
		xy.prefix = xy.prefix.union(y.prefix)
	}
	xy.suffix = y.suffix
	if y.canEmpty {
		xy.suffix = xy.suffix.union(x.suffix)
	}
	// A match of x ends with a suffix of x, and the match of y after it
	// starts with a prefix of y, so the text holds one of their joins.
	if len(x.suffix)*len(y.prefix) <= trigramMaxSet*trigramMaxSet {
		xy.match = xy.match.and(x.suffix.cross(y.prefix).query())
	}
	xy.simplify()
	return xy
}

func alternateInfo(x, y regexInfo) regexInfo {
	if x.exactKnown && y.exactKnown {
		xy := regexInfo{
			canEmpty:   x.canEmpty || y.canEmpty,
			exact:      x.exact.union(y.exact),
			exactKnown: true,
			match:      x.match.or(y.match),
		}
		xy.simplify()
		return xy
	}
	x.demote()
	y.demote()
	xy := regexInfo{
		canEmpty: x.canEmpty || y.canEmpty,
		prefix:   x.prefix.union(y.prefix),
		suffix:   x.suffix.union(y.suffix),
		match:    x.match.or(y.match),
	}
	xy.simplify()
	return xy
}

// analyzeRegexp returns the regexInfo of a simplified parsed pattern.
func analyzeRegexp(re *syntax.Regexp) regexInfo {
	switch re.Op {
	case syntax.OpNoMatch:
		return regexInfo{exactKnown: true, match: noneTrigrams}
	case syntax.OpEmptyMatch, syntax.OpBeginLine, syntax.OpEndLine, syntax.OpBeginText, syntax.OpEndText,
		syntax.OpWordBoundary, syntax.OpNoWordBoundary:
		return emptyInfo()
	case syntax.OpLiteral:
		info := emptyInfo()
		for _, c := range re.Rune {
			info = concatInfo(info, literalInfo(c, re.Flags&syntax.FoldCase != 0))
		}
		return info
	case syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return anyCharInfo()
	case syntax.OpCharClass:
		return classInfo(re.Rune)
	case syntax.OpCapture:
		return analyzeRegexp(re.Sub[0])
	case syntax.OpConcat:
		info := emptyInfo()
		for _, sub := range re.Sub {
			info = concatInfo(info, analyzeRegexp(sub))
		}
		return info
	case syntax.OpAlternate:
		info := regexInfo{exactKnown: true, match: noneTrigrams}
		for i, sub := range re.Sub {
			if i == 0 {
				info = analyzeRegexp(sub)
				continue
			}
			info = alternateInfo(info, analyzeRegexp(sub))
		}
		return info
	case syntax.OpQuest:
		return alternateInfo(analyzeRegexp(re.Sub[0]), emptyInfo())
	case syntax.OpPlus:
		// At least one x: x's prefixes, suffixes and query hold, but its
		// exact set does not.
		info := analyzeRegexp(re.Sub[0])
		info.demote()
		return info
	case syntax.OpRepeat:
		// Simplify leaves no repeat; this keeps the walk sound if it did.
		if re.Min == 0 {
			return anyMatchInfo()
		}
		info := analyzeRegexp(re.Sub[0])
		info.demote()
		return info
	}
	// OpStar, and anything else, can match any text.
	return anyMatchInfo()
}
