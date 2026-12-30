package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/spf13/cobra"
)

var (
	findingRetestCreateStatus   string
	findingRetestCreateNote     string
	findingRetestCreateTestedAt string
	findingRetestCreateRequests []string
	findingRetestUpdateStatus   string
	findingRetestUpdateNote     string
	findingRetestUpdateTestedAt string
	findingRetestLinkRequest    string
	findingRetestUnlinkRequest  string
)

type findingRetestRequest struct {
	Status   *string  `json:"status,omitempty"`
	Note     *string  `json:"note,omitempty"`
	TestedAt *string  `json:"tested_at,omitempty"`
	Requests []string `json:"requests,omitempty"`
}

func init() {
	findingRetestCreateCmd.Flags().StringVar(&findingRetestCreateStatus, "status", "", "Retest status: Fixed, Partial, or Vulnerable. Required")
	findingRetestCreateCmd.Flags().StringVar(&findingRetestCreateNote, "note", "", "Markdown note for this retest; cite finding artifacts with artifact:<id>")
	findingRetestCreateCmd.Flags().StringVar(&findingRetestCreateTestedAt, "tested-at", "", "When the retest was performed, as RFC 3339 (defaults to now)")
	findingRetestCreateCmd.Flags().StringArrayVar(&findingRetestCreateRequests, "request", nil, "UUID of a request/response pair to link to this retest. Repeat to link more than one. An unknown pair refuses the whole create")
	findingRetestCreateCmd.MarkFlagRequired("status")

	findingRetestUpdateCmd.Flags().StringVar(&findingRetestUpdateStatus, "status", "", "Replacement status: Fixed, Partial, or Vulnerable")
	findingRetestUpdateCmd.Flags().StringVar(&findingRetestUpdateNote, "note", "", "Replacement Markdown note")
	findingRetestUpdateCmd.Flags().StringVar(&findingRetestUpdateTestedAt, "tested-at", "", "Replacement RFC 3339 timestamp")

	findingRetestLinkCmd.Flags().StringVar(&findingRetestLinkRequest, "request", "", "UUID of the request/response pair")
	findingRetestLinkCmd.MarkFlagRequired("request")
	findingRetestUnlinkCmd.Flags().StringVar(&findingRetestUnlinkRequest, "request", "", "UUID of the request/response pair")
	findingRetestUnlinkCmd.MarkFlagRequired("request")

	findingRetestCmd.AddCommand(
		findingRetestCreateCmd,
		findingRetestListCmd,
		findingRetestGetCmd,
		findingRetestUpdateCmd,
		findingRetestDeleteCmd,
		findingRetestLinkCmd,
		findingRetestUnlinkCmd,
	)
	findingCmd.AddCommand(findingRetestCmd)
}

var findingRetestCmd = &cobra.Command{
	Use:   "retest",
	Short: "Record and manage remediation retests on a finding",
	Args:  cobra.NoArgs,
	RunE:  showSubcommandHelp,
}

var findingRetestCreateCmd = &cobra.Command{
	Use:   "create FINDING_UUID",
	Short: "Create a retest on a finding",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if findingRetestCreateStatus == "" {
			return errors.New("finding retest create requires a non-empty --status")
		}
		path, err := serviceIDPath("/finding/", args[0], "/retest")
		if err != nil {
			return err
		}
		request := findingRetestRequest{Status: &findingRetestCreateStatus}
		if cmd.Flags().Changed("note") {
			request.Note = &findingRetestCreateNote
		}
		if cmd.Flags().Changed("tested-at") {
			request.TestedAt = &findingRetestCreateTestedAt
		}
		request.Requests = findingRetestCreateRequests
		return runFindingRetestCommand(cmd, http.MethodPost, path, "creating finding retest", "create", request)
	},
}

var findingRetestListCmd = &cobra.Command{
	Use:   "list FINDING_UUID",
	Short: "List retests of a finding oldest-first",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/finding/", args[0], "/retest")
		if err != nil {
			return err
		}
		return runFindingRetestCommand(cmd, http.MethodGet, path, "listing finding retests", "list", nil)
	},
}

var findingRetestGetCmd = &cobra.Command{
	Use:   "get FINDING_UUID RETEST_UUID",
	Short: "Get one retest of a finding",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := findingRetestItemPath(args[0], args[1], "")
		if err != nil {
			return err
		}
		return runFindingRetestCommand(cmd, http.MethodGet, path, "getting finding retest", "get", nil)
	},
}

var findingRetestUpdateCmd = &cobra.Command{
	Use:   "update FINDING_UUID RETEST_UUID",
	Short: "Update a finding retest",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		var request findingRetestRequest
		if cmd.Flags().Changed("status") {
			if findingRetestUpdateStatus == "" {
				return errors.New("finding retest update requires a non-empty --status")
			}
			request.Status = &findingRetestUpdateStatus
		}
		if cmd.Flags().Changed("note") {
			request.Note = &findingRetestUpdateNote
		}
		if cmd.Flags().Changed("tested-at") {
			request.TestedAt = &findingRetestUpdateTestedAt
		}
		if request.Status == nil && request.Note == nil && request.TestedAt == nil {
			return errors.New("finding retest update requires at least one changed flag")
		}
		path, err := findingRetestItemPath(args[0], args[1], "")
		if err != nil {
			return err
		}
		return runFindingRetestCommand(cmd, http.MethodPost, path, "updating finding retest", "update", request)
	},
}

var findingRetestDeleteCmd = &cobra.Command{
	Use:   "delete FINDING_UUID RETEST_UUID",
	Short: "Delete a retest from a finding",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := findingRetestItemPath(args[0], args[1], "")
		if err != nil {
			return err
		}
		return runFindingRetestCommand(cmd, http.MethodDelete, path, "deleting finding retest", "delete", nil)
	},
}

var findingRetestLinkCmd = &cobra.Command{
	Use:   "link FINDING_UUID RETEST_UUID",
	Short: "Link traffic to a finding retest",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runFindingRetestTrafficCommand(cmd, args[0], args[1], findingRetestLinkRequest, true)
	},
}

var findingRetestUnlinkCmd = &cobra.Command{
	Use:   "unlink FINDING_UUID RETEST_UUID",
	Short: "Unlink traffic from a finding retest",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runFindingRetestTrafficCommand(cmd, args[0], args[1], findingRetestUnlinkRequest, false)
	},
}

func findingRetestItemPath(findingRaw, retestRaw, suffix string) (string, error) {
	findingID, err := parseServiceID(findingRaw)
	if err != nil {
		return "", err
	}
	retestID, err := parseServiceID(retestRaw)
	if err != nil {
		return "", err
	}
	return "/finding/" + findingID + "/retest/" + retestID + suffix, nil
}

func runFindingRetestTrafficCommand(cmd *cobra.Command, findingRaw, retestRaw, requestID string, link bool) error {
	path, err := findingRetestItemPath(findingRaw, retestRaw, "/traffic")
	if err != nil {
		return err
	}
	method, operation := http.MethodPost, "linking request"
	var payload any = struct {
		ID string `json:"id"`
	}{ID: requestID}
	if !link {
		reqID, err := parseServiceID(requestID)
		if err != nil {
			return err
		}
		method, operation, payload = http.MethodDelete, "unlinking request", nil
		path += "/" + reqID
	}
	body, err := runEntityRequest(cmd, method, path, operation, "finding retest traffic request", payload, rejectInstanceStatus)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSONBody(cmd, body)
	}
	var result struct {
		FindingID string `json:"finding_id"`
		RetestID  string `json:"retest_id"`
		ID        string `json:"id"`
	}
	if err := json.Unmarshal(body, &result); err != nil || result.ID == "" || result.RetestID == "" {
		return errors.New("decoding finding retest traffic response")
	}
	verb := "linked to"
	if !link {
		verb = "unlinked from"
	}
	_, err = fmt.Fprintf(cmd.ErrOrStderr(), "request %s %s finding retest %s successfully\n", result.ID, verb, result.RetestID)
	return err
}

func runFindingRetestCommand(cmd *cobra.Command, method, path, operation, human string, payload any) error {
	body, err := runEntityRequest(cmd, method, path, operation, "finding retest request", payload, rejectInstanceStatus)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSONBody(cmd, body)
	}
	if human == "list" {
		return writeFindingRetestListHuman(body, cmd.OutOrStdout())
	}
	if human == "get" {
		return writeFindingRetestGetHuman(body, cmd.OutOrStdout())
	}
	var result struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &result); err != nil || result.ID == "" {
		return errors.New("decoding finding retest response")
	}
	_, err = fmt.Fprintf(cmd.ErrOrStderr(), "finding retest %s %sd successfully\n", result.ID, human)
	return err
}

func writeFindingRetestListHuman(body []byte, stdout io.Writer) error {
	var response struct {
		Items []struct {
			ID       string            `json:"id"`
			Status   string            `json:"status"`
			Note     string            `json:"note"`
			TestedAt string            `json:"tested_at"`
			Items    []json.RawMessage `json:"items"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding finding retest list: %w", err)
	}
	table := newListTable(stdout, "ID", "STATUS", "TESTED AT", "REQUESTS", "NOTE")
	for _, item := range response.Items {
		table.row(item.ID, item.Status, item.TestedAt, len(item.Items), truncateDisplay(item.Note, trafficPathDisplayLimit))
	}
	return table.flush()
}

func writeFindingRetestGetHuman(body []byte, stdout io.Writer) error {
	var response struct {
		ID        string            `json:"id"`
		FindingID string            `json:"finding_id"`
		Status    string            `json:"status"`
		Note      string            `json:"note"`
		TestedAt  string            `json:"tested_at"`
		CreatedAt string            `json:"created_at"`
		Items     []json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding finding retest: %w", err)
	}
	_, err := fmt.Fprintf(stdout, "id: %s\nfinding_id: %s\nstatus: %s\ntested_at: %s\ncreated_at: %s\nrequests: %d\nnote: %s\n",
		response.ID, response.FindingID, response.Status, response.TestedAt, response.CreatedAt, len(response.Items), response.Note)
	return err
}
