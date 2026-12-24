package domain

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestLaunchTargetNormalize(t *testing.T) {
	t.Parallel()

	t.Run("should default port to 443 for TLS and 80 for plain", func(t *testing.T) {
		tlsTarget, err := (LaunchTarget{Host: "example.com", TLS: true}).Normalize()
		if err != nil {
			t.Fatalf("Normalize() returned unexpected error: %v", err)
		}
		if !reflect.DeepEqual(tlsTarget, LaunchTarget{Host: "example.com", Port: 443, TLS: true}) {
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
		if !reflect.DeepEqual(plainTarget, LaunchTarget{Host: "example.com", Port: 80, TLS: false}) {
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
		if !reflect.DeepEqual(target, want) {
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

func TestLaunchConnectionOptionsValidate(t *testing.T) {
	t.Parallel()

	t.Run("should normalize target and accept default protocol", func(t *testing.T) {
		opts, err := (LaunchConnectionOptions{
			Target: LaunchTarget{Host: "example.com", TLS: true, SNI: "front.example"},
			Name:   "front-conn",
		}).Normalize()
		if err != nil {
			t.Fatalf("Normalize() unexpected error: %v", err)
		}
		if opts.Target.Port != 443 || opts.Target.Host != "example.com" || !opts.Target.TLS || opts.Target.SNI != "front.example" {
			t.Fatalf("unexpected normalized target: %+v", opts.Target)
		}
		if opts.Name != "front-conn" || opts.Protocol != LaunchConnectionProtocolDefault {
			t.Fatalf("unexpected options: %+v", opts)
		}
	})

	t.Run("should reject invalid target and unknown protocols", func(t *testing.T) {
		if _, err := (LaunchConnectionOptions{Target: LaunchTarget{Host: ""}}).Normalize(); !errors.Is(err, ErrInvalidLaunchTarget) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrInvalidLaunchTarget, err)
		}
		if _, err := (LaunchConnectionOptions{
			Target:   LaunchTarget{Host: "127.0.0.1", Port: 80},
			Protocol: LaunchConnectionProtocol("http3"),
		}).Normalize(); !errors.Is(err, ErrInvalidLaunchConnection) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrInvalidLaunchConnection, err)
		}
	})

	t.Run("should expose distinct sentinel errors and constants", func(t *testing.T) {
		sentinels := []error{
			ErrLaunchConnectionNotFound,
			ErrLaunchConnectionClosed,
			ErrLaunchConnectionBusy,
			ErrLaunchConnectionProtocolMismatch,
			ErrInvalidLaunchConnection,
		}
		for i := range sentinels {
			if sentinels[i] == nil {
				t.Fatalf("sentinel %d is nil", i)
			}
			for j := i + 1; j < len(sentinels); j++ {
				if errors.Is(sentinels[i], sentinels[j]) {
					t.Fatalf("sentinels %v and %v should be distinct", sentinels[i], sentinels[j])
				}
			}
		}
		if LaunchConnectionOpen != "open" || LaunchConnectionClosed != "closed" {
			t.Fatalf("unexpected states: %q %q", LaunchConnectionOpen, LaunchConnectionClosed)
		}
		reasons := []LaunchConnectionCloseReason{
			LaunchConnectionReasonUser,
			LaunchConnectionReasonOriginClosed,
			LaunchConnectionReasonRouteSwapped,
			LaunchConnectionReasonCancelled,
			LaunchConnectionReasonInterrupted,
		}
		wantReasons := []LaunchConnectionCloseReason{"user", "origin_closed", "route_swapped", "cancelled", "interrupted"}
		if !reflect.DeepEqual(reasons, wantReasons) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", wantReasons, reasons)
		}
	})
}

func TestLaunchTargetALPN(t *testing.T) {
	t.Parallel()

	t.Run("should keep the list in order and tell an empty one from none", func(t *testing.T) {
		t.Parallel()
		for _, alpn := range [][]string{nil, {}, {"h2", "http/1.1", "h2"}, {strings.Repeat("a", 255)}} {
			target, err := (LaunchTarget{Host: "example.com", TLS: true, ALPN: alpn}).Normalize()
			if err != nil || !reflect.DeepEqual(target.ALPN, alpn) {
				t.Fatalf("\nwanted:\n%#v\ngot:\n%#v %v", alpn, target.ALPN, err)
			}
			if got, ok := target.Metadata()["alpn"]; ok != (alpn != nil) || ok && !reflect.DeepEqual(got, alpn) {
				t.Fatalf("metadata\nwanted:\n%#v\ngot:\n%#v", alpn, got)
			}
		}
	})

	t.Run("should refuse a list without TLS and names a handshake cannot carry", func(t *testing.T) {
		t.Parallel()
		for name, target := range map[string]LaunchTarget{
			"no TLS":            {ALPN: []string{"h2"}},
			"empty, no TLS":     {ALPN: []string{}},
			"empty name":        {TLS: true, ALPN: []string{"h2", ""}},
			"name too long":     {TLS: true, ALPN: []string{strings.Repeat("a", 256)}},
			"space":             {TLS: true, ALPN: []string{"h2", " http/1.1"}},
			"control character": {TLS: true, ALPN: []string{"h2\n"}},
			"not ASCII":         {TLS: true, ALPN: []string{"h\u00b2"}},
			"list too long":     {TLS: true, ALPN: slices.Repeat([]string{strings.Repeat("a", 255)}, 129)},
		} {
			target.Host = "example.com"
			if _, err := target.Normalize(); !errors.Is(err, ErrInvalidLaunchALPN) || !errors.Is(err, ErrInvalidLaunchTarget) {
				t.Fatalf("%s\nwanted:\n%v\ngot:\n%v", name, ErrInvalidLaunchALPN, err)
			}
		}
	})

	t.Run("should refuse a list on an h2 launch connection", func(t *testing.T) {
		t.Parallel()
		_, err := (LaunchConnectionOptions{
			Target:   LaunchTarget{Host: "example.com", TLS: true, ALPN: []string{"h2"}},
			Protocol: LaunchConnectionProtocolH2,
		}).Normalize()
		if !errors.Is(err, ErrInvalidLaunchConnection) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", ErrInvalidLaunchConnection, err)
		}
	})
}
