package service

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
	"github.com/tfkr-ae/marasi/wordlist"
)

// newMCPArmoryClient connects an agent to a real project whose Armory runs
// go through a running proxy listener, with the wordlists ids.txt and
// words.txt.
func newMCPArmoryClient(t *testing.T) (client *mcpTestClient, lifecycle *ProjectLifecycle, token string) {
	t.Helper()
	server, lifecycle, dir, _ := newProjectOpenServer(t)
	manager, err := wordlist.NewManager(dir)
	if err != nil {
		t.Fatal(err)
	}
	lifecycle.proxy.WordlistManager = manager
	for name, content := range map[string]string{"ids.txt": "1\nabc\n3\n", "words.txt": "one\ntwo\nthree\n"} {
		if err := os.WriteFile(filepath.Join(dir, "wordlists", name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := lifecycle.proxy.WithOptions(marasi.WithBasePipeline(), marasi.WithDefaultModifierPipeline()); err != nil {
		t.Fatal(err)
	}
	listener, err := lifecycle.proxy.GetListener("127.0.0.1", "0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan struct{})
	go func() {
		defer close(served)
		_ = lifecycle.proxy.Serve(listener)
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-served
	})
	client = newMCPTestClient(t, server)
	return client, lifecycle, mcpCall[serviceStatusBody](t, client, "service_status", nil).ProjectToken
}

// waitForMCPRun reads the run until its status is want and it has entries,
// which are stored in the background, or fails.
func waitForMCPRun(t *testing.T, client *mcpTestClient, id uuid.UUID, want domain.ArmoryRunStatus, entries int) armoryRun {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		run := mcpCall[armoryRun](t, client, "armory_run_get", map[string]any{"id": id})
		if run.Status == want && run.Progress.Entries >= entries {
			return run
		}
		if time.Now().After(deadline) {
			t.Fatalf("\nwanted:\nrun %s with %d entries\ngot:\n%s %v", want, entries, run.Status, run.Progress)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestMCPArmoryTemplateTools(t *testing.T) {
	t.Parallel()

	client, lifecycle, token := newMCPArmoryClient(t)

	t.Run("should create, read, edit, list and delete a template", func(t *testing.T) {
		raw := "GET /?id=@@1@@&b=<2> HTTP/1.1\r\nHost: example.com\r\n\r\n"
		created := mcpCall[armoryTemplate](t, client, "armory_template_create", map[string]any{"name": "Ids", "description": "by id", "raw_template": raw, "project_token": token})
		if created.RawTemplate != raw || created.Framing != stream.FramingNone {
			t.Fatalf("\nwanted:\n%q with no framing\ngot:\n%v", raw, created)
		}
		updated := mcpCall[armoryTemplate](t, client, "armory_template_update", map[string]any{"id": created.ID, "description": "", "project_token": token})
		if updated.Name != "Ids" || updated.Description != "" || updated.RawTemplate != raw {
			t.Fatalf("\nwanted:\nonly the description cleared\ngot:\n%v", updated)
		}
		if got := mcpCall[armoryTemplate](t, client, "armory_template_get", map[string]any{"id": created.ID}); got != updated {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", updated, got)
		}
		list := mcpCall[armoryTemplateList](t, client, "armory_template_list", map[string]any{"project_token": token})
		if len(list.Items) != 1 || list.Items[0].ID != created.ID {
			t.Fatalf("\nwanted:\n%s\ngot:\n%v", created.ID, list.Items)
		}
		if deleted := mcpCall[armoryID](t, client, "armory_template_delete", map[string]any{"id": created.ID, "project_token": token}); deleted.ID != created.ID {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", created.ID, deleted.ID)
		}
		client.refuse(t, "armory_template_get", map[string]any{"id": created.ID}, "not_found")
	})

	t.Run("should create a template from a pair, with and without a form", func(t *testing.T) {
		pair := seedTrafficPair(t, lifecycle, "GET", "api.example.com", "/v1/users", 200)
		for _, arguments := range []map[string]any{{"id": pair, "project_token": token}, {"id": pair, "form": "protoscope", "project_token": token}} {
			created := mcpCall[armoryTemplate](t, client, "armory_template_create_from_pair", arguments)
			if created.Name != "GET api.example.com /v1/users" {
				t.Fatalf("\nwanted:\nGET api.example.com /v1/users\ngot:\n%s", created.Name)
			}
		}
		client.refuse(t, "armory_template_create_from_pair", map[string]any{"id": uuid.New(), "project_token": token}, "not_found")
	})

	t.Run("should set a template's framing and remove it with an empty string", func(t *testing.T) {
		raw := "POST /test.Echo/Say HTTP/2\r\n:authority: example.com\r\ncontent-type: application/grpc\r\n\r\n--- message ---\n1:VARINT @@1@@\n"
		created := mcpCall[armoryTemplate](t, client, "armory_template_create", map[string]any{"name": "Echo", "raw_template": raw, "framing": "grpc", "project_token": token})
		if created.Framing != stream.FramingGRPC {
			t.Fatalf("\nwanted:\ngrpc\ngot:\n%s", created.Framing)
		}
		cleared := mcpCall[armoryTemplate](t, client, "armory_template_update", map[string]any{"id": created.ID, "framing": "", "project_token": token})
		if cleared.Framing != stream.FramingNone {
			t.Fatalf("\nwanted:\nno framing\ngot:\n%s", cleared.Framing)
		}
		if message := client.refuse(t, "armory_template_create", map[string]any{"name": "Bad", "raw_template": strings.Replace(raw, "application/grpc", "text/plain", 1), "framing": "grpc", "project_token": token}, "invalid_armory_request"); message == "" {
			t.Fatal("\nwanted:\nthe reason the template is refused\ngot:\nnone")
		}
	})
}

func TestMCPArmoryRunTools(t *testing.T) {
	t.Parallel()

	client, _, token := newMCPArmoryClient(t)
	arrived := make(chan string, 16)
	release := make(chan struct{})
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			arrived <- r.URL.RawQuery
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}
	}))
	t.Cleanup(origin.Close)
	host := strings.TrimPrefix(origin.URL, "http://")
	raw := func(path string) string { return "GET " + path + "?q=@@x@@ HTTP/1.1\r\nHost: " + host + "\r\n\r\n" }
	draft := func(t *testing.T, path string) armoryRun {
		t.Helper()
		template := mcpCall[armoryTemplate](t, client, "armory_template_create", map[string]any{"name": path, "raw_template": raw(path), "project_token": token})
		return mcpCall[armoryRun](t, client, "armory_run_create", map[string]any{
			"template_id": template.ID, "attack_type": "harpoon", "wordlists": []string{"words.txt"}, "use_https": false, "max_concurrent": 1, "project_token": token,
		})
	}

	t.Run("should validate a run without saving it", func(t *testing.T) {
		valid := map[string]any{"raw_template": raw("/"), "attack_type": "harpoon", "wordlists": []string{"words.txt"}}
		if got := mcpCall[armoryRunValidation](t, client, "armory_run_validate", valid); got.Status != "ok" {
			t.Fatalf("\nwanted:\nok\ngot:\n%s", got.Status)
		}
		grpcRaw := "POST /test.Echo/Say HTTP/2\r\n:authority: " + host + "\r\ncontent-type: application/grpc\r\n\r\n--- message ---\n1:VARINT @@1@@\n"
		if got := mcpCall[armoryRunValidation](t, client, "armory_run_validate", map[string]any{
			"raw_template": grpcRaw, "framing": "grpc", "attack_type": "harpoon", "wordlists": []string{"ids.txt"},
		}); got.Status != "ok" {
			t.Fatalf("\nwanted:\nok for grpc framing\ngot:\n%s", got.Status)
		}
		if message := client.refuse(t, "armory_run_validate", map[string]any{
			"raw_template": strings.Replace(grpcRaw, "@@1@@", "bad@@1@@", 1), "framing": "grpc", "attack_type": "harpoon", "wordlists": []string{"ids.txt"},
		}, "invalid_armory_request"); !strings.Contains(message, "line 6") {
			t.Fatalf("\nwanted:\nbroken grpc message refused at line 6\ngot:\n%s", message)
		}
		valid["wordlists"] = []string{}
		if message := client.refuse(t, "armory_run_validate", valid, "invalid_armory_request"); !strings.Contains(message, "either one wordlist or one wordlist per template position") {
			t.Fatalf("\nwanted:\nthe number of wordlists refused\ngot:\n%s", message)
		}
		valid["wordlists"] = []string{""}
		if message := client.refuse(t, "armory_run_validate", valid, "invalid_armory_request"); !strings.Contains(message, "wordlist name must not be empty") {
			t.Fatalf("\nwanted:\nempty wordlist name refused\ngot:\n%s", message)
		}
	})

	t.Run("should validate, scope-check, and run per-position harpoon", func(t *testing.T) {
		twoPosRaw := "GET /perpos/@@base@@?w=@@init@@ HTTP/1.1\r\nHost: " + host + "\r\n\r\n"
		if got := mcpCall[armoryRunValidation](t, client, "armory_run_validate", map[string]any{
			"raw_template": twoPosRaw, "attack_type": "harpoon", "wordlists": []string{"ids.txt", "words.txt"}, "use_https": false,
		}); got.Status != "ok" || !got.Scope.Complete || got.Scope.CheckedURLs != 4 {
			t.Fatalf("\nwanted:\nok with 4 checked URLs (fallback + 3 ids)\ngot:\n%+v", got)
		}
		template := mcpCall[armoryTemplate](t, client, "armory_template_create", map[string]any{"name": "perpos", "raw_template": twoPosRaw, "project_token": token})
		run := mcpCall[armoryRun](t, client, "armory_run_create", map[string]any{
			"template_id": template.ID, "attack_type": "harpoon", "wordlists": []string{"ids.txt", "words.txt"}, "use_https": false, "max_concurrent": 1, "project_token": token,
		})
		if scoped := mcpCall[armoryRunScope](t, client, "armory_run_scope", map[string]any{"id": run.ID}); !scoped.Complete || scoped.CheckedURLs != 4 {
			t.Fatalf("\nwanted:\n4 checked URLs\ngot:\n%+v", scoped)
		}
		client.call(t, "armory_run_start", map[string]any{"id": run.ID, "project_token": token})
		waitForMCPRun(t, client, run.ID, domain.ArmoryRunCompleted, 6)
		page := mcpCall[trafficList](t, client, "armory_run_traffic", map[string]any{"id": run.ID, "limit": 10})
		gotPaths := make([]string, len(page.Items))
		for i, item := range page.Items {
			gotPaths[i] = item.Path
		}
		wantPaths := []string{
			"/perpos/1?w=init", "/perpos/abc?w=init", "/perpos/3?w=init",
			"/perpos/base?w=one", "/perpos/base?w=two", "/perpos/base?w=three",
		}
		if !slices.Equal(gotPaths, wantPaths) {
			t.Fatalf("\nwanted paths:\n%v\ngot:\n%v", wantPaths, gotPaths)
		}
	})

	t.Run("should say which URLs of a draft and an unsaved run are out of scope, and start it all the same", func(t *testing.T) {
		rule := mcpCall[scopeRuleBody](t, client, "scope_rule_add", map[string]any{"action": "exclude", "path": "/oos/t.*", "project_token": token})
		template := mcpCall[armoryTemplate](t, client, "armory_template_create", map[string]any{"name": "oos", "raw_template": "GET /oos/@@x@@?q=1 HTTP/1.1\r\nHost: " + host + "\r\n\r\n", "project_token": token})
		settings := map[string]any{"attack_type": "harpoon", "wordlists": []string{"words.txt"}, "use_https": false}
		unsaved := maps.Clone(settings)
		unsaved["raw_template"] = template.RawTemplate
		settings["template_id"], settings["project_token"] = template.ID, token
		run := mcpCall[armoryRun](t, client, "armory_run_create", settings)
		// The run keeps its own copy, so a changed template does not count.
		client.call(t, "armory_template_update", map[string]any{"id": template.ID, "raw_template": raw("/changed"), "project_token": token})

		check := func() armoryRunScope {
			return mcpCall[armoryRunScope](t, client, "armory_run_scope", map[string]any{"id": run.ID})
		}
		want := []string{origin.URL + "/oos/two", origin.URL + "/oos/three"}
		for name, got := range map[string]armoryRunScope{
			"saved": check(), "unsaved": mcpCall[armoryRunValidation](t, client, "armory_run_validate", unsaved).Scope,
		} {
			examples := got.OutOfScope.Examples
			if !got.ScopeEnabled || !got.Complete || got.IncompleteReason != "" || got.CheckedURLs != 3 || got.OutOfScope.Count != 2 || len(examples) != 2 ||
				examples[0].URL != want[0] || examples[1].URL != want[1] || examples[0].Rule == nil || examples[0].Rule.ID != rule.ID {
				t.Fatalf("\nwanted:\n%v out of scope of 3 by rule %d for the %s run\ngot:\n%+v", want, rule.ID, name, got)
			}
		}
		client.call(t, "scope_disable", map[string]any{"project_token": token})
		if got := check(); got.ScopeEnabled || got.OutOfScope.Count != 2 {
			t.Fatalf("\nwanted:\nthe same count with scope off\ngot:\n%+v", got)
		}
		client.call(t, "scope_enable", map[string]any{"project_token": token})

		client.call(t, "armory_run_start", map[string]any{"id": run.ID, "project_token": token})
		waitForMCPRun(t, client, run.ID, domain.ArmoryRunCompleted, 3)
		if got := check(); got.OutOfScope.Count != 2 {
			t.Fatalf("\nwanted:\na finished run still checked\ngot:\n%+v", got)
		}
	})

	t.Run("should run a draft and list its traffic page by page", func(t *testing.T) {
		run := draft(t, "/fast")
		if run.Status != domain.ArmoryRunDraft || run.UseHTTPS || run.MaxConcurrent != 1 {
			t.Fatalf("\nwanted:\nan HTTP draft, one request at a time\ngot:\n%v", run)
		}
		change := map[string]any{"id": run.ID, "project_token": token}
		if started := mcpCall[armoryRun](t, client, "armory_run_start", change); started.StartedAt == nil {
			t.Fatalf("\nwanted:\na start time\ngot:\n%v", started)
		}
		finished := waitForMCPRun(t, client, run.ID, domain.ArmoryRunCompleted, 3)
		if finished.Progress.Entries != 3 || finished.FinishedAt == nil {
			t.Fatalf("\nwanted:\n3 entries and a finish time\ngot:\n%v", finished)
		}
		client.refuse(t, "armory_run_start", change, "not_a_draft")
		page := mcpCall[trafficList](t, client, "armory_run_traffic", map[string]any{"id": run.ID, "limit": 2})
		if len(page.Items) != 2 || page.Items[0].Path != "/fast?q=one" || page.NextCursor == nil {
			t.Fatalf("\nwanted:\nthe first 2 pairs and a cursor\ngot:\n%v", page)
		}
		last := mcpCall[trafficList](t, client, "armory_run_traffic", map[string]any{"id": run.ID, "limit": 2, "cursor": *page.NextCursor})
		if len(last.Items) != 1 || last.Items[0].Path != "/fast?q=three" || last.NextCursor != nil {
			t.Fatalf("\nwanted:\nthe last pair and no cursor\ngot:\n%v", last)
		}
		client.refuse(t, "armory_run_traffic", map[string]any{"id": run.ID, "limit": 501}, "bad_request")
	})

	t.Run("should pause, resume and cancel a run", func(t *testing.T) {
		run := draft(t, "/slow")
		change := map[string]any{"id": run.ID, "project_token": token}
		client.refuse(t, "armory_run_pause", change, "run_not_in_progress")
		client.refuse(t, "armory_run_cancel", change, "run_not_active")
		client.call(t, "armory_run_start", change)
		select {
		case <-arrived:
		case <-time.After(10 * time.Second):
			t.Fatal("\nwanted:\nthe first request at the origin\ngot:\nnone")
		}
		if paused := mcpCall[armoryRun](t, client, "armory_run_pause", change); paused.Status != domain.ArmoryRunPaused {
			t.Fatalf("\nwanted:\npaused\ngot:\n%s", paused.Status)
		}
		active := mcpCall[armoryRunList](t, client, "armory_run_list", map[string]any{"status": []string{"in_progress", "paused"}})
		if len(active.Items) != 1 || active.Items[0].ID != run.ID {
			t.Fatalf("\nwanted:\nonly the paused run\ngot:\n%v", active.Items)
		}
		client.refuse(t, "armory_run_delete", change, "run_active")
		client.refuse(t, "armory_template_delete", map[string]any{"id": run.TemplateID, "project_token": token}, "template_has_active_run")
		if resumed := mcpCall[armoryRun](t, client, "armory_run_resume", change); resumed.Status != domain.ArmoryRunInProgress {
			t.Fatalf("\nwanted:\nin_progress\ngot:\n%s", resumed.Status)
		}
		client.refuse(t, "armory_run_resume", change, "run_not_paused")
		client.call(t, "armory_run_cancel", change)
		close(release)
		waitForMCPRun(t, client, run.ID, domain.ArmoryRunCancelled, 0)
	})

	t.Run("should list a template's runs and delete a run", func(t *testing.T) {
		run := draft(t, "/listed")
		list := func() []armoryRun {
			return mcpCall[armoryRunList](t, client, "armory_template_run_list", map[string]any{"id": run.TemplateID}).Items
		}
		if runs := list(); len(runs) != 1 || runs[0].ID != run.ID {
			t.Fatalf("\nwanted:\n%s\ngot:\n%v", run.ID, runs)
		}
		if deleted := mcpCall[armoryID](t, client, "armory_run_delete", map[string]any{"id": run.ID, "project_token": token}); deleted.ID != run.ID {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", run.ID, deleted.ID)
		}
		if runs := list(); len(runs) != 0 {
			t.Fatalf("\nwanted:\nno runs\ngot:\n%v", runs)
		}
	})

	t.Run("should list the payloads a run could not send", func(t *testing.T) {
		grpc := "POST /test.Echo/Say HTTP/2\r\n:authority: " + host + "\r\ncontent-type: application/grpc\r\n\r\n--- message ---\n1:VARINT @@1@@\n"
		template := mcpCall[armoryTemplate](t, client, "armory_template_create", map[string]any{"name": "Echo", "raw_template": grpc, "framing": "grpc", "project_token": token})
		run := mcpCall[armoryRun](t, client, "armory_run_create", map[string]any{
			"template_id": template.ID, "attack_type": "harpoon", "wordlists": []string{"ids.txt"}, "use_https": false, "project_token": token,
		})
		client.call(t, "armory_run_start", map[string]any{"id": run.ID, "project_token": token})
		waitForMCPRun(t, client, run.ID, domain.ArmoryRunCompleted, 0)
		failed := mcpCall[armoryFailedAttemptList](t, client, "armory_run_failed_attempts", map[string]any{"id": run.ID}).Items
		if len(failed) != 1 || !slices.Equal(failed[0].Payloads, []armoryPayload{{Position: 0, Value: "abc"}}) || failed[0].Error == "" {
			t.Fatalf("\nwanted:\nabc at position 0 with its error\ngot:\n%v", failed)
		}
	})
}

func TestMCPArmoryProjectToken(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	client := newMCPTestClient(t, server)
	id := uuid.New()
	run := map[string]any{"template_id": id, "attack_type": "harpoon", "wordlists": []string{"words.txt"}}
	for name, arguments := range map[string]map[string]any{
		"armory_template_create":           {"name": "x"},
		"armory_template_create_from_pair": {"id": id},
		"armory_template_update":           {"id": id, "name": "x"},
		"armory_template_delete":           {"id": id},
		"armory_run_create":                run,
		"armory_run_start":                 {"id": id},
		"armory_run_pause":                 {"id": id},
		"armory_run_resume":                {"id": id},
		"armory_run_cancel":                {"id": id},
		"armory_run_delete":                {"id": id},
	} {
		t.Run("should refuse "+name+" with a missing or stale project token", func(t *testing.T) {
			if message := client.refuse(t, name, arguments, "invalid_arguments"); !strings.Contains(message, "project_token is required") {
				t.Fatalf("\nwanted:\nproject_token is required\ngot:\n%s", message)
			}
			arguments["project_token"] = "stale.0"
			client.refuse(t, name, arguments, "project_changed")
		})
	}
}

func TestMCPArmoryDescriptions(t *testing.T) {
	t.Parallel()

	t.Run("should show the escapes as they are written in a template", func(t *testing.T) {
		tools, err := builtMCPTools()
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range tools {
			if tool.name != "armory_template_create" {
				continue
			}
			if want := "write \\ as \\\\, @ as \\@ and {{ as {{`{{`}}"; !strings.Contains(tool.description, want) {
				encoded, _ := json.Marshal(tool.description)
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, encoded)
			}
			return
		}
		t.Fatal("\nwanted:\narmory_template_create declared\ngot:\nno such tool")
	})

	t.Run("should describe harpoon one-or-per-position wordlists in run tool schemas", func(t *testing.T) {
		tools, err := builtMCPTools()
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"armory_run_create", "armory_run_validate"} {
			var found bool
			for _, tool := range tools {
				if tool.name != name {
					continue
				}
				found = true
				schema, err := json.Marshal(tool.input)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(schema), "one shared wordlist or one per payload position") {
					t.Fatalf("\nwanted:\n%s schema mentioning harpoon per-position wordlists\ngot:\n%s", name, schema)
				}
			}
			if !found {
				t.Fatalf("\nwanted:\n%s declared\ngot:\nno such tool", name)
			}
		}
	})
}
