package db

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"unicode/utf8"

	"modernc.org/sqlite"
)

// wsMessageTextCheckFunction settles candidate WebSocket messages for
// repeated-trigram text queries over message_index, matching against the exact
// text produced by messageIndexColumn.webSocketText.
//
// ws_message_text_check(payload, metadata, column, term) returns 1 on match,
// 0 on definite miss, and NULL when non-ASCII case folding requires FTS5 to
// settle that row. column is "payload", "metadata", or "" for both.
const wsMessageTextCheckFunction = "ws_message_text_check"

// wsMessageRegexCheckFunction settles candidate WebSocket messages for
// regex(payload, "<pattern>") queries over message_index, running the compiled
// pattern over the exact text produced by messageIndexColumn.webSocketText.
//
// ws_message_regex_check(payload, metadata, column, pattern) returns 1 when
// the indexed text matches pattern and 0 otherwise.
const wsMessageRegexCheckFunction = "ws_message_regex_check"

// streamMessageTextCheckFunction settles candidate stream messages for
// repeated-trigram text queries over message_index, matching against the exact
// text produced by messageIndexColumn.streamText.
//
// stream_message_text_check(payload, compressed, direction, metadata,
// request_raw, response_raw, response_content_type, column, term) returns 1 on
// match, 0 on definite miss, and NULL when non-ASCII case folding requires FTS5
// to settle that row. column is "payload", "metadata", or "" for both.
const streamMessageTextCheckFunction = "stream_message_text_check"

// streamMessageRegexCheckFunction settles candidate stream messages for
// regex(payload, "<pattern>") queries over message_index, running the compiled
// pattern over the exact text produced by messageIndexColumn.streamText.
//
// stream_message_regex_check(payload, compressed, direction, metadata,
// request_raw, response_raw, response_content_type, column, pattern) returns 1
// when the indexed text matches pattern and 0 otherwise.
const streamMessageRegexCheckFunction = "stream_message_regex_check"

var messageIndexColumns = []messageIndexColumn{messagePayloadColumn, messageMetadataColumn}

func parseMessageIndexColumn(name string) (messageIndexColumn, bool) {
	switch messageIndexColumn(name) {
	case messagePayloadColumn:
		return messagePayloadColumn, true
	case messageMetadataColumn:
		return messageMetadataColumn, true
	default:
		return "", false
	}
}

func driverNullString(v driver.Value) sql.NullString {
	switch s := v.(type) {
	case string:
		return sql.NullString{String: s, Valid: true}
	case []byte:
		return sql.NullString{String: string(s), Valid: true}
	default:
		return sql.NullString{}
	}
}

func driverBool(v driver.Value) bool {
	switch b := v.(type) {
	case bool:
		return b
	case int64:
		return b != 0
	default:
		return false
	}
}

func init() {
	sqlite.MustRegisterDeterministicScalarFunction(wsMessageTextCheckFunction, 4, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		payload := rawMessage(args[0])
		metadata := driverNullString(args[1])
		column, ok := args[2].(string)
		if !ok {
			return nil, fmt.Errorf("%s: column is %T, not text", wsMessageTextCheckFunction, args[2])
		}
		term, ok := args[3].(string)
		if !ok {
			return nil, fmt.Errorf("%s: term is %T, not text", wsMessageTextCheckFunction, args[3])
		}
		match, known, err := webSocketMessageTextCheck(payload, metadata, column, term)
		switch {
		case err != nil:
			return nil, err
		case !known:
			return nil, nil
		case match:
			return int64(1), nil
		default:
			return int64(0), nil
		}
	})

	sqlite.MustRegisterDeterministicScalarFunction(wsMessageRegexCheckFunction, 4, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		payload := rawMessage(args[0])
		metadata := driverNullString(args[1])
		name, _ := args[2].(string)
		column, ok := parseMessageIndexColumn(name)
		if !ok {
			return nil, fmt.Errorf("checking %s: unknown column %v", wsMessageRegexCheckFunction, args[2])
		}
		text, err := column.webSocketText(payload, metadata)
		if err != nil {
			// A row with malformed metadata was never indexed; treat as no text.
			text = nil
		}
		return queryRegexpMatch(wsMessageRegexCheckFunction, text, args[3])
	})

	sqlite.MustRegisterDeterministicScalarFunction(streamMessageTextCheckFunction, 9, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		payload := rawMessage(args[0])
		compressed := driverBool(args[1])
		direction, _ := args[2].(string)
		metadata := driverNullString(args[3])
		requestRaw := rawMessage(args[4])
		responseRaw := rawMessage(args[5])
		responseContentType := driverNullString(args[6]).String
		column, ok := args[7].(string)
		if !ok {
			return nil, fmt.Errorf("%s: column is %T, not text", streamMessageTextCheckFunction, args[7])
		}
		term, ok := args[8].(string)
		if !ok {
			return nil, fmt.Errorf("%s: term is %T, not text", streamMessageTextCheckFunction, args[8])
		}
		match, known, err := streamMessageTextCheck(payload, compressed, direction, metadata, requestRaw, responseRaw, responseContentType, column, term)
		switch {
		case err != nil:
			return nil, err
		case !known:
			return nil, nil
		case match:
			return int64(1), nil
		default:
			return int64(0), nil
		}
	})

	sqlite.MustRegisterDeterministicScalarFunction(streamMessageRegexCheckFunction, 9, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		payload := rawMessage(args[0])
		compressed := driverBool(args[1])
		direction, _ := args[2].(string)
		metadata := driverNullString(args[3])
		requestRaw := rawMessage(args[4])
		responseRaw := rawMessage(args[5])
		responseContentType := driverNullString(args[6]).String
		name, _ := args[7].(string)
		column, ok := parseMessageIndexColumn(name)
		if !ok {
			return nil, fmt.Errorf("checking %s: unknown column %v", streamMessageRegexCheckFunction, args[7])
		}
		text, err := column.streamText(payload, compressed, direction, metadata, requestRaw, responseRaw, responseContentType)
		if err != nil {
			// A row with malformed metadata was never indexed; treat as no text.
			text = nil
		}
		return queryRegexpMatch(streamMessageRegexCheckFunction, text, args[8])
	})
}

func webSocketMessageTextCheck(payload []byte, metadata sql.NullString, column, term string) (match, known bool, err error) {
	if !utf8.ValidString(term) {
		return false, false, nil
	}
	columns := messageIndexColumns
	if column != "" {
		one, ok := parseMessageIndexColumn(column)
		if !ok {
			return false, false, fmt.Errorf("checking %s: unknown column %q", wsMessageTextCheckFunction, column)
		}
		columns = []messageIndexColumn{one}
	}
	needle, final := foldASCII(term)
	for _, c := range columns {
		raw, textErr := c.webSocketText(payload, metadata)
		if textErr != nil {
			continue
		}
		text, _ := raw.(string)
		folded, ascii := foldASCII(text)
		if strings.Contains(folded, needle) {
			return true, true, nil
		}
		final = final && ascii
	}
	return false, final, nil
}

func streamMessageTextCheck(
	payload []byte,
	compressed bool,
	direction string,
	metadata sql.NullString,
	requestRaw, responseRaw []byte,
	responseContentType, column, term string,
) (match, known bool, err error) {
	if !utf8.ValidString(term) {
		return false, false, nil
	}
	columns := messageIndexColumns
	if column != "" {
		one, ok := parseMessageIndexColumn(column)
		if !ok {
			return false, false, fmt.Errorf("checking %s: unknown column %q", streamMessageTextCheckFunction, column)
		}
		columns = []messageIndexColumn{one}
	}
	needle, final := foldASCII(term)
	for _, c := range columns {
		raw, textErr := c.streamText(payload, compressed, direction, metadata, requestRaw, responseRaw, responseContentType)
		if textErr != nil {
			continue
		}
		text, _ := raw.(string)
		folded, ascii := foldASCII(text)
		if strings.Contains(folded, needle) {
			return true, true, nil
		}
		final = final && ascii
	}
	return false, final, nil
}
