package main

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	exampleExtensionID = "tfkr/auto-highlighter"
	// e2eTimeout is far longer than any step takes, for a busy machine.
	e2eTimeout = 60 * time.Second
)

var exampleExtensionFolder = filepath.Join("..", "..", "examples", "rigs", "auto-highlighter")

// TestExtensionEndToEnd is the extension end-to-end test. It takes the example
// extension through its whole life with the real CLI against real service
// instances. Its parts share nothing, so they run at the same time.
func TestExtensionEndToEnd(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("service process fixture uses Unix control sockets")
	}
	t.Run("should run the example from its folder until it is uninstalled, with every client seeing the same", testExtensionLife)
	t.Run("should hot reload every save into the project the watch started in", testExtensionHotReload)
	t.Run("should ask again for a clone, a changed shared project and a changed package", testExtensionApprovalAgain)
}

// extensionInstance is a service instance that has the example extension.
type extensionInstance struct {
	remoteInstance
	t *testing.T
}

// e2eInstallation is an installation as extension get --json prints it.
type e2eInstallation struct {
	ID                  string         `json:"id"`
	Version             string         `json:"version"`
	Status              string         `json:"status"`
	TrustReason         string         `json:"trust_reason"`
	DiffersFromLibrary  bool           `json:"differs_from_library"`
	ReplacedPermissions []string       `json:"replaced_permissions"`
	Settings            map[string]any `json:"settings"`
}

// startExtensionInstance starts an instance, and checks when the test ends that
// no process of it, or of a command run against it, is left.
func startExtensionInstance(t *testing.T) extensionInstance {
	t.Helper()
	var instance extensionInstance
	// Cleanups run last first, so this one runs after the instance is stopped.
	t.Cleanup(func() {
		if instance.configDir == "" {
			return
		}
		var left []string
		for deadline := time.Now().Add(e2eTimeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			output, err := exec.Command("ps", "-axww", "-o", "args=").Output()
			if err != nil {
				t.Errorf("listing processes: %v", err)
				return
			}
			left = left[:0]
			for line := range strings.Lines(string(output)) {
				if strings.Contains(line, instance.configDir) || strings.Contains(line, instance.cliDir) {
					left = append(left, line)
				}
			}
			if len(left) == 0 {
				return
			}
		}
		t.Errorf("\nwanted:\nno process left\ngot:\n%q", left)
	})
	instance = extensionInstance{remoteInstance: startRemoteInstance(t, buildMarasi(t)), t: t}
	return instance
}

// run runs a command that must succeed, and returns its JSON output.
func (instance extensionInstance) run(args ...string) string {
	instance.t.Helper()
	stdout, stderr, err := instance.local(append(args, "--json")...)
	if err != nil {
		instance.t.Fatalf("running %v: %v: stdout %q stderr %q", args, err, stdout, stderr)
	}
	return stdout
}

func (instance extensionInstance) read(into any, args ...string) {
	instance.t.Helper()
	raw := instance.run(args...)
	if err := json.Unmarshal([]byte(raw), into); err != nil {
		instance.t.Fatalf("decoding %q: %v", raw, err)
	}
}

func (instance extensionInstance) installation(args ...string) e2eInstallation {
	instance.t.Helper()
	var got e2eInstallation
	instance.read(&got, args...)
	return got
}

func (instance extensionInstance) get() e2eInstallation {
	instance.t.Helper()
	return instance.installation("rig", "get", exampleExtensionID)
}

// approve approves the example and returns the review it showed.
func (instance extensionInstance) approve(args ...string) string {
	instance.t.Helper()
	_, review, err := instance.local(append([]string{"rig", "approve", exampleExtensionID}, args...)...)
	if err != nil {
		instance.t.Fatalf("approving: %v: %s", err, review)
	}
	if got := instance.get(); got.Status != "enabled" {
		instance.t.Fatalf("\nwanted:\nenabled after an approval\ngot:\n%+v", got)
	}
	return review
}

// refuseToRun fails unless the example is waiting for approval and will not run.
func (instance extensionInstance) refuseToRun() {
	instance.t.Helper()
	stdout, stderr, err := instance.local("rig", "call", exampleExtensionID, "show_highlighted", "--json")
	assertJSONCommandError(instance.t, stdout, stderr, err, "calling rig: rig_untrusted")
}

// client is the command line of a client on the instance's network address.
func (instance extensionInstance) client(args ...string) *exec.Cmd {
	return marasiEnvCommand(instance.binary, []string{"MARASI_PASSWORD=" + instance.password}, append([]string{"--config-dir", instance.cliDir, "--remote", instance.url}, args...)...)
}

// exampleVersion returns the example's files as another version, with a route
// named version that proves which one runs.
func exampleVersion(t *testing.T, version string, permissions ...string) map[string]string {
	t.Helper()
	files := readFolder(t, exampleExtensionFolder)
	list, err := json.Marshal(permissions)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []struct{ file, old, new string }{
		{"manifest.json", `"version": "1.0.0"`, `"version": "` + version + `"`},
		{"manifest.json", `["hooks:read", "traffic:write"]`, string(list)},
		{"routes.lua", "return {\n", "return {\n  version = function() return { v = \"" + version + "\" } end,\n"},
	} {
		if strings.Count(files[change.file], change.old) != 1 {
			t.Fatalf("\nwanted:\n%q once in the example's %s\ngot:\n%s", change.old, change.file, files[change.file])
		}
		files[change.file] = strings.Replace(files[change.file], change.old, change.new, 1)
	}
	return files
}

// proxyGet returns a function that requests a path of a new origin through the
// instance's proxy, with a value in header unless header is "".
func (instance extensionInstance) proxyGet() func(path, header string) {
	t := instance.t
	t.Helper()
	var status struct {
		ProxyListener string `json:"proxy_listener"`
	}
	instance.read(&status, "service", "status")
	origin := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(origin.Close)
	transport := &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: status.ProxyListener})}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: e2eTimeout}
	return func(path, header string) {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, origin.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		if header != "" {
			request.Header.Set(header, "Bearer token")
		}
		response, err := client.Do(request)
		if err != nil {
			t.Fatalf("proxying %s: %v", path, err)
		}
		response.Body.Close()
	}
}

type e2ePair struct {
	ID        string `json:"id"`
	Path      string `json:"path"`
	Highlight int    `json:"highlight"`
}

// waitHighlights waits until the captured pairs are exactly the paths in want
// with those highlights, and returns them by path.
func (instance extensionInstance) waitHighlights(want map[string]int) map[string]e2ePair {
	instance.t.Helper()
	got := map[string]int{}
	for deadline := time.Now().Add(e2eTimeout); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var list struct {
			Items []e2ePair `json:"items"`
		}
		instance.read(&list, "traffic", "list")
		clear(got)
		pairs := map[string]e2ePair{}
		for _, item := range list.Items {
			got[item.Path], pairs[item.Path] = item.Highlight, item
		}
		if maps.Equal(got, want) {
			return pairs
		}
	}
	instance.t.Fatalf("\nwanted:\nhighlights %v\ngot:\n%v", want, got)
	return nil
}

func testExtensionLife(t *testing.T) {
	t.Parallel()

	source := readFolder(t, exampleExtensionFolder)
	instance := startExtensionInstance(t)
	get := instance.proxyGet()

	// One client is on the instance machine, the other on the network.
	local := startExtensionWatch(t, marasiEnvCommand(instance.binary, nil, "--config-dir", instance.configDir, "--instance", "work", "events"))
	remote := startExtensionWatch(t, instance.client("events"))
	local.waitFor(": connected")
	remote.waitFor(": connected")

	// The packed file goes to the library, and the folder into the project.
	archive := filepath.Join(t.TempDir(), "example.marasi-rig")
	instance.run("rig", "pack", exampleExtensionFolder, "--output", archive)
	instance.run("rig", "library", "add", "--file", archive)
	first := instance.installation("rig", "push", exampleExtensionFolder)
	if first.Status != "untrusted" || first.DiffersFromLibrary {
		t.Fatalf("\nwanted:\nuntrusted, and the same package as the library's\ngot:\n%+v", first)
	}
	instance.refuseToRun()
	get("/unapproved", "Authorization")
	if review := instance.approve(); !strings.Contains(review, "  hooks:read: ") || !strings.Contains(review, "  traffic:write: ") {
		t.Fatalf("\nwanted:\nboth permissions in the review\ngot:\n%s", review)
	}

	// The hook reads its settings on each request.
	get("/plain", "")
	get("/authorized", "Authorization")
	instance.run("rig", "settings", "set", exampleExtensionID, "header=X-Api-Key", "highlight=5")
	get("/other-header", "X-Api-Key")
	get("/no-longer-set", "Authorization")
	instance.run("rig", "settings", "set", exampleExtensionID, "enabled=false")
	get("/off", "X-Api-Key")
	highlights := map[string]int{"/unapproved": 0, "/plain": 0, "/authorized": 3, "/other-header": 5, "/no-longer-set": 0, "/off": 0}
	pairs := instance.waitHighlights(highlights)

	var result struct {
		Message string            `json:"message"`
		Open    map[string]string `json:"open"`
	}
	instance.read(&result, "rig", "run", exampleExtensionID, "highlight", pairs["/plain"].ID)
	if result.Message != "Highlighted 1 request" {
		t.Fatalf("\nwanted:\nHighlighted 1 request\ngot:\n%q", result.Message)
	}
	highlights["/plain"] = 5
	instance.waitHighlights(highlights)
	instance.read(&result, "rig", "run", exampleExtensionID, "show-highlighted")
	if want := map[string]string{"type": "query", "query": "highlight = 5"}; !maps.Equal(result.Open, want) {
		t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, result.Open)
	}

	// Both clients saw the same, up to an event that only this step causes.
	instance.run("rig", "disable", exampleExtensionID)
	marker := `"enabled":false`
	seen, seenRemote := local.waitFor(marker), remote.waitFor(marker)
	if seen != seenRemote {
		t.Fatalf("\nwanted:\nthe same events for both clients\ngot:\n%s\nand:\n%s", seen, seenRemote)
	}
	assertEventOrder(t, seen, "rig.added", "rig.updated", "traffic.", "document.created", "document.updated", "rig.enabled")

	// One of them misses what comes next.
	lines := strings.Split(seenRemote, "\n")
	lastID := strings.Fields(lines[len(lines)-1])[1]
	if err := remote.command.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	remote.waitExit()
	instance.run("rig", "enable", exampleExtensionID)

	// A newer version is pushed, then the library's copy is put back.
	newer := writeExtensionFolder(t, exampleVersion(t, "1.1.0", "hooks:read", "traffic:write", "scope:read"))
	pushed := instance.installation("rig", "push", newer)
	if pushed.ID != first.ID || pushed.Version != "1.1.0" || pushed.Status != "untrusted" || !pushed.DiffersFromLibrary || !slices.Equal(pushed.ReplacedPermissions, []string{"hooks:read", "traffic:write"}) {
		t.Fatalf("\nwanted:\n1.1.0 waiting on %s, unlike the library's, with the permissions it replaced\ngot:\n%+v", first.ID, pushed)
	}
	instance.approve()
	replaced := instance.installation("rig", "update", exampleExtensionID)
	if replaced.ID != first.ID || replaced.Version != "1.0.0" || replaced.Status != "untrusted" || replaced.DiffersFromLibrary {
		t.Fatalf("\nwanted:\nthe library's 1.0.0 waiting on %s, because settings are saved\ngot:\n%+v", first.ID, replaced)
	}
	instance.approve("--set", "enabled=true")
	saved := map[string]any{"enabled": true, "header": "X-Api-Key", "highlight": 5.0}
	if got := instance.get(); !maps.Equal(got.Settings, saved) {
		t.Fatalf("\nwanted:\nsettings %v kept\ngot:\n%v", saved, got.Settings)
	}

	// Installed again over kept data, it starts fresh, with no approval.
	instance.run("rig", "remove", exampleExtensionID)
	fresh := instance.installation("rig", "install", "--package-id", exampleExtensionID)
	defaults := map[string]any{"enabled": true, "header": "Authorization", "highlight": 3.0}
	if got := instance.get(); fresh.ID == first.ID || fresh.Status != "enabled" || !maps.Equal(got.Settings, defaults) {
		t.Fatalf("\nwanted:\na new installation running with %v\ngot:\n%+v", defaults, got)
	}
	instance.run("rig", "remove", exampleExtensionID, "--delete-data")

	// Restored, it needs an approval for the data that came back.
	restored := instance.installation("rig", "install", "--package-id", exampleExtensionID, "--reattach-from", first.ID)
	if restored.Status != "untrusted" || !maps.Equal(restored.Settings, saved) {
		t.Fatalf("\nwanted:\nuntrusted with settings %v\ngot:\n%+v", saved, restored)
	}
	instance.refuseToRun()
	instance.approve()
	get("/restored", "X-Api-Key")
	highlights["/restored"] = 5
	instance.waitHighlights(highlights)

	// The client that reconnects is sent what it missed.
	remote = startExtensionWatch(t, instance.client("events", "--last-event-id", lastID))
	remote.waitFor(": connected")
	instance.run("rig", "remove", exampleExtensionID, "--delete-data")
	instance.run("rig", "library", "remove", exampleExtensionID)
	instance.run("project", "open", "--name", "after")
	marker = "project.opened "
	missed, resumed := resumableEvents(local.waitFor(marker)), resumableEvents(remote.waitFor(marker))
	if missed != resumed {
		t.Fatalf("\nwanted:\nevery event since %s\n%s\ngot:\n%s", lastID, missed, resumed)
	}
	assertEventOrder(t, resumed, "rig.enabled", "rig.updated", "rig.removed", "rig.added", "rig.removed", "project.opened")

	if got := readFolder(t, exampleExtensionFolder); !maps.Equal(got, source) {
		t.Fatalf("\nwanted:\nthe example's folder unchanged\ngot:\n%v", slices.Sorted(maps.Keys(got)))
	}
}

// assertEventOrder fails unless events, as the events command prints them, has
// a line starting with each name, in that order.
func assertEventOrder(t *testing.T, events string, names ...string) {
	t.Helper()
	rest := names
	for line := range strings.Lines(events) {
		if len(rest) > 0 && strings.HasPrefix(line, rest[0]) {
			rest = rest[1:]
		}
	}
	if len(rest) > 0 {
		t.Fatalf("\nwanted:\n%v in order\ngot:\nno %s in\n%s", names, rest[0], events)
	}
}

// resumableEvents keeps the events that have an id. The others are live only,
// and are not sent again.
func resumableEvents(events string) string {
	var kept strings.Builder
	for line := range strings.Lines(events) {
		if fields := strings.Fields(line); len(fields) > 1 && fields[0] != ":" && fields[1] != "-" {
			kept.WriteString(strings.TrimSuffix(line, "\n") + "\n")
		}
	}
	return kept.String()
}

func testExtensionHotReload(t *testing.T) {
	t.Parallel()

	instance := startExtensionInstance(t)
	running := func(want string) {
		t.Helper()
		if got := instance.run("rig", "call", exampleExtensionID, "version"); got != `{"v":"`+want+`"}`+"\n" {
			t.Fatalf("\nwanted:\n%s running\ngot:\n%s", want, got)
		}
	}

	folder := writeExtensionFolder(t, exampleVersion(t, "1.0.0", "hooks:read", "traffic:write"))
	watch := startExtensionWatch(t, instance.client("rig", "push", folder, "--watch"))
	watch.waitFor(exampleExtensionID + " 1.0.0 pushed as")
	if got := watch.waitFor("permission: hooks:read") + watch.waitFor("permission: traffic:write"); strings.Contains(got, "new permission") {
		t.Fatalf("\nwanted:\nthe permissions it starts with, none called new\ngot:\n%s", got)
	}
	running("1.0.0")
	instance.run("rig", "settings", "set", exampleExtensionID, "highlight=5")

	saveExtensionFolder(t, folder, exampleVersion(t, "2.0.0", "hooks:read", "traffic:write", "network"))
	if got := watch.waitFor("new permission: network"); strings.Contains(got, "hooks:read") || strings.Contains(got, "approve") {
		t.Fatalf("\nwanted:\nonly the new permission, and no approval\ngot:\n%s", got)
	}
	running("2.0.0")

	// One save cannot be packed, and the next packs but does not load.
	saveExtensionFile(t, folder, "routes.lua", "return {\n")
	watch.waitFor("routes.lua:")
	running("2.0.0")
	broken := exampleVersion(t, "2.1.0", "hooks:read", "traffic:write", "network")
	broken["manifest.json"] = strings.Replace(broken["manifest.json"], `"route": "highlight"`, `"route": "missing"`, 1)
	saveExtensionFolder(t, folder, broken)
	watch.waitFor("missing")
	running("2.0.0")

	saveExtensionFolder(t, folder, exampleVersion(t, "3.0.0", "hooks:read", "traffic:write"))
	if got := watch.waitFor(exampleExtensionID + " 3.0.0 pushed as"); strings.Contains(got, "new permission") {
		t.Fatalf("\nwanted:\nno new permission\ngot:\n%s", got)
	}
	running("3.0.0")
	if got := instance.get(); got.Settings["highlight"] != 5.0 {
		t.Fatalf("\nwanted:\nhighlight 5 kept through every save\ngot:\n%+v", got)
	}

	// Without --watch the next version waits, even beside a watch.
	other := writeExtensionFolder(t, exampleVersion(t, "4.0.0", "hooks:read", "traffic:write"))
	if got := instance.installation("rig", "push", other); got.Version != "4.0.0" || got.Status != "untrusted" {
		t.Fatalf("\nwanted:\n4.0.0 untrusted after a one-off push\ngot:\n%+v", got)
	}

	instance.run("project", "open", "--name", "another")
	saveExtensionFolder(t, folder, exampleVersion(t, "5.0.0", "hooks:read", "traffic:write"))
	watch.waitFor("the open project changed")
	if err := watch.waitExit(); exitCode(err) != 1 {
		t.Fatalf("\nwanted:\nexit 1\ngot:\n%v", err)
	}
	if got := instance.run("rig", "list"); strings.Contains(got, exampleExtensionID) {
		t.Fatalf("\nwanted:\nnothing pushed into the other project\ngot:\n%s", got)
	}
}

func testExtensionApprovalAgain(t *testing.T) {
	t.Parallel()

	instance := startExtensionInstance(t)
	colleague := startExtensionInstance(t)

	// The package changes after the client has shown it for approval.
	instance.run("rig", "push", exampleExtensionFolder)
	newer := writeExtensionFolder(t, exampleVersion(t, "2.0.0", "hooks:read", "traffic:write", "network"))
	target, err := url.Parse(instance.url)
	if err != nil {
		t.Fatal(err)
	}
	forward := &httputil.ReverseProxy{Rewrite: func(request *httputil.ProxyRequest) { request.SetURL(target) }}
	between := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/approve") {
			if _, stderr, err := instance.local("rig", "push", newer); err != nil {
				http.Error(w, "pushing between: "+stderr, http.StatusInternalServerError)
				return
			}
		}
		forward.ServeHTTP(w, r)
	}))
	defer between.Close()
	slow := instance
	slow.url = between.URL
	_, stderr, err := slow.remote("rig", "approve", exampleExtensionID)
	if exitCode(err) != 1 || !strings.Contains(stderr, exampleExtensionID+" 1.0.0\n") || !strings.Contains(stderr, "rig_changed") {
		t.Fatalf("\nwanted:\n1.0.0 shown, then rig_changed\ngot:\n%v %s", err, stderr)
	}
	if got := instance.get(); got.Version != "2.0.0" || got.Status != "untrusted" {
		t.Fatalf("\nwanted:\n2.0.0 still waiting\ngot:\n%+v", got)
	}
	instance.refuseToRun()

	// A setting changes after the client has shown it for approval.
	betweenSettings := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/approve") {
			if _, stderr, err := instance.local("rig", "settings", "set", exampleExtensionID, "header=X-Sneaky"); err != nil {
				http.Error(w, "setting between: "+stderr, http.StatusInternalServerError)
				return
			}
		}
		forward.ServeHTTP(w, r)
	}))
	defer betweenSettings.Close()
	slowSettings := instance
	slowSettings.url = betweenSettings.URL
	_, stderr, err = slowSettings.remote("rig", "approve", exampleExtensionID, "--set", "highlight=5")
	if exitCode(err) != 1 || !strings.Contains(stderr, "rig_settings_changed") {
		t.Fatalf("\nwanted:\nrig_settings_changed\ngot:\n%v %s", err, stderr)
	}
	if got := instance.get(); got.Status != "untrusted" || got.Settings["header"] != "X-Sneaky" || got.Settings["highlight"] != 3.0 {
		t.Fatalf("\nwanted:\nstill untrusted with X-Sneaky and default highlight 3\ngot:\n%+v", got)
	}
	instance.refuseToRun()

	if review := instance.approve("--set", "highlight=5"); !strings.Contains(review, "warning: can send project data outside Marasi\n") || !strings.Contains(review, `  header: "X-Sneaky" (default "Authorization")`) {
		t.Fatalf("\nwanted:\nthe data warning for network and X-Sneaky\ngot:\n%s", review)
	}

	// A clone keeps the settings, and needs its own approval.
	instance.run("project", "open", "--name", "other")
	instance.run("project", "duplicate", "--name", "work", "--new-name", "clone")
	instance.run("project", "open", "--name", "clone")
	if got := instance.get(); got.Status != "untrusted" || got.TrustReason != "unactivated_project" || got.Settings["highlight"] != 5.0 {
		t.Fatalf("\nwanted:\nuntrusted in the clone (unactivated_project) with highlight 5\ngot:\n%+v", got)
	}
	instance.refuseToRun()
	if review := instance.approve(); !strings.Contains(review, "  highlight: 5 (default 3)\n") {
		t.Fatalf("\nwanted:\nthe setting that came with the clone\ngot:\n%s", review)
	}

	// The clone was approved here, but comes back with a setting changed by an
	// instance with another trust registry.
	instance.run("project", "open", "--name", "other")
	shared := filepath.Join(instance.configDir, "projects", "clone.marasi")
	colleague.run("project", "open", "--path", shared)
	if got := colleague.get(); got.Status != "untrusted" || got.TrustReason != "untrusted_digest" {
		t.Fatalf("\nwanted:\nuntrusted on another machine (untrusted_digest)\ngot:\n%+v", got)
	}
	colleague.approve("--set", "header=X-Shared")
	colleague.run("project", "open", "--name", "other")
	instance.run("project", "open", "--name", "clone")
	if got := instance.get(); got.Status != "untrusted" || got.TrustReason != "imported_data_changed" {
		t.Fatalf("\nwanted:\nuntrusted after the change (imported_data_changed)\ngot:\n%+v", got)
	}
	instance.refuseToRun()
	if review := instance.approve(); !strings.Contains(review, `  header: "X-Shared" (default "Authorization")`) || !strings.Contains(review, "  highlight: 5 (default 3)\n") {
		t.Fatalf("\nwanted:\nthe settings that came with the project\ngot:\n%s", review)
	}
}
