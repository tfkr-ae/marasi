package db

import (
	"database/sql/driver"
	"fmt"
	"math"
	"regexp"
	"regexp/syntax"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"modernc.org/sqlite"
)

// shortestRegexCondition is the shortest regex condition a query can hold
// with a pattern: a four-letter field and an empty pattern.
const shortestRegexCondition = `regex(host,"")`

// maxQueryRegexConditions is the most regex conditions, and so the most
// distinct patterns, one query can hold within maxQueryLength.
const maxQueryRegexConditions = maxQueryLength / len(shortestRegexCondition)

// queryRegexpCacheSize bounds how many compiled query patterns are kept. It
// holds every pattern of the largest query twice over, so a query's patterns
// stay cached while it runs even with another large query running beside it.
const queryRegexpCacheSize = 2 * maxQueryRegexConditions

// queryRegexpCache holds compiled query patterns by pattern text, so a SQL
// function called once per row finds the pattern the translator compiled
// instead of compiling it again. Compiling takes 1.2 to 2.8 µs against
// about 0.12 µs to match a host, so compiling per row would make a scan of
// every pair 15 to 20 times slower. modernc gives SQL functions no SQLite
// auxdata to keep the compiled pattern in, so the cache is process-wide.
// A *regexp.Regexp is safe for concurrent use.
//
// A full cache drops its least recently used pattern. A query holds fewer
// patterns than half the cache, so its own patterns never drop each other:
// only more than queryRegexpCacheSize-maxQueryRegexConditions new patterns
// from other queries can drop one of them while it runs.
type queryRegexpCache struct {
	mu       sync.RWMutex
	patterns map[string]*cachedQueryRegexp
	// clock orders uses: each hit stamps its entry with the next tick.
	clock atomic.Int64
	// compiles counts every compile, for tests.
	compiles atomic.Int64
}

// cachedQueryRegexp is a compiled pattern, the literals every match
// contains, and the tick of its last use.
type cachedQueryRegexp struct {
	re       *regexp.Regexp
	required []string
	lastUsed atomic.Int64
}

// matchString reports whether text matches the pattern. A text that lacks
// one of the required literals cannot match, and a substring search finds
// that far faster than the regex: at 37% density most bodies a walk checks
// lack the literal.
func (c *cachedQueryRegexp) matchString(text string) bool {
	for _, literal := range c.required {
		if !strings.Contains(text, literal) {
			return false
		}
	}
	return c.re.MatchString(text)
}

var queryRegexps = &queryRegexpCache{patterns: make(map[string]*cachedQueryRegexp)}

// compiledQueryRegexp returns pattern compiled as Go RE2 syntax, compiling it
// only when the cache does not hold it. The translator calls it to validate
// a pattern, which fills the cache before the query runs; SQL functions call
// it for each row. An invalid pattern returns Go's error and is not kept.
func compiledQueryRegexp(pattern string) (*regexp.Regexp, error) {
	entry, err := cachedQueryPattern(pattern)
	if err != nil {
		return nil, err
	}
	return entry.re, nil
}

// cachedQueryPattern is compiledQueryRegexp's cache entry for pattern.
func cachedQueryPattern(pattern string) (*cachedQueryRegexp, error) {
	c := queryRegexps
	// A hit takes only the read lock: the use tick is atomic.
	c.mu.RLock()
	entry, ok := c.patterns[pattern]
	if ok {
		entry.lastUsed.Store(c.clock.Add(1))
	}
	c.mu.RUnlock()
	if ok {
		return entry, nil
	}
	c.compiles.Add(1)
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	// regexp.Compile accepted the pattern, so syntax.Parse does too.
	parsed, _ := syntax.Parse(pattern, syntax.Perl)
	c.mu.Lock()
	defer c.mu.Unlock()
	if kept, ok := c.patterns[pattern]; ok {
		kept.lastUsed.Store(c.clock.Add(1))
		return kept, nil
	}
	if len(c.patterns) >= queryRegexpCacheSize {
		// A scan for the oldest costs far less than the compile before it.
		var oldest string
		oldestUse := int64(math.MaxInt64)
		for text, kept := range c.patterns {
			if used := kept.lastUsed.Load(); used < oldestUse {
				oldest, oldestUse = text, used
			}
		}
		delete(c.patterns, oldest)
	}
	entry = &cachedQueryRegexp{re: re, required: requiredLiterals(parsed)}
	entry.lastUsed.Store(c.clock.Add(1))
	c.patterns[pattern] = entry
	return entry, nil
}

// requiredLiterals returns literals that every match of the parsed pattern
// contains, exactly as written. It never returns a literal some match lacks:
//
//   - a case-sensitive literal is required where it stands;
//   - a (?i) literal is skipped, since Go folds it to characters such as the
//     Kelvin sign that a plain search would not find;
//   - a literal holding U+FFFD is skipped, since Go matches it against any
//     invalid UTF-8 byte;
//   - a capture, x+ and x{n,} with n >= 1 require what their body requires,
//     and a concatenation what each of its parts requires. Nothing else
//     requires anything.
func requiredLiterals(re *syntax.Regexp) []string {
	switch re.Op {
	case syntax.OpLiteral:
		literal := string(re.Rune)
		if re.Flags&syntax.FoldCase != 0 || literal == "" || strings.ContainsRune(literal, utf8.RuneError) {
			return nil
		}
		return []string{literal}
	case syntax.OpCapture, syntax.OpPlus:
		return requiredLiterals(re.Sub[0])
	case syntax.OpRepeat:
		if re.Min >= 1 {
			return requiredLiterals(re.Sub[0])
		}
	case syntax.OpConcat:
		var literals []string
		for _, sub := range re.Sub {
			literals = append(literals, requiredLiterals(sub)...)
		}
		return literals
	}
	return nil
}

// regexMatchFunction is the SQL function that matches a structured text
// column against a query pattern.
//
// regex_match(value, pattern) returns 1 when value matches pattern anywhere,
// and 0 when it does not or value is NULL.
const regexMatchFunction = "regex_match"

func init() {
	sqlite.MustRegisterDeterministicScalarFunction(regexMatchFunction, 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		return queryRegexpMatch(regexMatchFunction, args[0], args[1])
	})
}

// queryRegexpMatch is the result of a SQL function that matches a query
// pattern: 1 when value, text or nil, matches pattern, and 0 when it does
// not or value is nil.
func queryRegexpMatch(function string, value, pattern driver.Value) (driver.Value, error) {
	source, ok := pattern.(string)
	if !ok {
		return nil, fmt.Errorf("calling %s: pattern is %T, not text", function, pattern)
	}
	re, err := cachedQueryPattern(source)
	if err != nil {
		return nil, fmt.Errorf("calling %s: %w", function, err)
	}
	var match bool
	switch text := value.(type) {
	case nil:
	case string:
		match = re.matchString(text)
	default:
		return nil, fmt.Errorf("calling %s: value is %T, not text", function, value)
	}
	if match {
		return int64(1), nil
	}
	return int64(0), nil
}
