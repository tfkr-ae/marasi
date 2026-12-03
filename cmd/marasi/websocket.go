package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

func init() {
	websocketListCmd.Flags().StringVar(&websocketListLimit, "limit", "200", "Maximum number of items to return, from 1 to 500")
	websocketListCmd.Flags().StringVar(&websocketListCursor, "cursor", "", "UUID of the last item, used to fetch the next older page")
	websocketMessagesCmd.Flags().StringVar(&websocketMessagesLimit, "limit", "200", "Maximum number of items to return, from 1 to 500")
	websocketMessagesCmd.Flags().StringVar(&websocketMessagesCursor, "cursor", "", "UUID of the last item, used to fetch the next older page")
	websocketMessagesCmd.Flags().StringVarP(&websocketMessagesQuery, "query", "q", "", "AIP-160 query to narrow the connection's messages")
	websocketInjectCmd.Flags().StringVar(&websocketInjectDirection, "direction", "", "Frame direction: client or server. Required")
	websocketInjectCmd.Flags().IntVar(&websocketInjectOpcode, "opcode", 0, "WebSocket opcode from 0 to 15. Required")
	websocketInjectCmd.Flags().StringVar(&websocketInjectFile, "file", "", "Read frame bytes from a file. If omitted, use piped stdin or an empty payload")
	websocketInjectCmd.Flags().StringVar(&websocketInjectCompress, "compress", "auto", "With permessage-deflate: auto compresses text and binary messages for the receiver, never sends them uncompressed")
	websocketCloseCmd.Flags().IntVar(&websocketCloseCode, "code", 0, "WebSocket close status code. Omit to leave it unset")
	websocketCloseCmd.Flags().StringVar(&websocketCloseReason, "reason", "", "Close reason text")
	websocketCmd.AddCommand(websocketListCmd, websocketGetCmd, websocketMessagesCmd, websocketInjectCmd, websocketCloseCmd)
	rootCmd.AddCommand(websocketCmd)
	trafficCmd.AddCommand(trafficWebSocketCmd)
}

var websocketCmd = &cobra.Command{
	Use:   "websocket",
	Short: "Inspect, inject, and close WebSocket connections",
}

var websocketListLimit string
var websocketListCursor string
var websocketMessagesLimit string
var websocketMessagesCursor string
var websocketMessagesQuery string
var websocketInjectDirection string
var websocketInjectOpcode int
var websocketInjectFile string
var websocketInjectCompress string
var websocketCloseCode int
var websocketCloseReason string

var websocketCloseCmd = &cobra.Command{
	Use:   "close CONNECTION_ID",
	Short: "Close a live WebSocket connection",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		request := make(map[string]any)
		if cmd.Flags().Changed("code") {
			request["code"] = websocketCloseCode
		}
		if cmd.Flags().Changed("reason") {
			request["reason"] = websocketCloseReason
		}
		payload, err := json.Marshal(request)
		if err != nil {
			return fmt.Errorf("encoding websocket close: %w", err)
		}
		path, err := serviceIDPath("/websocket/", args[0], "/close")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodPost, path, "closing websocket connection", payload)
		if err != nil {
			return err
		}
		if jsonOutput {
			_, err = cmd.OutOrStdout().Write(body)
			return err
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "websocket %s closed\n", args[0])
		return err
	},
}

var websocketInjectCmd = &cobra.Command{
	Use:   "inject CONNECTION_ID",
	Short: "Inject a frame into a live WebSocket connection",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if !cmd.Flags().Changed("direction") || websocketInjectDirection != "client" && websocketInjectDirection != "server" {
			return errors.New("websocket inject --direction must be client or server")
		}
		if !cmd.Flags().Changed("opcode") || websocketInjectOpcode < 0 || websocketInjectOpcode > 15 {
			return errors.New("websocket inject --opcode must be an integer from 0 to 15")
		}
		if websocketInjectCompress != "auto" && websocketInjectCompress != "never" {
			return errors.New("websocket inject --compress must be auto or never")
		}
		var compress string
		if cmd.Flags().Changed("compress") {
			compress = websocketInjectCompress
		}
		raw, err := readInjectedBytes(cmd, websocketInjectFile, "websocket")
		if err != nil {
			return err
		}
		payload, err := json.Marshal(struct {
			Direction string `json:"direction"`
			Opcode    int    `json:"opcode"`
			Payload   string `json:"payload"`
			Compress  string `json:"compress,omitempty"`
		}{websocketInjectDirection, websocketInjectOpcode, base64.StdEncoding.EncodeToString(raw), compress})
		if err != nil {
			return fmt.Errorf("encoding websocket injection: %w", err)
		}
		path, err := serviceIDPath("/websocket/", args[0], "/inject")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodPost, path, "injecting websocket message", payload)
		if err != nil {
			return err
		}
		if jsonOutput {
			_, err = cmd.OutOrStdout().Write(body)
			return err
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "websocket %s injected\n", args[0])
		return err
	},
}

var websocketListCmd = &cobra.Command{
	Use:   "list",
	Short: "List saved WebSocket connections",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		limit, err := parsePageLimit(websocketListLimit)
		if err != nil {
			return err
		}
		query := url.Values{"limit": {limit}}
		if err := setCursorQuery(query, websocketListCursor); err != nil {
			return err
		}
		called, err := callInstance(ctx, http.MethodGet, "/websocket?"+query.Encode(), "", nil)
		if err != nil {
			return err
		}
		body := called.Body
		if called.StatusCode != http.StatusOK {
			return controlAPIError("listing websocket connections", called.Status, body)
		}
		if jsonOutput {
			_, err = cmd.OutOrStdout().Write(body)
			return err
		}
		var page struct {
			Items []struct {
				ID        string `json:"id"`
				RequestID string `json:"request_id"`
				State     string `json:"state"`
				Transport string `json:"transport"`
				Host      string `json:"host"`
				Path      string `json:"path"`
			} `json:"items"`
			NextCursor *string `json:"next_cursor"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return fmt.Errorf("decoding websocket list: %w", err)
		}
		table := newListTable(cmd.OutOrStdout(), "ID", "REQUEST ID", "STATE", "TRANSPORT", "HOST", "PATH")
		for _, item := range page.Items {
			path := item.Path
			pathRunes := []rune(path)
			if len(pathRunes) > trafficPathDisplayLimit {
				path = string(pathRunes[:trafficPathDisplayLimit-3]) + "..."
			}
			table.row(item.ID, item.RequestID, item.State, item.Transport, item.Host, path)
		}
		if err := table.flush(); err != nil {
			return err
		}
		if page.NextCursor != nil {
			_, err = fmt.Fprintf(cmd.ErrOrStderr(), "next_cursor=%s\n", *page.NextCursor)
		}
		return err
	},
}

var websocketGetCmd = &cobra.Command{
	Use:   "get CONNECTION_ID",
	Short: "Get one WebSocket connection",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/websocket/", args[0], "")
		if err != nil {
			return err
		}
		return getWebSocketConnection(cmd, path, "getting websocket connection")
	},
}

var websocketMessagesCmd = &cobra.Command{
	Use:   "messages CONNECTION_ID",
	Short: "List stored WebSocket messages",
	Long: `List stored WebSocket messages for one connection, newest page first
(printed oldest first within each page).

-q/--query narrows the connection's messages with an AIP-160 query over:
  bare text       search payload and metadata (at least 3 characters)
  payload:"..."   search payload text (at least 3 characters; UTF-8 in binary frames included, capped at 256 KB)
  regex(payload, "...")   RE2 match over payload (needs a 3-character literal)
  metadata:"..."  search metadata JSON text (at least 3 characters)
  metadata.<key>  compare JSON key (=, !=, :*, regex)
  direction       client or server (=, !=, leading/trailing *, regex)
  opcode          wire integer (=, !=, <, <=, >, >=) or RFC 6455 name: text, binary, close, ping, pong (=, !=)
  frame_count     integer comparisons (=, !=, <, <=, >, >=)
  length          payload byte length (=, !=, <, <=, >, >=)
  compressed      boolean (= true|false, != true|false)
  is_binary       boolean (= true|false, != true|false)
  created_at      RFC 3339 timestamp comparisons (=, !=, <, <=, >, >=)

Combine conditions with AND, OR, NOT and parentheses.`,
	Example: `  marasi websocket messages "$CONNECTION_ID"
  marasi websocket messages "$CONNECTION_ID" -q 'direction = "client" AND opcode = "text"'
  marasi websocket messages "$CONNECTION_ID" -q 'regex(payload, "token=\\w+")'`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()
		id, err := parseServiceID(args[0])
		if err != nil {
			return err
		}
		limit, err := parsePageLimit(websocketMessagesLimit)
		if err != nil {
			return err
		}
		query := url.Values{"limit": {limit}}
		if err := setCursorQuery(query, websocketMessagesCursor); err != nil {
			return err
		}
		if cmd.Flags().Changed("query") {
			query.Set("q", websocketMessagesQuery)
		}
		called, err := callInstance(ctx, http.MethodGet, "/websocket/"+id+"/message?"+query.Encode(), "", nil)
		if err != nil {
			return err
		}
		body := called.Body
		if called.StatusCode != http.StatusOK {
			return controlAPIError("listing websocket messages", called.Status, body)
		}
		if jsonOutput {
			_, err = cmd.OutOrStdout().Write(body)
			return err
		}
		var page struct {
			Items []struct {
				ID        string `json:"id"`
				Direction string `json:"direction"`
				Opcode    int    `json:"opcode"`
				Payload   string `json:"payload"`
			} `json:"items"`
			NextCursor *string `json:"next_cursor"`
			Index      *struct {
				Complete bool `json:"complete"`
			} `json:"index"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return fmt.Errorf("decoding websocket messages: %w", err)
		}
		table := newListTable(cmd.OutOrStdout(), "ID", "DIRECTION", "OPCODE", "PREVIEW")
		for i := len(page.Items) - 1; i >= 0; i-- {
			message := page.Items[i]
			payload, err := base64.StdEncoding.DecodeString(message.Payload)
			if err != nil {
				return fmt.Errorf("decoding websocket message payload: %w", err)
			}
			preview := fmt.Sprintf("binary %d bytes", len(payload))
			if message.Opcode == 1 && utf8.Valid(payload) {
				runes := []rune(string(payload))
				if len(runes) > 80 {
					runes = runes[:80]
				}
				quoted := strconv.Quote(string(runes))
				preview = quoted[1 : len(quoted)-1]
			}
			table.row(message.ID, message.Direction, message.Opcode, preview)
		}
		if err := table.flush(); err != nil {
			return err
		}
		if page.NextCursor != nil {
			if _, err = fmt.Fprintf(cmd.ErrOrStderr(), "next_cursor=%s\n", *page.NextCursor); err != nil {
				return err
			}
		}
		if page.Index != nil && !page.Index.Complete {
			_, err = fmt.Fprintln(cmd.ErrOrStderr(), messageIndexBuildingNotice)
		}
		return err
	},
}

var trafficWebSocketCmd = &cobra.Command{
	Use:   "websocket REQUEST_ID",
	Short: "Get the WebSocket connection opened by a traffic pair",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/traffic/", args[0], "/websocket")
		if err != nil {
			return err
		}
		return getWebSocketConnection(cmd, path, "getting traffic websocket")
	},
}

func getWebSocketConnection(cmd *cobra.Command, path, operation string) error {
	ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	called, err := callInstance(ctx, http.MethodGet, path, "", nil)
	if err != nil {
		return err
	}
	body := called.Body
	responseStatus := called.Status
	responseCode := called.StatusCode
	if responseCode != http.StatusOK {
		return controlAPIError(operation, responseStatus, body)
	}
	if jsonOutput {
		_, err = cmd.OutOrStdout().Write(body)
		return err
	}
	return writeWebSocketConnectionHuman(body, cmd.OutOrStdout())
}

func writeWebSocketConnectionHuman(body []byte, stdout io.Writer) error {
	var connection struct {
		ID          string  `json:"id"`
		RequestID   string  `json:"request_id"`
		State       string  `json:"state"`
		Transport   string  `json:"transport"`
		Host        string  `json:"host"`
		Path        string  `json:"path"`
		StartedAt   string  `json:"started_at"`
		ClosedAt    *string `json:"closed_at"`
		CloseCode   int     `json:"close_code"`
		CloseReason string  `json:"close_reason"`
		Deflate     *struct {
			ServerNoContextTakeover bool `json:"server_no_context_takeover"`
			ClientNoContextTakeover bool `json:"client_no_context_takeover"`
			ServerMaxWindowBits     int  `json:"server_max_window_bits"`
			ClientMaxWindowBits     int  `json:"client_max_window_bits"`
		} `json:"deflate"`
		RemovedExtensions []string `json:"removed_extensions"`
	}
	if err := json.Unmarshal(body, &connection); err != nil {
		return fmt.Errorf("decoding websocket connection: %w", err)
	}
	closedAt := "null"
	if connection.ClosedAt != nil {
		closedAt = *connection.ClosedAt
	}
	deflate := "null"
	if d := connection.Deflate; d != nil {
		deflate = fmt.Sprintf(
			"server_no_context_takeover=%t client_no_context_takeover=%t server_max_window_bits=%d client_max_window_bits=%d",
			d.ServerNoContextTakeover,
			d.ClientNoContextTakeover,
			d.ServerMaxWindowBits,
			d.ClientMaxWindowBits,
		)
	}
	_, err := fmt.Fprintf(stdout,
		"id: %s\nrequest_id: %s\nstate: %s\ntransport: %s\nhost: %s\npath: %s\nstarted_at: %s\nclosed_at: %s\nclose_code: %d\nclose_reason: %s\ndeflate: %s\nremoved_extensions: %s\n",
		connection.ID,
		connection.RequestID,
		connection.State,
		connection.Transport,
		connection.Host,
		connection.Path,
		connection.StartedAt,
		closedAt,
		connection.CloseCode,
		connection.CloseReason,
		deflate,
		strings.Join(connection.RemovedExtensions, ", "),
	)
	return err
}

// readInjectedBytes reads the bytes to inject: the file when --file is
// set, else piped stdin, else none, so an open terminal is not read.
func readInjectedBytes(cmd *cobra.Command, file, what string) ([]byte, error) {
	if cmd.Flags().Changed("file") {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("reading %s file: %w", what, err)
		}
		return raw, nil
	}
	stdin := cmd.InOrStdin()
	if f, ok := stdin.(*os.File); ok {
		info, err := f.Stat()
		if err != nil {
			return nil, fmt.Errorf("checking stdin: %w", err)
		}
		if info.Mode()&os.ModeCharDevice != 0 {
			return nil, nil
		}
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		return nil, fmt.Errorf("reading %s from stdin: %w", what, err)
	}
	return raw, nil
}
