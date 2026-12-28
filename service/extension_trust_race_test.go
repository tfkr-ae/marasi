package service

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

// onNextExtensionLoad runs hook once, while the next extension is loading its
// Lua and after its approval was checked.
func onNextExtensionLoad(lifecycle *ProjectLifecycle, hook func()) {
	ran := false
	lifecycle.extensionOptions = append(lifecycle.extensionOptions, func(*extensions.Runtime) error {
		if !ran {
			ran = true
			hook()
		}
		return nil
	})
}

func TestExtensionTrustRevokedDuringLoad(t *testing.T) {
	t.Parallel()

	assertStopped := func(t *testing.T, server *Server, id string) {
		t.Helper()
		got := readTestExtension(t, server, id)
		if got.Status != domain.ExtensionStatusUntrusted || got.TrustReason != domain.TrustReasonUntrustedDigest || got.ExtensionToken != "" {
			t.Fatalf("\nwanted:\nuntrusted (untrusted_digest)\ngot:\n%+v", got)
		}
		assertExtensionRoute(t, server, id, http.StatusConflict, "extension_untrusted")
	}

	t.Run("should stop an approved package that is being installed", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, _, _ := newProjectOpenServer(t)
		first := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/live", "1.0.0"))
		requireStatus(t, requestControlAPI(server, http.MethodDelete, "/extensions/"+first.ID.String(), ""), http.StatusOK)

		revoked := make(chan int, 1)
		onNextExtensionLoad(lifecycle, func() {
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				revoked <- requestControlAPI(server, http.MethodDelete, "/extensions/trust/"+first.Digest, "").Code
			}()
			// The revocation may have to wait for the install, so do not insist.
			select {
			case <-finished:
			case <-time.After(300 * time.Millisecond):
			}
		})
		id := installTestArchive(t, server, reviewedPackage("tfkr/live", "1.0.0")).ID.String()
		if got := <-revoked; got != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d", got)
		}
		assertStopped(t, server, id)
	})

	t.Run("should stop an approved package in a project that is opening", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, dir, current := newProjectOpenServer(t)
		installed := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/live", "1.0.0"))
		if err := lifecycle.Open(context.Background(), canonicalProjectPath(t, filepath.Join(dir, "other.marasi"))); err != nil {
			t.Fatal(err)
		}
		status := 0
		onNextExtensionLoad(lifecycle, func() {
			status = requestControlAPI(server, http.MethodDelete, "/extensions/trust/"+installed.Digest, "").Code
		})
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		if status != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d", status)
		}
		assertStopped(t, server, installed.ID.String())
	})
}

func TestExtensionApprovalWriteFailure(t *testing.T) {
	t.Parallel()

	// failApprovals makes every approval written to marasi.db fail until the
	// returned function is called.
	failApprovals := func(t *testing.T, lifecycle *ProjectLifecycle) (restore func()) {
		t.Helper()
		store, err := lifecycle.LocalStore(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		raw, err := sqlx.Open("sqlite", store.DBPath()+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = raw.Close() })
		raw.MustExec(`CREATE TRIGGER fail_approval BEFORE INSERT ON trusted_packages BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
		return func() { raw.MustExec(`DROP TRIGGER fail_approval`) }
	}

	for _, tc := range []struct {
		name    string
		enabled bool
	}{
		{"should keep the running version and its approval", true},
		{"should keep a disabled version and its approval", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server, lifecycle, dir, current := newProjectOpenServer(t)
			first := permittedPackage("tfkr/live", "1.0.0", `["scope:read"]`)
			first["routes.lua"] = `local v = require("version") return { version = { readonly = true, handler = function() return v end } }`
			first["lib/version.lua"] = `return "1.0.0"`
			id := decodeReplacement(t, pushApproved(t, server, first)).ID.String()
			if !tc.enabled {
				requireStatus(t, requestControlAPI(server, http.MethodPost, "/extensions/"+id+"/enable", `{"enabled":false}`), http.StatusOK)
			}
			before := requestControlAPI(server, http.MethodGet, "/extensions/"+id, "").Body.String()
			trusted := requestControlAPI(server, http.MethodGet, "/extensions/trust", "").Body.String()
			events := connectServiceEvents(t, server)

			restore := failApprovals(t, lifecycle)
			requireStatus(t, pushApproved(t, server, reviewedPackage("tfkr/live", "2.0.0")), http.StatusInternalServerError)
			assertUnchanged := func() {
				t.Helper()
				if after := requestControlAPI(server, http.MethodGet, "/extensions/"+id, "").Body.String(); after != before {
					t.Fatalf("\nwanted:\n%s\ngot:\n%s", before, after)
				}
				if after := requestControlAPI(server, http.MethodGet, "/extensions/trust", "").Body.String(); after != trusted {
					t.Fatalf("\nwanted:\n%s\ngot:\n%s", trusted, after)
				}
				if tc.enabled {
					assertExtensionRoute(t, server, id, http.StatusOK, "1.0.0")
				}
			}
			assertUnchanged()
			for _, next := range []string{canonicalProjectPath(t, filepath.Join(dir, "other.marasi")), current} {
				if err := lifecycle.Open(context.Background(), next); err != nil {
					t.Fatal(err)
				}
			}
			assertUnchanged()

			restore()
			decodeReplacement(t, pushApproved(t, server, reviewedPackage("tfkr/live", "3.0.0")))
			for {
				event := nextHTTPServiceEvent(t, events)
				if !strings.HasPrefix(event.name, "extension.") {
					continue
				}
				if event.name != "extension.updated" || !strings.Contains(string(event.data), `"version":"3.0.0"`) {
					t.Fatalf("\nwanted:\nno extension event before 3.0.0\ngot:\n%s %s", event.name, event.data)
				}
				break
			}
		})
	}

	t.Run("should install nothing when a first version cannot be approved", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, _, _ := newProjectOpenServer(t)
		restore := failApprovals(t, lifecycle)
		requireStatus(t, pushApproved(t, server, reviewedPackage("tfkr/live", "1.0.0")), http.StatusInternalServerError)
		if list := requestControlAPI(server, http.MethodGet, "/extensions", "").Body.String(); strings.Contains(list, "tfkr/live") {
			t.Fatalf("\nwanted:\nnothing installed\ngot:\n%s", list)
		}
		restore()
		id := decodeReplacement(t, pushApproved(t, server, reviewedPackage("tfkr/live", "1.0.0"))).ID.String()
		assertExtensionRoute(t, server, id, http.StatusOK, "1.0.0")
	})
}
