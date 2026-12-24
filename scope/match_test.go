package scope

import (
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

func TestParseCheckURL(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name  string
		input string
		want  string // the URL the rules see, or "" when it does not parse
	}{
		{"a host", "example.com", "https://example.com"},
		{"a host with no dot", "intranet", "https://intranet"},
		{"a host and path", "example.com/x", "https://example.com/x"},
		{"a host and port", "example.com:443", "https://example.com:443"},
		{"a host, port and path", "example.com:443/x", "https://example.com:443/x"},
		{"a host, port and query", "example.com:443?q=1", "https://example.com:443?q=1"},
		{"a host, port and fragment", "example.com:443#top", "https://example.com:443#top"},
		{"surrounding space", "  example.com:443/x\t", "https://example.com:443/x"},
		{"localhost and a port", "localhost:8080", "https://localhost:8080"},
		{"a host with no dot and a port", "intranet:8080/x", "https://intranet:8080/x"},
		{"an IPv4 address and port", "127.0.0.1:8080/x", "https://127.0.0.1:8080/x"},
		{"an IPv6 address and port", "[::1]:8443", "https://[::1]:8443"},
		{"a URL in the query of a host", "example.com/x?next=https://a.example/", "https://example.com/x?next=https://a.example/"},
		{"a URL in the query of a host and port", "example.com:443/x?next=https://a.example/", "https://example.com:443/x?next=https://a.example/"},
		{"an http URL", "http://example.com:443/x", "http://example.com:443/x"},
		{"a WebSocket URL", "wss://example.com/x", "wss://example.com/x"},
		{"a mailto URL", "mailto:a@example.com", "mailto:a@example.com"},
		{"a tel URL whose number is no port", "tel:5551234", "tel:5551234"},
		{"a scheme and a path", "file:/etc/hosts", "file:/etc/hosts"},
		{"an empty input", " ", ""},
		{"an empty scheme", "://example.com", ""},
		{"a URL with a scheme that does not parse", "https://%zz", ""},
	} {
		t.Run("should read "+test.name, func(t *testing.T) {
			got := ""
			if parsed, ok := ParseCheckURL(test.input); ok {
				got = parsed.String()
			}
			if got != test.want {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q", test.want, got)
			}
		})
	}
}

func TestRuleForURLWithAPortAndNoScheme(t *testing.T) {
	t.Parallel()

	parsed, ok := ParseCheckURL("example.com:8443/admin")
	if !ok {
		t.Fatal("wanted the URL to parse")
	}
	if rule := RuleForURL(parsed, domain.ScopeExclude); rule.Host != `example\.com` || rule.Path != "/admin(/.*)?" {
		t.Fatalf("\nwanted:\na rule for example.com and /admin\ngot:\n%+v", rule)
	}
}
