package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/service"
)

// exportErrorBodyLimit caps how many bytes of a non-200 control API error
// response body `marasi project export` reads before formatting the refusal.
const exportErrorBodyLimit = 1 << 20

var projectOpenPath string
var projectOpenName string
var projectExportForce bool

func init() {
	projectOpenCmd.Flags().StringVar(&projectOpenPath, "path", "", "Project file path, such as /path/project.marasi. Set this or --name, not both")
	projectOpenCmd.Flags().StringVar(&projectOpenName, "name", "", "Project name under the default projects directory. Set this or --path, not both")
	projectOpenCmd.MarkFlagsMutuallyExclusive("path", "name")
	projectOpenCmd.MarkFlagsOneRequired("path", "name")
	for _, command := range []*cobra.Command{projectRenameCmd, projectDuplicateCmd, projectDeleteCmd} {
		command.Flags().String("path", "", "Project file path, such as /path/project.marasi. Set this or --name, not both")
		command.Flags().String("name", "", "Project name under the default projects directory. Set this or --path, not both")
		command.MarkFlagsMutuallyExclusive("path", "name")
		command.MarkFlagsOneRequired("path", "name")
	}
	for _, command := range []*cobra.Command{projectRenameCmd, projectDuplicateCmd} {
		command.Flags().String("new-name", "", "Name for the new project, in the same directory, checked as a project name is")
		_ = command.MarkFlagRequired("new-name")
	}
	projectExportCmd.Flags().BoolVar(&projectExportForce, "force", false, "Overwrite the output file if it already exists")
	projectCmd.AddCommand(projectListCmd, projectOpenCmd, projectRenameCmd, projectDuplicateCmd, projectExportCmd, projectDeleteCmd)
	rootCmd.AddCommand(projectCmd)
}

var projectCmd = &cobra.Command{
	Use:   "project",
	Short: "List, open, rename, duplicate, export and delete projects",
}

var projectListCmd = &cobra.Command{
	Use:   "list",
	Short: "List named projects",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		items, err := listProjects(cmd)
		if err != nil {
			return err
		}
		if jsonOutput {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(service.ProjectList{Items: items})
		}
		table := newListTable(cmd.OutOrStdout(), "NAME", "MODIFIED", "BYTES", "PAIRS", "PROJECT")
		for _, item := range items {
			table.row(item.Name, item.ModifiedAt.Format(time.RFC3339), optionalCount(item.ProjectBytes), optionalCount(item.Pairs), item.Project)
		}
		if err := table.flush(); err != nil {
			return fmt.Errorf("writing project list: %w", err)
		}
		return nil
	},
}

// optionalCount prints a count that can be unknown, as - when it is.
func optionalCount(count *int64) string {
	if count == nil {
		return "-"
	}
	return strconv.FormatInt(*count, 10)
}

// listProjects lists the named projects on the instance machine over
// --remote, and in this machine's config dir otherwise, which needs no
// running instance.
func listProjects(cmd *cobra.Command) ([]service.ProjectListItem, error) {
	if !endpoint.remote() {
		return service.ListProjects(configDir)
	}
	body, err := runControlRequest(cmd, http.MethodGet, "/project/list", "listing projects", nil)
	if err != nil {
		return nil, err
	}
	var list service.ProjectList
	if err := json.Unmarshal(body, &list); err != nil || list.Items == nil {
		return nil, errors.New("invalid project list response: items must be an array")
	}
	return list.Items, nil
}

var projectRenameCmd = &cobra.Command{
	Use:   "rename",
	Short: "Rename a project that is not open, with its -wal and -shm files",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runProjectAction(cmd, "/project/rename", "renaming project", true)
	},
}

var projectDuplicateCmd = &cobra.Command{
	Use:   "duplicate",
	Short: "Copy a project that is not open to a new name, as a consistent snapshot",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runProjectAction(cmd, "/project/duplicate", "duplicating project", true)
	},
}

var projectExportCmd = &cobra.Command{
	Use:   "export OUTPUT_PATH",
	Short: "Export a consistent snapshot of the open project without closing it",
	Long: `Stream a single-transaction consistent .marasi snapshot of the open project
from the selected service instance (local or --remote) to OUTPUT_PATH without
closing the open project.

Refuses to overwrite an existing file unless --force is passed. Text output
prints the written file path on stdout; --json prints {"path": "..."}.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return exportOpenProject(ctx, endpoint, args[0], projectExportForce, jsonOutput, cmd.OutOrStdout())
	},
}

func exportOpenProject(ctx context.Context, target instanceEndpoint, rawOutput string, force, asJSON bool, stdout io.Writer) error {
	if rawOutput == "" {
		return errors.New("output path cannot be empty")
	}
	absOutput, err := filepath.Abs(rawOutput)
	if err != nil {
		return fmt.Errorf("resolving output path %q: %w", rawOutput, err)
	}
	parentDir := filepath.Dir(absOutput)
	parentInfo, err := os.Stat(parentDir)
	if err != nil {
		return fmt.Errorf("checking output directory %s: %w", parentDir, err)
	}
	if !parentInfo.IsDir() {
		return fmt.Errorf("%s: parent path is not a directory", parentDir)
	}
	if info, err := os.Lstat(absOutput); err == nil {
		if info.IsDir() {
			return fmt.Errorf("%s: output path is a directory", absOutput)
		}
		if !force {
			return fmt.Errorf("%s: output file already exists (pass --force to overwrite)", absOutput)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("checking output path %s: %w", absOutput, err)
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://marasi/project/export", nil)
	if err != nil {
		return fmt.Errorf("creating export request: %w", err)
	}
	if projectToken != "" {
		request.Header.Set("X-Marasi-Project-Token", projectToken)
	}
	client := target.client()
	defer client.Close()
	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return target.unreachable(err)
	}
	if response.StatusCode != http.StatusOK {
		errBody, readErr := io.ReadAll(io.LimitReader(response.Body, exportErrorBodyLimit))
		closeErr := response.Body.Close()
		if readErr != nil || closeErr != nil {
			return errors.Join(wrapError("reading control response", readErr), wrapError("closing control response", closeErr))
		}
		return rejectInstanceStatus("exporting project", instanceResponse{
			StatusCode: response.StatusCode,
			Status:     response.Status,
			Body:       errBody,
		}, asJSON)
	}

	tempFile, err := os.CreateTemp(parentDir, ".marasi-export-*")
	if err != nil {
		_ = response.Body.Close()
		return fmt.Errorf("creating temporary export file: %w", err)
	}
	tempPath := tempFile.Name()
	defer os.Remove(tempPath)

	_, copyErr := io.Copy(tempFile, response.Body)
	bodyCloseErr := response.Body.Close()
	fileCloseErr := tempFile.Close()
	if copyErr != nil || bodyCloseErr != nil || fileCloseErr != nil {
		return errors.Join(
			wrapError("streaming project export", copyErr),
			wrapError("closing export response", bodyCloseErr),
			wrapError("closing export file", fileCloseErr),
		)
	}

	if force {
		if err := os.Rename(tempPath, absOutput); err != nil {
			return fmt.Errorf("writing exported project: %w", err)
		}
	} else {
		if err := os.Link(tempPath, absOutput); err != nil {
			if errors.Is(err, os.ErrExist) {
				return fmt.Errorf("%s: output file already exists (pass --force to overwrite)", absOutput)
			}
			return fmt.Errorf("writing exported project: %w", err)
		}
	}

	if asJSON {
		return json.NewEncoder(stdout).Encode(struct {
			Path string `json:"path"`
		}{Path: absOutput})
	}
	if _, err := fmt.Fprintln(stdout, absOutput); err != nil {
		return fmt.Errorf("writing export path: %w", err)
	}
	return nil
}

var projectDeleteCmd = &cobra.Command{
	Use:   "delete",
	Short: "Delete a project that is not open, with its -wal and -shm files",
	Long:  "Delete a project that is not open, with its -wal and -shm files. It does not ask for confirmation. A symlinked project deletes the link, not its target.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runProjectAction(cmd, "/project/delete", "deleting project", false)
	},
}

// runProjectAction sends a project rename, duplicate or delete to the
// instance, which refuses its open project and one another Marasi holds.
// --name names a project in the instance's projects directory, and --path a
// file on the instance machine, made absolute here when that is this one.
func runProjectAction(cmd *cobra.Command, route, operation string, withNewName bool) error {
	request := map[string]string{}
	if cmd.Flags().Changed("path") {
		path, _ := cmd.Flags().GetString("path")
		if !endpoint.remote() {
			absolute, err := filepath.Abs(path)
			if err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
			path = absolute
		}
		request["path"] = path
	} else {
		raw, _ := cmd.Flags().GetString("name")
		// Checked here so a bad name fails with the rule it broke.
		name, err := service.CleanProjectName(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", raw, err)
		}
		request["name"] = name
	}
	if withNewName {
		raw, _ := cmd.Flags().GetString("new-name")
		newName, err := service.CleanProjectName(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", raw, err)
		}
		request["new_name"] = newName
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("encoding project request: %w", err)
	}
	body, err := runControlRequest(cmd, http.MethodPost, route, operation, payload)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSONBody(cmd, body)
	}
	var result struct {
		Name    string `json:"name"`
		Project string `json:"project"`
	}
	if err := json.Unmarshal(body, &result); err != nil || result.Name == "" || result.Project == "" {
		return fmt.Errorf("invalid %s response: name and project must be non-empty strings", route)
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "name: %s\nproject: %s\n", result.Name, result.Project); err != nil {
		return fmt.Errorf("writing project result: %w", err)
	}
	return nil
}

var projectOpenCmd = &cobra.Command{
	Use:     "open",
	Aliases: []string{"switch"},
	Short:   "Open a project in the selected service instance",
	Long:    "Open a project in the selected service instance. Every open WebSocket and other upgraded connection, in scope or not, belongs to the project it was opened in and is closed first.",
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()

		request, err := resolveProjectOpenRequest(cmd)
		if err != nil {
			return err
		}
		return openProject(ctx, endpoint, jsonOutput, request, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

// projectOpenRequest is the body of POST /project/open: exactly one of a
// project file path or a project name.
type projectOpenRequest struct {
	Path string `json:"path,omitempty"`
	Name string `json:"name,omitempty"`
}

// resolveProjectOpenRequest resolves --path or --name into the request to
// send. Locally the CLI resolves both to a canonical path. Over --remote
// both name something on the instance machine, so --path goes unchanged and
// --name goes as a name for the instance to resolve in its own config dir.
func resolveProjectOpenRequest(cmd *cobra.Command) (projectOpenRequest, error) {
	if cmd.Flags().Changed("path") {
		if endpoint.remote() {
			return projectOpenRequest{Path: projectOpenPath}, nil
		}
		path, err := service.ResolveProjectPath(projectOpenPath)
		if err != nil {
			return projectOpenRequest{}, fmt.Errorf("%s: %w", projectOpenPath, err)
		}
		return projectOpenRequest{Path: path}, nil
	}
	if endpoint.remote() {
		// Checked here too so a bad name fails with the rule it broke, not
		// with the instance's bare invalid_project_request.
		name, err := service.CleanProjectName(projectOpenName)
		if err != nil {
			return projectOpenRequest{}, fmt.Errorf("%s: %w", projectOpenName, err)
		}
		return projectOpenRequest{Name: name}, nil
	}
	path, err := service.ResolveNamedProjectPath(configDir, projectOpenName)
	if err != nil {
		return projectOpenRequest{}, fmt.Errorf("%s: %w", projectOpenName, err)
	}
	return projectOpenRequest{Path: path}, nil
}

func openProject(ctx context.Context, target instanceEndpoint, asJSON bool, request projectOpenRequest, stdout, stderr io.Writer) error {
	// JSON mode writes nothing to stderr (docs/adr/2026-10-06-cli-output-contract.md), so only a human sees waits.
	if !asJSON {
		// Over --remote the CLI does not know the canonical path the instance
		// will open, so it prints every wait reported while it opens.
		waitTarget := request.Path
		if target.remote() {
			waitTarget = ""
		}
		stop := watchProjectWaits(ctx, target, waitTarget, stderr)
		defer stop()
	}
	body, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("encoding project open request: %w", err)
	}
	response, err := dialInstance(ctx, target, http.MethodPost, "/project/open", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	responseBody := response.Body
	if response.StatusCode != http.StatusOK {
		return rejectInstanceStatus("opening project", instanceResponse{
			StatusCode: response.StatusCode,
			Status:     response.Status,
			Body:       responseBody,
		}, asJSON)
	}
	if asJSON {
		if _, err := stdout.Write(responseBody); err != nil {
			return fmt.Errorf("writing project open response: %w", err)
		}
		return nil
	}
	return writeProjectOpenHuman(responseBody, stdout)
}

func writeProjectOpenHuman(body []byte, stdout io.Writer) error {
	var response struct {
		Project string `json:"project"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding project open response: %w", err)
	}
	if response.Project == "" {
		return errors.New("invalid project open response: project must be a non-empty string")
	}
	if _, err := fmt.Fprintf(stdout, "project: %s\n", response.Project); err != nil {
		return fmt.Errorf("writing project open result: %w", err)
	}
	return nil
}

// projectWaitConnectTimeout bounds how long project open waits for its
// events subscription before it opens without reporting waits.
const projectWaitConnectTimeout = 2 * time.Second

// watchProjectWaits prints each project.waiting event for target, or every
// one when target is empty, to stderr until the returned stop is called. It returns once the subscription is
// connected, or has failed, so no wait is missed. A failed subscription is
// not an error: the open itself reports an instance that is not running.
func watchProjectWaits(ctx context.Context, source instanceEndpoint, target string, stderr io.Writer) func() {
	ctx, cancel := context.WithCancel(ctx)
	client := source.client()
	connected, finished := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(finished)
		defer client.Close()
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://marasi/events", nil)
		if err != nil {
			return
		}
		response, err := client.Do(request)
		if err != nil {
			return
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return
		}
		_ = readEventFrames(bufio.NewReader(response.Body), func(line string) error {
			if line == ": connected" {
				close(connected)
			}
			return nil
		}, func(frame eventFrame) error {
			if frame.name == "project.waiting" {
				writeProjectWaits(stderr, target, frame.data)
			}
			return nil
		})
	}()
	timer := time.NewTimer(projectWaitConnectTimeout)
	defer timer.Stop()
	select {
	case <-connected:
	case <-finished:
	case <-timer.C:
	}
	return func() {
		cancel()
		<-finished
	}
}

// writeProjectWaits prints one line per wait in a project.waiting event for
// target, or in any project.waiting event when target is empty.
func writeProjectWaits(stderr io.Writer, target, data string) {
	var event struct {
		Project    string                `json:"project"`
		WaitingFor []service.ProjectWait `json:"waiting_for"`
	}
	if err := json.Unmarshal([]byte(data), &event); err != nil || (target != "" && event.Project != target) {
		return
	}
	for _, wait := range event.WaitingFor {
		switch wait.Kind {
		case "checkpoint":
			line := fmt.Sprintf("waiting for Checkpoint %s %s", wait.Type, wait.ID)
			if wait.Summary != "" {
				line += ": " + wait.Summary
			}
			fmt.Fprintln(stderr, line)
		case "rig":
			fmt.Fprintf(stderr, "waiting for rig %s\n", wait.Name)
		case "work":
			noun := "requests or control calls"
			if wait.Count == 1 {
				noun = "request or control call"
			}
			fmt.Fprintf(stderr, "waiting for %d %s in project work\n", wait.Count, noun)
		}
	}
}
