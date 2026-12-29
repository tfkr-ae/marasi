package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

var (
	workshopRunSnippetID string
	workshopRunLibrary   bool
	workshopRunName      string
	workshopRunTimeout   time.Duration

	workshopHookAttachLibrary bool
	workshopHookAttachName    string

	workshopSnippetLibrary  bool
	workshopSnippetListKind string
	workshopSnippetSaveKind string
	workshopSnippetSaveID   string
	workshopSnippetSaveName string
	workshopSnippetSaveFile string

	workshopHistoryLimit int
	workshopHistoryClear bool
)

func init() {
	workshopRunCmd.Flags().StringVar(&workshopRunSnippetID, "snippet", "", "Run a saved Workshop snippet by UUID")
	workshopRunCmd.Flags().BoolVar(&workshopRunLibrary, "library", false, "Read --snippet from the machine-local Workshop library instead of the open project")
	workshopRunCmd.Flags().StringVar(&workshopRunName, "name", "", "Optional label recorded in Run History for an inline script")
	workshopRunCmd.Flags().DurationVar(&workshopRunTimeout, "timeout", 0, "Execution deadline (defaults to 30s, max 5m)")

	workshopHookAttachCmd.Flags().BoolVar(&workshopHookAttachLibrary, "library", false, "Attach a saved Hook snippet UUID from the machine-local Workshop library")
	workshopHookAttachCmd.Flags().StringVar(&workshopHookAttachName, "name", "", "Optional label recorded in Hook History for an inline file or stdin hook")

	workshopSnippetCmd.PersistentFlags().BoolVar(&workshopSnippetLibrary, "library", false, "Operate on the machine-local Workshop library instead of the open project")
	workshopSnippetListCmd.Flags().StringVar(&workshopSnippetListKind, "kind", "", "Filter snippets by kind: script or hook")
	workshopSnippetSaveCmd.Flags().StringVar(&workshopSnippetSaveID, "id", "", "Update an existing snippet UUID instead of creating a new one")
	workshopSnippetSaveCmd.Flags().StringVar(&workshopSnippetSaveName, "name", "", "Snippet name (required when creating)")
	workshopSnippetSaveCmd.Flags().StringVar(&workshopSnippetSaveKind, "kind", "", "Snippet kind: script or hook (defaults to script when creating)")
	workshopSnippetSaveCmd.Flags().StringVar(&workshopSnippetSaveFile, "file", "", "Read Lua source from a file (or - for stdin)")

	workshopHistoryCmd.PersistentFlags().IntVar(&workshopHistoryLimit, "limit", 0, "Maximum number of history entries to return")
	workshopHistoryCmd.PersistentFlags().BoolVar(&workshopHistoryClear, "clear", false, "Clear all persisted entries in this history")

	workshopHookCmd.AddCommand(
		workshopHookStatusCmd,
		workshopHookAttachCmd,
		workshopHookDetachCmd,
	)
	workshopSnippetCmd.AddCommand(
		workshopSnippetListCmd,
		workshopSnippetGetCmd,
		workshopSnippetSaveCmd,
		workshopSnippetDeleteCmd,
	)
	workshopHistoryCmd.AddCommand(
		workshopHistoryRunsCmd,
		workshopHistoryHooksCmd,
	)
	workshopCmd.AddCommand(
		workshopRunCmd,
		workshopHookCmd,
		workshopSnippetCmd,
		workshopHistoryCmd,
	)
	rootCmd.AddCommand(workshopCmd)
}

var workshopCmd = &cobra.Command{
	Use:   "workshop",
	Short: "Run ad-hoc Bench scripts, manage Bench hooks, snippets, and Workshop history",
	Long: `Work with Marasi Workshop Bench on the open project: run one-off Lua
scripts (POST /workshop/run), attach or detach a live Bench hook
(POST /workshop/hook/attach, POST /workshop/hook/detach), manage project
and machine-local library snippets (/workshop/snippets,
/workshop/library/snippets), and inspect Run or Hook History.`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var workshopRunCmd = &cobra.Command{
	Use:   "run [FILE|-]",
	Short: "Execute an ad-hoc Lua script or saved Script snippet",
	Long: `Execute Lua code in a fresh, cancellable Routes-like VM with full
project and network access (POST /workshop/run), persisting the result
and captured logs to Run History (bounded to the 100 newest runs).

Pass a Lua file path, "-" for stdin, or --snippet ID (with --library for
a machine-local library snippet). Combining --snippet with FILE/- runs
that source attributed to the snippet.

In --json mode, prints the full {"run": {...}} response even when the
script fails or times out so callers can inspect run.status, run.error,
and run.logs.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		req := map[string]any{}
		if cmd.Flags().Changed("snippet") {
			id, err := parseServiceID(workshopRunSnippetID)
			if err != nil {
				return err
			}
			req["snippet_id"] = id
		}
		if workshopRunLibrary {
			req["scope"] = string(domain.WorkshopScopeLibrary)
		}
		if workshopRunName != "" {
			req["snippet_name"] = workshopRunName
		}
		if cmd.Flags().Changed("timeout") {
			if workshopRunTimeout < time.Millisecond {
				return errors.New("timeout must be at least 1ms")
			}
			req["timeout_ms"] = int(workshopRunTimeout / time.Millisecond)
		}

		if len(args) == 1 {
			code, label, err := readWorkshopLuaArg(cmd, args[0])
			if err != nil {
				return err
			}
			req["code"] = code
			if workshopRunName == "" && !cmd.Flags().Changed("snippet") && label != "" {
				req["snippet_name"] = label
			}
		} else if !cmd.Flags().Changed("snippet") {
			piped, err := stdinIsPiped(cmd)
			if err != nil {
				return err
			}
			if !piped {
				return errors.New("workshop run requires a file path, -, --snippet ID, or piped stdin")
			}
			raw, err := io.ReadAll(cmd.InOrStdin())
			if err != nil {
				return fmt.Errorf("reading script from stdin: %w", err)
			}
			req["code"] = string(raw)
		}

		payload, err := json.Marshal(req)
		if err != nil {
			return fmt.Errorf("encoding workshop run request: %w", err)
		}
		body, err := runControlRequest(cmd, http.MethodPost, "/workshop/run", "running workshop script", payload)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		return writeWorkshopRunHuman(body, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

var workshopHookCmd = &cobra.Command{
	Use:   "hook",
	Short: "Inspect, attach, or detach the open project's live Bench hook",
	Long: `Manage the single live Bench hook for the open project. A Bench hook
runs with full hooks:write and network capabilities and stays active on
the service instance across client disconnects until detached, project
switch, or service instance restart.

Saved project Hook snippets auto-reattach on reopen only when locally
trusted in marasi.db; untrusted hooks from shared projects execute zero
Lua and report status untrusted_pending.`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

var workshopHookStatusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show the open project's Bench hook status",
	Long: `Show whether a Bench hook is attached, detached, or untrusted_pending
on the open project (GET /workshop/hook), including active session
counters.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		body, err := runControlRequest(cmd, http.MethodGet, "/workshop/hook", "getting workshop hook status", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		return writeWorkshopHookStatusHuman(body, cmd.OutOrStdout())
	},
}

var workshopHookAttachCmd = &cobra.Command{
	Use:   "attach <FILE|-|SNIPPET-ID>",
	Short: "Attach a Bench hook from a file, stdin, or saved Hook snippet UUID",
	Long: `Mount a live Bench hook on the open project's proxy traffic
(POST /workshop/hook/attach). The Lua chunk must return a table exporting
any of request, response, ws_message, or stream_message.

Pass a saved Hook snippet UUID (with --library for a library snippet) to
attach and trust it for auto-reattach on reopen, or a file path / "-" for
an ephemeral inline hook.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		target := args[0]
		req := map[string]any{}
		if target == "-" {
			if workshopHookAttachLibrary {
				return errors.New("--library can only be used with a saved snippet UUID")
			}
			code, _, err := readWorkshopLuaArg(cmd, target)
			if err != nil {
				return err
			}
			req["code"] = code
			if workshopHookAttachName != "" {
				req["snippet_name"] = workshopHookAttachName
			}
		} else if parsedID, err := uuid.Parse(strings.TrimSpace(target)); err == nil {
			req["snippet_id"] = parsedID.String()
			if workshopHookAttachLibrary {
				req["scope"] = string(domain.WorkshopScopeLibrary)
			}
		} else {
			if workshopHookAttachLibrary {
				return errors.New("--library can only be used with a saved snippet UUID")
			}
			code, label, err := readWorkshopLuaArg(cmd, target)
			if err != nil {
				return err
			}
			req["code"] = code
			if workshopHookAttachName != "" {
				req["snippet_name"] = workshopHookAttachName
			} else if label != "" {
				req["snippet_name"] = label
			}
		}

		payload, err := json.Marshal(req)
		if err != nil {
			return fmt.Errorf("encoding workshop hook attach request: %w", err)
		}
		body, err := runControlRequest(cmd, http.MethodPost, "/workshop/hook/attach", "attaching workshop hook", payload)
		if err != nil {
			return err
		}
		var resp struct {
			SnippetName string   `json:"snippet_name"`
			Hooks       []string `json:"hooks"`
		}
		_ = json.Unmarshal(body, &resp)
		name := resp.SnippetName
		if name == "" {
			name = "hook"
		}
		return writeConfirmation(cmd, body, "workshop hook attached (%s, hooks: %s)\n", name, strings.Join(resp.Hooks, ", "))
	},
}

var workshopHookDetachCmd = &cobra.Command{
	Use:   "detach",
	Short: "Detach the active Bench hook and clear auto-reattach",
	Long: `Tear down the open project's live Bench hook, close its active Hook
History session, and clear project/local auto-reattach markers
(POST /workshop/hook/detach).`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		body, err := runControlRequest(cmd, http.MethodPost, "/workshop/hook/detach", "detaching workshop hook", []byte(`{}`))
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, body, "workshop hook detached\n")
	},
}

var workshopSnippetCmd = &cobra.Command{
	Use:   "snippet",
	Short: "List, read, save, and delete Workshop Bench snippets",
	Long: `Manage saved Workshop Bench snippets (script and hook kinds) in the
open project (/workshop/snippets) or the machine-local library
(/workshop/library/snippets with --library).`,
	Args: cobra.NoArgs,
	RunE: showSubcommandHelp,
}

func workshopSnippetBasePath() string {
	if workshopSnippetLibrary {
		return "/workshop/library/snippets"
	}
	return "/workshop/snippets"
}

var workshopSnippetListCmd = &cobra.Command{
	Use:   "list",
	Short: "List saved Workshop snippets",
	Long:  `List saved Workshop snippets in the open project or (--library) the machine-local library.`,
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		path := workshopSnippetBasePath()
		if cmd.Flags().Changed("kind") {
			if !domain.WorkshopSnippetKind(workshopSnippetListKind).Valid() {
				return fmt.Errorf("invalid kind %q: must be script or hook", workshopSnippetListKind)
			}
			path += "?" + url.Values{"kind": {workshopSnippetListKind}}.Encode()
		}
		body, err := runControlRequest(cmd, http.MethodGet, path, "listing workshop snippets", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		return writeWorkshopSnippetListHuman(body, cmd.OutOrStdout())
	},
}

var workshopSnippetGetCmd = &cobra.Command{
	Use:   "get ID",
	Short: "Get one Workshop snippet by UUID",
	Long:  `Get one saved Workshop snippet's metadata and Lua source by UUID.`,
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath(workshopSnippetBasePath()+"/", args[0], "")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodGet, path, "getting workshop snippet", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		return writeWorkshopSnippetGetHuman(body, cmd.OutOrStdout())
	},
}

var workshopSnippetSaveCmd = &cobra.Command{
	Use:   "save [FILE|-]",
	Short: "Create or update a Workshop snippet",
	Long: `Create a new Workshop snippet (POST) or update an existing one when
--id is provided (PUT). Pass Lua source via FILE, "-", --file, or piped
stdin. Pass --library to store the snippet in the machine-local library.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) == 1 && cmd.Flags().Changed("file") {
			return errors.New("workshop snippet save accepts a file argument or --file, not both")
		}
		var (
			code    string
			hasCode bool
		)
		switch {
		case len(args) == 1:
			c, _, err := readWorkshopLuaArg(cmd, args[0])
			if err != nil {
				return err
			}
			code, hasCode = c, true
		case cmd.Flags().Changed("file"):
			c, _, err := readWorkshopLuaArg(cmd, workshopSnippetSaveFile)
			if err != nil {
				return err
			}
			code, hasCode = c, true
		default:
			piped, err := stdinIsPiped(cmd)
			if err != nil {
				return err
			}
			if piped {
				raw, err := io.ReadAll(cmd.InOrStdin())
				if err != nil {
					return fmt.Errorf("reading snippet code from stdin: %w", err)
				}
				code, hasCode = string(raw), true
			}
		}

		isUpdate := cmd.Flags().Changed("id")
		if isUpdate {
			path, err := serviceIDPath(workshopSnippetBasePath()+"/", workshopSnippetSaveID, "")
			if err != nil {
				return err
			}
			req := map[string]any{}
			if cmd.Flags().Changed("name") {
				req["name"] = workshopSnippetSaveName
			}
			if cmd.Flags().Changed("kind") {
				if !domain.WorkshopSnippetKind(workshopSnippetSaveKind).Valid() {
					return fmt.Errorf("invalid kind %q: must be script or hook", workshopSnippetSaveKind)
				}
				req["kind"] = workshopSnippetSaveKind
			}
			if hasCode {
				req["code"] = code
			}
			if len(req) == 0 {
				return errors.New("workshop snippet save --id requires at least one of --name, --kind, or code input")
			}
			payload, err := json.Marshal(req)
			if err != nil {
				return fmt.Errorf("encoding workshop snippet update: %w", err)
			}
			body, err := runControlRequest(cmd, http.MethodPut, path, "updating workshop snippet", payload)
			if err != nil {
				return err
			}
			var saved domain.WorkshopSnippet
			_ = json.Unmarshal(body, &saved)
			return writeConfirmation(cmd, body, "workshop snippet %s updated\n", saved.ID)
		}

		if strings.TrimSpace(workshopSnippetSaveName) == "" {
			return errors.New("workshop snippet save requires --name when creating a new snippet")
		}
		kind := domain.WorkshopSnippetKindScript
		if cmd.Flags().Changed("kind") {
			kind = domain.WorkshopSnippetKind(workshopSnippetSaveKind)
			if !kind.Valid() {
				return fmt.Errorf("invalid kind %q: must be script or hook", workshopSnippetSaveKind)
			}
		}
		payload, err := json.Marshal(map[string]any{
			"name": workshopSnippetSaveName,
			"kind": kind,
			"code": code,
		})
		if err != nil {
			return fmt.Errorf("encoding workshop snippet create: %w", err)
		}
		body, err := runControlRequest(cmd, http.MethodPost, workshopSnippetBasePath(), "creating workshop snippet", payload)
		if err != nil {
			return err
		}
		var saved domain.WorkshopSnippet
		_ = json.Unmarshal(body, &saved)
		return writeConfirmation(cmd, body, "workshop snippet %s saved (%s)\n", saved.ID, saved.Name)
	},
}

var workshopSnippetDeleteCmd = &cobra.Command{
	Use:   "delete ID",
	Short: "Delete a saved Workshop snippet",
	Long:  `Delete a saved Workshop snippet by UUID from the open project or (--library) the machine-local library.`,
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath(workshopSnippetBasePath()+"/", args[0], "")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodDelete, path, "deleting workshop snippet", nil)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, body, "workshop snippet %s deleted\n", args[0])
	},
}

var workshopHistoryCmd = &cobra.Command{
	Use:   "history [runs|hooks]",
	Short: "Inspect or clear Workshop Run History or Hook History",
	Long: `Inspect or clear persisted Workshop Run History (GET/DELETE /workshop/runs,
default) or Bench Hook Session History (GET/DELETE /workshop/hook/sessions).`,
	Args: cobra.NoArgs,
	RunE: runWorkshopHistoryRuns,
}

var workshopHistoryRunsCmd = &cobra.Command{
	Use:   "runs",
	Short: "List or clear persisted Workshop script runs",
	Long:  `List (GET /workshop/runs) or clear (--clear, DELETE /workshop/runs) bounded Workshop script Run History.`,
	Args:  cobra.NoArgs,
	RunE:  runWorkshopHistoryRuns,
}

var workshopHistoryHooksCmd = &cobra.Command{
	Use:   "hooks",
	Short: "List or clear persisted Bench hook sessions",
	Long:  `List (GET /workshop/hook/sessions) or clear (--clear, DELETE /workshop/hook/sessions) bounded Bench Hook Session History.`,
	Args:  cobra.NoArgs,
	RunE:  runWorkshopHistoryHooks,
}

func runWorkshopHistoryRuns(cmd *cobra.Command, _ []string) error {
	return runWorkshopHistory(cmd, "/workshop/runs", "workshop runs", writeWorkshopRunsHuman)
}

func runWorkshopHistoryHooks(cmd *cobra.Command, _ []string) error {
	return runWorkshopHistory(cmd, "/workshop/hook/sessions", "workshop hook sessions", writeWorkshopHookSessionsHuman)
}

func runWorkshopHistory(cmd *cobra.Command, route, label string, writeHuman func([]byte, io.Writer) error) error {
	if workshopHistoryClear {
		body, err := runControlRequest(cmd, http.MethodDelete, route, "clearing "+label, nil)
		if err != nil {
			return err
		}
		var cleared struct {
			Deleted int64 `json:"deleted"`
		}
		_ = json.Unmarshal(body, &cleared)
		return writeConfirmation(cmd, body, "cleared %d %s\n", cleared.Deleted, label)
	}
	path := route
	if workshopHistoryLimit > 0 {
		path += "?limit=" + strconv.Itoa(workshopHistoryLimit)
	}
	body, err := runControlRequest(cmd, http.MethodGet, path, "listing "+label, nil)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSONBody(cmd, body)
	}
	return writeHuman(body, cmd.OutOrStdout())
}

func readWorkshopLuaArg(cmd *cobra.Command, arg string) (string, string, error) {
	if arg == "-" {
		raw, err := io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return "", "", fmt.Errorf("reading lua from stdin: %w", err)
		}
		return string(raw), "stdin", nil
	}
	raw, err := os.ReadFile(arg)
	if err != nil {
		return "", "", fmt.Errorf("reading lua file %q: %w", arg, err)
	}
	return string(raw), filepath.Base(arg), nil
}

func writeWorkshopRunHuman(body []byte, stdout, stderr io.Writer) error {
	var resp struct {
		Run domain.WorkshopRun `json:"run"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("decoding workshop run: %w", err)
	}
	for _, entry := range resp.Run.Logs {
		if _, err := fmt.Fprintf(stderr, "[%s] %s\n", entry.Level, entry.Text); err != nil {
			return err
		}
	}
	if resp.Run.Status != domain.WorkshopRunStatusOK {
		msg := resp.Run.Error
		if msg == "" {
			msg = string(resp.Run.Status)
		}
		return fmt.Errorf("workshop run %s (%s): %s", resp.Run.ID, resp.Run.Status, msg)
	}
	if resp.Run.Result != nil {
		encoded, err := json.MarshalIndent(resp.Run.Result, "", "  ")
		if err != nil {
			return fmt.Errorf("formatting workshop run result: %w", err)
		}
		if _, err := fmt.Fprintf(stdout, "%s\n", encoded); err != nil {
			return err
		}
	}
	return nil
}

func writeWorkshopHookStatusHuman(body []byte, w io.Writer) error {
	var resp struct {
		Status      string                      `json:"status"`
		SnippetID   string                      `json:"snippet_id"`
		SnippetName string                      `json:"snippet_name"`
		Scope       string                      `json:"scope"`
		CodeDigest  string                      `json:"code_digest"`
		Hooks       []string                    `json:"hooks"`
		Session     *domain.WorkshopHookSession `json:"session"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("decoding workshop hook status: %w", err)
	}
	tw := newTableWriter(w)
	_, _ = fmt.Fprintf(tw, "STATUS\t%s\n", resp.Status)
	if resp.SnippetName != "" {
		_, _ = fmt.Fprintf(tw, "SNIPPET\t%s\n", resp.SnippetName)
	}
	if resp.SnippetID != "" {
		_, _ = fmt.Fprintf(tw, "SNIPPET ID\t%s\n", resp.SnippetID)
	}
	if resp.Scope != "" {
		_, _ = fmt.Fprintf(tw, "SCOPE\t%s\n", resp.Scope)
	}
	if len(resp.Hooks) > 0 {
		_, _ = fmt.Fprintf(tw, "HOOKS\t%s\n", strings.Join(resp.Hooks, ", "))
	}
	if resp.CodeDigest != "" {
		_, _ = fmt.Fprintf(tw, "DIGEST\t%s\n", resp.CodeDigest)
	}
	if resp.Session != nil {
		_, _ = fmt.Fprintf(tw, "SESSION ID\t%s\n", resp.Session.ID)
		_, _ = fmt.Fprintf(tw, "HITS\t%d\n", resp.Session.Hits)
		_, _ = fmt.Fprintf(tw, "ERRORS\t%d\n", resp.Session.Errors)
	}
	return tw.Flush()
}

func writeWorkshopSnippetListHuman(body []byte, w io.Writer) error {
	var resp struct {
		Items []domain.WorkshopSnippet `json:"items"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("decoding workshop snippets: %w", err)
	}
	table := newListTable(w, "ID", "KIND", "NAME", "UPDATED AT")
	for _, item := range resp.Items {
		table.row(item.ID, item.Kind, item.Name, item.UpdatedAt.Format(time.RFC3339))
	}
	return table.flush()
}

func writeWorkshopSnippetGetHuman(body []byte, w io.Writer) error {
	var item domain.WorkshopSnippet
	if err := json.Unmarshal(body, &item); err != nil {
		return fmt.Errorf("decoding workshop snippet: %w", err)
	}
	tw := newTableWriter(w)
	_, _ = fmt.Fprintf(tw, "ID\t%s\n", item.ID)
	_, _ = fmt.Fprintf(tw, "NAME\t%s\n", item.Name)
	_, _ = fmt.Fprintf(tw, "KIND\t%s\n", item.Kind)
	_, _ = fmt.Fprintf(tw, "UPDATED AT\t%s\n", item.UpdatedAt.Format(time.RFC3339))
	if err := tw.Flush(); err != nil {
		return err
	}
	if item.Code != "" {
		_, err := fmt.Fprintf(w, "\n%s\n", strings.TrimRight(item.Code, "\n"))
		return err
	}
	return nil
}

func writeWorkshopRunsHuman(body []byte, w io.Writer) error {
	var resp struct {
		Items []domain.WorkshopRun `json:"items"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("decoding workshop runs: %w", err)
	}
	table := newListTable(w, "ID", "STATUS", "SCOPE", "NAME", "DURATION", "STARTED AT")
	for _, item := range resp.Items {
		name := item.SnippetName
		if name == "" {
			name = "-"
		}
		table.row(item.ID, item.Status, item.Scope, name, fmt.Sprintf("%dms", item.DurationMS), item.StartedAt.Format(time.RFC3339))
	}
	return table.flush()
}

func writeWorkshopHookSessionsHuman(body []byte, w io.Writer) error {
	var resp struct {
		Items []domain.WorkshopHookSession `json:"items"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("decoding workshop hook sessions: %w", err)
	}
	table := newListTable(w, "ID", "SCOPE", "NAME", "HITS", "ERRORS", "ATTACHED AT", "DETACHED AT")
	for _, item := range resp.Items {
		name := item.SnippetName
		if name == "" {
			name = "-"
		}
		detached := "active"
		if item.DetachedAt != nil {
			detached = item.DetachedAt.Format(time.RFC3339)
		}
		table.row(item.ID, item.Scope, name, item.Hits, item.Errors, item.AttachedAt.Format(time.RFC3339), detached)
	}
	return table.flush()
}
