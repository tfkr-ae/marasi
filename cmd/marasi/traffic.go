package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/spf13/cobra"
)

var trafficListQueryText string
var trafficListLimit string
var trafficListCursor string
var trafficListExclude []string
var trafficListExcludeSource []string
var trafficListAsOf string
var trafficListBackward bool
var trafficListOrderBy string
var trafficMetadataUpdateFile string

const trafficPathDisplayLimit = 40

const trafficListLong = `List the newest page of traffic. Each row starts with the pair's
number, its # in capture order, then its id.

--query (-q) takes an AIP-160 query that narrows the list. Fields:

  host, scheme, path, content_type
      = and !=, with exact case. A * at the start or end of the value
      matches anything there, for example host = "*.example.com" or
      path = "/api/*".
  method
      = and !=, in any case, for example method = "post". A * at the
      start or end of the value matches anything there.
  upstream_proxy
      = and != against the name of the upstream proxy that carried the
      pair, with exact case, for example upstream_proxy = "burp".
      upstream_proxy = "" matches pairs sent directly. Pairs with no
      response yet, or captured before routes were recorded, match
      neither.
  client_protocol, origin_protocol
      = and != against the protocol the pair used between the client and
      Marasi, or between Marasi and the origin: "http/1.1" or "h2", for
      example client_protocol = "h2". They differ only when Marasi
      translated the pair between versions.
  streamed
      streamed:* matches streamed pairs, such as gRPC calls, and
      NOT streamed:* every other pair.
  request_framing, response_framing
      = and != against a streamed pair's message framing in that
      direction: "grpc", "grpc-web", "connect", or in responses "sse" or
      "ndjson", for example response_framing = "sse". = "*" matches a
      pair whose direction is streamed; != also matches a pair whose
      direction is not. A pair matches from the moment its head is
      stored, while it is still live.
  grpc_status
      = != < <= > >= against the grpc-status a gRPC pair's response
      ended with, from its trailers or a trailers-only head, for example
      grpc_status = 3 or grpc_status != 0. Pairs that are not gRPC, and
      pairs captured before it was recorded, have none and match no
      comparison.
  id
      = and != against the pair's id, a quoted UUID, for example
      id = "01937f5d-351a-7e68-936d-61a7a25661a3".
  number
      = != < <= > >= against the pair's number in capture order, for
      example number = 10 or number > 500. Numbers start at 1, never
      change and are never reused, so deleted pairs leave gaps.
  status_code
      = != < <= > >=, for example status_code >= 500. status_code:*
      matches pairs that have a response, and NOT status_code:* matches
      in-flight pairs.
  length
      = != < <= > >= against the stored response body's length in bytes,
      for example length > 100000. It counts the body as stored, so a
      chunked response or one with no Content-Length has its real length,
      and a gzip, x-gzip, deflate, br or zstd response its decoded length.
      A response with no body has length 0. A pair with no response yet
      has no length.
  requested_at, responded_at
      = != < <= > >= against an RFC 3339 timestamp, for example
      requested_at > "2024-01-02T15:04:05Z".
  metadata.<key>
      = and != against the JSON value at that key, for example
      metadata.extension = "workshop". metadata.<key>:* matches pairs
      that have the key, with any value, including null.
      metadata.origin_certificate_error says why the origin's TLS
      certificate did not verify, for example because it is self-signed
      or expired. Such an origin is accepted, so
      metadata.origin_certificate_error:* finds the pairs sent to one.
      metadata.origin_outdated_tls is "TLS 1.0" or "TLS 1.1" when the
      origin speaks nothing newer.
      metadata.negotiated_alpn is the protocol the origin chose for a
      pair launched with an --alpn list, "" when it chose none.
  request_head, request_body, response_head, response_body
      : (contains), ignoring case, for example response_body:"password".
      A head is the request or status line plus headers. Binary bodies
      are not searched.
  note
      : (contains), ignoring case, for example note:"idor candidate".
      note:* matches pairs that have a note, and NOT note:* pairs that
      have none.
  metadata
      : (contains), ignoring case, anywhere in the metadata, for example
      metadata:"workshop".
  launchpad
      Launchpad membership. launchpad = "<launchpad id>" matches pairs
      in that launchpad, launchpad != "<launchpad id>" matches pairs not
      in it, including pairs in no launchpad, and launchpad:* matches
      pairs in any launchpad. The id is a quoted launchpad UUID.
  finding
      Linked findings. finding = "<finding id>" matches pairs linked to
      that finding, finding != "<finding id>" matches every other pair,
      and finding:* matches pairs linked to any finding. finding:"text"
      searches linked findings' title, writeup, treatment plan and CVSS
      vector, ignoring case, with no 3-character minimum (for example
      finding:"IDOR" or finding:"C1").
  finding.severity
      = and != against a linked finding's severity, ignoring ASCII case,
      with optional leading or trailing * wildcards, for example
      finding.severity = "high" or finding.severity != "info". != is the
      complement of =.
  finding.cvss_score
      = != < <= > >= against a linked finding's numeric CVSS score,
      taking whole or decimal numbers, for example
      finding.cvss_score >= 7.0. != is the complement of =.
  test_case
      Linked test cases. test_case = "<test case id>",
      test_case != "<test case id>" and test_case:* work like finding.
      test_case:"text" searches linked test cases' title, description,
      category, tags and note, ignoring case, with no 3-character
      minimum.
  test_case.category
      = and != against a linked test case's category, with exact case
      and optional leading or trailing * wildcards, for example
      test_case.category = "Authentication". != is the complement of =.
  test_case.tags
      test_case.tags:"tag" matches pairs linked to a test case carrying
      that tag, ignoring case, with no 3-character minimum (for example
      test_case.tags:"owasp" or test_case.tags:"v2"). test_case.tags:*
      matches pairs linked to a test case with at least one tag.
  websocket
      WebSocket connections. websocket:* matches pairs that upgraded to
      a WebSocket connection, NOT websocket:* matches every other pair,
      websocket = "<connection id>" matches the pair owning that
      WebSocket connection UUID, and websocket != "<connection id>"
      matches every other pair.
  websocket_message
      WebSocket messages. websocket_message:* matches pairs whose
      WebSocket connection has at least one stored message, and
      websocket_message:"text" searches WebSocket message payloads
      (including UTF-8 text in binary frames; opaque binary payloads are
      skipped) and metadata, ignoring case. Terms need at least 3
      characters; only the first 256 KB of each message payload is
      searched.
  stream_message
      Stream messages. stream_message:* matches streamed pairs with at
      least one stored stream message, and stream_message:"text"
      searches stream message payloads (including protobuf text form for
      gRPC, gRPC-Web and Connect protobuf messages, plus SSE and NDJSON
      text) and metadata, ignoring case. Terms need at least 3
      characters; only the first 256 KB of each message payload is
      searched.
  sitemap
      A sitemap node and everything below it, by node name, for example
      sitemap = "https://api.example.com/users/{int}". != matches every
      other pair. A name no node has matches nothing.
  highlight
      A pair's highlight, a whole number from 1 to 8. highlight = 3
      matches pairs with highlight 3, highlight != 3 matches every other
      pair, including pairs with no highlight, highlight:* matches pairs
      with any highlight, and NOT highlight:* matches pairs with none.
  in_scope
      Whether the pair is in scope under the project's scope as it is
      now, not as it was when the pair was captured. in_scope matches
      pairs in scope and NOT in_scope (or in_scope = false) pairs out of
      it, for example NOT in_scope AND host = "cdn.example.com". While
      scope is switched off, every pair is in scope. A rule change
      applies to the next query.

Bare text, for example "hbGci", searches every text part, including
notes, metadata, linked findings, linked test cases, WebSocket messages
and stream messages. Bare text terms need at least 3 characters.

regex(<field>, "<pattern>") matches a Go RE2 regular expression against
host, method, scheme, path, content_type, upstream_proxy,
client_protocol, origin_protocol, request_framing, response_framing,
finding, finding.severity, test_case, test_case.category or
test_case.tags, for example regex(path, "^/v\\d+/users/\\d+$") or
regex(finding, "CVE-202\\d-\\d+"), or a metadata key whose
value is a JSON string, as in regex(metadata.extension, "^\\d+$"). On
status_code it matches the code's digits, as in
regex(status_code, "^(401|403|5\\d\\d)$"). It is unanchored and
case-sensitive unless the pattern starts with (?i); method and
finding.severity match the case they were stored in. A pair with no
value, such as an in-flight pair's status_code, never matches. The
pattern is a quoted string, so write each regex backslash twice: "\\d",
"\\.". On request_head, request_body, response_head, response_body,
note, websocket_message and stream_message, the pattern needs a literal
of at least 3 characters, as in regex(response_body, "card=\\d{16}") or
regex(websocket_message, "user_\\d+"); bodies are matched decoded and
protobuf stream messages in protobuf text form. Patterns on finding,
finding.severity, test_case, test_case.category and test_case.tags have
no 3-character literal requirement.

Combine conditions with AND, OR, NOT, -, and parentheses. A space
between conditions means AND. OR binds tighter than AND, so
a AND b OR c means a AND (b OR c). Use parentheses to group otherwise.

--exclude hides pairs of a content type. Repeat it to hide several. Each
value is an exact type such as text/html or a whole major type such as
image/*; parameters such as charset are ignored. Pairs with no content
type yet are never hidden.

--exclude-source hides pairs by how they were sent: armory for those an
Armory run sent, launchpad for those a launch sent, rig for those a rig
or Workshop RequestBuilder sent. Repeat it for several. A captured pair
linked to a launchpad is not hidden, and a run's pairs stay armory after
the run is deleted.

Sorting: --order-by takes one field and an optional desc, for example
--order-by 'length desc'. The fields are requested_at, number, method,
host, path, status_code, content_type, length, client_protocol and
origin_protocol. The default is 'requested_at desc', newest first.
number is capture order; under concurrent capture it can differ from
requested_at by a few places. Text sorts in byte order, as stored: host
includes its port and path its ?query. Equal values list oldest first
ascending and newest first with desc. Pairs with no response yet
have no status_code, content_type or length, and sort last either way.

The same query and exclusions work in traffic count, traffic sitemap and
the traffic bulk commands. traffic validate checks a query, exclusions
and sort without running them and prints an error's position.

Paging: stderr shows next_cursor, prev_cursor and as_of. Pass a cursor
back with --cursor, and --backward to walk back toward the start of the
list (newer pairs, by default). Pass the same --order-by on every page.
Pass the as_of back with --as-of so every page belongs to the same set of
results and leaves out pairs captured since.`

func init() {
	trafficListCmd.Flags().StringVarP(&trafficListQueryText, "query", "q", "", "AIP-160 query that narrows the list; see the fields above")
	trafficListCmd.Flags().StringVar(&trafficListLimit, "limit", "200", "Maximum number of items to return, from 1 to 500")
	trafficListCmd.Flags().StringVar(&trafficListCursor, "cursor", "", "Cursor from an earlier page's next_cursor or prev_cursor")
	trafficListCmd.Flags().StringArrayVar(&trafficListExclude, "exclude", nil, "Content type to hide, exact or major/*; repeat for more")
	addExcludeSourceFlag(trafficListCmd, &trafficListExcludeSource)
	trafficListCmd.Flags().StringVar(&trafficListAsOf, "as-of", "", "as_of UUID from the first page, to keep later pages in the same results")
	trafficListCmd.Flags().BoolVar(&trafficListBackward, "backward", false, "Walk from --cursor back toward the start of the list")
	trafficListCmd.Flags().StringVar(&trafficListOrderBy, "order-by", "", "Sort: one field, then optional desc; see Sorting above")
	trafficRequestCmd.Flags().StringVar(&trafficRequestForm, "form", "", "Print a gRPC, gRPC-Web or Connect request as a message-form body: named (the protobuf named form where a schema matches) or protoscope")
	trafficMetadataUpdateCmd.Flags().StringVar(&trafficMetadataUpdateFile, "file", "", "Read the metadata JSON from a file instead of stdin")
	trafficMetadataCmd.AddCommand(trafficMetadataGetCmd, trafficMetadataUpdateCmd)
	trafficCmd.AddCommand(trafficListCmd, trafficGetCmd, trafficRequestCmd, trafficMetadataCmd)
	rootCmd.AddCommand(trafficCmd)
}

var trafficCmd = &cobra.Command{
	Use:   "traffic",
	Short: "List and get captured traffic",
}

var trafficListCmd = &cobra.Command{
	Use:   "list",
	Short: "List the newest page of traffic",
	Long:  trafficListLong,
	Example: `  marasi traffic list -q 'host = "*.example.com" AND status_code >= 500'
  marasi traffic list -q 'method = "POST" path = "/api/*"'
  marasi traffic list -q 'metadata.extension = "workshop" AND NOT status_code = 404'
  marasi traffic list -q 'launchpad:* AND response_body:"token"'
  marasi traffic list --exclude 'image/*' --exclude 'font/*'
  marasi traffic list --exclude-source armory --exclude-source launchpad --exclude-source rig`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()

		query, err := trafficListQuery()
		if err != nil {
			return err
		}
		return listTraffic(ctx, endpoint, jsonOutput, query, cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

var trafficGetCmd = &cobra.Command{
	Use:   "get UUID",
	Short: "Get one request/response pair",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		ctx, cancel := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
		defer cancel()

		return getTraffic(ctx, endpoint, jsonOutput, args[0], cmd.OutOrStdout())
	},
}

// trafficRequestForm is the form traffic request prints a message-form
// body in, "" for the joined bytes.
var trafficRequestForm string

var trafficRequestCmd = &cobra.Command{
	Use:   "request UUID",
	Short: "Print a pair's raw request ready to launch",
	Long: `Print a pair's raw request ready to launch with launchpad launch --raw-file.
A streamed pair's request is stored with an empty body; here its request
stream messages are joined into the body in their envelopes, as they went
to the origin. A pair whose request direction is still open is refused with
stream_request_open. Any other pair's raw request prints as stored.

With --form named or --form protoscope, a gRPC, gRPC-Web or Connect pair's
request prints as a message-form body instead: the head, then each request
message that reached the origin under a separator naming its form
("--- message named ---" or "--- message ---"). named writes a message in
the protobuf named form when a schema defines the pair's method, and in the
protobuf text form otherwise; protoscope always writes the protobuf text
form. Edit it and launch it with launchpad launch --framing, which stderr
names; the instance encodes each message and rebuilds every envelope and
length. A request with no message form prints its joined bytes.`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		if err := checkTextForm(trafficRequestForm); err != nil {
			return err
		}
		path, err := serviceIDPath("/traffic/", args[0], "/request/joined")
		if err != nil {
			return err
		}
		if trafficRequestForm != "" {
			path += "?" + url.Values{"form": {trafficRequestForm}}.Encode()
		}
		body, err := runControlRequest(cmd, http.MethodGet, path, "getting the request", nil)
		if err != nil {
			return err
		}
		if jsonOutput {
			return writeJSONBody(cmd, body)
		}
		var joined struct {
			Raw      []byte `json:"raw"`
			Streamed bool   `json:"streamed"`
			Messages int    `json:"messages"`
			Omitted  int    `json:"omitted"`
			Framing  string `json:"framing"`
		}
		if err := json.Unmarshal(body, &joined); err != nil {
			return fmt.Errorf("decoding the request: %w", err)
		}
		if _, err := cmd.OutOrStdout().Write(joined.Raw); err != nil {
			return err
		}
		if joined.Streamed {
			if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "joined %d request messages, %d left out\n", joined.Messages, joined.Omitted); err != nil {
				return err
			}
		}
		if joined.Framing != "" {
			_, err = fmt.Fprintf(cmd.ErrOrStderr(), "message-form body: launch it with --framing %s\n", joined.Framing)
		}
		return err
	},
}

var trafficMetadataCmd = &cobra.Command{
	Use:   "metadata",
	Short: "Get or replace metadata for a request/response pair",
}

var trafficMetadataGetCmd = &cobra.Command{
	Use:   "get UUID",
	Short: "Get metadata for a request/response pair",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		path, err := serviceIDPath("/traffic/", args[0], "/metadata")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodGet, path, "getting metadata", nil)
		if err != nil {
			return err
		}
		_, err = cmd.OutOrStdout().Write(body)
		return err
	},
}

var trafficMetadataUpdateCmd = &cobra.Command{
	Use:   "update UUID",
	Short: "Replace metadata for a request/response pair",
	Long:  "Replace metadata for a request/response pair. Pass exactly one of --file and piped stdin.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		payload, err := readTrafficMetadataUpdate(cmd)
		if err != nil {
			return err
		}
		path, err := serviceIDPath("/traffic/", args[0], "/metadata")
		if err != nil {
			return err
		}
		body, err := runControlRequest(cmd, http.MethodPut, path, "updating metadata", payload)
		if err != nil {
			return err
		}
		return writeConfirmation(cmd, body, "metadata %s updated\n", args[0])
	},
}

// trafficListQuery encodes the traffic list flags as a query string.
func trafficListQuery() (string, error) {
	limit, err := parsePageLimit(trafficListLimit)
	if err != nil {
		return "", err
	}
	query := url.Values{}
	query.Set("limit", limit)
	if trafficListQueryText != "" {
		query.Set("q", trafficListQueryText)
	}
	if trafficListCursor != "" {
		query.Set("cursor", trafficListCursor)
	}
	if trafficListOrderBy != "" {
		query.Set("order_by", trafficListOrderBy)
	}
	for _, value := range trafficListExclude {
		query.Add("exclude", value)
	}
	for _, value := range trafficListExcludeSource {
		query.Add("exclude_source", value)
	}
	if trafficListAsOf != "" {
		asOf, err := parseServiceID(trafficListAsOf)
		if err != nil {
			return "", err
		}
		query.Set("as_of", asOf)
	}
	if trafficListBackward {
		query.Set("direction", "backward")
	}
	return query.Encode(), nil
}

// listTraffic prints one page of traffic for the instance.
func listTraffic(ctx context.Context, target instanceEndpoint, asJSON bool, query string, stdout, stderr io.Writer) error {
	response, err := dialInstance(ctx, target, http.MethodGet, "/traffic?"+query, "", nil)
	if err != nil {
		return err
	}
	body := response.Body
	if err := rejectInstanceStatus("listing traffic", response, asJSON); err != nil {
		return err
	}
	if asJSON {
		if _, err := stdout.Write(body); err != nil {
			return err
		}
	} else {
		if err := writeTrafficListHuman(body, stdout, stderr); err != nil {
			return err
		}
	}
	return nil
}

// writeTrafficListHuman writes a tab-separated traffic page, then the next
// cursor, the previous cursor and the as_of bound on stderr when the body has
// them.
// A page that reports an incomplete traffic index also gets a notice on stderr;
// pages without an index field, such as Launchpad members, get none.
func writeTrafficListHuman(body []byte, stdout, stderr io.Writer) error {
	var page struct {
		Items []struct {
			ID         string `json:"id"`
			Number     int64  `json:"number"`
			Method     string `json:"method"`
			Host       string `json:"host"`
			Path       string `json:"path"`
			StatusCode int    `json:"status_code"`
			Length     string `json:"length"`

			ClientProtocol string `json:"client_protocol"`
			OriginProtocol string `json:"origin_protocol"`
			GRPCStatus     *int   `json:"grpc_status"`
		} `json:"items"`
		NextCursor *string `json:"next_cursor"`
		PrevCursor *string `json:"prev_cursor"`
		AsOf       *string `json:"as_of"`
		Index      *struct {
			Complete bool `json:"complete"`
		} `json:"index"`
		Source *jobNotice `json:"source"`
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return fmt.Errorf("decoding traffic list: %w", err)
	}

	table := newListTable(stdout, "#", "ID", "METHOD", "HOST", "PATH", "STATUS", "LENGTH", "PROTOCOL")
	for _, item := range page.Items {
		table.row(item.Number, item.ID, item.Method, item.Host, truncateText(item.Path, trafficPathDisplayLimit), statusCell(item.StatusCode, item.GRPCStatus), item.Length,
			protocolCell(item.ClientProtocol, item.OriginProtocol))
	}
	if err := table.flush(); err != nil {
		return err
	}
	if page.NextCursor != nil {
		fmt.Fprintf(stderr, "next_cursor=%s\n", *page.NextCursor)
	}
	if page.PrevCursor != nil {
		fmt.Fprintf(stderr, "prev_cursor=%s\n", *page.PrevCursor)
	}
	if page.AsOf != nil {
		fmt.Fprintf(stderr, "as_of=%s\n", *page.AsOf)
	}
	if page.Index != nil && !page.Index.Complete {
		fmt.Fprintln(stderr, "notice: the traffic index is still building; text results may be incomplete")
	}
	writeSourceNotice(stderr, page.Source)
	return nil
}

// statusCell is a pair's status code in a list, followed by a gRPC pair's
// grpc-status.
func statusCell(statusCode int, grpcStatus *int) string {
	if grpcStatus == nil {
		return fmt.Sprint(statusCode)
	}
	return fmt.Sprintf("%d (grpc %d)", statusCode, *grpcStatus)
}

// protocolCell is a pair's protocol in a list: the one protocol when both
// legs used it, otherwise the client's and the origin's.
func protocolCell(client, origin string) string {
	if client == origin || origin == "" {
		return client
	}
	return client + "->" + origin
}

// getTraffic prints one request/response pair.
func getTraffic(ctx context.Context, target instanceEndpoint, asJSON bool, id string, stdout io.Writer) error {
	id, err := parseServiceID(id)
	if err != nil {
		return err
	}
	response, err := dialInstance(ctx, target, http.MethodGet, "/traffic/"+id, "", nil)
	if err != nil {
		return err
	}
	if err := rejectInstanceStatus("getting traffic", response, asJSON); err != nil {
		return err
	}
	body := response.Body
	if asJSON {
		if _, err := stdout.Write(body); err != nil {
			return err
		}
	} else {
		if err := writeTrafficGetHuman(body, stdout); err != nil {
			return err
		}
	}
	return nil
}

// controlAPIError formats a control API failure.
// A JSON string error field is preferred over status. A message is appended when the API sends one.
// A query error's position is appended so it survives into the CLI error.
func controlAPIError(operation, status string, body []byte) error {
	var payload struct {
		Error    json.RawMessage `json:"error"`
		Message  string          `json:"message"`
		Position int             `json:"position"`
	}
	var message string
	if json.Unmarshal(body, &payload) == nil && json.Unmarshal(payload.Error, &message) == nil {
		if payload.Message != "" && payload.Position > 0 {
			return fmt.Errorf("%s: %s: %s at position %d", operation, message, payload.Message, payload.Position)
		}
		if payload.Message != "" {
			return fmt.Errorf("%s: %s: %s", operation, message, payload.Message)
		}
		return fmt.Errorf("%s: %s", operation, message)
	}
	return fmt.Errorf("%s: %s", operation, status)
}

// controlRefusal returns the error code and message of a control API
// refusal body, or empty strings when the body has none.
func controlRefusal(response instanceResponse) (code, message string) {
	var payload struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(response.Body, &payload) != nil {
		return "", ""
	}
	return payload.Error, payload.Message
}

// explainsRefusal reports whether a control API refusal tells the user what
// to fix, so it is shown in human mode too: a 400 with an error code and a
// message, such as invalid_query or invalid_cursor, a 404 whose message names
// what is missing, such as a pair a create links, or a 409 launch_pending,
// project_changed, rig_changed, rig_settings_changed, or
// newer_marasi_required.
func explainsRefusal(response instanceResponse) bool {
	code, message := controlRefusal(response)
	switch response.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound:
		return code != "" && message != ""
	case http.StatusConflict:
		return code == "launch_pending" || code == "project_changed" || code == "rig_changed" || code == "rig_settings_changed" ||
			code == "newer_marasi_required"
	case http.StatusInternalServerError:
		return code == "project_upgrade_failed" && message != ""
	}
	return false
}

// streamedDirectionLine is one direction of a pair's streamed state.
type streamedDirectionLine struct {
	Framing string  `json:"framing"`
	Ending  *string `json:"ending"`
}

// String is the direction's framing and its ending, or live while it has
// none: "grpc (complete)".
func (d streamedDirectionLine) String() string {
	ending := "live"
	if d.Ending != nil {
		ending = *d.Ending
	}
	return d.Framing + " (" + ending + ")"
}

// writeTrafficGetHuman writes one traffic pair as labeled fields and raw HTTP messages.
func writeTrafficGetHuman(body []byte, stdout io.Writer) error {
	var detail struct {
		ID       string          `json:"id"`
		Number   int64           `json:"number"`
		Note     string          `json:"note"`
		Metadata json.RawMessage `json:"metadata"`
		Request  struct {
			Scheme      string `json:"scheme"`
			Method      string `json:"method"`
			Host        string `json:"host"`
			Path        string `json:"path"`
			Raw         []byte `json:"raw"`
			RequestedAt string `json:"requested_at"`
		} `json:"request"`
		Response struct {
			Status      string `json:"status"`
			StatusCode  int    `json:"status_code"`
			ContentType string `json:"content_type"`
			Length      string `json:"length"`
			Raw         []byte `json:"raw"`
			RespondedAt string `json:"responded_at"`
		} `json:"response"`
		UpstreamProxy *struct {
			Name    string `json:"name"`
			Address string `json:"address"`
		} `json:"upstream_proxy"`
		ClientProtocol string `json:"client_protocol"`
		OriginProtocol string `json:"origin_protocol"`
		GRPCStatus     *int   `json:"grpc_status"`
		IndexCut       struct {
			RequestBody  bool `json:"request_body"`
			ResponseBody bool `json:"response_body"`
		} `json:"index_cut"`
		Streamed *struct {
			Request  *streamedDirectionLine `json:"request"`
			Response *streamedDirectionLine `json:"response"`
		} `json:"streamed"`
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		return fmt.Errorf("decoding traffic: %w", err)
	}

	fmt.Fprintf(stdout, "id: %s\n", detail.ID)
	fmt.Fprintf(stdout, "number: %d\n", detail.Number)
	fmt.Fprintf(stdout, "scheme: %s\n", detail.Request.Scheme)
	// An instance from before HTTP/2 sends no protocols.
	if detail.ClientProtocol != "" {
		fmt.Fprintf(stdout, "client_protocol: %s\n", detail.ClientProtocol)
		fmt.Fprintf(stdout, "origin_protocol: %s\n", detail.OriginProtocol)
	}
	if streamed := detail.Streamed; streamed != nil {
		var parts []string
		for _, d := range []struct {
			name      string
			direction *streamedDirectionLine
		}{{"request", streamed.Request}, {"response", streamed.Response}} {
			if d.direction != nil {
				parts = append(parts, d.name+" "+d.direction.String())
			}
		}
		fmt.Fprintf(stdout, "streamed: %s\n", strings.Join(parts, ", "))
	}
	fmt.Fprintf(stdout, "method: %s\n", detail.Request.Method)
	fmt.Fprintf(stdout, "host: %s\n", detail.Request.Host)
	fmt.Fprintf(stdout, "path: %s\n", detail.Request.Path)
	fmt.Fprintf(stdout, "requested_at: %s\n", detail.Request.RequestedAt)
	fmt.Fprintf(stdout, "status: %s\n", detail.Response.Status)
	fmt.Fprintf(stdout, "status_code: %d\n", detail.Response.StatusCode)
	if detail.GRPCStatus != nil {
		fmt.Fprintf(stdout, "grpc_status: %d\n", *detail.GRPCStatus)
	}
	fmt.Fprintf(stdout, "content_type: %s\n", detail.Response.ContentType)
	fmt.Fprintf(stdout, "length: %s\n", detail.Response.Length)
	fmt.Fprintf(stdout, "responded_at: %s\n", detail.Response.RespondedAt)
	// Only a body over the search index's 256 KB cap prints the line.
	var cut []string
	if detail.IndexCut.RequestBody {
		cut = append(cut, "request_body")
	}
	if detail.IndexCut.ResponseBody {
		cut = append(cut, "response_body")
	}
	if len(cut) > 0 {
		fmt.Fprintf(stdout, "index_cut: %s\n", strings.Join(cut, ", "))
	}
	// A pair with no response yet, or one captured before route
	// snapshots, has no route and prints no line.
	if route := detail.UpstreamProxy; route != nil {
		if route.Name == "" {
			fmt.Fprintln(stdout, "upstream_proxy: direct")
		} else {
			fmt.Fprintf(stdout, "upstream_proxy: %s (%s)\n", route.Name, route.Address)
		}
	}
	if detail.Note != "" {
		fmt.Fprintf(stdout, "note: %s\n", detail.Note)
	}
	var metadata map[string]any
	if err := json.Unmarshal(detail.Metadata, &metadata); err == nil && len(metadata) > 0 {
		fmt.Fprintf(stdout, "metadata: %s\n", detail.Metadata)
	}
	if err := writeTrafficRaw(stdout, "request", detail.Request.Raw); err != nil {
		return err
	}
	if utf8.Valid(detail.Request.Raw) && len(detail.Request.Raw) > 0 && detail.Request.Raw[len(detail.Request.Raw)-1] != '\n' {
		if _, err := fmt.Fprintln(stdout); err != nil {
			return err
		}
	}
	if detail.Response.StatusCode == -1 {
		fmt.Fprintln(stdout, "no response yet")
		return nil
	}
	return writeTrafficRaw(stdout, "response", detail.Response.Raw)
}

// writeTrafficRaw writes raw if it is valid UTF-8, otherwise a length note.
func writeTrafficRaw(stdout io.Writer, side string, raw []byte) error {
	if utf8.Valid(raw) {
		_, err := stdout.Write(raw)
		return err
	}
	_, err := fmt.Fprintf(stdout, "%s raw: %d bytes, not utf-8\n", side, len(raw))
	return err
}

func readTrafficMetadataUpdate(cmd *cobra.Command) ([]byte, error) {
	fileSet := cmd.Flags().Changed("file")
	stdinPresent, err := stdinIsPiped(cmd)
	if err != nil {
		return nil, err
	}
	if fileSet && stdinPresent {
		return nil, errors.New("traffic metadata update requires exactly one of --file or piped stdin")
	}
	if !fileSet && !stdinPresent {
		return nil, errors.New("traffic metadata update requires --file or piped stdin")
	}
	var raw []byte
	if fileSet {
		var err error
		raw, err = os.ReadFile(trafficMetadataUpdateFile)
		if err != nil {
			return nil, fmt.Errorf("reading metadata file: %w", err)
		}
	} else {
		var err error
		raw, err = io.ReadAll(cmd.InOrStdin())
		if err != nil {
			return nil, fmt.Errorf("reading metadata from stdin: %w", err)
		}
	}
	if len(raw) == 0 {
		return nil, errors.New("traffic metadata update requires a non-empty body")
	}
	return raw, nil
}
