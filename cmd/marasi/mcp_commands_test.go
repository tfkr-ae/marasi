package main

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"

	"github.com/tfkr-ae/marasi/service"
)

// commandTools are the tools of the commands whose tools are not just the
// command path with underscores. A key can end in a flag that makes the
// command a different tool.
var commandTools = map[string][]string{
	"armory run list --template":         {"armory_template_run_list"},
	"armory template create --from-pair": {"armory_template_create_from_pair"},
	"artifact upload":                    {"artifact_upload_to_finding", "artifact_upload_to_test_case"},
	"checkpoint drop":                    {"checkpoint_drop", "checkpoint_bulk_drop"},
	"checkpoint forward":                 {"checkpoint_forward", "checkpoint_bulk_forward"},
	"events":                             {"events_cursor", "events_wait"},
	"finding list-requests":              {"finding_get"},   // its items
	"test-case list-requests":            {"test_case_get"}, // its items
	"listener address":                   {"listener_status"},
	"rig library settings reset":         {"rig_library_settings_reset", "rig_library_settings_reset_key"},
	"rig run":                            {"rig_get", "rig_call"},
	"rig settings get":                   {"rig_get"},
	"rig settings set":                   {"rig_get", "document_list", "document_create", "document_update"}, // the marasi.settings document
	"rig update":                         {"rig_install"},                                                    // package_id with replace
	"traffic bulk metadata clear":        {"traffic_bulk_metadata"},
	"traffic bulk metadata set":          {"traffic_bulk_metadata"},
	"traffic bulk note append":           {"traffic_bulk_note"},
	"traffic bulk note clear":            {"traffic_bulk_note"},
	"traffic count --by":                 {"traffic_count_by_field", "traffic_count_by_path"},
	"traffic sitemap --node":             {"traffic_sitemap", "traffic_sitemap_levels"},
	"waypoint set":                       {"waypoint_set_text"},
	"waypoint show":                      {"waypoint_list"},         // returns both items and text
	"workshop history":                   {"workshop_history_runs"}, // the same as workshop history runs
	"workshop history --clear":           {"workshop_history_runs_clear"},
	"workshop history hooks --clear":     {"workshop_history_hooks_clear"},
	"workshop history runs --clear":      {"workshop_history_runs_clear"},
	"workshop snippet delete --library":  {"workshop_library_snippet_delete"},
	"workshop snippet get --library":     {"workshop_library_snippet_get"},
	"workshop snippet list --library":    {"workshop_library_snippet_list"},
	"workshop snippet save":              {"workshop_snippet_create", "workshop_snippet_update"},
	"workshop snippet save --library":    {"workshop_library_snippet_create", "workshop_library_snippet_update"},
}

// commandsWithoutTools are the commands that need no tool, with the reason.
var commandsWithoutTools = map[string]string{
	"mcp":           "serves the tools themselves",
	"rig pack":      "rig_install and rig_validate take a folder or the files",
	"rig push":      "rig_install takes a folder or the files, and replaces the running version",
	"service list":  "works without an instance; a client is connected to one",
	"service start": "works without an instance; starting one means choosing a project",
	"skill":         "guide replaces it",
}

// toolsWithoutCommands are the tools no command stands for, with the reason.
var toolsWithoutCommands = map[string]string{
	"checkpoint_enable":         "a route the CLI has no command for",
	"checkpoint_script_approve": "a route the CLI has no command for",
	"checkpoint_script_get":     "a route the CLI has no command for",
	"checkpoint_script_reset":   "a route the CLI has no command for",
	"checkpoint_script_update":  "a route the CLI has no command for",
	"guide":                     "the skill command prints the CLI's version of it",
	"project_bootstrap":         "a startup snapshot route for app shells; the CLI has individual commands",
	"rig_archive_download":      "a route the CLI has no command for",
	"rig_asset_download":        "a route the CLI has no command for",
	"rig_contract":              "rig api prints one entry of it",
	"rig_files":                 "a route the CLI has no command for",
	"rig_library_get":           "a route the CLI has no command for",
	"rig_validate":              "rig pack checks a folder without an instance",
	"scope_rule_check":          "a route the CLI has no command for",
	"traffic_read":              "a route the CLI has no command for",
	"traffic_response_joined":   "a route the CLI has no command for",
	"update_cancel":             "a route the CLI has no command for",
	"workshop_run_stop":         "a route the CLI has no command for",
}

// TestMCPCoversCommands keeps the tools and the CLI in step. The routes are
// checked in the service package; this finds commands that do more than their
// route.
func TestMCPCoversCommands(t *testing.T) {
	t.Parallel()

	tools := declaredToolNames(t)
	commands := map[string]*cobra.Command{}
	var walk func(*cobra.Command)
	walk = func(command *cobra.Command) {
		if command.Runnable() && !showsOnlyHelp(command) {
			commands[strings.TrimPrefix(command.CommandPath(), "marasi ")] = command
		}
		for _, child := range command.Commands() {
			// Cobra adds these two to the root command when it first runs.
			if child.Name() != "help" && child.Name() != "completion" {
				walk(child)
			}
		}
	}
	walk(rootCmd)
	used := map[string]bool{}

	t.Run("should have a tool for every command, or a reason for none", func(t *testing.T) {
		for path := range commands {
			names, mapped := commandTools[path]
			if _, exempt := commandsWithoutTools[path]; exempt {
				continue
			}
			if !mapped {
				names = []string{strings.NewReplacer(" ", "_", "-", "_").Replace(path)}
			}
			for _, name := range names {
				used[name] = true
				if !slices.Contains(tools, name) {
					t.Errorf("marasi %s has no tool %s: declare it, or add the command to commandTools or commandsWithoutTools", path, name)
				}
			}
		}
		for key, names := range commandTools {
			path, flag, _ := strings.Cut(key, " --")
			if command := commands[path]; command == nil || flag != "" && !acceptsFlag(command, "--"+flag) {
				t.Errorf("commandTools has %q, which is not a command: delete its line", key)
			}
			for _, name := range names {
				used[name] = true
				if !slices.Contains(tools, name) {
					t.Errorf("%q names the tool %s, which does not exist", key, name)
				}
			}
		}
		for path := range commandsWithoutTools {
			if commands[path] == nil || commandTools[path] != nil {
				t.Errorf("commandsWithoutTools has %q, which is not a command or has a tool: delete its line", path)
			}
		}
	})

	t.Run("should have a command for every tool, or a reason for none", func(t *testing.T) {
		for _, name := range tools {
			if _, exempt := toolsWithoutCommands[name]; exempt == used[name] {
				t.Errorf("%s must either belong to a command or be in toolsWithoutCommands (belongs to one: %v)", name, used[name])
			}
		}
		for name := range toolsWithoutCommands {
			if !slices.Contains(tools, name) {
				t.Errorf("toolsWithoutCommands has %s, which is not a tool: delete its line", name)
			}
		}
	})
}

// showsOnlyHelp reports whether command only groups its subcommands.
func showsOnlyHelp(command *cobra.Command) bool {
	return command.RunE != nil && reflect.ValueOf(command.RunE).Pointer() == reflect.ValueOf(showSubcommandHelp).Pointer()
}

// declaredToolNames returns the tools an MCP client of this build sees.
func declaredToolNames(t *testing.T) []string {
	t.Helper()
	server, err := service.NewMCPBridgeServer("test", nil)
	if err != nil {
		t.Fatal(err)
	}
	client, bridge := mcp.NewInMemoryTransports()
	if _, err := server.Connect(context.Background(), bridge, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil).Connect(context.Background(), client, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return bridgeToolNames(t, session)
}
