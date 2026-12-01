package db

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/domain"
)

// soundAlphabet holds the characters the soundness test builds bodies,
// notes and patterns from. It is small, so patterns match often. It holds
// characters Go folds together under (?i) and FTS5 does not: Cyrillic в
// and ᲀ, Cherokee Ꭰ and ꭰ, and Latin ɡ and Ɡ. It also holds ſ and the
// Kelvin sign, which Go folds to ASCII s and k, and İ, é and É.
var soundAlphabet = []rune("abcskABCSK=1 \n\"\u017f\u212a\u0130éÉвВ\u1c80\u13a0\uab70\u0261\ua7ac")

func soundText(r *rand.Rand, n int) string {
	var b strings.Builder
	for range n {
		b.WriteRune(soundAlphabet[r.IntN(len(soundAlphabet))])
	}
	return b.String()
}

// soundPattern returns a random Go RE2 pattern over soundAlphabet. Some of
// its literals are cut from corpus, so that patterns match.
func soundPattern(r *rand.Rand, corpus []string, depth int) string {
	choice := r.IntN(10)
	if depth > 2 {
		choice = r.IntN(3)
	}
	switch choice {
	case 0:
		return regexp.QuoteMeta(soundText(r, 1+r.IntN(4)))
	case 1:
		text := []rune(corpus[r.IntN(len(corpus))])
		start := r.IntN(len(text) - 6)
		return regexp.QuoteMeta(string(text[start : start+1+r.IntN(6)]))
	case 2:
		return []string{`[abc]`, `[a-c]`, `[^a]`, `\d`, `\w`, `\s`, `.`, `[sſ]`, `[kK]`, `[éÉ]`, `[A-Z]`}[r.IntN(11)]
	case 3, 4:
		return soundPattern(r, corpus, depth+1) + soundPattern(r, corpus, depth+1) + soundPattern(r, corpus, depth+1)
	case 5, 6:
		return "(" + soundPattern(r, corpus, depth+1) + "|" + soundPattern(r, corpus, depth+1) + ")"
	case 7:
		return "(?:" + soundPattern(r, corpus, depth+1) + ")" + []string{`*`, `+`, `?`, `{1,3}`, `{2}`, `{0,2}`}[r.IntN(6)]
	case 8:
		return []string{`^`, `$`, `\b`, `\B`}[r.IntN(4)] + soundPattern(r, corpus, depth+1)
	default:
		return soundPattern(r, corpus, depth+1) + soundPattern(r, corpus, depth+1)
	}
}

// queryString quotes s as an AIP-160 string.
func queryString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s) + `"`
}

// The trigram query a pattern gives, and the literals the check requires
// before it runs the pattern, must never leave out a real match: regex(...)
// on a body and on a note returns exactly the pairs Go's regexp finds in the
// same text, under either text plan.
func TestTrafficRepo_RegexOnIndexedTextIsSound(t *testing.T) {
	t.Parallel()
	if raceEnabled {
		// It reads from one goroutine, so the race detector finds nothing
		// here, and it slows SQLite about 25 times: 9 s becomes about 6 minutes. CI's test-norace
		// job runs it.
		t.Skip("one goroutine sweeping every read shape; the race detector only slows it")
	}
	repo, teardown := setupTestDB(t)
	defer teardown()
	r := rand.New(rand.NewPCG(3, 1))

	type stored struct {
		id         uuid.UUID
		body, note string
	}
	var pairs []stored
	for i := range 48 {
		body, note := soundText(r, 20+r.IntN(60)), soundText(r, 10+r.IntN(30))
		response := "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\n" + body
		if i%3 == 0 {
			response = "HTTP/1.1 200 OK\r\nContent-Encoding: gzip\r\n\r\n" + encode(t, body, "gzip")
		}
		id := captureRequest(t, repo, "sound.example.com", fmt.Sprintf("GET /%d HTTP/1.1\r\n\r\n", i))
		captureResponse(t, repo, id, []byte(response))
		if err := repo.UpdateNote(id, note); err != nil {
			t.Fatalf("noting pair %d\nwanted:\nnil\ngot:\n%v", i, err)
		}
		pairs = append(pairs, stored{id: id, body: body, note: note})
	}

	var corpus []string
	for _, pair := range pairs {
		corpus = append(corpus, pair.body, pair.note)
	}
	accepted, matched := 0, 0
	for i := range 3000 {
		// Alternate the plans; the walk's window of 5 pairs falls back to
		// the index plan mid-page.
		repo.textPlan, repo.walkCap = []textPlan{textPlanIndex, textPlanWalk}[i%2], 5
		prefix := []string{"", "", "(?i)", "(?m)", "(?s)", "(?im)"}[r.IntN(6)]
		pattern := prefix + soundPattern(r, corpus, 0)
		if r.IntN(2) == 0 {
			// A literal cut from stored text, inside random pieces.
			text := []rune(corpus[r.IntN(len(corpus))])
			start := r.IntN(len(text) - 9)
			literal := regexp.QuoteMeta(string(text[start : start+3+r.IntN(6)]))
			pattern = prefix + soundPattern(r, corpus, 3) + "(?:" + literal + "|" + soundPattern(r, corpus, 2) + ")" + soundPattern(r, corpus, 3)
			if r.IntN(2) == 0 {
				pattern = prefix + literal
			}
		}
		re := regexp.MustCompile(pattern)
		for _, field := range []string{"response_body", "note"} {
			query := "regex(" + field + ", " + queryString(pattern) + ")"
			items, _, _, err := listPage(repo, nil, 200, query)
			var queryErr *domain.QueryError
			if errors.As(err, &queryErr) && strings.Contains(queryErr.Message, "needs a literal") {
				continue
			}
			if err != nil {
				t.Fatalf("%s\nwanted:\nnil\ngot:\n%v", query, err)
			}
			var want []uuid.UUID
			for _, pair := range slices.Backward(pairs) {
				text := pair.body
				if field == "note" {
					text = pair.note
				}
				if re.MatchString(text) {
					want = append(want, pair.id)
				}
			}
			if got := idsOf(items); !slices.Equal(got, want) {
				t.Fatalf("%s\nwanted:\n%d pairs %v\ngot:\n%d pairs %v", query, len(want), want, len(got), got)
			}
			accepted++
			matched += len(want)
		}
	}
	if accepted < 1000 || matched < 500 {
		t.Fatalf("\nwanted:\nat least 1000 accepted patterns and 500 matches\ngot:\n%d accepted, %d matches", accepted, matched)
	}
}
