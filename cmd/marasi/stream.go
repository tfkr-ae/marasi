package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"
	"github.com/tfkr-ae/marasi/stream"
)

func init() {
	streamMessagesCmd.Flags().StringVar(&streamMessagesLimit, "limit", "200", "Maximum number of items to return, from 1 to 500")
	streamMessagesCmd.Flags().StringVar(&streamMessagesCursor, "cursor", "", "ID of the last message of the page before, to fetch the next page")
	streamMessagesCmd.Flags().StringVarP(&streamMessagesQuery, "query", "q", "", "Query messages with an AIP-160 query (payload, metadata, direction, framing, flags, length, compressed, created_at)")
	streamInjectCmd.Flags().StringVar(&streamInjectDirection, "direction", "", "Direction to inject into: request (toward the origin) or response (toward the client). Required")
	streamInjectCmd.Flags().StringVar(&streamInjectFile, "file", "", "Read the message's payload from a file. If omitted, use piped stdin or an empty payload")
	streamInjectCmd.Flags().BoolVar(&streamInjectText, "text", false, "Read the message as its text form (for protobuf, the named form when a schema defines the pair's method and protoscope text otherwise; the text for JSON codecs), which the instance encodes; text that does not parse is refused with its line and column")
	streamInjectCmd.Flags().StringVar(&streamInjectForm, "form", "", "The form of a protobuf message's text, named or protoscope; implies --text")
	streamGetCmd.Flags().StringVar(&streamGetForm, "form", "", "Read a protobuf message's text in this form: protoscope, or named, which is refused when no schema matches. Default: named when a schema matches")
	streamInjectCmd.Flags().StringVar(&streamInjectCompress, "compress", "auto", "auto compresses the message as its direction compresses (grpc-encoding, connect-content-encoding), never sends it uncompressed")
	streamCmd.AddCommand(streamMessagesCmd, streamGetCmd, streamInjectCmd, streamCancelCmd)
	rootCmd.AddCommand(streamCmd)
}

var streamCmd = &cobra.Command{
	Use:   "stream",
	Short: "Read, inject and cancel the stream messages of streamed pairs (gRPC)",
}

var streamInjectDirection string
var streamInjectFile string
var streamInjectCompress string

// streamInjectText sends the injected message as its text form.
var streamInjectText bool

// streamInjectForm is the form of the injected text, "" for the default.
var streamInjectForm string

// streamGetForm is the form stream get asks for, "" for the default.
var streamGetForm string

// checkTextForm refuses a --form that is neither named nor protoscope.
func checkTextForm(form string) error {
	if _, err := stream.ParseForm(form); err != nil {
		return fmt.Errorf("--form must be named or protoscope, not %q", form)
	}
	return nil
}

var streamMessagesLimit string
var streamMessagesCursor string
var streamMessagesQuery string

// streamMessage is a stream message as the control API returns it.
type streamMessage struct {
	ID         string          `json:"id"`
	PairID     string          `json:"pair_id"`
	Direction  string          `json:"direction"`
	Framing    string          `json:"framing"`
	Flags      *int            `json:"flags"`
	Payload    []byte          `json:"payload"`
	Compressed bool            `json:"compressed"`
	CreatedAt  string          `json:"created_at"`
	Metadata   json.RawMessage `json:"metadata"`
	// Text is the message's text form, which only stream get returns, nil
	// when it has none.
	Text *string `json:"text"`
	// Form is the form a protobuf message's text is in, named or
	// protoscope, nil for a JSON codec's text or none.
	Form *string `json:"form"`
}

var streamMessagesCmd = &cobra.Command{
	Use:   "messages PAIR_ID",
	Short: "List a streamed pair's stream messages, oldest first",
	Long: `List a streamed pair's stream messages, oldest first.

-q/--query narrows the pair's messages with an AIP-160 query over:
  bare text               search payload and metadata (at least 3 characters)
  payload:"..."           search payload text (at least 3 characters; protobuf decoded to text form, UTF-8 text framings included, capped at 256 KB)
  regex(payload, "...")   RE2 match over payload (needs a 3-character literal)
  metadata:"..."          search metadata JSON text (at least 3 characters)
  metadata.<key>          compare JSON key (=, !=, :*, regex)
  direction               request or response (=, !=, leading/trailing *, regex)
  framing                 grpc, grpc-web, connect, sse or ndjson (=, !=, leading/trailing *, regex)
  flags                   nullable envelope flags byte (=, !=, <, <=, >, >=, flags:* for presence)
  length                  payload byte length (=, !=, <, <=, >, >=)
  compressed              boolean (= true|false, != true|false)
  created_at              RFC 3339 timestamp comparisons (=, !=, <, <=, >, >=)

Combine conditions with AND, OR, NOT and parentheses.`,
	Example: `  marasi stream messages "$PAIR_ID"
  marasi stream messages "$PAIR_ID" -q 'direction = "response" AND framing = "grpc"'
  marasi stream messages "$PAIR_ID" -q 'flags:* AND regex(payload, "token=\\w+")'`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := parseServiceID(args[0])
		if err != nil {
			return err
		}
		limit, err := parsePageLimit(streamMessagesLimit)
		if err != nil {
			return err
		}
		query := url.Values{"limit": {limit}}
		if err := setCursorQuery(query, streamMessagesCursor); err != nil {
			return err
		}
		if cmd.Flags().Changed("query") {
			query.Set("q", streamMessagesQuery)
		}
		body, err := runControlRequest(cmd, http.MethodGet, "/stream/"+id+"/message?"+query.Encode(), "listing stream messages", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			_, err = cmd.OutOrStdout().Write(body)
			return err
		}
		var page struct {
			Items      []streamMessage `json:"items"`
			NextCursor *string         `json:"next_cursor"`
			Index      *struct {
				Complete bool `json:"complete"`
			} `json:"index"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return fmt.Errorf("decoding stream messages: %w", err)
		}
		table := newListTable(cmd.OutOrStdout(), "ID", "DIRECTION", "FRAMING", "FLAGS", "PREVIEW")
		for _, message := range page.Items {
			table.row(message.ID, message.Direction, message.Framing, streamFlags(message.Flags), streamPreview(message, 80))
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

var streamGetCmd = &cobra.Command{
	Use:   "get PAIR_ID MESSAGE_ID",
	Short: "Get one stream message of a streamed pair",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		pairID, err := parseServiceID(args[0])
		if err != nil {
			return err
		}
		id, err := parseServiceID(args[1])
		if err != nil {
			return err
		}
		if err := checkTextForm(streamGetForm); err != nil {
			return err
		}
		path := "/stream/" + pairID + "/message/" + id
		if streamGetForm != "" {
			path += "?" + url.Values{"form": {streamGetForm}}.Encode()
		}
		body, err := runControlRequest(cmd, http.MethodGet, path, "getting stream message", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			_, err = cmd.OutOrStdout().Write(body)
			return err
		}
		var message streamMessage
		if err := json.Unmarshal(body, &message); err != nil {
			return fmt.Errorf("decoding stream message: %w", err)
		}
		return writeStreamMessageHuman(cmd.OutOrStdout(), message)
	},
}

var streamInjectCmd = &cobra.Command{
	Use:   "inject PAIR_ID",
	Short: "Inject a stream message into a direction of a running streamed pair",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if streamInjectDirection != "request" && streamInjectDirection != "response" {
			return errors.New("stream inject --direction must be request or response")
		}
		if streamInjectCompress != "auto" && streamInjectCompress != "never" {
			return errors.New("stream inject --compress must be auto or never")
		}
		if err := checkTextForm(streamInjectForm); err != nil {
			return err
		}
		id, err := parseServiceID(args[0])
		if err != nil {
			return err
		}
		var compress string
		if cmd.Flags().Changed("compress") {
			compress = streamInjectCompress
		}
		raw, err := readInjectedBytes(cmd, streamInjectFile, "stream message")
		if err != nil {
			return err
		}
		request := struct {
			Direction string  `json:"direction"`
			Payload   *[]byte `json:"payload,omitempty"`
			Text      *string `json:"text,omitempty"`
			Form      string  `json:"form,omitempty"`
			Compress  string  `json:"compress,omitempty"`
		}{Direction: streamInjectDirection, Form: streamInjectForm, Compress: compress}
		if streamInjectText || streamInjectForm != "" {
			text := string(raw)
			request.Text = &text
		} else {
			if raw == nil {
				raw = []byte{}
			}
			request.Payload = &raw
		}
		payload, err := json.Marshal(request)
		if err != nil {
			return fmt.Errorf("encoding stream injection: %w", err)
		}
		body, err := runControlRequest(cmd, http.MethodPost, "/stream/"+id+"/inject", "injecting stream message", payload)
		if err != nil {
			return err
		}
		if jsonOutput {
			_, err = cmd.OutOrStdout().Write(body)
			return err
		}
		var message streamMessage
		if err := json.Unmarshal(body, &message); err != nil {
			return fmt.Errorf("decoding stream message: %w", err)
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "stream message %s injected\n", message.ID)
		return err
	},
}

var streamCancelCmd = &cobra.Command{
	Use:   "cancel PAIR_ID",
	Short: "Cancel a running streamed pair on both legs",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		id, err := parseServiceID(args[0])
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodPost, "/stream/"+id+"/cancel", "cancelling streamed pair", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			_, err = cmd.OutOrStdout().Write(body)
			return err
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "stream %s cancelled\n", id)
		return err
	},
}

func writeStreamMessageHuman(w io.Writer, m streamMessage) error {
	metadata := string(m.Metadata)
	if metadata == "" {
		metadata = "{}"
	}
	payload := streamPreview(m, -1)
	if !printable(m.Payload) {
		payload += " (--json gives them base64)"
	}
	_, err := fmt.Fprintf(w, "id: %s\npair_id: %s\ndirection: %s\nframing: %s\nflags: %s\ncompressed: %t\ncreated_at: %s\nmetadata: %s\npayload: %s\n",
		m.ID, m.PairID, m.Direction, m.Framing, streamFlags(m.Flags), m.Compressed, m.CreatedAt, metadata, payload)
	if err != nil || m.Text == nil {
		return err
	}
	text := *m.Text
	if !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	label := "text"
	if m.Form != nil {
		label += " (" + *m.Form + ")"
	}
	_, err = fmt.Fprintf(w, "%s:\n%s", label, text)
	return err
}

// streamFlags is a message's flags byte, - for a framing without one.
func streamFlags(flags *int) string {
	if flags == nil {
		return "-"
	}
	return strconv.Itoa(*flags)
}

// streamPreview is a message's payload as text, quoted and cut to limit
// runes (no cut when limit is negative), or its size when it is binary or
// was too large to keep.
func streamPreview(m streamMessage, limit int) string {
	var meta struct {
		TooLarge bool  `json:"too_large"`
		SizeSeen int64 `json:"size_seen"`
	}
	_ = json.Unmarshal(m.Metadata, &meta)
	switch {
	case meta.TooLarge:
		return fmt.Sprintf("too large: %d bytes", meta.SizeSeen)
	case !printable(m.Payload):
		return fmt.Sprintf("binary %d bytes", len(m.Payload))
	}
	runes := []rune(string(m.Payload))
	if limit >= 0 && len(runes) > limit {
		runes = runes[:limit]
	}
	quoted := strconv.Quote(string(runes))
	return quoted[1 : len(quoted)-1]
}

// printable reports whether payload is UTF-8 text with no control
// characters but whitespace.
func printable(payload []byte) bool {
	if !utf8.Valid(payload) {
		return false
	}
	for _, r := range string(payload) {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return false
		}
	}
	return true
}
