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

	"github.com/spf13/cobra"
)

var checkpointKind string
var checkpointForwardFile string

// checkpointForwardText sends a stream item's edit as its text form.
var checkpointForwardText bool

// checkpointForwardForm is the form of a stream item's text edit, "" for
// the default.
var checkpointForwardForm string
var checkpointInterceptResponse bool

func init() {
	checkpointListCmd.Flags().StringVar(&checkpointKind, "kind", "", "Keep only http, websocket, stream or trailer items")
	checkpointForwardCmd.Flags().StringVar(&checkpointForwardFile, "file", "", "Read edited bytes from a file. If omitted, use piped stdin. If stdin is not piped, forward the original bytes")
	checkpointForwardCmd.Flags().BoolVar(&checkpointForwardText, "text", false, "Send a stream item's edit as its text form (for protobuf, the form checkpoint get shows: named when a schema matches, protoscope text otherwise; the text for JSON codecs), which the instance encodes")
	checkpointForwardCmd.Flags().StringVar(&checkpointForwardForm, "form", "", "The form of a protobuf stream item's text edit, named or protoscope; implies --text")
	checkpointForwardCmd.Flags().BoolVar(&checkpointInterceptResponse, "intercept-response", false, "Hold the matching response")
	checkpointCmd.AddCommand(checkpointListCmd, checkpointGetCmd, checkpointForwardCmd, checkpointDropCmd, checkpointInterceptCmd, checkpointWebsocketInterceptCmd, checkpointStreamInterceptCmd)
	rootCmd.AddCommand(checkpointCmd)
}

var checkpointCmd = &cobra.Command{
	Use:   "checkpoint",
	Short: "Hold, forward, and drop intercepted traffic",
}

var checkpointListCmd = &cobra.Command{
	Use:   "list",
	Short: "List Checkpoint items",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		path := "/checkpoint"
		if cmd.Flags().Changed("kind") {
			switch checkpointKind {
			case "http", "websocket", "stream", "trailer":
			default:
				return errors.New("checkpoint list --kind must be http, websocket, stream or trailer")
			}
			path += "?" + url.Values{"kind": {checkpointKind}}.Encode()
		}
		body, err := runControlRequest(cmd, http.MethodGet, path, "listing checkpoint items", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			_, err = cmd.OutOrStdout().Write(body)
			return err
		}
		return writeCheckpointList(body, cmd.OutOrStdout())
	},
}

var checkpointGetCmd = &cobra.Command{
	Use:   "get UUID",
	Short: "Get one Checkpoint item",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/checkpoint/", args[0], "")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodGet, path, "getting checkpoint item", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			_, err = cmd.OutOrStdout().Write(body)
			return err
		}
		return writeCheckpointGet(body, cmd.OutOrStdout(), writesToTerminal(cmd.OutOrStdout()))
	},
}

var checkpointForwardCmd = &cobra.Command{
	Use:   "forward UUID...",
	Short: "Forward Checkpoint items",
	Long:  "Forward one Checkpoint item, edited or not, or several items unedited in one call. With --text, a stream item's edit is its text form, as checkpoint get --json shows it in text, and the instance encodes it; text that does not parse is refused with its line and column. A protobuf message's text is taken in the form checkpoint get shows (form), the named form when a schema matches; --form named or --form protoscope says which, and implies --text. A named form sent unchanged forwards the message's original bytes. With several UUIDs, --file, --text, --form and --intercept-response are refused, stdin is not read, and the output counts the items forwarded (done), no longer held (gone), and failed.",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkTextForm(checkpointForwardForm); err != nil {
			return err
		}
		if len(args) > 1 {
			if cmd.Flags().Changed("file") || cmd.Flags().Changed("text") || cmd.Flags().Changed("form") || cmd.Flags().Changed("intercept-response") {
				return errors.New("checkpoint forward with several UUIDs forwards the original bytes; --file, --text, --form and --intercept-response need one UUID")
			}
			return runCheckpointBulk(cmd, "/checkpoint/forward", args, "forwarding checkpoint items", "forwarded")
		}
		payload, err := encodeCheckpointForward(cmd, args[0])
		if err != nil {
			return err
		}
		path, err := serviceIDPath("/checkpoint/", args[0], "/forward")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodPost, path, "forwarding checkpoint item", payload)
		if err != nil {
			return err
		}
		if jsonOutput {
			_, err = cmd.OutOrStdout().Write(body)
			return err
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "checkpoint %s forwarded\n", args[0])
		return err
	},
}

var checkpointDropCmd = &cobra.Command{
	Use:   "drop UUID...",
	Short: "Drop Checkpoint items",
	Long:  "Drop one Checkpoint item, or several in one call. With several UUIDs, the output counts the items dropped (done), no longer held (gone), and failed.",
	Args:  cobra.MinimumNArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if len(args) > 1 {
			return runCheckpointBulk(cmd, "/checkpoint/drop", args, "dropping checkpoint items", "dropped")
		}
		path, err := serviceIDPath("/checkpoint/", args[0], "/drop")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodPost, path, "dropping checkpoint item", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			_, err = cmd.OutOrStdout().Write(body)
			return err
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "checkpoint %s dropped\n", args[0])
		return err
	},
}

// runCheckpointBulk forwards or drops several items in one call. Gone and
// failed items do not fail the command; the counts report them.
func runCheckpointBulk(cmd *cobra.Command, path string, args []string, operation, verb string) error {
	ids := make([]string, 0, len(args))
	for _, arg := range args {
		id, err := parseServiceID(arg)
		if err != nil {
			return err
		}
		ids = append(ids, id)
	}
	payload, err := json.Marshal(map[string][]string{"ids": ids})
	if err != nil {
		return fmt.Errorf("encoding checkpoint ids: %w", err)
	}
	body, err := runControlRequest(cmd, http.MethodPost, path, operation, payload)
	if err != nil {
		return err
	}
	if jsonOutput {
		_, err = cmd.OutOrStdout().Write(body)
		return err
	}
	var result struct {
		Done   int `json:"done"`
		Gone   int `json:"gone"`
		Failed int `json:"failed"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("decoding checkpoint result: %w", err)
	}
	_, err = fmt.Fprintf(cmd.ErrOrStderr(), "checkpoint %s %d, gone %d, failed %d\n", verb, result.Done, result.Gone, result.Failed)
	return err
}

var checkpointInterceptCmd = &cobra.Command{
	Use:   "intercept on|off",
	Short: "Set HTTP Checkpoint intercept",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runCheckpointFlag(cmd, args[0], "/checkpoint/intercept", "intercept", "setting checkpoint intercept", "intercept")
	},
}

var checkpointWebsocketInterceptCmd = &cobra.Command{
	Use:   "websocket-intercept on|off",
	Short: "Set WebSocket Checkpoint intercept",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runCheckpointFlag(cmd, args[0], "/checkpoint/websocket-intercept", "websocket_intercept", "setting checkpoint websocket intercept", "websocket-intercept")
	},
}

var checkpointStreamInterceptCmd = &cobra.Command{
	Use:   "stream-intercept on|off",
	Short: "Set stream message Checkpoint intercept",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runCheckpointFlag(cmd, args[0], "/checkpoint/stream-intercept", "stream_intercept", "setting checkpoint stream intercept", "stream-intercept")
	},
}

func runCheckpointFlag(cmd *cobra.Command, value, path, field, operation, name string) error {
	if value != "on" && value != "off" {
		return fmt.Errorf("checkpoint %s requires on or off", name)
	}
	payload, err := json.Marshal(map[string]bool{field: value == "on"})
	if err != nil {
		return fmt.Errorf("encoding checkpoint %s: %w", name, err)
	}
	body, err := runControlRequest(cmd, http.MethodPost, path, operation, payload)
	if err != nil {
		return err
	}
	if jsonOutput {
		_, err = cmd.OutOrStdout().Write(body)
		return err
	}
	_, err = fmt.Fprintf(cmd.ErrOrStderr(), "checkpoint %s %s\n", name, value)
	return err
}

func encodeCheckpointForward(cmd *cobra.Command, id string) ([]byte, error) {
	raw, edited, err := readCheckpointForwardBytes(cmd)
	if err != nil {
		return nil, err
	}
	asText := checkpointForwardText || checkpointForwardForm != ""
	if asText && !edited {
		return nil, errors.New("checkpoint forward --text or --form needs the edited text form from --file or piped stdin")
	}
	request := struct {
		Raw               *string `json:"raw,omitempty"`
		Payload           *string `json:"payload,omitempty"`
		Text              *string `json:"text,omitempty"`
		Form              string  `json:"form,omitempty"`
		InterceptResponse bool    `json:"intercept_response,omitempty"`
	}{Form: checkpointForwardForm, InterceptResponse: checkpointInterceptResponse}
	if edited {
		path, err := serviceIDPath("/checkpoint/", id, "")
		if err != nil {
			return nil, err
		}
		item, err := runControlRequest(cmd, http.MethodGet, path, "forwarding checkpoint item", nil)
		if err != nil {
			return nil, err
		}
		var parsed struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal(item, &parsed); err != nil {
			return nil, fmt.Errorf("decoding checkpoint item: %w", err)
		}
		encoded := base64.StdEncoding.EncodeToString(raw)
		switch {
		case asText && parsed.Type != "stream":
			return nil, fmt.Errorf("checkpoint forward --text and --form edit a stream item, not a %s item", parsed.Type)
		case asText:
			text := string(raw)
			request.Text = &text
		case parsed.Type == "websocket" || parsed.Type == "stream":
			request.Payload = &encoded
		default:
			request.Raw = &encoded
		}
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return nil, fmt.Errorf("encoding checkpoint forward: %w", err)
	}
	return payload, nil
}

func readCheckpointForwardBytes(cmd *cobra.Command) ([]byte, bool, error) {
	if cmd.Flags().Changed("file") {
		raw, err := os.ReadFile(checkpointForwardFile)
		if err != nil {
			return nil, false, fmt.Errorf("reading checkpoint file: %w", err)
		}
		return raw, true, nil
	}
	stdin := cmd.InOrStdin()
	if file, ok := stdin.(*os.File); ok {
		info, err := file.Stat()
		if err != nil {
			return nil, false, fmt.Errorf("checking stdin: %w", err)
		}
		if info.Mode()&os.ModeCharDevice != 0 {
			return nil, false, nil
		}
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		return nil, false, fmt.Errorf("reading checkpoint from stdin: %w", err)
	}
	return raw, true, nil
}

func writeCheckpointList(body []byte, stdout io.Writer) error {
	var response struct {
		Items []struct {
			ID            string `json:"id"`
			Type          string `json:"type"`
			InterceptedAt string `json:"intercepted_at"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding checkpoint list: %w", err)
	}
	table := newListTable(stdout, "ID", "TYPE", "INTERCEPTED AT")
	for _, item := range response.Items {
		table.row(item.ID, item.Type, item.InterceptedAt)
	}
	return table.flush()
}

// writeCheckpointGet writes the item's bytes unchanged, so get, edit, and
// forward round-trip exactly. On a terminal it ends the output with a newline,
// or the shell prompt can overwrite a payload such as "Test".
func writeCheckpointGet(body []byte, stdout io.Writer, terminal bool) error {
	var item struct {
		Type    string `json:"type"`
		Raw     []byte `json:"raw"`
		Payload []byte `json:"payload"`
	}
	if err := json.Unmarshal(body, &item); err != nil {
		return fmt.Errorf("decoding checkpoint item: %w", err)
	}
	data := item.Raw
	if item.Type == "websocket" || item.Type == "stream" {
		data = item.Payload
	}
	if terminal && len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	_, err := stdout.Write(data)
	return err
}

// writesToTerminal reports whether w is a terminal rather than a pipe or file.
func writesToTerminal(w io.Writer) bool {
	file, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := file.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
