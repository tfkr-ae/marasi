package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

var extensionRunConfirmed bool

func init() {
	extensionRunCmd.Flags().BoolVar(&extensionRunConfirmed, "yes", false, "Run an action that asks for confirmation")
	extensionCmd.AddCommand(extensionRunCmd)
}

var extensionRunCmd = &cobra.Command{
	Use:   "run RIG ACTION [ID...]",
	Short: "Run a rig action and print its message",
	Long: fmt.Sprintf(`Run an action an enabled rig declares in its manifest: read the rig
(GET /rigs/{uuid}), then call the action's route with its input
(POST /rigs/{uuid}/fn/{route}).

ACTION is an action's id. "rig get RIG --json" lists them under
manifest.actions, where "on" is what an action runs on: pair, finding or
test_case need 1 to %d ids of that kind, and project takes none. An
action with "confirm" set runs only with --yes.

Text output is the action's message, then "open:" with the pair, finding,
test_case or launchpad id, the Ledger query, or "interface" (with an
optional focus value) that its result names. --json prints everything
the route returned. "rig api actions" describes the input and the result.

Refused with rig_changed (409) if the rig changes between the two
requests. Other refusals are those of "rig call".`, domain.MaxExtensionActionIDs),
	Args: cobra.MinimumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		ids := args[2:]
		if len(ids) > domain.MaxExtensionActionIDs {
			return fmt.Errorf("an action runs on at most %d ids, not %d", domain.MaxExtensionActionIDs, len(ids))
		}
		input := domain.ExtensionActionInput{IDs: make([]string, len(ids))}
		for i, raw := range ids {
			id, err := parseServiceID(raw)
			if err != nil {
				return err
			}
			input.IDs[i] = id
		}
		path, err := extensionPath(cmd, args[0], "")
		if err != nil {
			return err
		}
		action, token, err := readExtensionAction(cmd, path, args[1])
		if err != nil {
			return err
		}
		if err := checkExtensionActionRun(action, len(ids), extensionRunConfirmed); err != nil {
			return err
		}
		input.Type = action.On
		payload, err := json.Marshal(input)
		if err != nil {
			return fmt.Errorf("encoding rig action input: %w", err)
		}
		headers := http.Header{}
		if token != "" {
			headers.Set("X-Marasi-Rig-Token", token)
		}
		body, err := runControlRequestWithHeaders(cmd, http.MethodPost, path+"/fn/"+action.Route, "running rig action", headers, payload)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		return writeExtensionActionResult(cmd, action, domain.ParseExtensionActionResult(body))
	},
}

// readExtensionAction reads the action called id from the installation at path,
// with the Rig token of the version that declares it.
func readExtensionAction(cmd *cobra.Command, path, id string) (domain.ExtensionAction, string, error) {
	body, err := runControlRequest(cmd, http.MethodGet, path, "getting rig", nil)
	if err != nil {
		return domain.ExtensionAction{}, "", err
	}
	var installed struct {
		PackageID string `json:"package_id"`
		Token     string `json:"rig_token"`
		Manifest  struct {
			Actions []domain.ExtensionAction `json:"actions"`
		} `json:"manifest"`
	}
	if err := json.Unmarshal(body, &installed); err != nil {
		return domain.ExtensionAction{}, "", fmt.Errorf("decoding rig: %w", err)
	}
	actions := installed.Manifest.Actions
	if len(actions) == 0 {
		return domain.ExtensionAction{}, "", fmt.Errorf("rig %s has no actions", installed.PackageID)
	}
	index := slices.IndexFunc(actions, func(action domain.ExtensionAction) bool { return action.ID == id })
	if index < 0 {
		names := make([]string, len(actions))
		for i, action := range actions {
			names[i] = printableText(action.ID)
		}
		return domain.ExtensionAction{}, "", fmt.Errorf("rig %s has no action %q; it has %s", installed.PackageID, id, strings.Join(names, ", "))
	}
	return actions[index], installed.Token, nil
}

// checkExtensionActionRun refuses a run on count ids that action's target or its
// confirmation does not allow.
func checkExtensionActionRun(action domain.ExtensionAction, count int, confirmed bool) error {
	subject := fmt.Sprintf("%d items", count)
	if count == 1 {
		subject = "1 item"
	}
	if action.On == domain.ExtensionActionOnProject {
		if count > 0 {
			return fmt.Errorf("action %q runs on the project and takes no ids", action.ID)
		}
		subject = "the project"
	} else if count == 0 {
		noun := strings.ReplaceAll(string(action.On), "_", " ")
		return fmt.Errorf("action %q runs on %ss; name at least one %s id", action.ID, noun, noun)
	}
	if action.Confirm && !confirmed {
		return fmt.Errorf("action %q asks for confirmation before acting on %s; pass --yes to run it", action.ID, subject)
	}
	return nil
}

func writeExtensionActionResult(cmd *cobra.Command, action domain.ExtensionAction, result domain.ExtensionActionResult) error {
	if result.Message == "" && result.Open == nil {
		_, err := fmt.Fprintf(cmd.ErrOrStderr(), "action %s finished\n", action.ID)
		return err
	}
	var b strings.Builder
	if result.Message != "" {
		lines := strings.Split(result.Message, "\n")
		for i, line := range lines {
			lines[i] = printableText(line)
		}
		b.WriteString(strings.Join(lines, "\n") + "\n")
	}
	if open := result.Open; open != nil {
		switch open.Type {
		case domain.ExtensionOpenQuery:
			fmt.Fprintf(&b, "open: %s %s\n", open.Type, printableText(open.Query))
		case domain.ExtensionOpenInterface:
			if open.Focus != "" {
				fmt.Fprintf(&b, "open: %s %s\n", open.Type, printableText(open.Focus))
			} else {
				fmt.Fprintf(&b, "open: %s\n", open.Type)
			}
		default:
			fmt.Fprintf(&b, "open: %s %s\n", open.Type, open.ID)
		}
	}
	_, err := io.WriteString(cmd.OutOrStdout(), b.String())
	return err
}

// printableText replaces the unprintable characters of text that comes from an
// extension or captured traffic, because a terminal escape in it could rewrite
// what the terminal shows.
func printableText(text string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return unicode.ReplacementChar
		}
		return r
	}, text)
}
