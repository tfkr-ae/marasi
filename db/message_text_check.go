package db

import (
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"unicode/utf8"

	"modernc.org/sqlite"
)

const (
	// wsMessageTextCheckFunction settles candidate WebSocket messages for
	// repeated-trigram text queries over message_index, matching against the
	// exact text produced by messageIndexColumn.webSocketText.
	//
	// ws_message_text_check(payload, metadata, column, term) returns 1 on
	// match, 0 on definite miss, and NULL when non-ASCII case folding requires
	// FTS5 to settle that row. column is "payload", "metadata", or "" for both.
	wsMessageTextCheckFunction = "ws_message_text_check"

	// wsMessageRegexCheckFunction settles candidate WebSocket messages for
	// regex(payload, "<pattern>") and regex(websocket_message, "<pattern>")
	// queries over message_index, running the compiled pattern over the exact
	// text produced by messageIndexColumn.webSocketText.
	wsMessageRegexCheckFunction = "ws_message_regex_check"

	// streamMessageTextCheckFunction checks a repeated-trigram text term
	// against the indexed payload (including protobuf text form) and metadata
	// text of a stream message.
	streamMessageTextCheckFunction = "stream_message_text_check"

	// streamMessageRegexCheckFunction checks a compiled RE2 pattern against
	// the indexed payload (including protobuf text form) and metadata text of
	// a stream message.
	streamMessageRegexCheckFunction = "stream_message_regex_check"
)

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

func parseMessageIndexColumns(column string) ([]messageIndexColumn, error) {
	if column == "" {
		return messageIndexColumns, nil
	}
	one, ok := parseMessageIndexColumn(column)
	if !ok {
		return nil, fmt.Errorf("unknown message index column %q", column)
	}
	return []messageIndexColumn{one}, nil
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

func sqlStringArg(v driver.Value) string {
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	default:
		return ""
	}
}

func sqlBoolArg(v driver.Value) bool {
	switch b := v.(type) {
	case bool:
		return b
	case int64:
		return b != 0
	default:
		return false
	}
}

func parseStreamMessageTextInput(args []driver.Value) streamMessageTextInput {
	return streamMessageTextInput{
		Payload:             rawMessage(args[0]),
		Compressed:          sqlBoolArg(args[1]),
		Direction:           sqlStringArg(args[2]),
		Metadata:            driverNullString(args[3]),
		RequestRaw:          rawMessage(args[4]),
		ResponseRaw:         rawMessage(args[5]),
		ResponseContentType: sqlStringArg(args[6]),
	}
}

func textCheckDriverResult(match, known bool, err error) (driver.Value, error) {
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
}

func messageTextCheck(funcName, column, term string, textOf func(messageIndexColumn) (any, error)) (match, known bool, err error) {
	if !utf8.ValidString(term) {
		return false, false, nil
	}
	columns, err := parseMessageIndexColumns(column)
	if err != nil {
		return false, false, fmt.Errorf("checking %s: %w", funcName, err)
	}
	needle, final := foldASCII(term)
	for _, c := range columns {
		raw, textErr := textOf(c)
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

func messageRegexCheck(funcName, column string, pattern driver.Value, textOf func(messageIndexColumn) (any, error)) (driver.Value, error) {
	columns, err := parseMessageIndexColumns(column)
	if err != nil {
		return nil, fmt.Errorf("checking %s: %w", funcName, err)
	}
	for _, c := range columns {
		text, textErr := textOf(c)
		if textErr != nil {
			// A row with malformed metadata was never indexed; treat as no text.
			text = nil
		}
		matched, err := queryRegexpMatch(funcName, text, pattern)
		if err != nil {
			return nil, err
		}
		if matched == int64(1) {
			return int64(1), nil
		}
	}
	return int64(0), nil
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
		match, known, err := messageTextCheck(wsMessageTextCheckFunction, column, term, func(c messageIndexColumn) (any, error) {
			return c.webSocketText(payload, metadata)
		})
		return textCheckDriverResult(match, known, err)
	})

	sqlite.MustRegisterDeterministicScalarFunction(wsMessageRegexCheckFunction, 4, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		payload := rawMessage(args[0])
		metadata := driverNullString(args[1])
		column, ok := args[2].(string)
		if !ok {
			return nil, fmt.Errorf("checking %s: column is %T, not text", wsMessageRegexCheckFunction, args[2])
		}
		return messageRegexCheck(wsMessageRegexCheckFunction, column, args[3], func(c messageIndexColumn) (any, error) {
			return c.webSocketText(payload, metadata)
		})
	})

	sqlite.MustRegisterDeterministicScalarFunction(streamMessageTextCheckFunction, 9, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		in := parseStreamMessageTextInput(args)
		column, ok := args[7].(string)
		if !ok {
			return nil, fmt.Errorf("%s: column is %T, not text", streamMessageTextCheckFunction, args[7])
		}
		term, ok := args[8].(string)
		if !ok {
			return nil, fmt.Errorf("%s: term is %T, not text", streamMessageTextCheckFunction, args[8])
		}
		match, known, err := messageTextCheck(streamMessageTextCheckFunction, column, term, func(c messageIndexColumn) (any, error) {
			return c.streamText(in)
		})
		return textCheckDriverResult(match, known, err)
	})

	sqlite.MustRegisterDeterministicScalarFunction(streamMessageRegexCheckFunction, 9, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		in := parseStreamMessageTextInput(args)
		column, ok := args[7].(string)
		if !ok {
			return nil, fmt.Errorf("%s: column is %T, not text", streamMessageRegexCheckFunction, args[7])
		}
		return messageRegexCheck(streamMessageRegexCheckFunction, column, args[8], func(c messageIndexColumn) (any, error) {
			return c.streamText(in)
		})
	})
}
