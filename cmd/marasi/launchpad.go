package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"slices"
	"strconv"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/domain"
)

var launchpadCreateName string
var launchpadCreateDescription string
var launchpadUpdateName string
var launchpadUpdateDescription string
var launchpadLinkRequest string
var launchpadLaunchScheme string
var launchpadLaunchRawFile string
var launchpadLaunchDetach bool
var launchpadLaunchFraming string
var launchpadLaunchHost string
var launchpadLaunchPort int
var launchpadLaunchTLS bool
var launchpadLaunchSNI string
var launchpadLaunchALPN []string
var launchpadLaunchRaw bool
var launchpadLaunchConnection string
var launchpadLaunchReadTimeout time.Duration
var launchpadGetQuery string
var launchpadGetExclude []string
var launchpadGetOrderBy string
var launchpadRenameName string
var launchpadMoveBefore string
var launchpadMoveTarget string
var launchpadSearchQuery string

type launchpadTargetRequest struct {
	Host string   `json:"host"`
	Port *int     `json:"port,omitempty"`
	TLS  bool     `json:"tls"`
	SNI  string   `json:"sni,omitempty"`
	ALPN []string `json:"alpn,omitzero"`
}

type launchpadRequest struct {
	Name          *string                 `json:"name,omitempty"`
	Description   *string                 `json:"description,omitempty"`
	RequestID     *string                 `json:"request_id,omitempty"`
	Raw           *string                 `json:"raw,omitempty"`
	Mode          *string                 `json:"mode,omitempty"`
	Scheme        *string                 `json:"scheme,omitempty"`
	Framing       *string                 `json:"framing,omitempty"`
	Target        *launchpadTargetRequest `json:"target,omitempty"`
	ConnectionID  *string                 `json:"connection_id,omitempty"`
	ReadTimeoutMS *int                    `json:"read_timeout_ms,omitempty"`

	RequestIDs        []string `json:"request_ids,omitempty"`
	TargetLaunchpadID *string  `json:"target_launchpad_id,omitempty"`
	BeforeRequestID   *string  `json:"before_request_id,omitempty"`
}

func init() {
	launchpadCreateCmd.Flags().StringVar(&launchpadCreateName, "name", "", "Launchpad name")
	launchpadCreateCmd.Flags().StringVar(&launchpadCreateDescription, "description", "", "Launchpad description")
	launchpadCreateCmd.MarkFlagRequired("name")
	launchpadGetCmd.Flags().StringVarP(&launchpadGetQuery, "query", "q", "", "AIP-160 traffic query that narrows the entries; see marasi traffic list --help")
	launchpadGetCmd.Flags().StringArrayVar(&launchpadGetExclude, "exclude", nil, "Content type to hide, exact or major/*; repeat for more")
	launchpadGetCmd.Flags().StringVar(&launchpadGetOrderBy, "order-by", "", "Sort the entries: one field, then optional desc, as in marasi traffic list --help; default entry order")
	launchpadSearchCmd.Flags().StringVarP(&launchpadSearchQuery, "query", "q", "", "AIP-160 traffic query to run over every launchpad's entries; see marasi traffic list --help")
	launchpadUpdateCmd.Flags().StringVar(&launchpadUpdateName, "name", "", "Launchpad name")
	launchpadUpdateCmd.Flags().StringVar(&launchpadUpdateDescription, "description", "", "Launchpad description")
	launchpadLinkCmd.Flags().StringVar(&launchpadLinkRequest, "request", "", "UUID of the request/response pair")
	launchpadLinkCmd.MarkFlagRequired("request")
	launchpadLaunchCmd.Flags().StringVar(&launchpadLaunchScheme, "scheme", "", "Request scheme: http or https. Required unless --host or --connection is set; must agree with --tls when --host is set")
	launchpadLaunchCmd.Flags().StringVar(&launchpadLaunchRawFile, "raw-file", "", "Read the raw HTTP request from a file. If omitted, read it from stdin")
	launchpadLaunchCmd.Flags().BoolVar(&launchpadLaunchDetach, "detach", false, "Print the launch id and pending status, and return without waiting for the launch to finish")
	launchpadLaunchCmd.Flags().StringVar(&launchpadLaunchFraming, "framing", "", "The raw request's body is a message-form body to encode for this framing: grpc, grpc-web or connect. Empty sends the raw bytes as given")
	launchpadLaunchCmd.Flags().StringVar(&launchpadLaunchHost, "host", "", "Explicit launch target host (separates where Marasi connects from the request's Host or :authority header)")
	launchpadLaunchCmd.Flags().IntVar(&launchpadLaunchPort, "port", 0, "Explicit launch target port (1-65535; defaults to 443 with --tls and 80 without). Requires --host")
	launchpadLaunchCmd.Flags().BoolVar(&launchpadLaunchTLS, "tls", false, "Connect to --host over TLS. Requires --host")
	launchpadLaunchCmd.Flags().StringVar(&launchpadLaunchSNI, "sni", "", "Explicit TLS SNI override for --host. Requires --host and --tls")
	launchpadLaunchCmd.Flags().StringSliceVar(&launchpadLaunchALPN, "alpn", nil, "Protocols the TLS handshake offers the origin by ALPN, in order, such as h2; repeat it or separate them with commas (default http/1.1). An empty value sends no ALPN extension. Requires --raw, --host and --tls")
	launchpadLaunchCmd.Flags().BoolVar(&launchpadLaunchRaw, "raw", false, "Send exact unparsed bytes directly to --host or --connection without HTTP parsing, framing validation, Content-Length recalculation, extensions, or Checkpoint")
	launchpadLaunchCmd.Flags().StringVar(&launchpadLaunchConnection, "connection", "", "UUID of an open global launch connection to reuse (from marasi launchpad connection open). Cannot be combined with --host, --port, --tls, --sni, --alpn, or --scheme")
	launchpadLaunchCmd.Flags().DurationVar(&launchpadLaunchReadTimeout, "read-timeout", 0, "Bound response reading for --raw launches (Go duration, e.g. 500ms, 2s, or 0s for write-only). Requires --raw")
	launchpadRenameCmd.Flags().StringVar(&launchpadRenameName, "name", "", "Entry name; an empty value clears it")
	launchpadRenameCmd.MarkFlagRequired("name")
	launchpadMoveCmd.Flags().StringVar(&launchpadMoveBefore, "before", "", "UUID of the entry to place the moved entries before. If omitted, they go after the last entry")
	launchpadMoveCmd.Flags().StringVar(&launchpadMoveTarget, "target", "", "UUID of the launchpad to move the entries to. If omitted, the entries stay in their launchpad")
	launchpadCmd.AddCommand(launchpadCreateCmd, launchpadListCmd, launchpadGetCmd, launchpadSearchCmd, launchpadUpdateCmd, launchpadDeleteCmd, launchpadLinkCmd, launchpadUnlinkCmd, launchpadRenameCmd, launchpadMoveCmd, launchpadLaunchCmd, launchpadPendingCmd, launchpadStatusCmd, launchpadCancelCmd, launchpadConnectionCmd)
	rootCmd.AddCommand(launchpadCmd)
}

var launchpadCmd = &cobra.Command{
	Use:   "launchpad",
	Short: "Create launchpads and launch raw HTTP requests",
}

var launchpadCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create an empty launchpad",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if launchpadCreateName == "" {
			return errors.New("launchpad create requires a non-empty --name")
		}
		request := launchpadRequest{Name: &launchpadCreateName}
		if cmd.Flags().Changed("description") {
			request.Description = &launchpadCreateDescription
		}
		return runLaunchpadCommand(cmd, http.MethodPost, "/launchpad", "creating launchpad", "create", request)
	},
}

var launchpadListCmd = &cobra.Command{
	Use:   "list",
	Short: "List launchpads oldest-first",
	Long:  "List launchpads oldest-first. Each row shows the launchpad id, name, description, primary host (with (+N) when entries span multiple hosts, or — when empty), entry count, and the status code of the newest entry. The status shows - when the launchpad has no entries or its newest entry has no response, because it is still in flight or ended without one.\n\nWith --json the command writes the control API body: {\"items\":[...]}, where each item has entry_count, last_status_code (null when there is no status), and hosts (distinct lowercased non-empty hosts ordered by entry count descending, then newest entry).",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runLaunchpadCommand(cmd, http.MethodGet, "/launchpad", "listing launchpads", "list", nil)
	},
}

var launchpadGetCmd = &cobra.Command{
	Use:   "get UUID",
	Short: "Get one launchpad and its entries",
	Long: `Get one launchpad and its entries, in entry order. Every entry the
launchpad gains goes last.

--query (-q) takes the same AIP-160 query as marasi traffic list and keeps
only the entries that match it. See marasi traffic list --help for the fields.

With --json each entry also has a name, which belongs to the entry in this
launchpad and starts as the pair's path with its query. Set it with marasi
launchpad rename. It is empty when the entry has no name.`,
	Example: `  marasi launchpad get UUID -q 'response_body:"token" AND status_code >= 500'`,
	Args:    cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/launchpad/", args[0], "")
		if err != nil {
			return err
		}
		query := url.Values{}
		if launchpadGetQuery != "" {
			query.Set("q", launchpadGetQuery)
		}
		if len(launchpadGetExclude) > 0 {
			query["exclude"] = launchpadGetExclude
		}
		if launchpadGetOrderBy != "" {
			query.Set("order_by", launchpadGetOrderBy)
		}
		if len(query) > 0 {
			path += "?" + query.Encode()
		}
		return runLaunchpadCommand(cmd, http.MethodGet, path, "getting launchpad", "get", nil)
	},
}

var launchpadSearchCmd = &cobra.Command{
	Use:   "search",
	Short: "Find matching entries across every launchpad",
	Long: `Run one traffic query over the entries of every launchpad and print one
row per match: the launchpad id and the request id. Rows are grouped by
launchpad, oldest launchpad first, and follow each launchpad's entry order.
A pair linked to several launchpads appears under each one. Linked captured
traffic counts as well as launched pairs. Launchpads without a match are left
out, and without --query every entry matches.

--query (-q) takes the same AIP-160 query as marasi traffic list. An invalid
query exits non-zero with invalid_query and its position in the text you typed.

With --json the command writes the control API body: an object that maps each
matching launchpad id to its request ids, or {} when nothing matches.`,
	Example: `  marasi launchpad search -q 'response_body:"token" AND status_code >= 500'`,
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		path := "/launchpad/search"
		if launchpadSearchQuery != "" {
			path += "?" + url.Values{"q": {launchpadSearchQuery}}.Encode()
		}
		return runLaunchpadCommand(cmd, http.MethodGet, path, "searching launchpads", "search", nil)
	},
}

var launchpadUpdateCmd = &cobra.Command{
	Use:   "update UUID",
	Short: "Update a launchpad",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		var request launchpadRequest
		if cmd.Flags().Changed("name") {
			if launchpadUpdateName == "" {
				return errors.New("launchpad update requires a non-empty --name")
			}
			request.Name = &launchpadUpdateName
		}
		if cmd.Flags().Changed("description") {
			request.Description = &launchpadUpdateDescription
		}
		if request.Name == nil && request.Description == nil {
			return errors.New("launchpad update requires --name or --description")
		}
		path, err := serviceIDPath("/launchpad/", args[0], "")
		if err != nil {
			return err
		}
		return runLaunchpadCommand(cmd, http.MethodPost, path, "updating launchpad", "update", request)
	},
}

var launchpadDeleteCmd = &cobra.Command{
	Use:   "delete UUID",
	Short: "Delete a launchpad",
	Long:  "Delete a launchpad. Its entries stay in the traffic list, and a launched pair keeps its metadata.launchpad_id. The delete is refused while a launch from the launchpad is pending (launch_pending).\n\nWith --json the command writes the control API body: {\"id\"}.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/launchpad/", args[0], "")
		if err != nil {
			return err
		}
		return runLaunchpadCommand(cmd, http.MethodDelete, path, "deleting launchpad", "delete", nil)
	},
}

var launchpadLinkCmd = &cobra.Command{
	Use:   "link UUID",
	Short: "Link a traffic pair to a launchpad",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/launchpad/", args[0], "/link")
		if err != nil {
			return err
		}
		return runLaunchpadCommand(cmd, http.MethodPost, path, "linking launchpad request", "link", launchpadRequest{RequestID: &launchpadLinkRequest})
	},
}

var launchpadUnlinkCmd = &cobra.Command{
	Use:   "unlink UUID REQUEST_UUID",
	Short: "Unlink a traffic pair from a launchpad",
	Long:  "Unlink a traffic pair from a launchpad. The pair stays in the traffic list.",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/launchpad/", args[0], "/link/")
		if err != nil {
			return err
		}
		requestID, err := parseServiceID(args[1])
		if err != nil {
			return err
		}
		return runLaunchpadCommand(cmd, http.MethodDelete, path+requestID, "unlinking launchpad request", "unlink", nil)
	},
}

var launchpadRenameCmd = &cobra.Command{
	Use:   "rename UUID REQUEST_UUID",
	Short: "Rename a launchpad entry",
	Long: `Set the name of one entry of a launchpad. The name belongs to the entry in
this launchpad, so the same pair keeps its name in any other launchpad. It is
stored exactly as given. --name "" clears it, and clients then show the pair's
path. To rename the launchpad itself, use marasi launchpad update.

With --json the command writes the control API body:
{"launchpad_id","request_id","name"}.`,
	Example: `  marasi launchpad rename UUID REQUEST_UUID --name "Login as admin"`,
	Args:    cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/launchpad/", args[0], "/link/")
		if err != nil {
			return err
		}
		requestID, err := parseServiceID(args[1])
		if err != nil {
			return err
		}
		return runLaunchpadCommand(cmd, http.MethodPost, path+requestID, "renaming launchpad entry", "rename", launchpadRequest{Name: &launchpadRenameName})
	},
}

var launchpadMoveCmd = &cobra.Command{
	Use:   "move UUID REQUEST_UUID...",
	Short: "Move launchpad entries to a new place",
	Long:  "Move entries of a launchpad to a new place in its entry order, or to another launchpad with --target. The moved entries go before the --before entry of the target, or after its last entry without it. They keep their entry order relative to each other, whatever the order of the arguments, and a repeated id counts once. Only the moved entries change place. Moved to another launchpad, the entries leave this one; a move never copies.\n\nThe move is refused as a whole, and changes nothing, if a pair is not an entry of the launchpad, if the --before entry is not an entry of the target or is itself moved (invalid_placement), if the target launchpad already holds a pair (already_linked), or if a pair moving to another launchpad is a pending launch (launch_pending).\n\nWith --json the command writes the control API body: {\"source_launchpad_id\",\"target_launchpad_id\",\"request_ids\"}, with the moved pairs in their new entry order.",
	Args:  cobra.MinimumNArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		source, err := parseServiceID(args[0])
		if err != nil {
			return err
		}
		path := "/launchpad/" + source + "/move"
		request := launchpadRequest{RequestIDs: make([]string, 0, len(args)-1)}
		for _, raw := range args[1:] {
			id, err := parseServiceID(raw)
			if err != nil {
				return err
			}
			request.RequestIDs = append(request.RequestIDs, id)
		}
		target := source
		if cmd.Flags().Changed("target") {
			if target, err = parseServiceID(launchpadMoveTarget); err != nil {
				return err
			}
		}
		request.TargetLaunchpadID = &target
		if cmd.Flags().Changed("before") {
			before, err := parseServiceID(launchpadMoveBefore)
			if err != nil {
				return err
			}
			request.BeforeRequestID = &before
		}
		return runLaunchpadCommand(cmd, http.MethodPost, path, "moving launchpad entries", "move", request)
	},
}

var launchpadLaunchCmd = &cobra.Command{
	Use:   "launch UUID",
	Short: "Launch a raw HTTP working copy and wait for its outcome",
	Long:  "Launch a request from a launchpad. Pass --raw-file or piped stdin. Set --scheme to http or https, pass an explicit launch target with --host [--port] [--tls] [--sni], or reuse an open launch connection with --connection CONNECTION_UUID. The launch id is the UUID of the traffic pair the launch creates.\n\nAn explicit launch target separates where Marasi connects from the Host or :authority header in the request. --port defaults to 443 with --tls and 80 without. When --host is given, --scheme is optional and must agree with --tls if set.\n\nWith --connection CONNECTION_UUID, the launch reuses an open global launch connection (opened with marasi launchpad connection open). --connection cannot be combined with --host, --port, --tls, --sni, --alpn, or --scheme, and fails closed with connection_busy, connection_closed, or not_found.\n\nWith --raw, Marasi sends your exact bytes directly to --host or --connection through the origin dialer without HTTP request parsing, framing validation, Content-Length recalculation, Lua extensions, Checkpoint holds, Marasi pages, or WebSocket hijacking. Loop checks, waypoints (dial address only), upstream proxies, and origin TLS recording still apply. Valid HTTP/1.x responses are decoded for storage; non-HTTP replies settle after a 2-second idle pause (or EOF). Pass --read-timeout (Go duration, including 0s for write-only) to bound response reading for a raw launch; --framing cannot be combined with --raw. With --tls, --alpn chooses the protocols the TLS handshake offers, for example --alpn h2 to send hand-written HTTP/2 frames: Marasi completes the handshake and adds no HTTP/2 framing of its own. The pair's metadata.negotiated_alpn is what the origin chose from the list, empty when it chose none; either way the bytes are sent. A 0-byte --raw launch on --connection reads the next buffered or delayed response without writing bytes.\n\nBy default the command waits until the launch ends and prints its final record: completed, cancelled, or failed with a reason. A failed launch exits non-zero. An interrupt (Ctrl-C or SIGTERM) while waiting cancels the launch and prints the cancelled record. If the launch finished before the cancel took effect, the command exits non-zero and reports the launch's final status.\n\nWith --detach the command prints the launch id and its pending status, and returns without waiting. Use launchpad cancel to cancel a detached launch.\n\nWith --framing grpc, grpc-web or connect, the body is a message-form body, as traffic request --form prints it: each message in its text form under a separator naming its form. The instance encodes each message, a named one against the schema for the request's path, and rebuilds every envelope and length before sending. A body that does not encode is refused with the message, line and column, and nothing is sent. Without --framing the raw bytes are sent as given.\n\nWith --json the command writes one JSON value: the final launch record, the start response with --detach, or an error.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		hasHost := cmd.Flags().Changed("host")
		hasPort := cmd.Flags().Changed("port")
		hasTLS := cmd.Flags().Changed("tls")
		hasSNI := cmd.Flags().Changed("sni")
		hasALPN := cmd.Flags().Changed("alpn")
		hasScheme := cmd.Flags().Changed("scheme")
		hasConnection := cmd.Flags().Changed("connection")
		hasReadTimeout := cmd.Flags().Changed("read-timeout")

		var connectionID *string
		if hasConnection {
			parsed, err := parseServiceID(launchpadLaunchConnection)
			if err != nil {
				return fmt.Errorf("parsing --connection: %w", err)
			}
			if hasHost || hasPort || hasTLS || hasSNI || hasALPN || hasScheme {
				return errors.New("launchpad launch --connection cannot be combined with --host, --port, --tls, --sni, --alpn, or --scheme")
			}
			connectionID = &parsed
		}

		if launchpadLaunchRaw {
			if !hasHost && !hasConnection {
				return errors.New("launchpad launch --raw requires --host or --connection")
			}
			if launchpadLaunchFraming != "" {
				return errors.New("launchpad launch --raw cannot be combined with --framing")
			}
		} else if hasReadTimeout {
			return errors.New("launchpad launch --read-timeout requires --raw")
		} else if hasALPN {
			return errors.New("launchpad launch --alpn requires --raw")
		}

		var readTimeoutMS *int
		if hasReadTimeout {
			if launchpadLaunchReadTimeout < 0 {
				return errors.New("launchpad launch --read-timeout must be non-negative")
			}
			if launchpadLaunchReadTimeout > 0 && launchpadLaunchReadTimeout < time.Millisecond {
				return errors.New("launchpad launch --read-timeout must be 0 or at least 1ms")
			}
			ms := int(launchpadLaunchReadTimeout / time.Millisecond)
			readTimeoutMS = &ms
		}

		var target *launchpadTargetRequest
		if !hasConnection {
			if hasHost {
				if hasPort && (launchpadLaunchPort < 1 || launchpadLaunchPort > 65535) {
					return errors.New("launchpad launch --port must be between 1 and 65535")
				}
				checkPort := 0
				if hasPort {
					checkPort = launchpadLaunchPort
				}
				normalized, err := (domain.LaunchTarget{
					Host: launchpadLaunchHost,
					Port: checkPort,
					TLS:  launchpadLaunchTLS,
					SNI:  launchpadLaunchSNI,
					ALPN: alpnFlag(cmd, launchpadLaunchALPN),
				}).Normalize()
				if err != nil {
					return fmt.Errorf("validating launch target: %w", err)
				}
				if hasScheme {
					if launchpadLaunchScheme != "http" && launchpadLaunchScheme != "https" {
						return errors.New("launchpad launch requires --scheme http or https")
					}
					if (launchpadLaunchScheme == "https") != normalized.TLS {
						return errors.New("launchpad launch --scheme disagrees with --tls")
					}
				}
				target = &launchpadTargetRequest{
					Host: normalized.Host,
					TLS:  normalized.TLS,
					SNI:  normalized.SNI,
					ALPN: normalized.ALPN,
				}
				if hasPort {
					port := normalized.Port
					target.Port = &port
				}
			} else {
				if hasPort || hasTLS || hasSNI {
					return errors.New("launchpad launch --port, --tls, and --sni require --host")
				}
				if launchpadLaunchScheme != "http" && launchpadLaunchScheme != "https" {
					return errors.New("launchpad launch requires --scheme http or https (or --host or --connection)")
				}
			}
		}

		raw, given, err := readFileOrStdin(cmd, "raw-file", launchpadLaunchRawFile, "raw request")
		if err != nil {
			return err
		}
		if !given && !(launchpadLaunchRaw && hasConnection) {
			return errors.New("launchpad launch requires --raw-file or piped stdin")
		}
		encoded := base64.StdEncoding.EncodeToString(raw)
		path, err := serviceIDPath("/launchpad/", args[0], "/launch")
		if err != nil {
			return err
		}
		request := launchpadRequest{Raw: &encoded, Target: target, ConnectionID: connectionID, ReadTimeoutMS: readTimeoutMS}
		if launchpadLaunchRaw {
			mode := string(domain.LaunchModeRaw)
			request.Mode = &mode
		}
		if hasScheme {
			request.Scheme = &launchpadLaunchScheme
		}
		if launchpadLaunchFraming != "" {
			request.Framing = &launchpadLaunchFraming
		}
		return runLaunch(cmd, path, request)
	},
}

var launchpadPendingCmd = &cobra.Command{
	Use:   "pending",
	Short: "List pending launches",
	Long:  "List the launches that are still pending, including launches started by other clients. Each row shows the launch id, the launchpad id, and the status. A launch leaves the list when it is completed, cancelled, or failed. Use launchpad status to read a finished launch, and launchpad cancel to cancel a pending one.\n\nWith --json the command writes the control API body: {\"items\":[...]}.",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runLaunchpadCommand(cmd, http.MethodGet, "/launch", "listing pending launches", "pending", nil)
	},
}

var launchpadStatusCmd = &cobra.Command{
	Use:   "status LAUNCH_ID",
	Short: "Get one launch, pending or finished",
	Long:  "Get a launch by its launch id, including a launch started by another client. The command prints the launch id, the launchpad id, and the status: pending, completed, cancelled, or failed. A finished launch also shows its reason when it has one. The command exits zero for any launch it finds, including a failed launch. An unknown launch id exits non-zero with not_found.\n\nWith --json the command writes the launch record from the control API.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/launch/", args[0], "")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodGet, path, "reading launch", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		return writeLaunchStatusHuman(body, cmd.OutOrStdout())
	},
}

var launchpadCancelCmd = &cobra.Command{
	Use:   "cancel LAUNCH_ID",
	Short: "Cancel a pending launch",
	Long:  "Cancel a pending launch by its launch id, including a launch started by another client. The launch ends as cancelled and its traffic pair records launch.status cancelled. Use it for a launch started with launchpad launch --detach or by another client; interrupting a waiting launchpad launch cancels its own launch. If the launch already finished, the command exits non-zero and reports the launch's final status.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		launchPath, err := serviceIDPath("/launch/", args[0], "")
		if err != nil {
			return err
		}
		ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return cancelLaunch(ctx, cmd, launchPath)
	},
}

// launchCancelError reports a refused cancel. A launch_finished refusal names
// the launch's final status so the caller sees what actually happened.
func launchCancelError(operation string, response instanceResponse) error {
	var finished struct {
		Error    string `json:"error"`
		LaunchID string `json:"launch_id"`
		Status   string `json:"status"`
		Reason   string `json:"reason"`
	}
	if json.Unmarshal(response.Body, &finished) != nil || finished.Error != "launch_finished" || finished.Status == "" {
		return controlAPIError(operation, response.Status, response.Body)
	}
	if finished.Reason != "" {
		return fmt.Errorf("%s: launch_finished: launch %s is %s (%s)", operation, finished.LaunchID, finished.Status, finished.Reason)
	}
	return fmt.Errorf("%s: launch_finished: launch %s is %s", operation, finished.LaunchID, finished.Status)
}

// launchPollInterval is how often a waiting launch command reads its launch.
const launchPollInterval = 100 * time.Millisecond

type launchRecord struct {
	LaunchID string `json:"launch_id"`
	Status   string `json:"status"`
	Reason   string `json:"reason"`
}

// runLaunch starts a launch and, unless --detach is set, waits for its final
// record. An interrupt while waiting cancels the launch and reports the result.
func runLaunch(cmd *cobra.Command, path string, body launchpadRequest) error {
	const operation = "launching launchpad request"
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	encoded, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encoding launchpad request: %w", err)
	}
	called, err := callInstance(ctx, http.MethodPost, path, "application/json", bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	if err := rejectLaunchpadStatus(operation, called, jsonOutput); err != nil {
		return err
	}
	var started launchRecord
	if err := json.Unmarshal(called.Body, &started); err != nil || started.LaunchID == "" || started.Status == "" {
		return errors.New("decoding launchpad response")
	}
	if launchpadLaunchDetach && jsonOutput {
		_, err = cmd.OutOrStdout().Write(called.Body)
		return err
	}
	if !jsonOutput {
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "launch %s %s\n", started.LaunchID, started.Status); err != nil {
			return err
		}
	}
	if launchpadLaunchDetach {
		return nil
	}

	launchPath, err := serviceIDPath("/launch/", started.LaunchID, "")
	if err != nil {
		return err
	}
	final, err := waitForLaunch(ctx, started.LaunchID, launchPath)
	if err != nil && ctx.Err() != nil {
		// Restore default signal handling so a second interrupt ends the command.
		stop()
		return cancelLaunch(cmd.Context(), cmd, launchPath)
	}
	if err != nil {
		return err
	}
	return writeLaunchRecord(cmd, operation, final)
}

// waitForLaunch reads the launch at launchPath until it leaves pending.
// A failed read names the launch, so the caller knows which launch to look up.
func waitForLaunch(ctx context.Context, launchID, launchPath string) (instanceResponse, error) {
	operation := "reading launch " + launchID
	for {
		called, err := callInstance(ctx, http.MethodGet, launchPath, "", nil)
		if err != nil {
			return instanceResponse{}, err
		}
		if err := rejectInstanceStatus(operation, called, jsonOutput); err != nil {
			return instanceResponse{}, err
		}
		var record launchRecord
		if err := json.Unmarshal(called.Body, &record); err != nil || record.Status == "" {
			return instanceResponse{}, errors.New("decoding launch response")
		}
		if record.Status != "pending" {
			return called, nil
		}
		select {
		case <-ctx.Done():
			return instanceResponse{}, ctx.Err()
		case <-time.After(launchPollInterval):
		}
	}
}

// cancelLaunch cancels the launch at launchPath and prints the cancelled
// record. A launch that finished first is an error that names its final status.
func cancelLaunch(ctx context.Context, cmd *cobra.Command, launchPath string) error {
	const operation = "cancelling launch"
	called, err := callInstance(ctx, http.MethodPost, launchPath+"/cancel", "", nil)
	if err != nil {
		return err
	}
	if called.StatusCode != http.StatusOK {
		return launchCancelError(operation, called)
	}
	return writeLaunchRecord(cmd, operation, called)
}

// writeLaunchRecord prints a final launch record. A failed launch is an error
// that names its reason, so the command exits non-zero.
func writeLaunchRecord(cmd *cobra.Command, operation string, response instanceResponse) error {
	var record launchRecord
	if err := json.Unmarshal(response.Body, &record); err != nil || record.LaunchID == "" || record.Status == "" {
		return errors.New("decoding launch response")
	}
	if record.Status == "failed" {
		if record.Reason != "" {
			return fmt.Errorf("%s: launch %s failed (%s)", operation, record.LaunchID, record.Reason)
		}
		return fmt.Errorf("%s: launch %s failed", operation, record.LaunchID)
	}
	if jsonOutput {
		_, err := cmd.OutOrStdout().Write(response.Body)
		return err
	}
	_, err := fmt.Fprintf(cmd.ErrOrStderr(), "launch %s %s\n", record.LaunchID, record.Status)
	return err
}

func runLaunchpadCommand(cmd *cobra.Command, method, path, operation, action string, body any) error {
	response, err := runEntityRequest(cmd, method, path, operation, "launchpad request", body, rejectLaunchpadStatus)
	if err != nil {
		return err
	}
	if jsonOutput {
		return writeJSONBody(cmd, response)
	}
	switch action {
	case "list":
		return writeLaunchpadListHuman(response, cmd.OutOrStdout())
	case "get":
		return writeLaunchpadGetHuman(response, cmd.OutOrStdout())
	case "search":
		return writeLaunchpadSearchHuman(response, cmd.OutOrStdout())
	case "pending":
		return writeLaunchListHuman(response, cmd.OutOrStdout())
	case "create":
		return writeLaunchpadChanged(cmd, response, "created")
	case "update":
		return writeLaunchpadChanged(cmd, response, "updated")
	case "delete":
		return writeLaunchpadChanged(cmd, response, "deleted")
	case "link":
		return writeLaunchpadLinkChanged(cmd, response, "linked to")
	case "unlink":
		return writeLaunchpadLinkChanged(cmd, response, "unlinked from")
	case "rename":
		return writeLaunchpadLinkChanged(cmd, response, "renamed in")
	case "move":
		return writeLaunchpadEntriesMoved(cmd, response)
	default:
		return fmt.Errorf("unsupported launchpad action %q", action)
	}
}

// writeLaunchpadChanged reports a created, updated or deleted launchpad on stderr.
// done is the past tense of the action, such as "created".
func writeLaunchpadChanged(cmd *cobra.Command, response []byte, done string) error {
	var result struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(response, &result); err != nil || result.ID == "" {
		return errors.New("decoding launchpad response")
	}
	_, err := fmt.Fprintf(cmd.ErrOrStderr(), "launchpad %s %s successfully\n", result.ID, done)
	return err
}

// writeLaunchpadLinkChanged reports a linked, unlinked or renamed request on stderr.
// done is the past tense with its preposition, such as "linked to".
func writeLaunchpadLinkChanged(cmd *cobra.Command, response []byte, done string) error {
	var result struct {
		LaunchpadID string `json:"launchpad_id"`
		RequestID   string `json:"request_id"`
	}
	if err := json.Unmarshal(response, &result); err != nil || result.LaunchpadID == "" || result.RequestID == "" {
		return errors.New("decoding launchpad response")
	}
	_, err := fmt.Fprintf(cmd.ErrOrStderr(), "request %s %s launchpad %s successfully\n", result.RequestID, done, result.LaunchpadID)
	return err
}

// writeLaunchpadEntriesMoved reports moved entries on stderr.
func writeLaunchpadEntriesMoved(cmd *cobra.Command, response []byte) error {
	var result struct {
		TargetLaunchpadID string   `json:"target_launchpad_id"`
		RequestIDs        []string `json:"request_ids"`
	}
	if err := json.Unmarshal(response, &result); err != nil || result.TargetLaunchpadID == "" {
		return errors.New("decoding launchpad response")
	}
	entries := "entries"
	if len(result.RequestIDs) == 1 {
		entries = "entry"
	}
	_, err := fmt.Fprintf(cmd.ErrOrStderr(), "%d %s moved to launchpad %s successfully\n", len(result.RequestIDs), entries, result.TargetLaunchpadID)
	return err
}

func writeLaunchpadListHuman(body []byte, stdout io.Writer) error {
	var response struct {
		Items []struct {
			ID             string   `json:"id"`
			Name           string   `json:"name"`
			Description    string   `json:"description"`
			EntryCount     int      `json:"entry_count"`
			LastStatusCode *int     `json:"last_status_code"`
			Hosts          []string `json:"hosts"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding launchpad list: %w", err)
	}
	table := newListTable(stdout, "ID", "NAME", "DESCRIPTION", "HOST", "ENTRIES", "LAST STATUS")
	for _, item := range response.Items {
		// "-" marks a launchpad with no entries or a newest entry still in flight.
		lastStatus := "-"
		if item.LastStatusCode != nil {
			lastStatus = strconv.Itoa(*item.LastStatusCode)
		}
		table.row(item.ID, truncateDisplay(item.Name, trafficPathDisplayLimit), truncateDisplay(item.Description, trafficPathDisplayLimit), launchpadHostSummary(item.Hosts), item.EntryCount, lastStatus)
	}
	return table.flush()
}

func launchpadHostSummary(hosts []string) string {
	if len(hosts) == 0 {
		return "—"
	}
	if len(hosts) == 1 {
		return hosts[0]
	}
	return fmt.Sprintf("%s (+%d)", hosts[0], len(hosts)-1)
}

// writeLaunchpadSearchHuman prints one row per match. Launchpad ids are
// UUIDv7, so sorting them lists launchpads oldest first.
func writeLaunchpadSearchHuman(body []byte, stdout io.Writer) error {
	var matches map[string][]string
	if err := json.Unmarshal(body, &matches); err != nil {
		return fmt.Errorf("decoding launchpad search: %w", err)
	}
	table := newListTable(stdout, "LAUNCHPAD ID", "REQUEST ID")
	for _, launchpadID := range slices.Sorted(maps.Keys(matches)) {
		for _, requestID := range matches[launchpadID] {
			table.row(launchpadID, requestID)
		}
	}
	return table.flush()
}

func writeLaunchListHuman(body []byte, stdout io.Writer) error {
	var response struct {
		Items []struct {
			LaunchID    string `json:"launch_id"`
			LaunchpadID string `json:"launchpad_id"`
			Status      string `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding launch list: %w", err)
	}
	table := newListTable(stdout, "LAUNCH ID", "LAUNCHPAD ID", "STATUS")
	for _, item := range response.Items {
		table.row(item.LaunchID, item.LaunchpadID, item.Status)
	}
	return table.flush()
}

func writeLaunchStatusHuman(body []byte, stdout io.Writer) error {
	var record struct {
		LaunchID    string `json:"launch_id"`
		LaunchpadID string `json:"launchpad_id"`
		Status      string `json:"status"`
		Reason      string `json:"reason"`
	}
	if err := json.Unmarshal(body, &record); err != nil || record.LaunchID == "" || record.Status == "" {
		return errors.New("decoding launch response")
	}
	if _, err := fmt.Fprintf(stdout, "launch_id: %s\nlaunchpad_id: %s\nstatus: %s\n", record.LaunchID, record.LaunchpadID, record.Status); err != nil {
		return err
	}
	if record.Reason != "" {
		_, err := fmt.Fprintf(stdout, "reason: %s\n", record.Reason)
		return err
	}
	return nil
}

func writeLaunchpadGetHuman(body []byte, stdout io.Writer) error {
	var response struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding launchpad: %w", err)
	}
	_, err := fmt.Fprintf(stdout, "id: %s\nname: %s\ndescription: %s\n", response.ID, response.Name, response.Description)
	if err != nil {
		return err
	}
	return writeTrafficListHuman(body, stdout, io.Discard)
}
