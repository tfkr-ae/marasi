package service

import (
	"io"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// routesWithoutTools are the patterns that need no tool, with the reason.
var routesWithoutTools = map[string]string{
	mcpPath:          "serves the tools themselves",
	"GET /wordlist/": "only refuses a wordlist with no name",
	"/rigs":          "hands requests on to the rig muxes, whose routes are listed",
	"/rigs/":         "hands requests on to the rig muxes, whose routes are listed",
}

// TestMCPCoverage keeps the tools and the control API's routes in step.
func TestMCPCoverage(t *testing.T) {
	t.Parallel()

	server, _, _, _ := newProjectOpenServer(t)
	server.EnableControlAddress("", nil, io.Discard)
	registered := registeredRoutes(t, server)
	tools, err := builtMCPTools()
	if err != nil {
		t.Fatalf("\nwanted:\nevery tool declared correctly\ngot:\n%v", err)
	}

	t.Run("should read routes registered directly, by helpers, in loops and in every mounted mux", func(t *testing.T) {
		for _, route := range []string{
			"GET /traffic", "/logs", "/service/status", "POST /service/stop", "POST /service/control-listener/start",
			"/listener/start", "/project/export", "GET /checkpoint", "POST /armory/run/{id}/pause", "POST /traffic/bulk/unlink",
			"GET /rigs/{id}/assets/{path...}", "GET /rigs/library", "GET /rigs/trust", "POST /rigs/validate",
		} {
			if !slices.Contains(registered, route) {
				t.Errorf("\nwanted:\n%s among the registered routes\ngot:\n%v", route, registered)
			}
		}
	})

	t.Run("should have a tool for every route, or list it as pending", func(t *testing.T) {
		covered := map[string]bool{}
		for _, tool := range tools {
			if tool.route == "" {
				continue
			}
			route := registeredRoute(registered, tool.route)
			if route == "" {
				t.Errorf("\nwanted:\n%s to call a registered route\ngot:\n%s", tool.name, tool.route)
			}
			covered[route] = true
		}
		pending := map[string]bool{}
		for _, route := range pendingToolRoutes {
			switch {
			case pending[route]:
				t.Errorf("%s is pending twice", route)
			case !slices.Contains(registered, route):
				t.Errorf("pending route %s is not registered; delete its line from mcp_pending_test.go", route)
			case covered[route]:
				t.Errorf("pending route %s has a tool; delete its line from mcp_pending_test.go", route)
			}
			pending[route] = true
		}
		for _, route := range registered {
			_, exempt := routesWithoutTools[route]
			if !covered[route] && !pending[route] && !exempt {
				t.Errorf("route %q has no tool: declare one with declareTool beside its registration", route)
			}
		}
	})

	t.Run("should mark the tool of a route that changes nothing on GET as read-only", func(t *testing.T) {
		for _, tool := range tools {
			if strings.HasPrefix(tool.route, "GET ") && !tool.published.Annotations.ReadOnlyHint && tool.run == nil {
				t.Errorf("%s calls %s but is not read-only", tool.name, tool.route)
			}
		}
	})
}

// registeredRoute returns the registered pattern a tool's route reaches, ""
// for none. A pattern with no method serves any.
func registeredRoute(registered []string, route string) string {
	if slices.Contains(registered, route) {
		return route
	}
	if _, path, ok := strings.Cut(route, " "); ok && slices.Contains(registered, path) {
		return path
	}
	return ""
}

// registeredRoutes returns the full pattern of every route server serves,
// sorted. They come from the muxes and not from the source, which cannot
// show the routes registered in loops and helpers.
func registeredRoutes(t *testing.T, server *Server) []string {
	t.Helper()
	mounted := map[string]bool{}
	var routes []string
	for _, mount := range server.mounts {
		if mount.prefix != "" {
			mounted[mount.prefix+"/"] = true
		}
		for _, pattern := range muxPatterns(t, mount.mux) {
			method, path, ok := strings.Cut(pattern, " ")
			if !ok {
				method, path = "", pattern
			} else {
				method += " "
			}
			routes = append(routes, method+mount.prefix+path)
		}
	}
	for _, pattern := range muxPatterns(t, server.mux) {
		if !mounted[pattern] {
			routes = append(routes, pattern)
		}
	}
	slices.Sort(routes)
	return routes
}

// muxPatterns returns the patterns registered on mux, which net/http does not
// export: it walks the mux's routing tree.
func muxPatterns(t *testing.T, mux *http.ServeMux) []string {
	t.Helper()
	var patterns []string
	var walk func(node reflect.Value)
	walk = func(node reflect.Value) {
		if node.Kind() == reflect.Pointer {
			if node.IsNil() {
				return
			}
			node = node.Elem()
		}
		if pattern := node.FieldByName("pattern"); !pattern.IsNil() {
			patterns = append(patterns, pattern.Elem().FieldByName("str").String())
		}
		children := node.FieldByName("children")
		few, many := children.FieldByName("s"), children.FieldByName("m")
		for i := range few.Len() {
			walk(few.Index(i).FieldByName("value"))
		}
		for _, key := range many.MapKeys() {
			walk(many.MapIndex(key))
		}
		walk(node.FieldByName("emptyChild"))
		walk(node.FieldByName("multiChild"))
	}
	walk(reflect.ValueOf(mux).Elem().FieldByName("tree"))
	if len(patterns) == 0 {
		t.Fatal("\nwanted:\nthe mux's patterns\ngot:\nnone: net/http's routing tree has changed")
	}
	return patterns
}
