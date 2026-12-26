package marasi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/extensions"
)

// luaCall matches a method call, with the library path before it when it is
// called on marasi: marasi.strings:upper( or request:headers():set(.
var luaCall = regexp.MustCompile(`(marasi[\w.]*)?:(\w+)\(`)

// luaFunction matches a function definition.
var luaFunction = regexp.MustCompile(`(?m)^function (\w+)\(`)

// TestWorkshopComment checks the comment a new project's Workshop holds: every
// function it names is in the Lua API, and its example runs.
func TestWorkshopComment(t *testing.T) {
	t.Parallel()
	h := startLaunchHarness(t)
	workshop, ok := h.proxy.GetExtension("workshop")
	if !ok {
		t.Fatal("getting workshop extension")
	}
	comment := workshop.MetadataSnapshot().LuaContent
	// The marasi-app verification skill waits for this line.
	if !strings.HasPrefix(comment, "--[[\nWelcome to the Marasi Workshop\n") {
		t.Fatalf("\nwanted:\na comment that starts with Welcome to the Marasi Workshop\ngot:\n%s", comment)
	}

	t.Run("should name only functions the Lua API has", func(t *testing.T) {
		reference := extensions.Reference()
		hooks, functions, methods := map[string]bool{}, map[string]bool{}, map[string]bool{}
		for _, hook := range reference.Hooks {
			hooks[hook.Name] = true
		}
		for _, library := range reference.Libraries {
			for _, function := range library.Functions {
				functions[library.Name+":"+function.Name] = true
			}
		}
		for _, typ := range reference.Types {
			for _, method := range typ.Methods {
				methods[method.Name] = true
			}
		}
		for _, definition := range luaFunction.FindAllStringSubmatch(comment, -1) {
			if !hooks[definition[1]] {
				t.Errorf("\nwanted:\na hook in the Lua API\ngot:\n%s", definition[1])
			}
		}
		for _, call := range luaCall.FindAllStringSubmatch(comment, -1) {
			library, name := call[1], call[2]
			if library != "" && !functions[library+":"+name] || library == "" && !methods[name] {
				t.Errorf("\nwanted:\na function in the Lua API\ngot:\n%s:%s", library, name)
			}
		}
	})

	t.Run("should hold an example that runs", func(t *testing.T) {
		start, end := strings.Index(comment, "\nfunction "), strings.LastIndex(comment, "\nend\n")
		if start < 0 || end < start {
			t.Fatalf("\nwanted:\nan example in the comment\ngot:\n%s", comment)
		}
		// The user pastes the example below the comment.
		updateExtension(t, h.proxy, "workshop", comment+comment[start:end+len("\nend\n")])

		seen := make(chan string, 1)
		origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen <- r.Header.Get("X-Workshop")
			w.Header().Set("Content-Type", "text/plain")
			_, _ = io.WriteString(w, "ok")
		}))
		defer origin.Close()
		id, err := h.proxy.Launch(rawGet(origin, "/example"), h.launchpadID.String(), false)
		if err != nil {
			t.Fatalf("Launch() returned unexpected error: %v", err)
		}
		if got := h.waitFinished(t); got.Status != domain.LaunchCompleted {
			t.Fatalf("\nwanted:\ncompleted\ngot:\n%+v", got)
		}
		if got := <-seen; got != "hello" {
			t.Errorf("\nwanted:\nX-Workshop: hello at the origin\ngot:\n%q", got)
		}
		row, err := h.repository.GetRequestResponseRow(id)
		if err != nil {
			t.Fatalf("getting pair: %v", err)
		}
		if !strings.Contains(string(row.Response.Raw), "X-Workshop: hello\r\n") {
			t.Errorf("\nwanted:\nX-Workshop: hello on the response\ngot:\n%s", row.Response.Raw)
		}
		var logs []string
		for _, entry := range workshop.LogSnapshot() {
			logs = append(logs, entry.Text)
		}
		if got, want := strings.Join(logs, "\n"), "GET\t/example\n200\ttext/plain"; got != want {
			t.Errorf("\nwanted:\n%s\ngot:\n%s", want, got)
		}
	})
}
