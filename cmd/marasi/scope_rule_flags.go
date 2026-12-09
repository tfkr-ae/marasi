package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"
)

// scopeRuleFlagSet are the flags of a pair of add and update commands for
// scope rules, project or global, which share their parsing and request.
type scopeRuleFlagSet struct {
	// noun names the rule in help and confirmations: "scope rule" or
	// "global scope rule".
	noun string

	scheme, host, port, path, note, action string
	disabled, enable, disable              bool
}

// register adds the pattern and note flags to add and update, --disabled
// to add, and --action, --enable and --disable to update. hostExample is a
// host pattern for the --host help; disabledHelp is the --disabled help.
func (f *scopeRuleFlagSet) register(add, update *cobra.Command, hostExample, disabledHelp string) {
	for _, cmd := range []*cobra.Command{add, update} {
		cmd.Flags().StringVar(&f.scheme, "scheme", "", "Pattern for the scheme, such as https")
		cmd.Flags().StringVar(&f.host, "host", "", "Pattern for the host, such as "+hostExample)
		cmd.Flags().StringVar(&f.port, "port", "", "Pattern for the port, such as 8443")
		cmd.Flags().StringVar(&f.path, "path", "", "Pattern for the path, such as /api/.*")
		cmd.Flags().StringVar(&f.note, "note", "", "Why the rule exists")
	}
	add.Flags().BoolVar(&f.disabled, "disabled", false, disabledHelp)
	update.Flags().StringVar(&f.action, "action", "", "include or exclude")
	update.Flags().BoolVar(&f.enable, "enable", false, "Enable the rule")
	update.Flags().BoolVar(&f.disable, "disable", false, "Disable the rule; it takes no part in matching")
	update.MarkFlagsMutuallyExclusive("enable", "disable")
}

// patterns are the pattern and note flags given on cmd.
func (f *scopeRuleFlagSet) patterns(cmd *cobra.Command) map[string]any {
	fields := map[string]any{}
	for name, value := range map[string]string{"scheme": f.scheme, "host": f.host, "port": f.port, "path": f.path, "note": f.note} {
		if cmd.Flags().Changed(name) {
			fields[name] = value
		}
	}
	return fields
}

// addRunE adds a rule of the action args[0] by POST path.
func (f *scopeRuleFlagSet) addRunE(path string) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		fields := f.patterns(cmd)
		fields["action"] = args[0]
		if f.disabled {
			fields["enabled"] = false
		}
		return runScopeRuleWrite(cmd, f.noun, http.MethodPost, path, "adding "+f.noun, fields, "added")
	}
}

// updateRunE changes the rule of args[0], which parseID checks, by POST
// pathPrefix + id.
func (f *scopeRuleFlagSet) updateRunE(pathPrefix string, parseID func(string) (string, error)) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, args []string) error {
		id, err := parseID(args[0])
		if err != nil {
			return err
		}
		fields := f.patterns(cmd)
		if cmd.Flags().Changed("action") {
			fields["action"] = f.action
		}
		if f.enable {
			fields["enabled"] = true
		}
		if f.disable {
			fields["enabled"] = false
		}
		if len(fields) == 0 {
			return fmt.Errorf("%s: give at least one change", cmd.CommandPath())
		}
		return runScopeRuleWrite(cmd, f.noun, http.MethodPost, pathPrefix+id, "updating "+f.noun, fields, "updated")
	}
}

// runScopeRuleWrite sends fields, when there are any, to path and confirms
// "<noun> <id> <done>" with the id of the rule the response gives.
func runScopeRuleWrite(cmd *cobra.Command, noun, method, path, operation string, fields map[string]any, done string) error {
	var body []byte
	if fields != nil {
		encoded, err := json.Marshal(fields)
		if err != nil {
			return fmt.Errorf("encoding %s: %w", noun, err)
		}
		body = encoded
	}
	response, err := runControlRequest(cmd, method, path, operation, body)
	if err != nil {
		return err
	}
	// A project rule's id is a number and a global's a string; either
	// prints as it is.
	var rule struct {
		ID json.RawMessage `json:"id"`
	}
	if err := json.Unmarshal(response, &rule); err != nil {
		return fmt.Errorf("decoding %s: %w", noun, err)
	}
	return writeScopeMutationResult(cmd, response, fmt.Sprintf("%s %s %s", noun, bytes.Trim(rule.ID, `"`), done))
}
