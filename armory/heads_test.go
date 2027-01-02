package armory

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

// originLines is what of a rendered request can name its URL: the request
// line up to the query string, and the Host and pseudo-header lines.
func originLines(raw string) string {
	head, _, _ := splitHead(strings.TrimLeft(raw, "\r\n"))
	var lines []string
	for index, line := range strings.Split(head, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if index == 0 {
			before, _, _ := strings.Cut(line, "?")
			lines = append(lines, before)
			continue
		}
		name, _, _ := strings.Cut(line, ":")
		if name == "" || strings.EqualFold(strings.TrimSpace(name), "host") {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

func headsRun(raw string, attack domain.ArmoryAttackType, wordlists ...string) *domain.ArmoryRun {
	return &domain.ArmoryRun{TemplateSnapshot: raw, AttackType: attack, Wordlists: wordlists}
}

func TestManager_ForEachHead(t *testing.T) {
	entries := map[string][]string{
		"a": {"one", "two", "Host", "x?y"},
		"b": {"red", "", "blue"},
		"c": {"1", "2"},
	}
	templates := map[string]struct {
		raw string
		// want are the positions that can change the URL.
		want []int
	}{
		"query and body":              {"GET /p?a=@@x@@&b=@@y@@ HTTP/1.1\r\nHost: h.test\r\n\r\n@@z@@", []int{}},
		"path and host":               {"GET /@@x@@?b=@@y@@ HTTP/1.1\r\nHost: @@z@@.test\r\n\r\n", []int{0, 2}},
		"plain headers":               {"GET / HTTP/1.1\r\nX-A: @@x@@@@y@@\r\nHost: h.test\r\nCookie: s=@@z@@.base64()\r\n\r\n", []int{}},
		"header name":                 {"GET / HTTP/1.1\r\n@@x@@: b.test\r\nHost: h.test\r\nX: @@y@@\r\n\r\n@@z@@", []int{0}},
		"a line of its own":           {"GET / HTTP/1.1\r\nHost: h.test\r\n@@x@@\r\nHost: @@y@@\r\n\r\n@@z@@", []int{0, 1}},
		"continued host":              {"GET / HTTP/1.1\r\nHost:\r\n h@@x@@\r\n\tY: @@y@@\r\n\r\n@@z@@", []int{0, 1}},
		"absolute form":               {"GET http://@@x@@/@@y@@?q=@@z@@ HTTP/1.1\r\nHost: h.test\r\n\r\n", []int{0, 1}},
		"version":                     {"GET /?q=@@x@@ HTTP/@@y@@\r\nHost: h.test\r\n\r\n@@z@@", []int{1}},
		"HTTP/2 authority":            {"GET / HTTP/2\n:authority: @@x@@\nx-a: @@y@@\n\n@@z@@", []int{0}},
		"HTTP/2 content-length":       {"POST /@@x@@ HTTP/2\r\n:authority: h.test\r\ncontent-length: 1\r\nx-a: @@y@@\r\n\r\n@@z@@", []int{0}},
		"fallback holding a line":     {"GET / HTTP/1.1\r\nX: @@a\r\nHost: evil.test@@\r\nHost: h.test\r\nY: @@y@@\r\n\r\n@@z@@", []int{0}},
		"function printing a line":    {"GET / HTTP/1.1\r\nX: {{.Payload 0 \"x\" | printf \"%s\\r\\nHost: %s\" \"q\"}}\r\nHost: h.test\r\n\r\n{{.Payload 1 \"y\"}}{{.Payload 2 \"z\"}}", []int{0}},
		"text after a printed line":   {"GET /?a={{print \" HTTP/1.1\\r\\nHost: \"}}@@x@@\r\nX: @@y@@\r\n\r\n@@z@@", []int{0}},
		"printed line in a header":    {"GET / HTTP/1.1\r\nX: {{print \"\\r\\nHost: \"}}@@x@@\r\nX: @@y@@\r\n\r\n@@z@@", []int{0}},
		"escaped braces in a header":  {"GET / HTTP/1.1\r\nHost: h.test\r\nX: {{`{{`}}@@x@@\r\n\r\n@@y@@@@z@@", []int{}},
		"variable":                    {"GET / HTTP/1.1\r\nX: {{$h := .Payload 0 \"h\"}}\r\nHost: {{$h}}\r\n\r\n{{.Payload 1 \"y\"}}{{.Payload 2 \"z\"}}", []int{0, 1, 2}},
		"control flow in the head":    {"GET / HTTP/1.1\r\n{{if .Payload 0 \"h\"}}Host: a.test{{else}}Host: b.test{{end}}\r\n\r\n{{.Payload 1 \"y\"}}{{.Payload 2 \"z\"}}", []int{0, 1, 2}},
		"control flow in the body":    {"GET /{{.Payload 0 \"h\"}} HTTP/1.1\r\nHost: a.test\r\n\r\n{{if .Payload 1 \"y\"}}{{.Payload 2 \"z\"}}{{end}}", []int{0}},
		"printed request line":        {"{{print \"\\r\\n\"}}GET http://h/@@x@@ HTTP/1.1\r\nHost: h.test\r\n\r\n@@y@@@@z@@", []int{0, 1, 2}},
		"blank lines before the head": {"\r\n\r\nGET /@@x@@ HTTP/1.1\r\nHost: h.test\r\n\r\n@@y@@@@z@@", []int{0}},
		"LF then CRLF":                {"GET / HTTP/1.1\nX: a\n\r\nHost: @@x@@\n\n@@y@@@@z@@", []int{0}},
	}
	for name, test := range templates {
		t.Run("should find what can change the URL with "+name, func(t *testing.T) {
			tmpl, err := parseFramedTemplate(test.raw, stream.FramingNone)
			if err != nil {
				t.Fatal(err)
			}
			heads, err := headTemplateOf(tmpl)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(heads.positions, test.want) {
				t.Fatalf("\nwanted:\n%v\ngot:\n%v", test.want, heads.positions)
			}
		})
		for _, attackCase := range []struct {
			name      string
			attack    domain.ArmoryAttackType
			wordlists []string
		}{
			{"harpoon", domain.ArmoryAttackHarpoon, []string{"a"}},
			{"per-position harpoon", domain.ArmoryAttackHarpoon, []string{"a", "b", "c"}},
			{"broadside", domain.ArmoryAttackBroadside, []string{"a"}},
			{"tandem", domain.ArmoryAttackTandem, []string{"a", "b", "c"}},
			{"maelstrom", domain.ArmoryAttackMaelstrom, []string{"a", "b", "c"}},
		} {
			t.Run("should give the URLs a "+attackCase.name+" run sends with "+name, func(t *testing.T) {
				manager := &Manager{wordlists: &testAttackWordlistProvider{entriesByName: entries}}
				tmpl, err := parseFramedTemplate(test.raw, stream.FramingNone)
				if err != nil {
					t.Fatal(err)
				}
				want := map[string]bool{}
				if err := manager.forEachPayloads(context.Background(), attackCase.attack, tmpl.allPositions(), attackCase.wordlists, func(payloads map[int]string) error {
					raw, err := tmpl.render(payloads)
					want[originLines(raw)] = true
					return err
				}); err != nil {
					t.Fatal(err)
				}
				got := map[string]bool{}
				if err := manager.ForEachHead(context.Background(), headsRun(test.raw, attackCase.attack, attackCase.wordlists...), func(head string) error {
					got[originLines(head)] = true
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
				}
			})
		}
	}

	t.Run("should read no wordlist when no payload can change the URL", func(t *testing.T) {
		provider := &testAttackWordlistProvider{openErr: errors.New("open failed")}
		var heads []string
		err := (&Manager{wordlists: provider}).ForEachHead(context.Background(), headsRun("POST /?q=@@x@@ HTTP/1.1\r\nHost: h.test\r\n\r\nlong body @@y@@", domain.ArmoryAttackMaelstrom, "a", "b"), func(head string) error {
			heads = append(heads, head)
			return nil
		})
		if want := []string{"POST /?q=x HTTP/1.1\r\nHost: h.test\r\n\r\n"}; err != nil || !slices.Equal(heads, want) {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q, error %v", want, heads, err)
		}
	})

	t.Run("should combine only the wordlists that can change the URL", func(t *testing.T) {
		provider := &testAttackWordlistProvider{entriesByName: map[string][]string{"passwords": make([]string, 1000), "hosts": {"a", "b"}}}
		count := 0
		err := (&Manager{wordlists: provider}).ForEachHead(context.Background(), headsRun("GET /?p=@@x@@ HTTP/1.1\r\nHost: @@h@@\r\n\r\n", domain.ArmoryAttackMaelstrom, "passwords", "hosts"), func(string) error {
			count++
			return nil
		})
		if err != nil || count != 2 {
			t.Fatalf("\nwanted:\n2 heads\ngot:\n%d, error %v", count, err)
		}
	})

	t.Run("should map each URL-affecting position to its own wordlist in per-position harpoon", func(t *testing.T) {
		provider := &testAttackWordlistProvider{
			entriesByName: map[string][]string{
				"paths": {"p1", "p2"},
				"hosts": {"h1.test"},
			},
			openErrByName: map[string]error{
				"queries": errors.New("should not open non-URL wordlist"),
			},
		}
		var got []string
		err := (&Manager{wordlists: provider}).ForEachHead(
			context.Background(),
			headsRun("GET /@@base@@?q=@@val@@ HTTP/1.1\r\nHost: @@origin.test@@\r\n\r\n", domain.ArmoryAttackHarpoon, "paths", "queries", "hosts"),
			func(head string) error {
				got = append(got, originLines(head))
				return nil
			},
		)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		want := []string{
			"GET /base\nHost: origin.test",
			"GET /p1\nHost: origin.test",
			"GET /p2\nHost: origin.test",
			"GET /base\nHost: h1.test",
		}
		if !slices.Equal(got, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, got)
		}
		if !slices.Equal(provider.opened, []string{"paths", "hosts"}) {
			t.Fatalf("\nwanted opened:\n[paths hosts]\ngot:\n%v", provider.opened)
		}
	})

	t.Run("should tell a template failure from a wordlist failure", func(t *testing.T) {
		visit := func(string) error { return nil }
		manager := &Manager{wordlists: &testAttackWordlistProvider{entries: []string{"one"}}}
		err := manager.ForEachHead(context.Background(), headsRun("GET /@@x@@{{index \"x\" 2}} HTTP/1.1\r\nHost: h\r\n\r\n", domain.ArmoryAttackHarpoon, "a"), visit)
		if !errors.Is(err, ErrTemplateFailed) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrTemplateFailed, err)
		}
		manager.wordlists = &testAttackWordlistProvider{openErr: errors.New("open failed")}
		err = manager.ForEachHead(context.Background(), headsRun("GET /@@x@@ HTTP/1.1\r\nHost: h\r\n\r\n", domain.ArmoryAttackHarpoon, "a"), visit)
		if err == nil || errors.Is(err, ErrTemplateFailed) {
			t.Fatalf("\nwanted:\na wordlist error\ngot:\n%v", err)
		}
	})

	t.Run("should stop when its context is done", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := (&Manager{}).ForEachHead(ctx, headsRun("GET /?@@x@@ HTTP/1.1\r\nHost: h\r\n\r\n", domain.ArmoryAttackHarpoon, "a"), func(string) error { return nil })
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", context.Canceled, err)
		}
	})
}
