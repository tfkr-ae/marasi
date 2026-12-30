package armory

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

func TestArmoryTemplate_H2ContentLength(t *testing.T) {
	t.Run("should update content-length in place for shorter, longer, multi-byte, and empty payloads", func(t *testing.T) {
		raw := "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-type: text/plain\r\ncontent-length: 5\r\nx-after: keep\r\n\r\n@@hello@@"
		tmpl, err := parseFramedTemplate(raw, stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		tests := []struct {
			name    string
			payload string
			wantCL  string
		}{
			{name: "should shrink content-length for a shorter payload", payload: "hi", wantCL: "2"},
			{name: "should keep content-length for an equal-length payload", payload: "world", wantCL: "5"},
			{name: "should grow content-length for a longer payload", payload: "hello world!", wantCL: "12"},
			{name: "should count UTF-8 bytes for multi-byte characters", payload: "héllo 🌍", wantCL: "11"},
			{name: "should set content-length to zero when an empty payload empties the body", payload: "", wantCL: "0"},
			{name: "should count blank lines inside the body as body bytes", payload: "a\r\n\r\nb", wantCL: "6"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := tmpl.render(map[int]string{0: tt.payload})
				if err != nil {
					t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
				}
				want := "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-type: text/plain\r\ncontent-length: " + tt.wantCL + "\r\nx-after: keep\r\n\r\n" + tt.payload
				if got != want {
					t.Fatalf("\nwanted:\n%q\ngot:\n%q", want, got)
				}
			})
		}
	})

	t.Run("should update content-length when an empty fallback body grows", func(t *testing.T) {
		raw := "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 0\r\n\r\n@@@@"
		tmpl, err := parseFramedTemplate(raw, stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		got, err := tmpl.render(map[int]string{0: "abc"})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		want := "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 3\r\n\r\nabc"
		if got != want {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", want, got)
		}
	})

	t.Run("should preserve field name case, spacing, position, and LF line endings", func(t *testing.T) {
		tests := []struct {
			name    string
			raw     string
			payload string
			want    string
		}{
			{
				name:    "should preserve LF endings and mixed-case header name",
				raw:     "POST /lf HTTP/2\n:authority: example.com\nContent-Length: 5\nx-after: 1\n\n@@hello@@",
				payload: "longer body",
				want:    "POST /lf HTTP/2\n:authority: example.com\nContent-Length: 11\nx-after: 1\n\nlonger body",
			},
			{
				name:    "should preserve no space after the colon",
				raw:     "POST /nospace HTTP/2\r\n:authority: example.com\r\nCONTENT-LENGTH:5\r\n\r\n@@hello@@",
				payload: "longer body",
				want:    "POST /nospace HTTP/2\r\n:authority: example.com\r\nCONTENT-LENGTH:11\r\n\r\nlonger body",
			},
			{
				name:    "should update when direct Go template payload syntax is in the body",
				raw:     "POST /direct HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\n\r\n{{.Payload 0 \"hello\"}}",
				payload: "longer body",
				want:    "POST /direct HTTP/2\r\n:authority: example.com\r\ncontent-length: 11\r\n\r\nlonger body",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				tmpl, err := parseFramedTemplate(tt.raw, stream.FramingNone)
				if err != nil {
					t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
				}
				got, err := tmpl.render(map[int]string{0: tt.payload})
				if err != nil {
					t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
				}
				if got != tt.want {
					t.Fatalf("\nwanted:\n%q\ngot:\n%q", tt.want, got)
				}
			})
		}
	})

	t.Run("should track content-length when earlier positions or uuid change its byte offset", func(t *testing.T) {
		raw := "POST /items/@@1@@ HTTP/2\r\n:authority: example.com\r\nx-req: {{uuid}}\r\nx-hdr: @@a@@\r\ncontent-length: 5\r\n\r\n@@hello@@"
		tmpl, err := parseFramedTemplate(raw, stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}

		got, err := tmpl.render(map[int]string{0: "123456", 1: "long-header-value", 2: "hello world"})
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if !strings.Contains(got, "\r\nx-hdr: long-header-value\r\ncontent-length: 11\r\n\r\nhello world") {
			t.Fatalf("\nwanted:\nupdated content-length 11 after shifted header\ngot:\n%q", got)
		}
	})

	t.Run("should send as typed when the fallback template is not eligible", func(t *testing.T) {
		tests := []struct {
			name     string
			raw      string
			payloads map[int]string
			want     string
		}{
			{
				name:     "should keep a wrong fallback content-length",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 10\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "longer payload"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 10\r\n\r\nlonger payload",
			},
			{
				name:     "should keep several matching content-length fields",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\ncontent-length: 5\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\ncontent-length: 5\r\n\r\nlonger",
			},
			{
				name:     "should keep several differing content-length fields",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\nContent-Length: 99\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\nContent-Length: 99\r\n\r\nlonger",
			},
			{
				name:     "should keep a signed content-length value",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: +5\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: +5\r\n\r\nlonger",
			},
			{
				name:     "should keep a leading-zero content-length value",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 05\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 05\r\n\r\nlonger",
			},
			{
				name:     "should keep a content-length value with extra leading space",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length:  5\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length:  5\r\n\r\nlonger",
			},
			{
				name:     "should keep a content-length value with trailing space",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5 \r\n\r\n@@hello@@",
				payloads: map[int]string{0: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5 \r\n\r\nlonger",
			},
			{
				name:     "should keep a content-length value with a tab",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: \t5\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: \t5\r\n\r\nlonger",
			},
			{
				name:     "should keep a non-numeric content-length value",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5, 5\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5, 5\r\n\r\nlonger",
			},
			{
				name:     "should keep content-length untouched when transfer-encoding is present",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\nTransfer-Encoding: chunked\r\ncontent-length: 5\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\nTransfer-Encoding: chunked\r\ncontent-length: 5\r\n\r\nlonger",
			},
			{
				name:     "should not add content-length when the template has none",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\n\r\nlonger",
			},
			{
				name:     "should keep a payload position inside the content-length value",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: @@5@@\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "99", 1: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 99\r\n\r\nlonger",
			},
			{
				name:     "should keep a partial payload position inside the content-length value",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 1@@2@@\r\n\r\n@@twelve bytes@@",
				payloads: map[int]string{0: "9", 1: "short"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 19\r\n\r\nshort",
			},
			{
				name:     "should keep direct Go template payload syntax inside the content-length value",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: {{.Payload 0 \"5\"}}\r\n\r\n{{.Payload 1 \"hello\"}}",
				payloads: map[int]string{0: "0", 1: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 0\r\n\r\nlonger",
			},
			{
				name:     "should keep an empty payload position abutting the end of the content-length value",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5@@@@\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "0", 1: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 50\r\n\r\nlonger",
			},
			{
				name:     "should keep an empty payload position abutting the start of the content-length value",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: @@@@5\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "0", 1: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 05\r\n\r\nlonger",
			},
			{
				name:     "should keep a payload position inside the content-length field name",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-@@length@@: 5\r\n\r\n@@hello@@",
				payloads: map[int]string{1: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\n\r\nlonger",
			},
			{
				name:     "should keep an empty payload position abutting content-length at EOF with no blank line",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 0@@@@",
				payloads: map[int]string{0: "9"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 09",
			},
			{
				name:     "should keep a content-length line generated inside a payload position",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\nx-a: @@1\r\ncontent-length: 5\r\nx-b: 2@@\r\n\r\n@@hello@@",
				payloads: map[int]string{1: "longer"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\nx-a: 1\r\ncontent-length: 5\r\nx-b: 2\r\n\r\nlonger",
			},
			{
				name:     "should not mistake a literal content-length in the body for a fuzzed header",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: @@22@@\r\n\r\nx\r\ncontent-length: 22\r\n",
				payloads: map[int]string{0: "99"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 99\r\n\r\nx\r\ncontent-length: 22\r\n",
			},
			{
				name:     "should leave HTTP/1.1 templates unchanged during render",
				raw:      "POST /api HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "longer"},
				want:     "POST /api HTTP/1.1\r\nHost: example.com\r\nContent-Length: 5\r\n\r\nlonger",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				tmpl, err := parseFramedTemplate(tt.raw, stream.FramingNone)
				if err != nil {
					t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
				}
				got, err := tmpl.render(tt.payloads)
				if err != nil {
					t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
				}
				if got != tt.want {
					t.Fatalf("\nwanted:\n%q\ngot:\n%q", tt.want, got)
				}
			})
		}
	})

	t.Run("should handle payloads that inject header lines or a blank line without damaging payload bytes", func(t *testing.T) {
		tests := []struct {
			name     string
			raw      string
			payloads map[int]string
			want     string
		}{
			{
				name:     "should keep an injected regular header and update the template content-length",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\nx-a: @@1@@\r\ncontent-length: 5\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "1\r\nx-injected: yes", 1: "hello world"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\nx-a: 1\r\nx-injected: yes\r\ncontent-length: 11\r\n\r\nhello world",
			},
			{
				name:     "should leave the request untouched when a payload injects a second content-length",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\nx-a: @@1@@\r\ncontent-length: 5\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "1\r\ncontent-length: 99", 1: "hello world"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\nx-a: 1\r\ncontent-length: 99\r\ncontent-length: 5\r\n\r\nhello world",
			},
			{
				name:     "should leave the request untouched when a payload injects transfer-encoding",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\nx-a: @@1@@\r\ncontent-length: 5\r\n\r\n@@hello@@",
				payloads: map[int]string{0: "1\r\ntransfer-encoding: chunked", 1: "hello world"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\nx-a: 1\r\ntransfer-encoding: chunked\r\ncontent-length: 5\r\n\r\nhello world",
			},
			{
				name:     "should leave the request untouched when a blank line before content-length moves it into the body",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\nx-a: @@1@@\r\ncontent-length: 5\r\n\r\nhello",
				payloads: map[int]string{0: "1\r\n\r\nsmuggled"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\nx-a: 1\r\n\r\nsmuggled\r\ncontent-length: 5\r\n\r\nhello",
			},
			{
				name:     "should leave an LF head untouched when a trailing LF payload creates a blank line before content-length",
				raw:      "POST /api HTTP/2\n:authority: example.com\nx-a: @@1@@\ncontent-length: 5\n\nhello",
				payloads: map[int]string{0: "1\n"},
				want:     "POST /api HTTP/2\n:authority: example.com\nx-a: 1\n\ncontent-length: 5\n\nhello",
			},
			{
				name:     "should never overwrite a payload-injected content-length before an injected blank line",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\nx-a: @@1@@\r\ncontent-length: 5\r\n\r\nhello",
				payloads: map[int]string{0: "1\r\ncontent-length: 99\r\n\r\nsmuggled"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\nx-a: 1\r\ncontent-length: 99\r\n\r\nsmuggled\r\ncontent-length: 5\r\n\r\nhello",
			},
			{
				name:     "should update content-length to the full body when a blank line is injected after content-length",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\nx-a: @@1@@\r\n\r\nhello",
				payloads: map[int]string{0: "1\r\n\r\nsmuggled"},
				// Body read by readH2RequestText is "smuggled\r\n\r\nhello" (17 bytes).
				want: "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 17\r\nx-a: 1\r\n\r\nsmuggled\r\n\r\nhello",
			},
			{
				name:     "should update content-length when an LF blank line is injected after content-length in a CRLF head",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\nx-a: @@1@@\r\n\r\nhello",
				payloads: map[int]string{0: "1\n\nsmuggled"},
				// splitH2Text splits at the earlier "\n\n"; body is "smuggled\r\n\r\nhello" (17 bytes).
				want: "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 17\r\nx-a: 1\n\nsmuggled\r\n\r\nhello",
			},
			{
				name:     "should not touch a content-length that a payload injected after an injected blank line",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\nx-a: @@1@@\r\n\r\nhello",
				payloads: map[int]string{0: "1\r\n\r\ncontent-length: 99\r\nsmuggled"},
				// Body is "content-length: 99\r\nsmuggled\r\n\r\nhello" (37 bytes).
				want: "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 37\r\nx-a: 1\r\n\r\ncontent-length: 99\r\nsmuggled\r\n\r\nhello",
			},
			{
				name:     "should leave the request untouched when a payload after content-length injects a second content-length before a blank line",
				raw:      "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\nx-a: @@1@@\r\n\r\nhello",
				payloads: map[int]string{0: "1\r\ncontent-length: 99\r\n\r\nsmuggled"},
				want:     "POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\nx-a: 1\r\ncontent-length: 99\r\n\r\nsmuggled\r\n\r\nhello",
			},
			{
				name:     "should leave the request untouched when a payload in the request line injects content-length and a blank line",
				raw:      "POST /@@p@@ HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\n\r\nhello",
				payloads: map[int]string{0: "x HTTP/2\r\ncontent-length: 99\r\n\r\nbody"},
				want:     "POST /x HTTP/2\r\ncontent-length: 99\r\n\r\nbody HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\n\r\nhello",
			},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				tmpl, err := parseFramedTemplate(tt.raw, stream.FramingNone)
				if err != nil {
					t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
				}
				got, err := tmpl.render(tt.payloads)
				if err != nil {
					t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
				}
				if got != tt.want {
					t.Fatalf("\nwanted:\n%q\ngot:\n%q", tt.want, got)
				}
			})
		}
	})

	t.Run("should reject user templates that call the internal content-length marker", func(t *testing.T) {
		_, err := parseFramedTemplate(`POST / HTTP/2`+"\r\n"+`:authority: example.com`+"\r\n"+`content-length: {{h2ContentLength $ "5"}}`+"\r\n\r\nhello", stream.FramingNone)
		if err == nil || !strings.Contains(err.Error(), `function "h2ContentLength" not defined`) {
			t.Fatalf("\nwanted:\nundefined function error\ngot:\n%v", err)
		}
	})

	t.Run("should queue updated HTTP/2 content-length values across a harpoon run", func(t *testing.T) {
		provider := &testAttackWordlistProvider{entries: []string{"a", "", "hello world", "é🌍"}}
		manager := &Manager{wordlists: provider}
		tmpl, err := parseFramedTemplate("POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 5\r\n\r\n@@hello@@", stream.FramingNone)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		exec := &execution{
			requests: make(chan string, 4),
			ctx:      context.Background(),
		}
		if err := manager.produceAttack(exec, tmpl, domain.ArmoryAttackHarpoon, []string{"words.txt"}); err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		close(exec.requests)
		var got []string
		for req := range exec.requests {
			got = append(got, req)
		}
		want := []string{
			"POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 1\r\n\r\na",
			"POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 0\r\n\r\n",
			"POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 11\r\n\r\nhello world",
			"POST /api HTTP/2\r\n:authority: example.com\r\ncontent-length: 6\r\n\r\né🌍",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", want, got)
		}
	})
}
