package db

import (
	"database/sql/driver"
	"fmt"
	"regexp"
	"sync"
	"sync/atomic"

	"modernc.org/sqlite"
)

// queryRegexpCacheSize bounds how many compiled query patterns are kept.
const queryRegexpCacheSize = 256

// queryRegexpCache holds compiled query patterns by pattern text, so a SQL
// function called once per row finds the pattern the translator compiled
// instead of compiling it again. Compiling takes 1.2 to 2.8 µs against
// about 0.12 µs to match a host, so compiling per row would make a scan of
// every pair 15 to 20 times slower. modernc gives SQL functions no SQLite
// auxdata to keep the compiled pattern in, so the cache is process-wide.
// A *regexp.Regexp is safe for concurrent use.
type queryRegexpCache struct {
	mu       sync.RWMutex
	patterns map[string]*regexp.Regexp
	// compiles counts every compile, for tests.
	compiles atomic.Int64
}

var queryRegexps = &queryRegexpCache{patterns: make(map[string]*regexp.Regexp)}

// compiledQueryRegexp returns pattern compiled as Go RE2 syntax, compiling it
// only when the cache does not hold it. The translator calls it to validate
// a pattern, which fills the cache before the query runs; SQL functions call
// it for each row. An invalid pattern returns Go's error and is not kept.
func compiledQueryRegexp(pattern string) (*regexp.Regexp, error) {
	c := queryRegexps
	c.mu.RLock()
	re, ok := c.patterns[pattern]
	c.mu.RUnlock()
	if ok {
		return re, nil
	}
	c.compiles.Add(1)
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if kept, ok := c.patterns[pattern]; ok {
		return kept, nil
	}
	if len(c.patterns) >= queryRegexpCacheSize {
		// Drop any one pattern. A query whose pattern is dropped while it
		// runs compiles it once more on its next row.
		for old := range c.patterns {
			delete(c.patterns, old)
			break
		}
	}
	c.patterns[pattern] = re
	return re, nil
}

// regexMatchFunction is the SQL function that matches a structured text
// column against a query pattern.
//
// regex_match(value, pattern) returns 1 when value matches pattern anywhere,
// and 0 when it does not or value is NULL.
const regexMatchFunction = "regex_match"

func init() {
	sqlite.MustRegisterDeterministicScalarFunction(regexMatchFunction, 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		pattern, ok := args[1].(string)
		if !ok {
			return nil, fmt.Errorf("%s: pattern is %T, not text", regexMatchFunction, args[1])
		}
		re, err := compiledQueryRegexp(pattern)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", regexMatchFunction, err)
		}
		var match bool
		switch value := args[0].(type) {
		case nil:
		case string:
			match = re.MatchString(value)
		case []byte:
			match = re.Match(value)
		default:
			match = re.MatchString(fmt.Sprint(value))
		}
		if match {
			return int64(1), nil
		}
		return int64(0), nil
	})
}
