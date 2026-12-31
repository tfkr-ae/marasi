package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
)

var testCaseCreateTitle string
var testCaseCreateDescription string
var testCaseCreateCategory string
var testCaseCreateTags []string
var testCaseCreateNote string
var testCaseCreateRequests []string
var testCaseUpdateTitle string
var testCaseUpdateDescription string
var testCaseUpdateCategory string
var testCaseUpdateTags []string
var testCaseUpdateNote string
var testCaseLinkRequest string
var testCaseUnlinkRequest string
var testCaseListFull bool
var testCaseListLinks string

type testCaseRequest struct {
	Title       *string   `json:"title,omitempty"`
	Description *string   `json:"description,omitempty"`
	Category    *string   `json:"category,omitempty"`
	Tags        *[]string `json:"tags,omitempty"`
	Note        *string   `json:"note,omitempty"`
	Requests    []string  `json:"requests,omitempty"`
}

func init() {
	testCaseCreateCmd.Flags().StringVar(&testCaseCreateTitle, "title", "", "Test case title. Required")
	testCaseCreateCmd.Flags().StringVar(&testCaseCreateDescription, "description", "", "Test case description")
	testCaseCreateCmd.Flags().StringVar(&testCaseCreateCategory, "category", "", "Test case category")
	testCaseCreateCmd.Flags().StringSliceVar(&testCaseCreateTags, "tag", nil, "Tag. Repeat the flag to set more than one")
	testCaseCreateCmd.Flags().StringVar(&testCaseCreateNote, "note", "", "Test case note")
	testCaseCreateCmd.Flags().StringArrayVar(&testCaseCreateRequests, "request", nil, "UUID of a request/response pair to link as evidence. Repeat the flag to link more than one. An unknown pair refuses the whole create")
	testCaseCreateCmd.MarkFlagRequired("title")
	testCaseUpdateCmd.Flags().StringVar(&testCaseUpdateTitle, "title", "", "Test case title")
	testCaseUpdateCmd.Flags().StringVar(&testCaseUpdateDescription, "description", "", "Test case description")
	testCaseUpdateCmd.Flags().StringVar(&testCaseUpdateCategory, "category", "", "Test case category")
	testCaseUpdateCmd.Flags().StringSliceVar(&testCaseUpdateTags, "tag", nil, "Tag. Repeat the flag to set more than one")
	testCaseUpdateCmd.Flags().StringVar(&testCaseUpdateNote, "note", "", "Test case note")
	testCaseListCmd.Flags().BoolVar(&testCaseListFull, "full", false, "Return every test case as test-case get does, with its linked traffic and artifacts")
	testCaseListCmd.Flags().StringVar(&testCaseListLinks, "links", "", "With --full, how linked pairs appear: summaries (default) or ids (pair UUIDs only, oldest first)")
	testCaseLinkCmd.Flags().StringVar(&testCaseLinkRequest, "request", "", "UUID of the request/response pair")
	testCaseLinkCmd.MarkFlagRequired("request")
	testCaseUnlinkCmd.Flags().StringVar(&testCaseUnlinkRequest, "request", "", "UUID of the request/response pair")
	testCaseUnlinkCmd.MarkFlagRequired("request")
	testCaseCmd.AddCommand(testCaseCreateCmd, testCaseListCmd, testCaseGetCmd, testCaseUpdateCmd, testCaseDeleteCmd, testCaseLinkCmd, testCaseUnlinkCmd, testCaseChecklistCmd, testCaseListRequestsCmd)
	rootCmd.AddCommand(testCaseCmd)
}

var testCaseCmd = &cobra.Command{
	Use:   "test-case",
	Short: "Create, list, and link test cases",
}

var testCaseListRequestsCmd = &cobra.Command{
	Use:   "list-requests UUID",
	Short: "List traffic linked to a test case oldest-first",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runListRequestsCommand(cmd, "test-case", args[0])
	},
}

var testCaseCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a test case",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if testCaseCreateTitle == "" {
			return errors.New("test-case create requires a non-empty --title")
		}
		request := testCaseRequest{Title: &testCaseCreateTitle}
		if cmd.Flags().Changed("description") {
			request.Description = &testCaseCreateDescription
		}
		if cmd.Flags().Changed("category") {
			request.Category = &testCaseCreateCategory
		}
		if cmd.Flags().Changed("tag") {
			request.Tags = &testCaseCreateTags
		}
		if cmd.Flags().Changed("note") {
			request.Note = &testCaseCreateNote
		}
		request.Requests = testCaseCreateRequests
		return runTestCaseCommand(cmd, http.MethodPost, "/test-case", "creating test case", "create", request)
	},
}

var testCaseListCmd = &cobra.Command{
	Use:   "list",
	Short: "List test cases newest-first",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		path, err := logbookListPath("/test-case", testCaseListFull, cmd.Flags().Changed("links"), testCaseListLinks)
		if err != nil {
			return err
		}
		if testCaseListFull {
			return runTestCaseCommand(cmd, http.MethodGet, path, "listing test cases", "list-full", nil)
		}
		return runTestCaseCommand(cmd, http.MethodGet, path, "listing test cases", "list", nil)
	},
}

func logbookListPath(base string, full, linksChanged bool, links string) (string, error) {
	if !linksChanged {
		if full {
			return base + "?full=1", nil
		}
		return base, nil
	}
	if !full {
		return "", errors.New("--links requires --full")
	}
	switch links {
	case "summaries":
		return base + "?full=1&links=summaries", nil
	case "ids":
		return base + "?full=1&links=ids", nil
	default:
		return "", fmt.Errorf("invalid --links value %q: must be summaries or ids", links)
	}
}

var testCaseGetCmd = &cobra.Command{
	Use:   "get UUID",
	Short: "Get one test case",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/test-case/", args[0], "")
		if err != nil {
			return err
		}
		return runTestCaseCommand(cmd, http.MethodGet, path, "getting test case", "get", nil)
	},
}

var testCaseChecklistCmd = &cobra.Command{
	Use:   "checklist",
	Short: "List predefined test cases",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runTestCaseCommand(cmd, http.MethodGet, "/test-case/checklist", "listing test case checklist", "checklist", nil)
	},
}

var testCaseUpdateCmd = &cobra.Command{
	Use:   "update UUID",
	Short: "Update a test case",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		var request testCaseRequest
		if cmd.Flags().Changed("title") {
			if testCaseUpdateTitle == "" {
				return errors.New("test-case update requires a non-empty --title")
			}
			request.Title = &testCaseUpdateTitle
		}
		if cmd.Flags().Changed("description") {
			request.Description = &testCaseUpdateDescription
		}
		if cmd.Flags().Changed("category") {
			request.Category = &testCaseUpdateCategory
		}
		if cmd.Flags().Changed("tag") {
			request.Tags = &testCaseUpdateTags
		}
		if cmd.Flags().Changed("note") {
			request.Note = &testCaseUpdateNote
		}
		if request.Title == nil && request.Description == nil && request.Category == nil && request.Tags == nil && request.Note == nil {
			return errors.New("test-case update requires at least one changed flag")
		}
		path, err := serviceIDPath("/test-case/", args[0], "")
		if err != nil {
			return err
		}
		return runTestCaseCommand(cmd, http.MethodPost, path, "updating test case", "update", request)
	},
}

var testCaseDeleteCmd = &cobra.Command{
	Use:   "delete UUID",
	Short: "Delete a test case",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/test-case/", args[0], "")
		if err != nil {
			return err
		}
		return runTestCaseCommand(cmd, http.MethodDelete, path, "deleting test case", "delete", nil)
	},
}

var testCaseLinkCmd = &cobra.Command{
	Use:   "link UUID",
	Short: "Link traffic to a test case",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runTrafficMembershipCommand(cmd, "test-case", args[0], testCaseLinkRequest, true)
	},
}

var testCaseUnlinkCmd = &cobra.Command{
	Use:   "unlink UUID",
	Short: "Unlink traffic from a test case",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runTrafficMembershipCommand(cmd, "test-case", args[0], testCaseUnlinkRequest, false)
	},
}

func runTrafficMembershipCommand(cmd *cobra.Command, resource, parentID, requestID string, link bool) error {
	parent, err := parseServiceID(parentID)
	if err != nil {
		return err
	}
	method, path, operation := http.MethodPost, "/"+resource+"/"+parent+"/traffic", "linking request"
	var payload any = struct {
		ID string `json:"id"`
	}{ID: requestID}
	if !link {
		request, err := parseServiceID(requestID)
		if err != nil {
			return err
		}
		method, path, operation, payload = http.MethodDelete, path+"/"+request, "unlinking request", nil
	}
	response, err := runEntityRequest(cmd, method, path, operation, "traffic link", payload, rejectInstanceStatus)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSONBody(cmd, response)
	}
	action := "unlinked"
	preposition := "from"
	label := resource
	if link {
		action = "linked"
		preposition = "to"
	}
	if resource == "test-case" {
		label = "test case"
	}
	_, err = fmt.Fprintf(cmd.ErrOrStderr(), "request %s %s %s %s %s successfully\n", requestID, action, preposition, label, parentID)
	return err
}

func runTestCaseCommand(cmd *cobra.Command, method, path, operation, action string, payload any) error {
	response, err := runEntityRequest(cmd, method, path, operation, "test case request", payload, rejectInstanceStatus)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSONBody(cmd, response)
	}
	if action == "list" || action == "list-full" {
		return writeTestCaseListHuman(response, cmd.OutOrStdout(), action == "list-full")
	}
	if action == "checklist" {
		return writeTestCaseChecklistHuman(response, cmd.OutOrStdout())
	}
	if action == "get" {
		return writeTestCaseGetHuman(response, cmd.OutOrStdout())
	}
	var result struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(response, &result); err != nil || result.ID == "" {
		return errors.New("decoding test case response")
	}
	_, err = fmt.Fprintf(cmd.ErrOrStderr(), "test case %s %sd successfully\n", result.ID, action)
	return err
}

// writeTestCaseListHuman prints the test case list as a table. full adds the
// count of linked requests and artifacts that GET /test-case?full=1 returns.
func writeTestCaseListHuman(body []byte, stdout io.Writer, full bool) error {
	var response struct {
		Items []struct {
			ID        string            `json:"id"`
			Title     string            `json:"title"`
			Category  string            `json:"category"`
			Tags      []string          `json:"tags"`
			CreatedAt string            `json:"created_at"`
			Items     []json.RawMessage `json:"items"`
			Artifacts []json.RawMessage `json:"artifacts"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding test case list: %w", err)
	}
	headers := []string{"ID", "TITLE", "CATEGORY", "TAGS", "CREATED AT"}
	if full {
		headers = append(headers, "REQUESTS", "ARTIFACTS")
	}
	table := newListTable(stdout, headers...)
	for _, item := range response.Items {
		cells := []any{item.ID, truncateDisplay(item.Title, trafficPathDisplayLimit), truncateDisplay(item.Category, trafficPathDisplayLimit), truncateDisplay(strings.Join(item.Tags, ","), trafficPathDisplayLimit), item.CreatedAt}
		if full {
			cells = append(cells, len(item.Items), len(item.Artifacts))
		}
		table.row(cells...)
	}
	return table.flush()
}

func writeTestCaseGetHuman(body []byte, stdout io.Writer) error {
	var response struct {
		ID          string   `json:"id"`
		Title       string   `json:"title"`
		Description string   `json:"description"`
		Category    string   `json:"category"`
		Tags        []string `json:"tags"`
		Note        string   `json:"note"`
		CreatedAt   string   `json:"created_at"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding test case: %w", err)
	}
	_, err := fmt.Fprintf(stdout, "id: %s\ntitle: %s\ndescription: %s\ncategory: %s\ntags: %s\nnote: %s\ncreated_at: %s\n", response.ID, response.Title, response.Description, response.Category, strings.Join(response.Tags, ","), response.Note, response.CreatedAt)
	return err
}

func writeTestCaseChecklistHuman(body []byte, stdout io.Writer) error {
	var response struct {
		Items []struct {
			Title    string `json:"title"`
			Category string `json:"category"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding test case checklist: %w", err)
	}
	table := newListTable(stdout, "TITLE", "CATEGORY")
	for _, item := range response.Items {
		table.row(truncateDisplay(item.Title, trafficPathDisplayLimit), truncateDisplay(item.Category, trafficPathDisplayLimit))
	}
	return table.flush()
}
