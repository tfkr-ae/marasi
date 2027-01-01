package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/spf13/cobra"
)

var waypointHostname string
var waypointOverride string
var waypointSetFile string

type waypointRequest struct {
	Hostname string `json:"hostname"`
	Override string `json:"override"`
}

type waypointRemoveRequest struct {
	Hostname string `json:"hostname"`
}

type waypointTextRequest struct {
	Text string `json:"text"`
}

func init() {
	waypointAddCmd.Flags().StringVar(&waypointHostname, "hostname", "", "Host or host:port to match")
	waypointAddCmd.Flags().StringVar(&waypointOverride, "override", "", "Host, IP, or host:port to dial instead")
	waypointAddCmd.MarkFlagRequired("hostname")
	waypointAddCmd.MarkFlagRequired("override")
	waypointUpdateCmd.Flags().StringVar(&waypointHostname, "hostname", "", "Host or host:port to match")
	waypointUpdateCmd.Flags().StringVar(&waypointOverride, "override", "", "Host, IP, or host:port to dial instead")
	waypointUpdateCmd.MarkFlagRequired("hostname")
	waypointUpdateCmd.MarkFlagRequired("override")
	waypointRemoveCmd.Flags().StringVar(&waypointHostname, "hostname", "", "Host or host:port to match")
	waypointRemoveCmd.MarkFlagRequired("hostname")
	waypointSetCmd.Flags().StringVar(&waypointSetFile, "file", "", "Read hosts-style waypoints text from a file")
	waypointCmd.AddCommand(waypointListCmd, waypointShowCmd, waypointSetCmd, waypointAddCmd, waypointUpdateCmd, waypointRemoveCmd)
	rootCmd.AddCommand(waypointCmd)
}

var waypointCmd = &cobra.Command{
	Use:   "waypoint",
	Short: "Map hostnames to alternate dial addresses (hosts-style)",
}

var waypointListCmd = &cobra.Command{
	Use:   "list",
	Short: "List active waypoints",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		body, err := runWaypointRequest(cmd, http.MethodGet, nil, "listing waypoints")
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		return writeWaypointList(body, cmd.OutOrStdout())
	},
}

var waypointShowCmd = &cobra.Command{
	Use:   "show",
	Short: "Show the project's hosts-style waypoints text",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		body, err := runWaypointRequest(cmd, http.MethodGet, nil, "showing waypoints")
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		var response struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(body, &response); err != nil {
			return fmt.Errorf("decoding waypoints text: %w", err)
		}
		_, err = io.WriteString(cmd.OutOrStdout(), response.Text)
		return err
	},
}

var waypointSetCmd = &cobra.Command{
	Use:   "set",
	Short: "Replace the project's hosts-style waypoints text",
	Long:  "Replace the open project's hosts-style waypoints text from --file or piped stdin. Pass an empty file or empty stdin to clear all waypoints.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		raw, ok, err := readFileOrStdin(cmd, "file", waypointSetFile, "waypoints")
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("waypoint set requires --file or piped stdin")
		}
		body, err := json.Marshal(waypointTextRequest{Text: string(raw)})
		if err != nil {
			return fmt.Errorf("encoding waypoint text request: %w", err)
		}
		response, err := runControlRequest(cmd, http.MethodPut, "/waypoint/text", "setting waypoints", body)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, response, "waypoints updated\n")
	},
}

var waypointAddCmd = &cobra.Command{
	Use:   "add",
	Short: "Add a waypoint",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		body, err := json.Marshal(waypointRequest{Hostname: waypointHostname, Override: waypointOverride})
		if err != nil {
			return fmt.Errorf("encoding waypoint request: %w", err)
		}
		response, err := runWaypointRequest(cmd, http.MethodPost, body, "adding waypoint")
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, response, "waypoint %s added\n", strings.TrimSpace(waypointHostname))
	},
}

var waypointUpdateCmd = &cobra.Command{
	Use:   "update",
	Short: "Update a waypoint",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		body, err := json.Marshal(waypointRequest{Hostname: waypointHostname, Override: waypointOverride})
		if err != nil {
			return fmt.Errorf("encoding waypoint request: %w", err)
		}
		response, err := runControlRequest(cmd, http.MethodPost, "/waypoint/update", "updating waypoint", body)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, response, "waypoint %s updated\n", strings.TrimSpace(waypointHostname))
	},
}

var waypointRemoveCmd = &cobra.Command{
	Use:   "remove",
	Short: "Remove a waypoint",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		body, err := json.Marshal(waypointRemoveRequest{Hostname: waypointHostname})
		if err != nil {
			return fmt.Errorf("encoding waypoint request: %w", err)
		}
		response, err := runWaypointRequest(cmd, http.MethodDelete, body, "removing waypoint")
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, response, "waypoint %s removed\n", strings.TrimSpace(waypointHostname))
	},
}

func runWaypointRequest(cmd *cobra.Command, method string, body []byte, operation string) ([]byte, error) {
	return runControlRequest(cmd, method, "/waypoint", operation, body)
}

func writeWaypointList(body []byte, stdout io.Writer) error {
	var response struct {
		Items []waypointRequest `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding waypoint list: %w", err)
	}
	for index, waypoint := range response.Items {
		if index > 0 {
			if _, err := fmt.Fprintln(stdout); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(stdout, "hostname: %s\noverride: %s\n", waypoint.Hostname, waypoint.Override); err != nil {
			return err
		}
	}
	return nil
}
