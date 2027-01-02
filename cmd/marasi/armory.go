package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

var armoryTemplateCreateName string
var armoryTemplateCreateDescription string
var armoryTemplateCreateRawFile string
var armoryTemplateCreateFromPair string
var armoryTemplateCreateForm string
var armoryTemplateUpdateName string
var armoryTemplateUpdateDescription string
var armoryTemplateUpdateRawFile string
var armoryTemplateCreateFraming string
var armoryTemplateUpdateFraming string
var armoryRunTemplate string
var armoryRunListStatuses []string
var armoryRunAttackType string
var armoryRunWordlists []string
var armoryRunHTTP bool
var armoryRunMaxConcurrent int
var armoryRunRawFile string
var armoryRunValidateFraming string
var armoryRunTrafficLimit string
var armoryRunTrafficCursor string

type armoryTemplateRequest struct {
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	RawTemplate *string `json:"raw_template,omitempty"`
	Framing     *string `json:"framing,omitempty"`
}

type armoryRunRequest struct {
	TemplateID    *string                 `json:"template_id,omitempty"`
	RawTemplate   *string                 `json:"raw_template,omitempty"`
	Framing       *string                 `json:"framing,omitempty"`
	AttackType    domain.ArmoryAttackType `json:"attack_type"`
	Wordlists     []string                `json:"wordlists"`
	UseHTTPS      *bool                   `json:"use_https,omitempty"`
	MaxConcurrent *int                    `json:"max_concurrent,omitempty"`
}

type armoryRunResponse struct {
	ID            string                  `json:"id"`
	TemplateID    string                  `json:"template_id"`
	Status        string                  `json:"status"`
	AttackType    domain.ArmoryAttackType `json:"attack_type"`
	UseHTTPS      bool                    `json:"use_https"`
	MaxConcurrent int                     `json:"max_concurrent"`
	Wordlists     []string                `json:"wordlists"`
	CreatedAt     string                  `json:"created_at"`
	StartedAt     *string                 `json:"started_at"`
	FinishedAt    *string                 `json:"finished_at"`
	Progress      struct {
		Entries        int `json:"entries"`
		FailedAttempts int `json:"failed_attempts"`
	} `json:"progress"`
}

type armoryFailedAttemptResponse struct {
	ID       string `json:"id"`
	Payloads []struct {
		Position int    `json:"position"`
		Value    string `json:"value"`
	} `json:"payloads"`
	Error     string `json:"error"`
	CreatedAt string `json:"created_at"`
}

func init() {
	armoryTemplateCreateCmd.Flags().StringVar(&armoryTemplateCreateName, "name", "", "Template name. Required unless --from-pair is set")
	armoryTemplateCreateCmd.Flags().StringVar(&armoryTemplateCreateDescription, "description", "", "Template description")
	armoryTemplateCreateCmd.Flags().StringVar(&armoryTemplateCreateRawFile, "raw-file", "", "Read the raw template from a file")
	armoryTemplateCreateCmd.Flags().StringVar(&armoryTemplateCreateFraming, "framing", "", "Request message framing: grpc, grpc-web or connect, for a template whose body is a message-form body. Empty for none")
	armoryTemplateCreateCmd.Flags().StringVar(&armoryTemplateCreateFromPair, "from-pair", "", "Build the template from this captured pair's request, named METHOD host path. A gRPC, gRPC-Web or Connect call's request messages become a message-form body with the call's framing. Cannot be used with --name, --description, --raw-file or --framing")
	armoryTemplateCreateCmd.Flags().StringVar(&armoryTemplateCreateForm, "form", "", "With --from-pair, the form of each protobuf message: named, the default, writes a message in the protobuf named form when a schema matches its method; protoscope always writes the protobuf text form")
	armoryTemplateCreateCmd.MarkFlagsMutuallyExclusive("from-pair", "raw-file")
	armoryTemplateCreateCmd.MarkFlagsMutuallyExclusive("from-pair", "name")
	armoryTemplateCreateCmd.MarkFlagsMutuallyExclusive("from-pair", "description")
	armoryTemplateCreateCmd.MarkFlagsOneRequired("from-pair", "name")
	armoryTemplateCreateCmd.MarkFlagsMutuallyExclusive("from-pair", "framing")
	armoryTemplateUpdateCmd.Flags().StringVar(&armoryTemplateUpdateName, "name", "", "Template name")
	armoryTemplateUpdateCmd.Flags().StringVar(&armoryTemplateUpdateDescription, "description", "", "Template description")
	armoryTemplateUpdateCmd.Flags().StringVar(&armoryTemplateUpdateRawFile, "raw-file", "", "Read the raw template from a file")
	armoryTemplateUpdateCmd.Flags().StringVar(&armoryTemplateUpdateFraming, "framing", "", "Request message framing: grpc, grpc-web or connect, for a template whose body is a message-form body. Empty for none")
	armoryRunListCmd.Flags().StringVar(&armoryRunTemplate, "template", "", "Template UUID. Omit to list every run in the project")
	armoryRunListCmd.Flags().StringArrayVar(&armoryRunListStatuses, "status", nil, "Only list runs with this status: draft, in_progress, paused, complete, failed, or cancelled. Repeat the flag or separate statuses with commas. Project-wide lists only")
	addArmoryRunFlags(armoryRunCreateCmd, true)
	addArmoryRunFlags(armoryRunValidateCmd, false)
	armoryRunValidateCmd.Flags().StringVar(&armoryRunRawFile, "raw-file", "", "Read the raw template from a file. If omitted, read it from stdin")
	armoryRunValidateCmd.Flags().StringVar(&armoryRunValidateFraming, "framing", "", "Request message framing: grpc, grpc-web or connect, for a template whose body is a message-form body. Empty for none")
	armoryRunTrafficCmd.Flags().StringVar(&armoryRunTrafficLimit, "limit", "200", "Maximum number of items to return, from 1 to 500")
	armoryRunTrafficCmd.Flags().StringVar(&armoryRunTrafficCursor, "cursor", "", "UUID of the last item, used to fetch the next page")
	armoryTemplateCmd.AddCommand(armoryTemplateListCmd, armoryTemplateGetCmd, armoryTemplateCreateCmd, armoryTemplateUpdateCmd, armoryTemplateDeleteCmd)
	armoryRunCmd.AddCommand(armoryRunListCmd, armoryRunGetCmd, armoryRunCreateCmd, armoryRunValidateCmd, armoryRunScopeCmd, armoryRunStartCmd, armoryRunPauseCmd, armoryRunResumeCmd, armoryRunCancelCmd, armoryRunDeleteCmd, armoryRunTrafficCmd, armoryRunFailedAttemptsCmd)
	armoryCmd.AddCommand(armoryTemplateCmd, armoryRunCmd)
	rootCmd.AddCommand(armoryCmd)
}

func addArmoryRunFlags(cmd *cobra.Command, includeTemplate bool) {
	if includeTemplate {
		cmd.Flags().StringVar(&armoryRunTemplate, "template", "", "Template UUID")
		cmd.MarkFlagRequired("template")
	}
	cmd.Flags().StringVar(&armoryRunAttackType, "attack-type", "", "Attack type: harpoon, broadside, tandem, or maelstrom")
	cmd.Flags().StringArrayVar(&armoryRunWordlists, "wordlist", nil, "Wordlist name. Repeat the flag to pass one per payload position in order (harpoon accepts one shared wordlist or one per position; broadside takes one; tandem and maelstrom take one per position)")
	cmd.Flags().BoolVar(&armoryRunHTTP, "http", false, "Use HTTP instead of HTTPS")
	cmd.Flags().IntVar(&armoryRunMaxConcurrent, "max-concurrent", 0, "Maximum concurrent requests, from 1 to 100. Omit to use 10")
	cmd.MarkFlagRequired("attack-type")
}

var armoryCmd = &cobra.Command{Use: "armory", Short: "Create Armory templates and runs"}
var armoryTemplateCmd = &cobra.Command{Use: "template", Short: "Create and edit Armory templates"}
var armoryRunCmd = &cobra.Command{Use: "run", Short: "Create, start, pause, resume, and cancel Armory runs"}

var armoryTemplateListCmd = &cobra.Command{
	Use: "list", Short: "List Armory templates", Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runArmoryCommand(cmd, http.MethodGet, "/armory/template", nil, "listing Armory templates", writeArmoryTemplateListHuman, "")
	},
}

var armoryTemplateGetCmd = &cobra.Command{
	Use: "get UUID", Short: "Get an Armory template", Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/armory/template/", args[0], "")
		if err != nil {
			return err
		}
		return runArmoryCommand(cmd, http.MethodGet, path, nil, "getting Armory template", writeArmoryTemplateHuman, "")
	},
}

var armoryTemplateCreateCmd = &cobra.Command{
	Use: "create", Short: "Create an Armory template", Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if cmd.Flags().Changed("from-pair") {
			path, err := serviceIDPath("/armory/template/from-pair/", armoryTemplateCreateFromPair, "")
			if err != nil {
				return err
			}
			var request any
			if cmd.Flags().Changed("form") {
				request = struct {
					Form string `json:"form"`
				}{armoryTemplateCreateForm}
			}
			return runArmoryCommand(cmd, http.MethodPost, path, request, "creating Armory template", nil, "armory template %s created successfully\n")
		}
		if cmd.Flags().Changed("form") {
			return errors.New("armory template create --form needs --from-pair")
		}
		if strings.TrimSpace(armoryTemplateCreateName) == "" {
			return errors.New("armory template create requires a non-empty --name")
		}
		request := armoryTemplateRequest{Name: &armoryTemplateCreateName}
		if cmd.Flags().Changed("description") {
			request.Description = &armoryTemplateCreateDescription
		}
		if cmd.Flags().Changed("raw-file") {
			raw, err := readArmoryRawFile(armoryTemplateCreateRawFile)
			if err != nil {
				return err
			}
			request.RawTemplate = &raw
		}
		if cmd.Flags().Changed("framing") {
			request.Framing = &armoryTemplateCreateFraming
		}
		return runArmoryCommand(cmd, http.MethodPost, "/armory/template", request, "creating Armory template", nil, "armory template %s created successfully\n")
	},
}

var armoryTemplateUpdateCmd = &cobra.Command{
	Use: "update UUID", Short: "Update an Armory template", Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		var request armoryTemplateRequest
		if cmd.Flags().Changed("name") {
			if strings.TrimSpace(armoryTemplateUpdateName) == "" {
				return errors.New("armory template update requires a non-empty --name")
			}
			request.Name = &armoryTemplateUpdateName
		}
		if cmd.Flags().Changed("description") {
			request.Description = &armoryTemplateUpdateDescription
		}
		if cmd.Flags().Changed("raw-file") {
			raw, err := readArmoryRawFile(armoryTemplateUpdateRawFile)
			if err != nil {
				return err
			}
			request.RawTemplate = &raw
		}
		if cmd.Flags().Changed("framing") {
			request.Framing = &armoryTemplateUpdateFraming
		}
		if request.Name == nil && request.Description == nil && request.RawTemplate == nil && request.Framing == nil {
			return errors.New("armory template update requires --name, --description, --raw-file, or --framing")
		}
		path, err := serviceIDPath("/armory/template/", args[0], "")
		if err != nil {
			return err
		}
		return runArmoryCommand(cmd, http.MethodPost, path, request, "updating Armory template", nil, "armory template %s updated successfully\n")
	},
}

var armoryTemplateDeleteCmd = &cobra.Command{
	Use: "delete UUID", Short: "Delete an Armory template", Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/armory/template/", args[0], "")
		if err != nil {
			return err
		}
		return runArmoryCommand(cmd, http.MethodDelete, path, nil, "deleting Armory template", nil, "armory template %s deleted successfully\n")
	},
}

var armoryRunListCmd = &cobra.Command{
	Use: "list", Short: "List Armory runs in the project or for one template", Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if !cmd.Flags().Changed("template") {
			path := "/armory/run"
			if len(armoryRunListStatuses) > 0 {
				path += "?" + url.Values{"status": armoryRunListStatuses}.Encode()
			}
			return runArmoryCommand(cmd, http.MethodGet, path, nil, "listing Armory runs", writeArmoryRunListHuman, "")
		}
		if cmd.Flags().Changed("status") {
			return errors.New("--status lists runs across the project; omit --template")
		}
		path, err := serviceIDPath("/armory/template/", armoryRunTemplate, "/run")
		if err != nil {
			return err
		}
		return runArmoryCommand(cmd, http.MethodGet, path, nil, "listing Armory runs", writeArmoryRunListHuman, "")
	},
}

var armoryRunGetCmd = &cobra.Command{
	Use: "get UUID", Short: "Get an Armory run", Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/armory/run/", args[0], "")
		if err != nil {
			return err
		}
		return runArmoryCommand(cmd, http.MethodGet, path, nil, "getting Armory run", writeArmoryRunHuman, "")
	},
}

var armoryRunCreateCmd = &cobra.Command{
	Use: "create", Short: "Create an Armory run", Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		request, err := armoryRunFlagsRequest(cmd)
		if err != nil {
			return err
		}
		request.TemplateID = &armoryRunTemplate
		return runArmoryCommand(cmd, http.MethodPost, "/armory/run", request, "creating Armory run", nil, "armory run %s created successfully\n")
	},
}

var armoryRunValidateCmd = &cobra.Command{
	Use: "validate", Short: "Validate an Armory run", Args: cobra.NoArgs,
	Long: `Check an Armory run before creating it: that the template parses and makes a
valid request, and that the number of wordlists fits the attack type. Nothing is
saved or sent. Pass --framing grpc, grpc-web or connect when the template has a
message-form body, so its messages are checked against that framing instead of
as raw text. The answer also says which URLs the run would request are out of
scope, as "armory run scope" does for a saved run.

--json prints {"status", "scope"}.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		request, err := armoryRunFlagsRequest(cmd)
		if err != nil {
			return err
		}
		if cmd.Flags().Changed("framing") {
			if err := validateArmoryFraming(armoryRunValidateFraming); err != nil {
				return err
			}
			request.Framing = &armoryRunValidateFraming
		}
		raw, err := readArmoryRaw(cmd)
		if err != nil {
			return err
		}
		request.RawTemplate = &raw
		return runArmoryCommand(cmd, http.MethodPost, "/armory/run/validate", request, "validating Armory run", writeArmoryValidateHuman, "")
	},
}

var armoryRunScopeCmd = &cobra.Command{
	Use: "scope UUID", Short: "Check which URLs an Armory run requests are out of scope", Args: cobra.ExactArgs(1),
	Long: `Check which URLs an Armory run requests are out of the project's scope, without
starting it. The URLs come from the run's own template copy, attack type and
wordlists. Scope never holds a run back.

URLs count once each, without their query string, which scope never matches.
Up to 5 out-of-scope URLs are named, each with the rule that decided when there
is one. The answer is the rules' own even while scope is switched off;
scope_enabled says whether scope is on.

complete is false when not every URL was checked, so a count of 0 does not
prove that the run stays in scope. incomplete_reason says why: request_limit or
time_limit for a run too large to check whole, wordlist_error, or
template_error.

--json prints {"scope_enabled", "complete", "incomplete_reason" (only when
incomplete), "checked_urls", "out_of_scope": {"count", "examples": [{"url",
"rule"}]}}. rule is null when the default policy decided.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/armory/run/", args[0], "/scope")
		if err != nil {
			return err
		}
		return runArmoryCommand(cmd, http.MethodGet, path, nil, "checking Armory run scope", writeArmoryScopeHuman, "")
	},
}

var armoryRunStartCmd = &cobra.Command{
	Use: "start UUID", Short: "Start an Armory run", Args: cobra.ExactArgs(1),
	Long: `Start an Armory run, which sends its requests.

The run's URLs are checked against the project's scope first, as "armory run
scope" does. While scope is on, URLs out of scope, or a check that could not
cover every URL, give a warning on stderr. With --json the warning is a
"warning" field added to the run, and stderr stays empty. The run starts either
way, without asking.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/armory/run/", args[0], "/start")
		if err != nil {
			return err
		}
		scopePath, err := serviceIDPath("/armory/run/", args[0], "/scope")
		if err != nil {
			return err
		}
		warning, checkErr := armoryRunScopeWarning(cmd, scopePath)
		if errors.Is(checkErr, context.Canceled) {
			return checkErr
		}
		if warning != "" && !jsonOutput {
			if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning); err != nil {
				return err
			}
		}
		body, err := runEntityRequest(cmd, http.MethodPost, path, "starting Armory run", "Armory request", nil, rejectInstanceStatus)
		if err != nil {
			return err
		}
		if checkErr != nil {
			// Only now: a run that does not exist fails both, and the start
			// says so.
			warning = fmt.Sprintf("the run was not checked against the scope: %v", checkErr)
			if !jsonOutput {
				if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", warning); err != nil {
					return err
				}
			}
		}
		if jsonOutput && warning != "" {
			encoded, err := json.Marshal(warning)
			if err != nil {
				return fmt.Errorf("encoding the scope warning: %w", err)
			}
			body = appendJSONFields(body, fmt.Sprintf(`"warning":%s`, encoded))
		}
		return writeArmoryResult(cmd, body, nil, "armory run %s started successfully\n")
	},
}

var armoryRunPauseCmd = &cobra.Command{
	Use: "pause UUID", Short: "Pause an in-progress Armory run", Args: cobra.ExactArgs(1),
	Long: "Pause an in-progress Armory run. Workers stop taking queued requests; requests already being sent finish and record their entries. The pause lasts only while the service instance runs: closing the project or stopping the service cancels a paused run.",
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/armory/run/", args[0], "/pause")
		if err != nil {
			return err
		}
		return runArmoryCommand(cmd, http.MethodPost, path, nil, "pausing Armory run", nil, "armory run %s paused successfully\n")
	},
}

var armoryRunResumeCmd = &cobra.Command{
	Use: "resume UUID", Short: "Resume a paused Armory run", Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/armory/run/", args[0], "/resume")
		if err != nil {
			return err
		}
		return runArmoryCommand(cmd, http.MethodPost, path, nil, "resuming Armory run", nil, "armory run %s resumed successfully\n")
	},
}

var armoryRunCancelCmd = &cobra.Command{
	Use: "cancel UUID", Short: "Cancel an in-progress or paused Armory run", Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/armory/run/", args[0], "/cancel")
		if err != nil {
			return err
		}
		return runArmoryCommand(cmd, http.MethodPost, path, nil, "cancelling Armory run", nil, "armory run %s cancelled successfully\n")
	},
}

var armoryRunDeleteCmd = &cobra.Command{
	Use: "delete UUID", Short: "Delete an Armory run", Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/armory/run/", args[0], "")
		if err != nil {
			return err
		}
		return runArmoryCommand(cmd, http.MethodDelete, path, nil, "deleting Armory run", nil, "armory run %s deleted successfully\n")
	},
}

var armoryRunTrafficCmd = &cobra.Command{
	Use: "traffic UUID", Short: "List traffic for an Armory run", Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := parseServiceID(args[0])
		if err != nil {
			return err
		}
		limit, err := parsePageLimit(armoryRunTrafficLimit)
		if err != nil {
			return err
		}
		query := url.Values{"limit": {limit}}
		if err := setCursorQuery(query, armoryRunTrafficCursor); err != nil {
			return err
		}
		path := "/armory/run/" + id + "/traffic?" + query.Encode()
		return runArmoryCommand(cmd, http.MethodGet, path, nil, "listing Armory run traffic", func(body []byte, stdout io.Writer) error {
			return writeTrafficListHuman(body, stdout, cmd.ErrOrStderr())
		}, "")
	},
}

var armoryRunFailedAttemptsCmd = &cobra.Command{
	Use: "failed-attempts UUID", Short: "List the requests an Armory run built but did not send", Args: cobra.ExactArgs(1),
	Long: "List an Armory run's failed attempts, oldest first: the requests it built but did not send because a payload left a message unable to encode, each with its payloads and the error.",
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/armory/run/", args[0], "/failed-attempts")
		if err != nil {
			return err
		}
		return runArmoryCommand(cmd, http.MethodGet, path, nil, "listing Armory run failed attempts", writeArmoryFailedAttemptsHuman, "")
	},
}

func armoryRunFlagsRequest(cmd *cobra.Command) (armoryRunRequest, error) {
	attackType, ok := domain.ParseArmoryAttackType(armoryRunAttackType)
	if !ok {
		return armoryRunRequest{}, errors.New("--attack-type must be harpoon, broadside, tandem, or maelstrom")
	}
	request := armoryRunRequest{AttackType: attackType, Wordlists: armoryRunWordlists}
	if request.Wordlists == nil {
		request.Wordlists = []string{}
	}
	if cmd.Flags().Changed("http") {
		useHTTPS := !armoryRunHTTP
		request.UseHTTPS = &useHTTPS
	}
	if cmd.Flags().Changed("max-concurrent") {
		request.MaxConcurrent = &armoryRunMaxConcurrent
	}
	return request, nil
}

func validateArmoryFraming(framing string) error {
	switch stream.Framing(framing) {
	case stream.FramingNone, stream.FramingGRPC, stream.FramingGRPCWeb, stream.FramingConnect:
		return nil
	}
	return fmt.Errorf("--framing must be grpc, grpc-web, or connect, not %q", framing)
}

func readArmoryRaw(cmd *cobra.Command) (string, error) {
	raw, given, err := readFileOrStdin(cmd, "raw-file", armoryRunRawFile, "raw template")
	if err != nil {
		return "", err
	}
	if !given {
		return "", errors.New("armory run validate requires --raw-file or piped stdin")
	}
	return string(raw), nil
}

func readArmoryRawFile(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading raw template file: %w", err)
	}
	return string(raw), nil
}

func runArmoryCommand(cmd *cobra.Command, method, path string, payload any, operation string, human func([]byte, io.Writer) error, successFormat string) error {
	body, err := runEntityRequest(cmd, method, path, operation, "Armory request", payload, rejectInstanceStatus)
	if err != nil {
		return err
	}
	return writeArmoryResult(cmd, body, human, successFormat)
}

// writeArmoryResult writes a control API body as --json does, by human, or as
// successFormat with the body's id.
func writeArmoryResult(cmd *cobra.Command, body []byte, human func([]byte, io.Writer) error, successFormat string) error {
	if jsonOutput {
		return writeJSONBody(cmd, body)
	}
	if human != nil {
		return human(body, cmd.OutOrStdout())
	}
	if successFormat != "" {
		var result struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(body, &result); err != nil || result.ID == "" {
			return errors.New("decoding Armory response")
		}
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), successFormat, result.ID); err != nil {
			return err
		}
	}
	return nil
}

func writeArmoryTemplateListHuman(body []byte, stdout io.Writer) error {
	var response struct {
		Items []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Framing string `json:"framing"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding Armory template list: %w", err)
	}
	for index, item := range response.Items {
		if index > 0 {
			if _, err := fmt.Fprintln(stdout); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(stdout, "id: %s\nname: %s\n", item.ID, item.Name); err != nil {
			return err
		}
		if item.Framing != "" {
			if _, err := fmt.Fprintf(stdout, "framing: %s\n", item.Framing); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeArmoryTemplateHuman(body []byte, stdout io.Writer) error {
	var response struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
		RawTemplate string `json:"raw_template"`
		Framing     string `json:"framing"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding Armory template: %w", err)
	}
	if _, err := fmt.Fprintf(stdout, "id: %s\nname: %s\ndescription: %s\n", response.ID, response.Name, response.Description); err != nil {
		return err
	}
	if response.Framing != "" {
		if _, err := fmt.Fprintf(stdout, "framing: %s\n", response.Framing); err != nil {
			return err
		}
	}
	_, err := io.WriteString(stdout, response.RawTemplate)
	return err
}

func writeArmoryRunListHuman(body []byte, stdout io.Writer) error {
	var response struct {
		Items []armoryRunResponse `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding Armory run list: %w", err)
	}
	for index, run := range response.Items {
		if index > 0 {
			if _, err := fmt.Fprintln(stdout); err != nil {
				return err
			}
		}
		if err := writeArmoryRunFields(stdout, run); err != nil {
			return err
		}
	}
	return nil
}

func writeArmoryRunHuman(body []byte, stdout io.Writer) error {
	var run armoryRunResponse
	if err := json.Unmarshal(body, &run); err != nil {
		return fmt.Errorf("decoding Armory run: %w", err)
	}
	return writeArmoryRunFields(stdout, run)
}

func writeArmoryRunFields(stdout io.Writer, run armoryRunResponse) error {
	_, err := fmt.Fprintf(stdout, "id: %s\ntemplate_id: %s\nstatus: %s\nattack_type: %s\nuse_https: %t\nmax_concurrent: %d\nwordlists: %s\ncreated_at: %s\nstarted_at: %s\nfinished_at: %s\nentries: %d\nfailed_attempts: %d\n", run.ID, run.TemplateID, run.Status, run.AttackType, run.UseHTTPS, run.MaxConcurrent, strings.Join(run.Wordlists, ", "), run.CreatedAt, optionalString(run.StartedAt), optionalString(run.FinishedAt), run.Progress.Entries, run.Progress.FailedAttempts)
	return err
}

func writeArmoryFailedAttemptsHuman(body []byte, stdout io.Writer) error {
	var response struct {
		Items []armoryFailedAttemptResponse `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding Armory failed attempts: %w", err)
	}
	for index, attempt := range response.Items {
		if index > 0 {
			if _, err := fmt.Fprintln(stdout); err != nil {
				return err
			}
		}
		payloads := make([]string, len(attempt.Payloads))
		for i, payload := range attempt.Payloads {
			payloads[i] = fmt.Sprintf("%d=%q", payload.Position, payload.Value)
		}
		if _, err := fmt.Fprintf(stdout, "id: %s\npayloads: %s\nerror: %s\ncreated_at: %s\n", attempt.ID, strings.Join(payloads, ", "), attempt.Error, attempt.CreatedAt); err != nil {
			return err
		}
	}
	return nil
}

func writeArmoryValidateHuman(body []byte, stdout io.Writer) error {
	var response struct {
		Status string `json:"status"`
		// Scope is absent from an instance older than the scope check.
		Scope *armoryScopeResponse `json:"scope"`
	}
	if err := json.Unmarshal(body, &response); err != nil || response.Status == "" {
		return errors.New("decoding Armory validation response")
	}
	if _, err := fmt.Fprintf(stdout, "status: %s\n", response.Status); err != nil {
		return err
	}
	if response.Scope == nil {
		return nil
	}
	return writeArmoryScopeFields(stdout, *response.Scope)
}

// armoryScopeResponse says which URLs a run requests are out of scope.
type armoryScopeResponse struct {
	ScopeEnabled     bool   `json:"scope_enabled"`
	Complete         bool   `json:"complete"`
	IncompleteReason string `json:"incomplete_reason"`
	CheckedURLs      int    `json:"checked_urls"`
	OutOfScope       struct {
		Count    int `json:"count"`
		Examples []struct {
			URL  string           `json:"url"`
			Rule *scopeRuleOutput `json:"rule"`
		} `json:"examples"`
	} `json:"out_of_scope"`
}

func decodeArmoryScope(body []byte) (armoryScopeResponse, error) {
	var response armoryScopeResponse
	if err := json.Unmarshal(body, &response); err != nil {
		return armoryScopeResponse{}, fmt.Errorf("decoding Armory run scope: %w", err)
	}
	return response, nil
}

func writeArmoryScopeHuman(body []byte, stdout io.Writer) error {
	response, err := decodeArmoryScope(body)
	if err != nil {
		return err
	}
	return writeArmoryScopeFields(stdout, response)
}

func writeArmoryScopeFields(stdout io.Writer, response armoryScopeResponse) error {
	var out strings.Builder
	fmt.Fprintf(&out, "scope_enabled: %t\ncomplete: %t\n", response.ScopeEnabled, response.Complete)
	if !response.Complete {
		fmt.Fprintf(&out, "incomplete_reason: %s\n", response.IncompleteReason)
	}
	fmt.Fprintf(&out, "checked_urls: %d\nout_of_scope: %d\n", response.CheckedURLs, response.OutOfScope.Count)
	for _, example := range response.OutOfScope.Examples {
		fmt.Fprintf(&out, "out_of_scope_url: %s", example.URL)
		if example.Rule != nil {
			fmt.Fprintf(&out, " (rule %d, %s, %s)", example.Rule.ID, example.Rule.Action, example.Rule.Owner)
		}
		out.WriteByte('\n')
	}
	_, err := io.WriteString(stdout, out.String())
	return err
}

// armoryRunScopeWarning checks the run at scopePath and returns what to warn
// about, or "" when its URLs are all in scope or scope is switched off.
func armoryRunScopeWarning(cmd *cobra.Command, scopePath string) (string, error) {
	body, err := runEntityRequest(cmd, http.MethodGet, scopePath, "checking Armory run scope", "Armory request", nil, rejectInstanceStatus)
	if err != nil {
		return "", err
	}
	response, err := decodeArmoryScope(body)
	if err != nil {
		return "", err
	}
	if !response.ScopeEnabled || response.Complete && response.OutOfScope.Count == 0 {
		return "", nil
	}
	warning := fmt.Sprintf("%d of the %d URLs checked for this run are out of scope", response.OutOfScope.Count, response.CheckedURLs)
	if examples := response.OutOfScope.Examples; len(examples) > 0 {
		urls := make([]string, len(examples))
		for i, example := range examples {
			urls[i] = example.URL
		}
		warning += ": " + strings.Join(urls, ", ")
		if len(urls) < response.OutOfScope.Count {
			warning += ", ..."
		}
	}
	if !response.Complete {
		warning += fmt.Sprintf(" (not every URL was checked: %s)", response.IncompleteReason)
	}
	return warning, nil
}
