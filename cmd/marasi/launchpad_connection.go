package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

var launchConnOpenHost string
var launchConnOpenPort int
var launchConnOpenTLS bool
var launchConnOpenSNI string
var launchConnOpenALPN []string
var launchConnOpenProtocol string
var launchConnOpenName string

type launchConnectionOpenRequest struct {
	Host     string   `json:"host"`
	Port     *int     `json:"port,omitempty"`
	TLS      bool     `json:"tls"`
	SNI      string   `json:"sni,omitempty"`
	ALPN     []string `json:"alpn,omitzero"`
	Protocol string   `json:"protocol,omitempty"`
	Name     string   `json:"name,omitempty"`
}

// launchConnectionRecord decodes a launch connection object (or 409
// connection_closed conflict body) returned by the control API.
type launchConnectionRecord struct {
	Error          string   `json:"error,omitempty"`
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Host           string   `json:"host"`
	Port           int      `json:"port"`
	TLS            bool     `json:"tls"`
	SNI            string   `json:"sni"`
	ALPN           []string `json:"alpn"`
	NegotiatedALPN *string  `json:"negotiated_alpn"`
	Protocol       string   `json:"protocol"`
	State          string   `json:"state"`
	Reason         string   `json:"reason"`
	OpenedAt       string   `json:"opened_at"`
	ClosedAt       string   `json:"closed_at"`
}

func init() {
	launchpadConnectionOpenCmd.Flags().StringVar(&launchConnOpenHost, "host", "", "Origin host to connect to (required)")
	launchpadConnectionOpenCmd.Flags().IntVar(&launchConnOpenPort, "port", 0, "Origin port (1-65535; defaults to 443 with --tls and 80 without)")
	launchpadConnectionOpenCmd.Flags().BoolVar(&launchConnOpenTLS, "tls", false, "Perform a TLS handshake on open (omit for raw TCP, even to port 443)")
	launchpadConnectionOpenCmd.Flags().StringVar(&launchConnOpenSNI, "sni", "", "Explicit TLS SNI override. Requires --tls")
	launchpadConnectionOpenCmd.Flags().StringSliceVar(&launchConnOpenALPN, "alpn", nil, "Protocols the TLS handshake offers the origin by ALPN, in order, such as h2; repeat it or separate them with commas (default http/1.1). An empty value sends no ALPN extension. Requires --tls and cannot be combined with --protocol")
	launchpadConnectionOpenCmd.Flags().StringVar(&launchConnOpenProtocol, "protocol", "", `Optional protocol to negotiate on open ("h2" for HTTP/2 via ALPN over TLS or prior-knowledge h2c over plain TCP; omit for raw TCP/TLS)`)
	launchpadConnectionOpenCmd.Flags().StringVar(&launchConnOpenName, "name", "", "Optional human-readable name (defaults to the connection's UUID)")
	launchpadConnectionOpenCmd.MarkFlagRequired("host")
	launchpadConnectionCmd.AddCommand(launchpadConnectionOpenCmd, launchpadConnectionListCmd, launchpadConnectionGetCmd, launchpadConnectionCloseCmd)
}

var launchpadConnectionCmd = &cobra.Command{
	Use:   "connection",
	Short: "Open, inspect, and close global launch connections",
	Long:  "Manage explicit, in-memory launch connections owned by the service instance for the open project. Launch connections are global across launchpads and can be reused by launches passing --connection CONNECTION_UUID. Connections fail closed when closed, busy, cancelled, or route-swapped, and close automatically on project switch or service stop.",
}

var launchpadConnectionOpenCmd = &cobra.Command{
	Use:   "open",
	Short: "Open a launch connection to an origin",
	Long:  "Open a live launch connection immediately through the proxy's origin dialer, enforcing loop prevention, waypoints, and the selected upstream proxy. Without --tls and --protocol, Marasi opens a raw TCP socket with no protocol handshake (even to port 443, for manual TLS or custom binary protocols). With --tls, Marasi completes the origin TLS handshake up front (with optional --sni). --alpn chooses the protocols that handshake offers and leaves the bytes to you: Marasi adds no HTTP/2 framing even when the origin chooses h2, so raw launches can carry hand-written frames. The record's negotiated_alpn is what the origin chose from the list, empty when it chose none. A connection whose origin chose anything but HTTP/1.x carries raw launches only and refuses a normal launch. Pass --protocol h2 to negotiate HTTP/2 up front (ALPN h2 alone over TLS with no HTTP/1.1 fallback, or prior-knowledge h2c preface and SETTINGS over plain TCP) for sequential normal HTTP/2 launches on shared streams 1, 3, 5.... If --name is omitted, the connection's UUID is used as its name.\n\nWith --json the command writes the opened launch connection record from the control API.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		hasPort := cmd.Flags().Changed("port")
		if hasPort && (launchConnOpenPort < 1 || launchConnOpenPort > 65535) {
			return errors.New("launchpad connection open --port must be between 1 and 65535")
		}
		checkPort := 0
		if hasPort {
			checkPort = launchConnOpenPort
		}
		normalizedOpts, err := (domain.LaunchConnectionOptions{
			Target: domain.LaunchTarget{
				Host: launchConnOpenHost,
				Port: checkPort,
				TLS:  launchConnOpenTLS,
				SNI:  launchConnOpenSNI,
				ALPN: alpnFlag(cmd, launchConnOpenALPN),
			},
			Name:     launchConnOpenName,
			Protocol: domain.LaunchConnectionProtocol(launchConnOpenProtocol),
		}).Normalize()
		if err != nil {
			return fmt.Errorf("validating launch connection options: %w", err)
		}
		normalized := normalizedOpts.Target
		req := launchConnectionOpenRequest{
			Host:     normalized.Host,
			TLS:      normalized.TLS,
			SNI:      normalized.SNI,
			ALPN:     normalized.ALPN,
			Protocol: string(normalizedOpts.Protocol),
			Name:     normalizedOpts.Name,
		}
		if hasPort {
			port := normalized.Port
			req.Port = &port
		}
		return runLaunchConnectionCommand(cmd, http.MethodPost, "/launch/connection", "opening launch connection", "open", &req)
	},
}

var launchpadConnectionListCmd = &cobra.Command{
	Use:   "list",
	Short: "List open launch connections oldest-first",
	Long:  "List all currently open launch connections for the open project, oldest first.\n\nWith --json the command writes the control API body: {\"items\":[...]}.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runLaunchConnectionCommand(cmd, http.MethodGet, "/launch/connection", "listing launch connections", "list", nil)
	},
}

var launchpadConnectionGetCmd = &cobra.Command{
	Use:   "get CONNECTION_UUID",
	Short: "Get an open or recently closed launch connection",
	Long:  "Get one launch connection by its UUID. Returns open connections as well as recently closed connections (with state closed, reason, and closed_at). An unknown id exits non-zero with not_found.\n\nWith --json the command writes the launch connection record from the control API.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/launch/connection/", args[0], "")
		if err != nil {
			return err
		}
		return runLaunchConnectionCommand(cmd, http.MethodGet, path, "getting launch connection", "get", nil)
	},
}

var launchpadConnectionCloseCmd = &cobra.Command{
	Use:   "close CONNECTION_UUID",
	Short: "Close an open launch connection",
	Long:  "Close an open launch connection with reason user. Exits non-zero with connection_closed if the connection is already closed, or not_found if unknown.\n\nWith --json the command writes the closed launch connection record from the control API.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/launch/connection/", args[0], "/close")
		if err != nil {
			return err
		}
		return runLaunchConnectionCommand(cmd, http.MethodPost, path, "closing launch connection", "close", nil)
	},
}

// alpnFlag is the launch target ALPN list --alpn gives: nil when the flag is
// absent, and empty but not nil for --alpn "", which sends no ALPN extension.
func alpnFlag(cmd *cobra.Command, protocols []string) []string {
	if !cmd.Flags().Changed("alpn") {
		return nil
	}
	return append([]string{}, protocols...)
}

func runLaunchConnectionCommand(cmd *cobra.Command, method, path, operation, action string, body any) error {
	ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	var requestBody io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encoding launch connection request: %w", err)
		}
		requestBody = bytes.NewReader(encoded)
	}
	called, err := callInstance(ctx, method, path, "application/json", requestBody)
	if err != nil {
		return err
	}
	if called.StatusCode != http.StatusOK {
		if action == "close" {
			return launchConnectionCloseError(operation, called)
		}
		return rejectLaunchConnectionStatus(operation, called, jsonOutput)
	}
	if jsonOutput {
		_, err = cmd.OutOrStdout().Write(called.Body)
		return err
	}
	switch action {
	case "open":
		return writeLaunchConnectionChanged(cmd, called.Body, "opened")
	case "close":
		return writeLaunchConnectionChanged(cmd, called.Body, "closed")
	case "list":
		return writeLaunchConnectionListHuman(called.Body, cmd.OutOrStdout())
	case "get":
		return writeLaunchConnectionGetHuman(called.Body, cmd.OutOrStdout())
	default:
		return fmt.Errorf("unsupported launch connection action %q", action)
	}
}

// rejectLaunchConnectionStatus surfaces structured control API refusals
// (including 502 upstream_error with cause messages) in human mode as well as
// JSON mode.
func rejectLaunchConnectionStatus(operation string, response instanceResponse, asJSON bool) error {
	if code, _ := controlRefusal(response); code != "" {
		return controlAPIError(operation, response.Status, response.Body)
	}
	return rejectLaunchpadStatus(operation, response, asJSON)
}

func launchConnectionCloseError(operation string, response instanceResponse) error {
	var closed launchConnectionRecord
	if json.Unmarshal(response.Body, &closed) == nil && closed.Error == "connection_closed" {
		if closed.ID != "" && closed.Reason != "" {
			return fmt.Errorf("%s: connection_closed: connection %s is closed (%s)", operation, closed.ID, closed.Reason)
		}
		if closed.ID != "" {
			return fmt.Errorf("%s: connection_closed: connection %s is closed", operation, closed.ID)
		}
		return fmt.Errorf("%s: connection_closed", operation)
	}
	return rejectLaunchConnectionStatus(operation, response, jsonOutput)
}

func writeLaunchConnectionChanged(cmd *cobra.Command, body []byte, done string) error {
	var record launchConnectionRecord
	if err := json.Unmarshal(body, &record); err != nil || record.ID == "" {
		return errors.New("decoding launch connection response")
	}
	_, err := fmt.Fprintf(cmd.ErrOrStderr(), "launch connection %s %s\n", record.ID, done)
	return err
}

func writeLaunchConnectionListHuman(body []byte, stdout io.Writer) error {
	var response struct {
		Items []launchConnectionRecord `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding launch connection list: %w", err)
	}
	table := newListTable(stdout, "ID", "NAME", "HOST", "PORT", "TLS", "SNI", "PROTOCOL", "STATE")
	for _, item := range response.Items {
		sni := item.SNI
		if sni == "" {
			sni = "-"
		}
		protocol := item.Protocol
		if protocol == "" {
			protocol = "-"
		}
		table.row(item.ID, truncateDisplay(item.Name, trafficPathDisplayLimit), item.Host, strconv.Itoa(item.Port), strconv.FormatBool(item.TLS), sni, protocol, item.State)
	}
	return table.flush()
}

func writeLaunchConnectionGetHuman(body []byte, stdout io.Writer) error {
	var record launchConnectionRecord
	if err := json.Unmarshal(body, &record); err != nil || record.ID == "" {
		return errors.New("decoding launch connection response")
	}
	if _, err := fmt.Fprintf(stdout, "id: %s\nname: %s\nhost: %s\nport: %d\ntls: %t\n", record.ID, record.Name, record.Host, record.Port, record.TLS); err != nil {
		return err
	}
	if record.SNI != "" {
		if _, err := fmt.Fprintf(stdout, "sni: %s\n", record.SNI); err != nil {
			return err
		}
	}
	if record.NegotiatedALPN != nil {
		negotiated := *record.NegotiatedALPN
		if negotiated == "" {
			negotiated = "-"
		}
		offered := strings.Join(record.ALPN, ",")
		if offered == "" {
			offered = "-"
		}
		if _, err := fmt.Fprintf(stdout, "alpn: %s\nnegotiated_alpn: %s\n", offered, negotiated); err != nil {
			return err
		}
	}
	if record.Protocol != "" {
		if _, err := fmt.Fprintf(stdout, "protocol: %s\n", record.Protocol); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(stdout, "state: %s\n", record.State); err != nil {
		return err
	}
	if record.Reason != "" {
		if _, err := fmt.Fprintf(stdout, "reason: %s\n", record.Reason); err != nil {
			return err
		}
	}
	if _, err := fmt.Fprintf(stdout, "opened_at: %s\n", record.OpenedAt); err != nil {
		return err
	}
	if record.ClosedAt != "" {
		if _, err := fmt.Fprintf(stdout, "closed_at: %s\n", record.ClosedAt); err != nil {
			return err
		}
	}
	return nil
}
