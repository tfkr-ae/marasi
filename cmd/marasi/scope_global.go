package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

var (
	scopeGlobalScheme   string
	scopeGlobalHost     string
	scopeGlobalPort     string
	scopeGlobalPath     string
	scopeGlobalNote     string
	scopeGlobalAction   string
	scopeGlobalDisabled bool
	scopeGlobalEnable   bool
	scopeGlobalDisable  bool
)

func init() {
	for _, cmd := range []*cobra.Command{scopeGlobalAddCmd, scopeGlobalUpdateCmd} {
		cmd.Flags().StringVar(&scopeGlobalScheme, "scheme", "", "Pattern for the scheme, such as https")
		cmd.Flags().StringVar(&scopeGlobalHost, "host", "", `Pattern for the host, such as (.*\.)?google\.com`)
		cmd.Flags().StringVar(&scopeGlobalPort, "port", "", "Pattern for the port, such as 443")
		cmd.Flags().StringVar(&scopeGlobalPath, "path", "", "Pattern for the path, such as /api/.*")
		cmd.Flags().StringVar(&scopeGlobalNote, "note", "", "Why the rule exists")
	}
	scopeGlobalAddCmd.Flags().BoolVar(&scopeGlobalDisabled, "disabled", false, "Add the global disabled; projects that lack it get a disabled copy")
	scopeGlobalUpdateCmd.Flags().StringVar(&scopeGlobalAction, "action", "", "include or exclude")
	scopeGlobalUpdateCmd.Flags().BoolVar(&scopeGlobalEnable, "enable", false, "Enable the global")
	scopeGlobalUpdateCmd.Flags().BoolVar(&scopeGlobalDisable, "disable", false, "Disable the global")
	scopeGlobalUpdateCmd.MarkFlagsMutuallyExclusive("enable", "disable")
	scopeGlobalCmd.AddCommand(scopeGlobalListCmd, scopeGlobalAddCmd, scopeGlobalUpdateCmd, scopeGlobalRemoveCmd, scopeGlobalResetCmd)
	scopeCmd.AddCommand(scopeGlobalCmd)
}

var scopeGlobalCmd = &cobra.Command{
	Use:   "global",
	Short: "Manage this machine's global scope rules",
	Long: `Manage this machine's global scope rules, kept in marasi_config.yaml and
shared by every service instance using this config directory.

Every project opened on this machine carries a copy of each global, so a shared
project brings the rules to a colleague. Opening a project adds the globals it
lacks and updates copies whose action, patterns or note changed; it never
deletes a copy and keeps the project's enabled choice. A change made here
reaches the open project of the instance you ask at once, and another
instance's project when it next opens.

Marasi ships built-in globals with fixed ids: excludes for Chrome's background
traffic. A machine is given each built-in once, so one you remove or change
stays that way, and a built-in a later release adds still arrives. Because the
ids are fixed, two testers' copies of a built-in are one rule in a shared
project. marasi scope global reset puts them back as shipped.

In scope list, a copy shows owner global. Inside a project it can only be
enabled or disabled, unless it is orphaned (this machine has no global with its
id); an orphaned copy can also be removed with marasi scope rule remove.`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var scopeGlobalListCmd = &cobra.Command{
	Use:   "list",
	Short: "List this machine's global scope rules",
	Long: `List this machine's global scope rules in the order they were added.

Text output prints a table with each global's id, action, enabled state,
patterns and note. An empty pattern prints as -. --json prints the control API
body: {"items": [{"id", "action", "scheme", "host", "port", "path", "enabled",
"note"}]}.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		response, err := runControlRequest(cmd, http.MethodGet, "/scope/globals", "listing global scope rules", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, response)
		}
		return writeScopeGlobalListHuman(response, cmd.OutOrStdout())
	},
}

var scopeGlobalAddCmd = &cobra.Command{
	Use:   "add include|exclude",
	Short: "Add a global scope rule",
	Long: `Add a global scope rule with a new id. The open project gets a copy at once.

` + scopeRulePatterns + `

A pattern that does not compile is refused with invalid_scope_rule and Go's
reason. Text output confirms the new global's id on stderr. --json prints the
global as scope global list gives it.`,
	Example:   `  marasi scope global add exclude --host '(.*\.)?google-analytics\.com' --note 'tracking noise'`,
	Args:      cobra.MatchAll(cobra.ExactArgs(1), cobra.OnlyValidArgs),
	ValidArgs: []string{"include", "exclude"},
	RunE: func(cmd *cobra.Command, args []string) error {
		fields := scopeGlobalFlags(cmd)
		fields["action"] = args[0]
		if scopeGlobalDisabled {
			fields["enabled"] = false
		}
		return runScopeGlobalWrite(cmd, http.MethodPost, "/scope/globals", "adding global scope rule", fields, "added")
	},
}

var scopeGlobalUpdateCmd = &cobra.Command{
	Use:   "update ID",
	Short: "Change a global scope rule",
	Long: `Change a global scope rule. Only the flags given change; pass a flag with an
empty value (--path '') to clear a pattern.

` + scopeRulePatterns + `

The open project's copy takes the new action, patterns and note at once, and
keeps its enabled state: the global's enabled flag only sets how a project
that lacks the global first gets its copy.

Text output confirms on stderr. --json prints the global as scope global list
gives it.`,
	Example: `  marasi scope global update 0b6f5f7c-3c43-4b39-9a8e-0d0f1c2a3b4c --path '/collect.*'`,
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := scopeGlobalID(args[0])
		if err != nil {
			return err
		}
		fields := scopeGlobalFlags(cmd)
		if cmd.Flags().Changed("action") {
			fields["action"] = scopeGlobalAction
		}
		if scopeGlobalEnable {
			fields["enabled"] = true
		}
		if scopeGlobalDisable {
			fields["enabled"] = false
		}
		if len(fields) == 0 {
			return fmt.Errorf("%s: give at least one change", cmd.CommandPath())
		}
		return runScopeGlobalWrite(cmd, http.MethodPost, "/scope/globals/"+id, "updating global scope rule", fields, "updated")
	},
}

var scopeGlobalRemoveCmd = &cobra.Command{
	Use:   "remove ID",
	Short: "Remove a global scope rule and the open project's copy",
	Long: `Remove a global scope rule from this machine, and its copy from the open
project. Copies in other projects stay; they show as orphaned on this machine
and can be removed there with marasi scope rule remove.

Text output confirms on stderr. --json prints the removed global.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := scopeGlobalID(args[0])
		if err != nil {
			return err
		}
		return runScopeGlobalWrite(cmd, http.MethodDelete, "/scope/globals/"+id, "removing global scope rule", nil, "removed")
	},
}

var scopeGlobalResetCmd = &cobra.Command{
	Use:   "reset",
	Short: "Put the built-in global scope rules back as shipped",
	Long: `Put every built-in global scope rule back to its shipped state: its action,
patterns, note and enabled flag, and add back any you removed. Your own globals
are left alone.

The open project's copies take the shipped action, patterns and note at once,
and keep the project's enabled state.

Text output confirms on stderr. --json prints the globals after the reset, as
scope global list gives them.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		response, err := runControlRequest(cmd, http.MethodPost, "/scope/globals/reset", "resetting built-in global scope rules", nil)
		if err != nil {
			return err
		}
		return writeScopeMutationResult(cmd, response, "built-in global scope rules reset")
	},
}

// scopeGlobalFlags are the pattern and note flags given on cmd.
func scopeGlobalFlags(cmd *cobra.Command) map[string]any {
	fields := map[string]any{}
	for name, value := range map[string]string{"scheme": scopeGlobalScheme, "host": scopeGlobalHost, "port": scopeGlobalPort, "path": scopeGlobalPath, "note": scopeGlobalNote} {
		if cmd.Flags().Changed(name) {
			fields[name] = value
		}
	}
	return fields
}

func scopeGlobalID(arg string) (string, error) {
	id, err := uuid.Parse(arg)
	if err != nil {
		return "", fmt.Errorf("invalid global scope rule id %q: use the id scope global list gives", arg)
	}
	return id.String(), nil
}

func runScopeGlobalWrite(cmd *cobra.Command, method, path, operation string, fields map[string]any, done string) error {
	var body []byte
	if fields != nil {
		encoded, err := json.Marshal(fields)
		if err != nil {
			return fmt.Errorf("encoding global scope rule: %w", err)
		}
		body = encoded
	}
	response, err := runControlRequest(cmd, method, path, operation, body)
	if err != nil {
		return err
	}
	var global struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(response, &global); err != nil {
		return fmt.Errorf("decoding global scope rule: %w", err)
	}
	return writeScopeMutationResult(cmd, response, fmt.Sprintf("global scope rule %s %s", global.ID, done))
}

func writeScopeGlobalListHuman(body []byte, stdout io.Writer) error {
	var response struct {
		Items []struct {
			ID      string `json:"id"`
			Action  string `json:"action"`
			Scheme  string `json:"scheme"`
			Host    string `json:"host"`
			Port    string `json:"port"`
			Path    string `json:"path"`
			Enabled bool   `json:"enabled"`
			Note    string `json:"note"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding global scope rule list: %w", err)
	}
	table := newListTable(stdout, "ID", "ACTION", "ENABLED", "SCHEME", "HOST", "PORT", "PATH", "NOTE")
	for _, global := range response.Items {
		table.row(global.ID, global.Action, global.Enabled, orDash(global.Scheme), orDash(global.Host), orDash(global.Port), orDash(global.Path), global.Note)
	}
	return table.flush()
}
