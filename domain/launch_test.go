package domain

import (
	"errors"
	"reflect"
	"testing"
)

func TestLaunchTargetNormalize(t *testing.T) {
	t.Parallel()

	t.Run("should default port to 443 for TLS and 80 for plain", func(t *testing.T) {
		tlsTarget, err := (LaunchTarget{Host: "example.com", TLS: true}).Normalize()
		if err != nil {
			t.Fatalf("Normalize() returned unexpected error: %v", err)
		}
		if tlsTarget != (LaunchTarget{Host: "example.com", Port: 443, TLS: true}) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", LaunchTarget{Host: "example.com", Port: 443, TLS: true}, tlsTarget)
		}
		if got := tlsTarget.HostPort(); got != "example.com:443" {
			t.Fatalf("HostPort()\nwanted:\nexample.com:443\ngot:\n%q", got)
		}
		if got := tlsTarget.Scheme(); got != "https" {
			t.Fatalf("Scheme()\nwanted:\nhttps\ngot:\n%q", got)
		}

		plainTarget, err := (LaunchTarget{Host: "example.com", TLS: false}).Normalize()
		if err != nil {
			t.Fatalf("Normalize() returned unexpected error: %v", err)
		}
		if plainTarget != (LaunchTarget{Host: "example.com", Port: 80, TLS: false}) {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", LaunchTarget{Host: "example.com", Port: 80, TLS: false}, plainTarget)
		}
		if got := plainTarget.HostPort(); got != "example.com:80" {
			t.Fatalf("HostPort()\nwanted:\nexample.com:80\ngot:\n%q", got)
		}
		if got := plainTarget.Scheme(); got != "http" {
			t.Fatalf("Scheme()\nwanted:\nhttp\ngot:\n%q", got)
		}
	})

	t.Run("should preserve explicit port, IPv6 host, and SNI", func(t *testing.T) {
		target, err := (LaunchTarget{Host: "[::1]", Port: 8443, TLS: true, SNI: "front.example"}).Normalize()
		if err != nil {
			t.Fatalf("Normalize() returned unexpected error: %v", err)
		}
		want := LaunchTarget{Host: "::1", Port: 8443, TLS: true, SNI: "front.example"}
		if target != want {
			t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", want, target)
		}
		if got := target.HostPort(); got != "[::1]:8443" {
			t.Fatalf("HostPort()\nwanted:\n[::1]:8443\ngot:\n%q", got)
		}
		wantMeta := map[string]any{
			"host": "::1",
			"port": 8443,
			"tls":  true,
			"sni":  "front.example",
		}
		if got := target.Metadata(); !reflect.DeepEqual(got, wantMeta) {
			t.Fatalf("Metadata()\nwanted:\n%#v\ngot:\n%#v", wantMeta, got)
		}
	})

	t.Run("should omit empty sni from metadata", func(t *testing.T) {
		target, err := (LaunchTarget{Host: "127.0.0.1", Port: 8080, TLS: false}).Normalize()
		if err != nil {
			t.Fatalf("Normalize() returned unexpected error: %v", err)
		}
		wantMeta := map[string]any{
			"host": "127.0.0.1",
			"port": 8080,
			"tls":  false,
		}
		if got := target.Metadata(); !reflect.DeepEqual(got, wantMeta) {
			t.Fatalf("Metadata()\nwanted:\n%#v\ngot:\n%#v", wantMeta, got)
		}
	})

	t.Run("should reject invalid targets", func(t *testing.T) {
		cases := []struct {
			name   string
			target LaunchTarget
		}{
			{"empty host", LaunchTarget{Port: 443, TLS: true}},
			{"whitespace host", LaunchTarget{Host: "   ", Port: 443, TLS: true}},
			{"host with spaces", LaunchTarget{Host: "a b", Port: 80}},
			{"host with newline", LaunchTarget{Host: "example.com\r\n", Port: 80}},
			{"host with path", LaunchTarget{Host: "example.com/path", Port: 80}},
			{"host with port", LaunchTarget{Host: "example.com:8443", Port: 8443, TLS: true}},
			{"bracketed non-ip host", LaunchTarget{Host: "[example.com]", Port: 80}},
			{"negative port", LaunchTarget{Host: "example.com", Port: -1, TLS: false}},
			{"port above 65535", LaunchTarget{Host: "example.com", Port: 65536, TLS: false}},
			{"sni without tls", LaunchTarget{Host: "127.0.0.1", Port: 80, TLS: false, SNI: "front.example"}},
			{"sni with newline", LaunchTarget{Host: "127.0.0.1", Port: 443, TLS: true, SNI: "front.example\r\n"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := tc.target.Normalize(); !errors.Is(err, ErrInvalidLaunchTarget) {
					t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrInvalidLaunchTarget, err)
				}
			})
		}
	})
}
