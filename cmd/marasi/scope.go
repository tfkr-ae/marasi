package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"

	"github.com/spf13/cobra"
)

// scopeRulePatterns explains the pattern flags in every rule command's help.
const scopeRulePatterns = `Each pattern is a Go regular expression (RE2) that must match the whole of
its URL part, so widen it with .* when you mean to: (.*\.)?target\.com, /admin.*.
An empty or absent pattern matches anything. Host has no port; port is the
effective port (443 for https, 80 for http when none is given); path never
includes the query string, which no rule matches.

An enabled exclude that matches puts a request out of scope, whatever else
matches. Otherwise an enabled include that matches puts it in scope. Otherwise
the default policy decides. Rules have no order.`

var (
	scopeRuleScheme   string
	scopeRuleHost     string
	scopeRulePort     string
	scopeRulePath     string
	scopeRuleNote     string
	scopeRuleAction   string
	scopeRuleDisabled bool
	scopeRuleEnable   bool
	scopeRuleDisable  bool
)

func init() {
	for _, cmd := range []*cobra.Command{scopeRuleAddCmd, scopeRuleUpdateCmd} {
		cmd.Flags().StringVar(&scopeRuleScheme, "scheme", "", "Pattern for the scheme, such as https")
		cmd.Flags().StringVar(&scopeRuleHost, "host", "", `Pattern for the host, such as (.*\.)?target\.com`)
		cmd.Flags().StringVar(&scopeRulePort, "port", "", "Pattern for the port, such as 8443")
		cmd.Flags().StringVar(&scopeRulePath, "path", "", "Pattern for the path, such as /api/.*")
		cmd.Flags().StringVar(&scopeRuleNote, "note", "", "Why the rule exists")
	}
	scopeRuleAddCmd.Flags().BoolVar(&scopeRuleDisabled, "disabled", false, "Add the rule disabled")
	scopeRuleUpdateCmd.Flags().StringVar(&scopeRuleAction, "action", "", "include or exclude")
	scopeRuleUpdateCmd.Flags().BoolVar(&scopeRuleEnable, "enable", false, "Enable the rule")
	scopeRuleUpdateCmd.Flags().BoolVar(&scopeRuleDisable, "disable", false, "Disable the rule; it takes no part in matching")
	scopeRuleUpdateCmd.MarkFlagsMutuallyExclusive("enable", "disable")
	scopeRuleCmd.AddCommand(scopeRuleAddCmd, scopeRuleUpdateCmd, scopeRuleRemoveCmd)
	scopeCmd.AddCommand(scopeListCmd, scopeCheckCmd, scopeRuleCmd, scopeDefaultCmd, scopeEnableCmd, scopeDisableCmd)
	rootCmd.AddCommand(scopeCmd)
}

var scopeCmd = &cobra.Command{
	Use:   "scope",
	Short: "Manage the open project's scope and check URLs against it",
	Long: `Manage the open project's scope: its rules, its default policy and its switch.

Scope is stored in the project. A change applies to the next request and
survives reopening the project. An out-of-scope request reaches the origin
untouched and is not stored; launches and Armory runs are always in scope.
While scope is switched off, everything is in scope.`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var scopeListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the scope switch, the default policy and every rule",
	Long: `List the scope switch, the default policy and every rule by id.

Owner is project, global (a copy of one of this machine's global scope rules,
see marasi scope global) or extension. A global copy can only be enabled or
disabled, unless it is orphaned: this machine has no global with its id. An
orphaned copy can also be removed.

Text output prints enabled and default lines, then a table with each rule's id,
action, owner (global (orphaned) for an orphaned copy), enabled state, patterns
and note. An empty pattern prints as -. --json prints the control API body:
{"enabled", "default", "rules": [{"id", "action", "scheme", "host", "port",
"path", "enabled", "note", "owner", "owner_id", "orphaned"}]}, where owner_id
names the global or extension and is absent for a project rule, and "orphaned"
is present only on a global copy.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		response, err := runControlRequest(cmd, http.MethodGet, "/scope", "listing scope rules", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, response)
		}
		return writeScopeListHuman(response, cmd.OutOrStdout())
	},
}

var scopeCheckCmd = &cobra.Command{
	Use:   "check URL",
	Short: "Check whether a URL is in scope and which rule decides",
	Long: `Check whether a URL is in scope under the rules and the default policy.

A URL with no scheme is taken as https. The answer is the rules' answer even
while scope is switched off; scope_enabled says whether it applies to traffic.
The deciding rule is the lowest id among the matching enabled excludes,
otherwise among the matching enabled includes; there is none when the default
policy decides.

Text output prints tested_url, in_scope, the deciding rule's id, action and
owner when there is one, and scope_enabled. --json prints the control API body:
{"in_scope", "tested_url", "rule" (a rule as scope list gives it, or null),
"scope_enabled"}.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		body, err := json.Marshal(struct {
			URL string `json:"url"`
		}{URL: args[0]})
		if err != nil {
			return fmt.Errorf("encoding scope check request: %w", err)
		}
		response, err := runControlRequest(cmd, http.MethodPost, "/scope/check", "checking scope", body)
		if err != nil {
			return err
		}
		if jsonOutput {
			_, err = cmd.OutOrStdout().Write(response)
			return err
		}
		return writeScopeCheckHuman(response, cmd.OutOrStdout())
	},
}

var scopeRuleCmd = &cobra.Command{
	Use:   "rule",
	Short: "Add, update or remove the project's scope rules",
	Args:  cobra.NoArgs,
	RunE:  showSubcommandHelp,
}

var scopeRuleAddCmd = &cobra.Command{
	Use:   "add include|exclude",
	Short: "Add a project scope rule",
	Long: `Add a project scope rule that includes or excludes the requests it matches.

` + scopeRulePatterns + `

A pattern that does not compile is refused with invalid_scope_rule and Go's
reason. Text output confirms the new rule's id on stderr. --json prints the
rule as scope list gives it.`,
	Example: `  marasi scope rule add include --host '(.*\.)?target\.com'
  marasi scope rule add exclude --host 'target\.com' --path '/logout.*' --note 'keeps the session'`,
	Args:      cobra.ExactArgs(1),
	ValidArgs: []string{"include", "exclude"},
	RunE: func(cmd *cobra.Command, args []string) error {
		fields := scopeRuleFlags(cmd)
		fields["action"] = args[0]
		if scopeRuleDisabled {
			fields["enabled"] = false
		}
		return runScopeRuleWrite(cmd, http.MethodPost, "/scope/rules", "adding scope rule", fields, "added")
	},
}

var scopeRuleUpdateCmd = &cobra.Command{
	Use:   "update ID",
	Short: "Change a project scope rule's patterns, action, note or enabled state",
	Long: `Change a scope rule. Only the flags given change; pass a flag with an empty
value (--path '') to clear a pattern.

` + scopeRulePatterns + `

Text output confirms on stderr. --json prints the rule as scope list gives it.`,
	Example: `  marasi scope rule update 3 --path '/api/.*'
  marasi scope rule update 3 --disable`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := scopeRuleID(args[0])
		if err != nil {
			return err
		}
		fields := scopeRuleFlags(cmd)
		if cmd.Flags().Changed("action") {
			fields["action"] = scopeRuleAction
		}
		if scopeRuleEnable {
			fields["enabled"] = true
		}
		if scopeRuleDisable {
			fields["enabled"] = false
		}
		if len(fields) == 0 {
			return fmt.Errorf("%s: give at least one change", cmd.CommandPath())
		}
		return runScopeRuleWrite(cmd, http.MethodPost, "/scope/rules/"+id, "updating scope rule", fields, "updated")
	},
}

var scopeRuleRemoveCmd = &cobra.Command{
	Use:   "remove ID",
	Short: "Remove a project scope rule",
	Long: `Remove a scope rule. To pause a rule instead, disable it with
marasi scope rule update ID --disable.

Text output confirms on stderr. --json prints the removed rule.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := scopeRuleID(args[0])
		if err != nil {
			return err
		}
		return runScopeRuleWrite(cmd, http.MethodDelete, "/scope/rules/"+id, "removing scope rule", nil, "removed")
	},
}

var scopeDefaultCmd = &cobra.Command{
	Use:   "default in|out",
	Short: "Set the default policy for requests no rule matches",
	Long: `Set the default policy: where a request that no enabled rule matches falls.
A new project starts in.

Text output confirms on stderr. --json prints the scope as scope list gives it.`,
	Args:      cobra.ExactArgs(1),
	ValidArgs: []string{"in", "out"},
	RunE: func(cmd *cobra.Command, args []string) error {
		if args[0] != "in" && args[0] != "out" {
			return fmt.Errorf("%s: the default policy is in or out, not %q", cmd.CommandPath(), args[0])
		}
		body, _ := json.Marshal(map[string]string{"default": args[0]})
		response, err := runControlRequest(cmd, http.MethodPost, "/scope/default", "setting the default policy", body)
		if err != nil {
			return err
		}
		return writeScopeMutationResult(cmd, response, "default policy set to "+args[0])
	},
}

var scopeEnableCmd = scopeSwitchCommand(true)
var scopeDisableCmd = scopeSwitchCommand(false)

func scopeSwitchCommand(enabled bool) *cobra.Command {
	use, short, long, done := "enable", "Switch scope on", `Switch scope on, so the rules and the default policy decide which requests
are in scope. A new project starts with scope on.`, "scope switched on"
	if !enabled {
		use, short, long, done = "disable", "Switch scope off, so everything is in scope", `Switch scope off: every request is in scope and the rules are kept. scope
check still reports what the rules say.`, "scope switched off"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Long:  long + "\n\nText output confirms on stderr. --json prints the scope as scope list gives it.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			body, _ := json.Marshal(map[string]bool{"enabled": enabled})
			response, err := runControlRequest(cmd, http.MethodPost, "/scope/enabled", "switching scope", body)
			if err != nil {
				return err
			}
			return writeScopeMutationResult(cmd, response, done)
		},
	}
}

// scopeRuleFlags are the pattern and note flags given on cmd.
func scopeRuleFlags(cmd *cobra.Command) map[string]any {
	fields := map[string]any{}
	for name, value := range map[string]string{"scheme": scopeRuleScheme, "host": scopeRuleHost, "port": scopeRulePort, "path": scopeRulePath, "note": scopeRuleNote} {
		if cmd.Flags().Changed(name) {
			fields[name] = value
		}
	}
	return fields
}

func scopeRuleID(arg string) (string, error) {
	id, err := strconv.ParseInt(arg, 10, 64)
	if err != nil || id <= 0 {
		return "", fmt.Errorf("invalid scope rule id %q: use the id scope list gives", arg)
	}
	return strconv.FormatInt(id, 10), nil
}

func runScopeRuleWrite(cmd *cobra.Command, method, path, operation string, fields map[string]any, done string) error {
	var body []byte
	if fields != nil {
		encoded, err := json.Marshal(fields)
		if err != nil {
			return fmt.Errorf("encoding scope rule: %w", err)
		}
		body = encoded
	}
	response, err := runControlRequest(cmd, method, path, operation, body)
	if err != nil {
		return err
	}
	var rule struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal(response, &rule); err != nil {
		return fmt.Errorf("decoding scope rule: %w", err)
	}
	return writeScopeMutationResult(cmd, response, fmt.Sprintf("scope rule %d %s", rule.ID, done))
}

func writeScopeMutationResult(cmd *cobra.Command, response []byte, confirmation string) error {
	if jsonOutput {
		_, err := cmd.OutOrStdout().Write(response)
		return err
	}
	_, err := fmt.Fprintln(cmd.ErrOrStderr(), confirmation)
	return err
}

type scopeRuleOutput struct {
	ID      int64  `json:"id"`
	Action  string `json:"action"`
	Scheme  string `json:"scheme"`
	Host    string `json:"host"`
	Port    string `json:"port"`
	Path    string `json:"path"`
	Enabled bool   `json:"enabled"`
	Note    string `json:"note"`
	Owner   string `json:"owner"`
	// Orphaned is present only on a global's copy.
	Orphaned *bool `json:"orphaned"`
}

// ownerLabel is the rule's owner as the text table prints it.
func (rule scopeRuleOutput) ownerLabel() string {
	if rule.Orphaned != nil && *rule.Orphaned {
		return rule.Owner + " (orphaned)"
	}
	return rule.Owner
}

func orDash(pattern string) string {
	if pattern == "" {
		return "-"
	}
	return pattern
}

func writeScopeListHuman(body []byte, stdout io.Writer) error {
	var response struct {
		Enabled bool              `json:"enabled"`
		Default string            `json:"default"`
		Rules   []scopeRuleOutput `json:"rules"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding scope list response: %w", err)
	}
	if _, err := fmt.Fprintf(stdout, "enabled: %t\ndefault: %s\n", response.Enabled, response.Default); err != nil {
		return err
	}
	table := newListTable(stdout, "ID", "ACTION", "OWNER", "ENABLED", "SCHEME", "HOST", "PORT", "PATH", "NOTE")
	for _, rule := range response.Rules {
		table.row(rule.ID, rule.Action, rule.ownerLabel(), rule.Enabled, orDash(rule.Scheme), orDash(rule.Host), orDash(rule.Port), orDash(rule.Path), rule.Note)
	}
	return table.flush()
}

func writeScopeCheckHuman(body []byte, stdout io.Writer) error {
	var response struct {
		InScope      bool             `json:"in_scope"`
		TestedURL    string           `json:"tested_url"`
		Rule         *scopeRuleOutput `json:"rule"`
		ScopeEnabled bool             `json:"scope_enabled"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding scope check response: %w", err)
	}
	if _, err := fmt.Fprintf(stdout, "tested_url: %s\nin_scope: %t\n", response.TestedURL, response.InScope); err != nil {
		return err
	}
	if response.Rule != nil {
		if _, err := fmt.Fprintf(stdout, "rule: %d (%s, %s)\n", response.Rule.ID, response.Rule.Action, response.Rule.Owner); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(stdout, "scope_enabled: %t\n", response.ScopeEnabled)
	return err
}
