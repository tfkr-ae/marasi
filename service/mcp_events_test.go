package service

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/tfkr-ae/marasi"
)

// newMCPEventsClient returns a service with nothing published yet and a
// client of its /mcp.
func newMCPEventsClient(t *testing.T) (*Server, *mcpTestClient) {
	t.Helper()
	server := newTestServer(&marasi.Proxy{}, func() {})
	return server, newMCPTestClient(t, server)
}

func TestMCPEventsWaitReplay(t *testing.T) {
	t.Parallel()

	t.Run("should return at once an event published between the cursor and the wait", func(t *testing.T) {
		server, client := newMCPEventsClient(t)
		cursor := mcpCall[eventsCursorResult](t, client, "events_cursor", nil).After
		server.events.publish("traffic.request", map[string]int{"n": 1})
		server.events.publish("checkpoint.held", map[string]string{"id": "a"})
		server.events.publish("traffic.response", map[string]int{"n": 2})

		got := mcpCall[eventsWaitResult](t, client, "events_wait", map[string]any{"after": cursor, "types": []string{"checkpoint.held", "checkpoint.dropped"}})
		if len(got.Events) != 1 || got.Events[0].Event != "checkpoint.held" || string(got.Events[0].Data) != `{"id":"a"}` ||
			got.Events[0].ID != eventID(processRunID, 2) || got.TimedOut || got.Reset != "" {
			t.Fatalf("\nwanted:\nthe held item alone\ngot:\n%+v", got)
		}
		// The next wait starts after everything this one looked at.
		if want := eventID(processRunID, 3); got.After != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, got.After)
		}
	})
}

// startWait starts an events_wait and returns its result's channel once the wait
// has subscribed. The channel gets nil if the call itself fails.
func (c *mcpTestClient) startWait(t *testing.T, server *Server, arguments map[string]any) <-chan *mcp.CallToolResult {
	t.Helper()
	results := make(chan *mcp.CallToolResult, 1)
	go func() {
		result, _ := c.session.CallTool(context.Background(), &mcp.CallToolParams{Name: "events_wait", Arguments: arguments})
		results <- result
	}()
	waitForSubscriberCount(t, server.events, 1)
	return results
}

// receiveWait returns the result of a wait that must have ended.
func receiveWait(t *testing.T, results <-chan *mcp.CallToolResult) *mcp.CallToolResult {
	t.Helper()
	select {
	case result := <-results:
		if result == nil {
			t.Fatal("\nwanted:\na result\ngot:\na failed call")
		}
		return result
	case <-time.After(10 * time.Second):
		t.Fatal("\nwanted:\nthe wait to end\ngot:\nstill waiting")
	}
	panic("unreachable")
}

// decodeWait decodes a wait's successful result.
func decodeWait(t *testing.T, result *mcp.CallToolResult) eventsWaitResult {
	t.Helper()
	var decoded eventsWaitResult
	if err := json.Unmarshal([]byte(mcpText(t, result)), &decoded); err != nil || result.IsError {
		t.Fatalf("\nwanted:\na successful wait\ngot:\n%v %s", err, mcpText(t, result))
	}
	return decoded
}

// eventNames returns the names of the events a wait returned.
func (r eventsWaitResult) eventNames() string {
	var names []string
	for _, event := range r.Events {
		names = append(names, event.Event)
	}
	return strings.Join(names, " ")
}

func TestMCPEventsWaitInput(t *testing.T) {
	t.Parallel()
	_, client := newMCPEventsClient(t)
	cursor := mcpCall[eventsCursorResult](t, client, "events_cursor", nil).After
	held := []string{"checkpoint.held"}

	for name, arguments := range map[string]map[string]any{
		"should teach cursor, trigger, wait when after is missing": {"types": held},
		"should teach cursor, trigger, wait when after is blank":   {"after": " ", "types": held},
	} {
		t.Run(name, func(t *testing.T) {
			message := client.refuse(t, "events_wait", arguments, "invalid_arguments")
			rest := message
			for _, step := range []string{"after is required", "1. cursor: call events_cursor", "2. trigger:", "3. wait: call events_wait"} {
				_, following, found := strings.Cut(rest, step)
				if !found {
					t.Fatalf("\nwanted:\n%q, in order\ngot:\n%s", step, message)
				}
				rest = following
			}
		})
	}

	t.Run("should teach the order in both descriptions", func(t *testing.T) {
		for _, name := range []string{"events_cursor", "events_wait"} {
			if description := client.tools[name].description; !strings.Contains(description, "The order is always cursor, trigger, wait") {
				t.Fatalf("\nwanted:\n%s to teach cursor, trigger, wait\ngot:\n%s", name, description)
			}
		}
	})

	t.Run("should list the valid types when one is unknown or none is given", func(t *testing.T) {
		for _, types := range [][]string{{"checkpoint.held", "checkpoint.hold"}, {"stream.connected"}, {}, nil} {
			message := client.refuse(t, "events_wait", map[string]any{"after": cursor, "types": types}, "invalid_arguments")
			for _, want := range eventTypes {
				if !strings.Contains(message, string(want)) {
					t.Fatalf("\nwanted:\n%s among the valid types for %v\ngot:\n%s", want, types, message)
				}
			}
			if len(types) == 2 && !strings.Contains(message, "checkpoint.hold ") {
				t.Fatalf("\nwanted:\nthe unknown type named\ngot:\n%s", message)
			}
		}
		client.refuse(t, "events_wait", map[string]any{"after": cursor}, "invalid_arguments")
	})

	t.Run("should refuse a timeout outside 0 to 5 minutes", func(t *testing.T) {
		for _, timeout := range []int{-1, 300_001} {
			client.refuse(t, "events_wait", map[string]any{"after": cursor, "types": held, "timeout_ms": timeout}, "invalid_arguments")
		}
	})
}

func TestMCPEventsWaitEnds(t *testing.T) {
	t.Parallel()

	t.Run("should end when a matching event arrives, and skip the others", func(t *testing.T) {
		server, client := newMCPEventsClient(t)
		cursor := mcpCall[eventsCursorResult](t, client, "events_cursor", nil).After
		results := client.startWait(t, server, map[string]any{"after": cursor, "types": []string{"launch.completed", "launch.failed"}, "timeout_ms": 300_000})
		server.events.publish("traffic.request", struct{}{})
		server.events.publish("launch.failed", struct{}{})
		got := decodeWait(t, receiveWait(t, results))
		if got.eventNames() != "launch.failed" || got.TimedOut || got.After != eventID(processRunID, 2) {
			t.Fatalf("\nwanted:\nlaunch.failed\ngot:\n%+v", got)
		}
		waitForSubscriberCount(t, server.events, 0)
	})

	t.Run("should end on timeout with an id that continues after what it skipped", func(t *testing.T) {
		server, client := newMCPEventsClient(t)
		cursor := mcpCall[eventsCursorResult](t, client, "events_cursor", nil).After
		server.events.publish("traffic.request", struct{}{})
		for _, timeout := range []int{0, 20} {
			got := mcpCall[eventsWaitResult](t, client, "events_wait", map[string]any{"after": cursor, "types": []string{"checkpoint.held"}, "timeout_ms": timeout})
			if !got.TimedOut || got.Events == nil || len(got.Events) != 0 || got.After != eventID(processRunID, 1) {
				t.Fatalf("\nwanted:\na timeout after the first event\ngot:\n%+v", got)
			}
		}
	})

	for _, version := range []string{mcpVersionStateless, mcpVersionHandshake} {
		t.Run("should end when a client of "+version+" leaves", func(t *testing.T) {
			server := newTestServer(&marasi.Proxy{}, func() {})
			service := httptest.NewServer(server)
			defer service.Close()
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			request := rawMCPCall(t, ctx, service.URL+mcpPath, version, "events_wait", `{"after":"`+server.events.currentID()+`","types":["checkpoint.held"],"timeout_ms":300000}`)
			done := make(chan struct{})
			go func() {
				defer close(done)
				if response, err := service.Client().Do(request); err == nil {
					_, _ = io.Copy(io.Discard, response.Body)
					response.Body.Close()
				}
			}()
			waitForSubscriberCount(t, server.events, 1)
			leave()
			<-done
			waitForSubscriberCount(t, server.events, 0)
		})
	}

	t.Run("should end when the service stops, and refuse a later wait", func(t *testing.T) {
		stopped := make(chan struct{})
		server := newTestServer(&marasi.Proxy{}, func() { close(stopped) })
		client := newMCPTestClient(t, server)
		arguments := map[string]any{"after": server.events.currentID(), "types": []string{"checkpoint.held"}, "timeout_ms": 300_000}
		results := client.startWait(t, server, arguments)
		if response := requestControlAPI(server, http.MethodPost, "/service/stop", ""); response.Code != http.StatusAccepted {
			t.Fatalf("\nwanted:\n202\ngot:\n%d %s", response.Code, response.Body)
		}
		result := receiveWait(t, results)
		if text := mcpText(t, result); !result.IsError || !strings.Contains(text, `"service_stopping"`) {
			t.Fatalf("\nwanted:\nservice_stopping\ngot:\n%s", text)
		}
		<-stopped
		client.refuse(t, "events_wait", arguments, "service_stopping")
	})
}

func TestMCPEventsWaitShutdown(t *testing.T) {
	t.Parallel()

	t.Run("should end when a signal shuts the service down", func(t *testing.T) {
		server, client := newMCPEventsClient(t)
		results := client.startWait(t, server, map[string]any{"after": server.events.currentID(), "types": []string{"checkpoint.held"}, "timeout_ms": 300_000})
		server.EndEventWaits()
		server.EndEventWaits() // a second call is harmless
		result := receiveWait(t, results)
		if text := mcpText(t, result); !result.IsError || !strings.Contains(text, `"service_stopping"`) {
			t.Fatalf("\nwanted:\nservice_stopping\ngot:\n%s", text)
		}
	})
}

func TestMCPEventsWaitOverflow(t *testing.T) {
	t.Parallel()

	t.Run("should not lose a match when events outrun the wait", func(t *testing.T) {
		server, client := newMCPEventsClient(t)
		results := client.startWait(t, server, map[string]any{"after": server.events.currentID(), "types": []string{"checkpoint.held"}, "timeout_ms": 300_000})
		for range eventQueueSize + 500 {
			server.events.publish("traffic.request", struct{}{})
		}
		server.events.publish("checkpoint.held", struct{}{})
		if got := decodeWait(t, receiveWait(t, results)); got.eventNames() != "checkpoint.held" || got.Reset != "" {
			t.Fatalf("\nwanted:\ncheckpoint.held\ngot:\n%+v", got)
		}
	})
}

func TestMCPEventsWaitReset(t *testing.T) {
	t.Parallel()

	server, client := newMCPEventsClient(t)
	expired := server.events.currentID()
	for range eventReplayEvents + 1 {
		server.events.publish("checkpoint.held", struct{}{})
	}
	for reason, after := range map[string]string{
		"expired":   expired,
		"restarted": uuid.NewString() + ".1",
		"invalid":   "nonsense",
	} {
		t.Run("should report "+reason+" and an id to continue from", func(t *testing.T) {
			arguments := map[string]any{"after": after, "types": []string{"checkpoint.held"}, "timeout_ms": 300_000}
			got := mcpCall[eventsWaitResult](t, client, "events_wait", arguments)
			if got.Reset != reason || len(got.Events) != 0 || got.TimedOut {
				t.Fatalf("\nwanted:\nreset %s with no events\ngot:\n%+v", reason, got)
			}
			arguments["after"], arguments["timeout_ms"] = got.After, 0
			if next := mcpCall[eventsWaitResult](t, client, "events_wait", arguments); next.Reset != "" || !next.TimedOut {
				t.Fatalf("\nwanted:\na wait that continues\ngot:\n%+v", next)
			}
		})
	}
}

func TestMCPEventsWaitLiveOnly(t *testing.T) {
	t.Parallel()

	server, client := newMCPEventsClient(t)
	arguments := map[string]any{"after": server.events.currentID(), "types": []string{"rig.log"}, "timeout_ms": 300_000}
	server.events.publishExtensionLive(uuid.New(), "rig.log", map[string]string{"text": "before"})

	t.Run("should return a live-only event that arrives during the wait, with no id", func(t *testing.T) {
		results := client.startWait(t, server, arguments)
		server.events.publishExtensionLive(uuid.New(), "rig.log", map[string]string{"text": "during"})
		got := decodeWait(t, receiveWait(t, results))
		if got.eventNames() != "rig.log" || got.Events[0].ID != "" || string(got.Events[0].Data) != `{"text":"during"}` || got.After != arguments["after"] {
			t.Fatalf("\nwanted:\nthe log written during the wait\ngot:\n%+v", got)
		}
	})
}

func TestMCPEventsWaitProjectSwitch(t *testing.T) {
	t.Parallel()

	t.Run("should let a project open while a call waits, and wait on across it", func(t *testing.T) {
		server, _, dir, _ := newProjectOpenServer(t)
		client := newMCPTestClient(t, server)
		cursor := mcpCall[eventsCursorResult](t, client, "events_cursor", nil).After
		waiting := client.startWait(t, server, map[string]any{"after": cursor, "types": []string{"checkpoint.held"}, "timeout_ms": 300_000})

		opened := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			opened <- requestControlAPI(server, http.MethodPost, "/project/open", projectOpenBody(filepath.Join(dir, "next.marasi")))
		}()
		select {
		case response := <-opened:
			if response.Code != http.StatusOK {
				t.Fatalf("\nwanted:\n200\ngot:\n%d %s", response.Code, response.Body)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("\nwanted:\nthe project to open\ngot:\nheld up by the wait")
		}
		got := mcpCall[eventsWaitResult](t, client, "events_wait", map[string]any{"after": cursor, "types": []string{"project.opened", "project.waiting"}})
		if got.eventNames() != "project.opened" {
			t.Fatalf("\nwanted:\nproject.opened, having waited for nothing\ngot:\n%+v", got)
		}
		server.events.publish("checkpoint.held", struct{}{})
		if got := decodeWait(t, receiveWait(t, waiting)); got.eventNames() != "checkpoint.held" {
			t.Fatalf("\nwanted:\nthe wait to go on in the new project\ngot:\n%+v", got)
		}
	})
}

// TestEventTypes keeps eventTypes equal to what the service publishes. It
// reads the source, since most events need a scenario of their own.
func TestEventTypes(t *testing.T) {
	t.Parallel()

	// Names that look like an event's but are not one an agent can wait for.
	notEvents := map[string]bool{
		droppedEvent.name: true, "stream.connected": true, "stream.reset": true,
		"websocket.held_by": true, "websocket.state": true, "websocket.transport": true,
		"upstream_proxy.active": true, "marasi.db": true,
	}
	named := regexp.MustCompile(`^[a-z][a-z_]*(\.[a-z_]+)+$`)
	groups := map[string]bool{}
	for _, name := range eventTypes {
		group, _, _ := strings.Cut(string(name), ".")
		groups[group] = true
	}
	published := map[string]bool{"launch.completed": true, "launch.cancelled": true, "launch.failed": true} // "launch." + status
	add := func(expression ast.Expr, always bool) {
		literal, ok := expression.(*ast.BasicLit)
		if !ok || literal.Kind != token.STRING {
			return
		}
		name, err := strconv.Unquote(literal.Value)
		group, _, _ := strings.Cut(name, ".")
		if err == nil && named.MatchString(name) && !notEvents[name] && (always || groups[group]) {
			published[name] = true
		}
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	inspect := func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.CallExpr:
			callee := ""
			switch function := node.Fun.(type) {
			case *ast.Ident:
				callee = function.Name
			case *ast.SelectorExpr:
				callee = function.Sel.Name
			}
			if strings.HasPrefix(callee, "publish") {
				for _, argument := range node.Args {
					add(argument, true)
				}
			}
		case *ast.BasicLit:
			add(node, false)
		}
		return true
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || name == "events_wait.go" {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, inspect)
	}

	t.Run("should list every event the service publishes, and no other", func(t *testing.T) {
		for name := range published {
			if !slices.Contains(eventTypes, eventType(name)) {
				t.Errorf("\nwanted:\n%s in eventTypes, or in notEvents\ngot:\nneither", name)
			}
		}
		for _, name := range eventTypes {
			if !published[string(name)] {
				t.Errorf("\nwanted:\n%s published by the service\ngot:\nno mention of it", name)
			}
		}
	})
}
