package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
)

func TestCompileWaypoints(t *testing.T) {
	t.Parallel()

	t.Run("should parse hosts lines, comments, blank lines, optional ports, IPv6, and preserve casing", func(t *testing.T) {
		input := "# Lab environment\r\n" +
			"10.0.0.5 App.Internal api.internal # shared ingress\r\n" +
			"\r" +
			"127.0.0.1:8443 app.internal:443\n" +
			"::1 ipv6-bare.internal\n" +
			"[::1]:9443 ipv6-port.internal:443\n" +
			"# 10.0.0.9 commented.internal\n"

		snap, err := domain.CompileWaypoints(input)
		if err != nil {
			t.Fatalf("\nwanted:\nvalid compilation\ngot:\n%v", err)
		}

		if strings.Contains(snap.Text(), "\r") {
			t.Fatalf("\nwanted:\nnormalized LF text\ngot:\n%q", snap.Text())
		}

		items := snap.Items()
		if len(items) != 5 {
			t.Fatalf("\nwanted:\n5 active waypoints\ngot:\n%d (%+v)", len(items), items)
		}

		// Exact host:port beats host-only; host-only preserves incoming port.
		for _, tc := range []struct {
			input string
			want  string
			ok    bool
		}{
			{"app.internal:443", "127.0.0.1:8443", true},
			{"APP.INTERNAL:443", "127.0.0.1:8443", true},
			{"App.Internal:80", "10.0.0.5:80", true},
			{"app.internal:8080", "10.0.0.5:8080", true},
			{"app.internal", "10.0.0.5", true},
			{"API.INTERNAL:443", "10.0.0.5:443", true},
			{"ipv6-bare.internal:443", "[::1]:443", true},
			{"ipv6-bare.internal", "::1", true},
			{"ipv6-port.internal:443", "[::1]:9443", true},
			{"ipv6-port.internal:80", "", false},
			{"commented.internal:443", "", false},
			{"unknown.internal:443", "", false},
		} {
			got, ok := snap.Resolve(tc.input)
			if ok != tc.ok || got != tc.want {
				t.Errorf("Resolve(%q)\nwanted:\n(%q, %v)\ngot:\n(%q, %v)", tc.input, tc.want, tc.ok, got, ok)
			}
		}
	})

	t.Run("should resolve multi-hop alias chains with exact-port-beats-host-only at every hop", func(t *testing.T) {
		input := strings.Join([]string{
			"10.0.0.5 lab-box",
			"10.0.0.9:9443 lab-box:9443",
			"lab-box app.internal api.internal",
			"lab-box:8443 app.internal:443",
			"lab-box:9443 api.internal:443",
		}, "\n")

		snap, err := domain.CompileWaypoints(input)
		if err != nil {
			t.Fatalf("\nwanted:\nvalid chain\ngot:\n%v", err)
		}

		for _, tc := range []struct {
			input string
			want  string
		}{
			{"app.internal:443", "10.0.0.5:8443"},
			{"app.internal:80", "10.0.0.5:80"},
			{"app.internal", "10.0.0.5"},
			{"api.internal:443", "10.0.0.9:9443"},
			{"api.internal:8080", "10.0.0.5:8080"},
		} {
			got, ok := snap.Resolve(tc.input)
			if !ok || got != tc.want {
				t.Errorf("Resolve(%q)\nwanted:\n(%q, true)\ngot:\n(%q, %v)", tc.input, tc.want, got, ok)
			}
		}
	})

	t.Run("should reject malformed lines with line-numbered errors", func(t *testing.T) {
		input := strings.Join([]string{
			"10.0.0.5",
			"https://10.0.0.5 app.internal",
			"10.0.0.5 app.internal/path",
			"10.0.0.5:70000 app.internal",
			"10.0.0.5:0 app.internal",
			"10.0.0.5 *.internal",
			"127.0.0.999 bad-ip.internal",
		}, "\n")

		_, err := domain.CompileWaypoints(input)
		var valErr *domain.WaypointValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("\nwanted:\nWaypointValidationError\ngot:\n%v", err)
		}
		if len(valErr.Errors) != 7 {
			t.Fatalf("\nwanted:\n7 line errors\ngot:\n%d: %+v", len(valErr.Errors), valErr.Errors)
		}
		for i, lineErr := range valErr.Errors {
			if lineErr.Line != i+1 {
				t.Errorf("error[%d]:\nwanted:\nline %d\ngot:\nline %d (%s)", i, i+1, lineErr.Line, lineErr.Message)
			}
		}
	})

	t.Run("should reject case-insensitive duplicate keys naming both lines", func(t *testing.T) {
		input := "10.0.0.5 App.Internal\n# comment\n10.0.0.6 app.internal\n"
		_, err := domain.CompileWaypoints(input)
		var valErr *domain.WaypointValidationError
		if !errors.As(err, &valErr) {
			t.Fatalf("\nwanted:\nWaypointValidationError\ngot:\n%v", err)
		}
		if len(valErr.Errors) != 1 || valErr.Errors[0].Line != 3 || !strings.Contains(valErr.Errors[0].Message, "line 1") {
			t.Fatalf("\nwanted:\nline 3 duplicate referencing line 1\ngot:\n%+v", valErr.Errors)
		}
	})

	t.Run("should reject self-loops and multi-hop cycles naming the cycle", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			input    string
			wantLine int
			wantSub  string
		}{
			{
				name:     "direct host self-loop",
				input:    "app.internal app.internal\n",
				wantLine: 1,
				wantSub:  "app.internal -> app.internal",
			},
			{
				name:     "port-changing host-only self-loop",
				input:    "app.internal:8443 app.internal\n",
				wantLine: 1,
				wantSub:  "app.internal:8443",
			},
			{
				name:     "two-hop cycle across lines",
				input:    "b.internal a.internal\n# spacer\na.internal b.internal\n",
				wantLine: 3,
				wantSub:  "lines 1, 3",
			},
			{
				name:     "mixed host-only and port-specific cycle",
				input:    "b.internal a.internal\na.internal b.internal:443\n",
				wantLine: 2,
				wantSub:  "443",
			},
		} {
			t.Run("should reject "+tc.name, func(t *testing.T) {
				_, err := domain.CompileWaypoints(tc.input)
				var valErr *domain.WaypointValidationError
				if !errors.As(err, &valErr) || len(valErr.Errors) == 0 {
					t.Fatalf("\nwanted:\nWaypointValidationError\ngot:\n%v", err)
				}
				if valErr.Errors[0].Line != tc.wantLine || !strings.Contains(valErr.Errors[0].Message, tc.wantSub) {
					t.Fatalf("\nwanted:\nline %d containing %q\ngot:\n%+v", tc.wantLine, tc.wantSub, valErr.Errors)
				}
			})
		}
	})

	t.Run("should allow non-cyclic same-host port remapping", func(t *testing.T) {
		snap, err := domain.CompileWaypoints("127.0.0.1:8443 127.0.0.1:443\n")
		if err != nil {
			t.Fatalf("\nwanted:\nvalid port remap\ngot:\n%v", err)
		}
		got, ok := snap.Resolve("127.0.0.1:443")
		if !ok || got != "127.0.0.1:8443" {
			t.Fatalf("\nwanted:\n127.0.0.1:8443\ngot:\n(%q, %v)", got, ok)
		}
	})
}

func TestSurgicalWaypointTextEdits(t *testing.T) {
	t.Parallel()

	t.Run("should add, split-update, and remove without losing comments or siblings", func(t *testing.T) {
		base := "# env\n10.0.0.5 app.internal api.internal web.internal # trio\n"

		added, err := domain.AddWaypointToText(base, "db.internal:5432", "10.0.0.9:5432")
		if err != nil {
			t.Fatalf("AddWaypointToText: %v", err)
		}
		wantAdded := base + "10.0.0.9:5432 db.internal:5432\n"
		if added != wantAdded {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", wantAdded, added)
		}

		// Split middle host off multi-host line.
		updated, changed, err := domain.UpdateWaypointInText(added, "API.INTERNAL", "10.0.0.7")
		if err != nil || !changed {
			t.Fatalf("\nwanted:\nchanged=true, nil error\ngot:\nchanged=%v err=%v", changed, err)
		}
		wantUpdated := "# env\n10.0.0.5 app.internal web.internal # trio\n10.0.0.7 api.internal\n10.0.0.9:5432 db.internal:5432\n"
		if updated != wantUpdated {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", wantUpdated, updated)
		}

		// Remove first host off remaining multi-host line keeps sibling and comment.
		removed, err := domain.RemoveWaypointFromText(updated, "app.internal")
		if err != nil {
			t.Fatalf("RemoveWaypointFromText: %v", err)
		}
		wantRemoved := "# env\n10.0.0.5 web.internal # trio\n10.0.0.7 api.internal\n10.0.0.9:5432 db.internal:5432\n"
		if removed != wantRemoved {
			t.Fatalf("\nwanted:\n%q\ngot:\n%q", wantRemoved, removed)
		}
	})
}
