package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/scope"
)

func init() {
	scopeCmd.AddCommand(scopePutCommand(true), scopePutCommand(false))
}

// scopePutCommand is marasi scope include (in) or marasi scope exclude.
func scopePutCommand(in bool) *cobra.Command {
	use, short, status, where, action, opposite, operation := "include URL", "Put a URL in scope by changing the project's rules", scope.StatusIn, "in scope", "include", "exclude", "putting a URL in scope"
	if !in {
		use, short, status, where, action, opposite, operation = "exclude URL", "Put a URL out of scope by changing the project's rules", scope.StatusOut, "out of scope", "exclude", "include", "putting a URL out of scope"
	}
	return &cobra.Command{
		Use:   use,
		Short: short,
		Long: fmt.Sprintf(`Put a URL %[1]s, the same way as marasi-app's sitemap menu.

A URL with no scheme is taken as https. The command deletes the project
%[3]s rule that matches the URL exactly, if there is one, and stops there if
that leaves the URL %[1]s. Otherwise it adds a project %[2]s rule, even
when the default policy already puts the URL %[1]s, so the rule outlasts
a change of default. The rule's host and path are the URL's, escaped, and its
path pattern covers that path and everything below it. A URL with no path, or
the path /, gives a host-only rule. Scheme, port and the query string are not
part of the rule. An identical disabled project rule is enabled instead of a
second one being added, and an identical enabled one means nothing changes.

It never edits or deletes a global or extension-owned rule. When one of them
still keeps the URL from being %[1]s, the response names it as
blocked_by; remove or disable it with marasi scope rule update ID --disable.

Text output prints tested_url and in_scope, then a line for each rule deleted,
added or enabled, and for blocked_by: its id, action, owner and patterns.
--json prints the control API body: {"tested_url", "status", "in_scope",
"deleted", "added", "enabled", "blocked_by"}, each rule as scope list gives
it, or null.`, where, action, opposite),
		Example: fmt.Sprintf("  marasi scope %s https://target.com/admin\n  marasi scope %s target.com", action, action),
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			body, err := json.Marshal(map[string]string{"url": args[0], "status": string(status)})
			if err != nil {
				return fmt.Errorf("encoding scope request: %w", err)
			}
			response, err := runControlRequest(cmd, http.MethodPost, "/scope/url", operation, body)
			if err != nil {
				return err
			}
			if jsonOutput {
				_, err = cmd.OutOrStdout().Write(response)
				return err
			}
			return writeScopePutHuman(response, cmd.OutOrStdout())
		},
	}
}

// scopePutRuleOutput is a rule in the response of POST /scope/url.
type scopePutRuleOutput struct {
	scopeRuleOutput
	OwnerID string `json:"owner_id"`
}

func (rule scopePutRuleOutput) String() string {
	owner := rule.Owner
	if rule.OwnerID != "" {
		owner += " " + rule.OwnerID
	}
	text := fmt.Sprintf("rule %d (%s, %s)", rule.ID, rule.Action, owner)
	for _, part := range []struct{ name, pattern string }{{"scheme", rule.Scheme}, {"host", rule.Host}, {"port", rule.Port}, {"path", rule.Path}} {
		if part.pattern != "" {
			text += " " + part.name + "=" + part.pattern
		}
	}
	return text
}

func writeScopePutHuman(body []byte, stdout io.Writer) error {
	var response struct {
		TestedURL string              `json:"tested_url"`
		InScope   bool                `json:"in_scope"`
		Deleted   *scopePutRuleOutput `json:"deleted"`
		Added     *scopePutRuleOutput `json:"added"`
		Enabled   *scopePutRuleOutput `json:"enabled"`
		BlockedBy *scopePutRuleOutput `json:"blocked_by"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding scope response: %w", err)
	}
	var out strings.Builder
	fmt.Fprintf(&out, "tested_url: %s\nin_scope: %t\n", response.TestedURL, response.InScope)
	for _, line := range []struct {
		name string
		rule *scopePutRuleOutput
	}{{"deleted", response.Deleted}, {"added", response.Added}, {"enabled", response.Enabled}, {"blocked_by", response.BlockedBy}} {
		if line.rule != nil {
			fmt.Fprintf(&out, "%s: %s\n", line.name, line.rule)
		}
	}
	_, err := io.WriteString(stdout, out.String())
	return err
}
