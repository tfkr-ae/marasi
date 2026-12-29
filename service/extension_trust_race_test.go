package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tfkr-ae/marasi"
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
		assertExtensionRoute(t, server, id, http.StatusConflict, "rig_untrusted")
	}

	t.Run("should stop an approved package that is being installed", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, _, _ := newProjectOpenServer(t)
		first := installAndApproveTestPackage(t, server, reviewedPackage("tfkr/live", "1.0.0"))
		requireStatus(t, requestControlAPI(server, http.MethodDelete, "/rigs/"+first.ID.String(), ""), http.StatusOK)

		revoked := make(chan int, 1)
		onNextExtensionLoad(lifecycle, func() {
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				revoked <- requestControlAPI(server, http.MethodDelete, "/rigs/trust/"+first.Digest, "").Code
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
			status = requestControlAPI(server, http.MethodDelete, "/rigs/trust/"+installed.Digest, "").Code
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
				requireStatus(t, requestControlAPI(server, http.MethodPost, "/rigs/"+id+"/enable", `{"enabled":false}`), http.StatusOK)
			}
			before := requestControlAPI(server, http.MethodGet, "/rigs/"+id, "").Body.String()
			trusted := requestControlAPI(server, http.MethodGet, "/rigs/trust", "").Body.String()
			events := connectServiceEvents(t, server)

			restore := failApprovals(t, lifecycle)
			requireStatus(t, pushApproved(t, server, reviewedPackage("tfkr/live", "2.0.0")), http.StatusInternalServerError)
			assertUnchanged := func() {
				t.Helper()
				if after := requestControlAPI(server, http.MethodGet, "/rigs/"+id, "").Body.String(); after != before {
					t.Fatalf("\nwanted:\n%s\ngot:\n%s", before, after)
				}
				if after := requestControlAPI(server, http.MethodGet, "/rigs/trust", "").Body.String(); after != trusted {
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
				if !strings.HasPrefix(event.name, "rig.") {
					continue
				}
				if event.name != "rig.updated" || !strings.Contains(string(event.data), `"version":"3.0.0"`) {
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
		if list := requestControlAPI(server, http.MethodGet, "/rigs", "").Body.String(); strings.Contains(list, "tfkr/live") {
			t.Fatalf("\nwanted:\nnothing installed\ngot:\n%s", list)
		}
		restore()
		id := decodeReplacement(t, pushApproved(t, server, reviewedPackage("tfkr/live", "1.0.0"))).ID.String()
		assertExtensionRoute(t, server, id, http.StatusOK, "1.0.0")
	})
}

func TestCheckpointTrustRevokedDuringOpen(t *testing.T) {
	t.Parallel()

	const customScript = "function interceptRequest(req) return req:path() == '/revoked-trap' end\n"

	saveCustomScript := func(t *testing.T, server *Server) checkpointScriptPayload {
		t.Helper()
		body, err := json.Marshal(map[string]string{"lua_content": customScript})
		if err != nil {
			t.Fatal(err)
		}
		res := requestControlAPI(server, http.MethodPut, "/checkpoint/script", string(body))
		requireStatus(t, res, http.StatusOK)
		var saved checkpointScriptPayload
		decodeResponse(t, res, &saved)
		if saved.ScriptStatus != domain.CheckpointScriptStatusReady || saved.IsDefault {
			t.Fatalf("\nwanted:\nready non-default checkpoint script\ngot:\n%+v", saved)
		}
		return saved
	}

	onNextPrepare := func(lifecycle *ProjectLifecycle, hook func(marasi.ProjectResources)) {
		prev := lifecycle.prepare
		ran := false
		lifecycle.prepare = func(ctx context.Context, path string) (marasi.ProjectResources, error) {
			resources, err := prev(ctx, path)
			if err != nil || ran {
				return resources, err
			}
			ran = true
			hook(resources)
			return resources, nil
		}
	}

	assertUntrustedAndStopped := func(t *testing.T, server *Server) {
		t.Helper()
		if server.proxy.CheckpointRuntime().LuaState != nil {
			t.Fatal("\nwanted:\nnil Checkpoint LuaState\ngot:\nnon-nil")
		}
		var script checkpointScriptPayload
		decodeResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint/script", ""), &script)
		if script.ScriptStatus != domain.CheckpointScriptStatusUntrusted || script.ScriptError != "" || script.IsDefault {
			t.Fatalf("\nwanted:\nuntrusted_script non-default with empty error\ngot:\n%+v", script)
		}
		var list struct {
			ScriptStatus domain.CheckpointScriptStatus `json:"script_status"`
			ScriptError  string                        `json:"script_error"`
		}
		decodeResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint", ""), &list)
		if list.ScriptStatus != domain.CheckpointScriptStatusUntrusted || list.ScriptError != "" {
			t.Fatalf("\nwanted:\nuntrusted_script in GET /checkpoint\ngot:\n%+v", list)
		}

		trapPair := marasi.NewTestPair(httptest.NewRequest(http.MethodGet, "https://example.com/revoked-trap", nil))
		if err := marasi.SetupRequestModifier(server.proxy, trapPair); err != nil {
			t.Fatal(err)
		}
		if err := marasi.CheckpointRequestModifier(server.proxy, trapPair); err != nil {
			t.Fatal(err)
		}
		if server.proxy.HasPendingCheckpoint() {
			t.Fatal("\nwanted:\nno predicate hold after checkpoint script revocation\ngot:\npending item")
		}
	}

	t.Run("should stop a Checkpoint script revoked while switching to its project", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, dir, current := newProjectOpenServer(t)
		saved := saveCustomScript(t, server)
		if err := lifecycle.Open(context.Background(), canonicalProjectPath(t, filepath.Join(dir, "other.marasi"))); err != nil {
			t.Fatal(err)
		}

		events := connectServiceEvents(t, server)
		revokeStatus := 0
		onNextPrepare(lifecycle, func(resources marasi.ProjectResources) {
			if resources.Checkpoint == nil || resources.Checkpoint.LuaState == nil {
				t.Error("expected prepareCheckpoint to have loaded the trusted VM before revocation")
			}
			revokeStatus = requestControlAPI(server, http.MethodDelete, "/rigs/trust/"+saved.Digest, "").Code
		})
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		if revokeStatus != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d", revokeStatus)
		}
		for {
			event := nextHTTPServiceEvent(t, events)
			if event.name == "project.opened" {
				break
			}
		}
		assertUntrustedAndStopped(t, server)
	})

	t.Run("should stop a Checkpoint script revoked while reopening after a failed restart", func(t *testing.T) {
		t.Parallel()
		server, lifecycle := newRestartServer(t, newRestartListener())
		server.EnableRestart(func(context.Context, Handover) (Successor, error) {
			return Successor{}, &RestartError{Err: errors.New("successor failed")}
		})
		saved := saveCustomScript(t, server)

		revokeStatus := 0
		onNextPrepare(lifecycle, func(resources marasi.ProjectResources) {
			if resources.Checkpoint == nil || resources.Checkpoint.LuaState == nil {
				t.Error("expected prepareCheckpoint to have loaded the trusted VM before revocation")
			}
			revokeStatus = requestControlAPI(server, http.MethodDelete, "/rigs/trust/"+saved.Digest, "").Code
		})
		res := requestControlAPI(server, http.MethodPost, "/service/restart", "")
		if res.Code != http.StatusInternalServerError {
			t.Fatalf("\nwanted:\n500 restart_failed\ngot:\n%d %s", res.Code, res.Body.String())
		}
		if revokeStatus != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d", revokeStatus)
		}
		if lifecycle.Path() == "" {
			t.Fatal("\nwanted:\nproject reopened after failed restart\ngot:\nnone open")
		}
		assertUntrustedAndStopped(t, server)
	})

	t.Run("should stop a Checkpoint script when trust cannot be read after opening", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, dir, current := newProjectOpenServer(t)
		saveCustomScript(t, server)
		if err := lifecycle.Open(context.Background(), canonicalProjectPath(t, filepath.Join(dir, "other.marasi"))); err != nil {
			t.Fatal(err)
		}
		store, err := lifecycle.LocalStore(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		raw, err := sqlx.Open("sqlite", store.DBPath()+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = raw.Close() })

		onNextPrepare(lifecycle, func(resources marasi.ProjectResources) {
			if resources.Checkpoint == nil || resources.Checkpoint.LuaState == nil {
				t.Error("expected prepareCheckpoint to have loaded the trusted VM before trust broke")
			}
			raw.MustExec(`DROP TABLE trusted_checkpoint_scripts`)
		})
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		assertUntrustedAndStopped(t, server)
	})

	t.Run("should mark a disabled Checkpoint script untrusted when revoked while opening", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, dir, current := newProjectOpenServer(t)
		saved := saveCustomScript(t, server)
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/checkpoint/enable", `{"enabled":false}`), http.StatusOK)
		if err := lifecycle.Open(context.Background(), canonicalProjectPath(t, filepath.Join(dir, "other.marasi"))); err != nil {
			t.Fatal(err)
		}

		revokeStatus := 0
		onNextPrepare(lifecycle, func(marasi.ProjectResources) {
			revokeStatus = requestControlAPI(server, http.MethodDelete, "/rigs/trust/"+saved.Digest, "").Code
		})
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		if revokeStatus != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d", revokeStatus)
		}
		requireStatus(t, requestControlAPI(server, http.MethodPost, "/checkpoint/enable", `{"enabled":true}`), http.StatusOK)
		assertUntrustedAndStopped(t, server)
	})

	t.Run("should keep Marasi's default Checkpoint script ready even when trust cannot be read", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, dir, current := newProjectOpenServer(t)
		if err := lifecycle.Open(context.Background(), canonicalProjectPath(t, filepath.Join(dir, "other.marasi"))); err != nil {
			t.Fatal(err)
		}
		store, err := lifecycle.LocalStore(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		raw, err := sqlx.Open("sqlite", store.DBPath()+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = raw.Close() })

		onNextPrepare(lifecycle, func(marasi.ProjectResources) {
			raw.MustExec(`DROP TABLE trusted_checkpoint_scripts`)
		})
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		if server.proxy.CheckpointRuntime().LuaState == nil {
			t.Fatal("\nwanted:\nlive Checkpoint LuaState for default script\ngot:\nnil")
		}
		var script checkpointScriptPayload
		decodeResponse(t, requestControlAPI(server, http.MethodGet, "/checkpoint/script", ""), &script)
		if !script.IsDefault || script.ScriptStatus != domain.CheckpointScriptStatusReady {
			t.Fatalf("\nwanted:\ndefault ready checkpoint script\ngot:\n%+v", script)
		}
	})

	t.Run("should clear script_error and mark a broken Checkpoint script untrusted when revoked while opening", func(t *testing.T) {
		t.Parallel()
		server, lifecycle, dir, current := newProjectOpenServer(t)
		brokenScript := "function interceptRequest(req return true end\n"
		digest := domain.CheckpointScriptDigest(brokenScript)
		store, err := lifecycle.LocalStore(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.TrustCheckpointScript(context.Background(), digest); err != nil {
			t.Fatal(err)
		}
		if err := lifecycle.Open(context.Background(), canonicalProjectPath(t, filepath.Join(dir, "other.marasi"))); err != nil {
			t.Fatal(err)
		}
		repo := openTestRepository(t, current)
		if _, err := repo.UpdateCheckpointLuaContent(brokenScript); err != nil {
			repo.Close()
			t.Fatal(err)
		}
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}

		revokeStatus := 0
		onNextPrepare(lifecycle, func(resources marasi.ProjectResources) {
			if resources.Checkpoint == nil || resources.Checkpoint.ScriptStatus() != domain.CheckpointScriptStatusError {
				t.Errorf("expected script_error before revocation, got %v", resources.Checkpoint)
			}
			revokeStatus = requestControlAPI(server, http.MethodDelete, "/rigs/trust/"+digest, "").Code
		})
		if err := lifecycle.Open(context.Background(), current); err != nil {
			t.Fatal(err)
		}
		if revokeStatus != http.StatusOK {
			t.Fatalf("\nwanted:\n200\ngot:\n%d", revokeStatus)
		}
		assertUntrustedAndStopped(t, server)
	})
}
