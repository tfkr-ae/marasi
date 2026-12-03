package armory

import (
	"fmt"
	"strings"

	"github.com/tfkr-ae/marasi/stream"
)

// Quoting states of a message-form body, read byte by byte.
const (
	// outsideString is any place outside a string literal: between
	// fields, in a number, a comment or a hex literal.
	outsideString = 0
	// insideEscape is right after a backslash in a string literal.
	insideEscape = -1
)

// quotedString is the string literal a payload position sits inside.
type quotedString struct {
	// form is the form of the message the string is in: a protoscope
	// string, or a text-format string of a named message.
	form stream.Form
	// quote is the quote that opens and closes the string.
	quote byte
}

// quotedPositions reports, for each position, the quoted string it sits
// inside in a message-form body whose messages are protobuf, nil for one
// outside every string. literal is the template's text with every position
// at its fallback. A position that opens and closes in different places,
// such as inside a string and outside it, is refused with its number, line
// and column.
func quotedPositions(raw, literal string, framing stream.Framing, positions []markedPosition) ([]*quotedString, error) {
	quoted := make([]*quotedString, len(positions))
	if framing == stream.FramingNone || len(positions) == 0 {
		return quoted, nil
	}
	head, blank, _ := splitHead(literal)
	if blank == "" {
		return quoted, nil
	}
	if !requestSubject(head, nil).Protoscope() {
		return quoted, nil
	}
	states, strs := stringStates(literal, len(head)+len(blank))
	for number, position := range positions {
		opens, closes := states[position.start], states[position.end]
		if opens != closes || opens == insideEscape {
			line := strings.Count(raw[:position.marker], "\n") + 1
			column := position.marker - strings.LastIndex(raw[:position.marker], "\n")
			return nil, fmt.Errorf("payload position %d at line %d column %d must open and close inside the same quoted string, or both outside one", number, line, column)
		}
		if opens != outsideString {
			quoted[number] = &strs[opens-1]
		}
	}
	return quoted, nil
}

// stringStates is, for each offset of literal, the state a value put in
// there would be read in: outsideString, insideEscape, or the number of the
// string literal it is inside, with each string literal by number less
// one. Offsets before bodyStart are outside, and each separator line
// starts a new message outside any string. A protoscope message's strings
// are in double quotes, and its comments and hex literals hold none; a
// named message's are in double or single quotes, and its comments hold
// none.
func stringStates(literal string, bodyStart int) ([]int, []quotedString) {
	states := make([]int, len(literal)+1)
	var strs []quotedString
	state := outsideString
	comment, hexLiteral := false, false
	form := stream.FormProtoscope
	for index := bodyStart; index < len(literal); index++ {
		if index == bodyStart || literal[index-1] == '\n' {
			line, _, _ := strings.Cut(literal[index:], "\n")
			if separator, ok := separatorLine(line); ok {
				state, comment, hexLiteral = outsideString, false, false
				form = separator.form
			}
		}
		states[index] = state
		c := literal[index]
		switch {
		case state == insideEscape:
			state = len(strs)
		case state != outsideString:
			switch c {
			case '\\':
				state = insideEscape
			case strs[state-1].quote:
				state = outsideString
			}
		case comment:
			comment = c != '\n'
		case hexLiteral:
			hexLiteral = c != '`'
		case c == '#':
			comment = true
		case c == '`' && form == stream.FormProtoscope:
			hexLiteral = true
		case c == '"' || c == '\'' && form == stream.FormNamed:
			strs = append(strs, quotedString{form: form, quote: c})
			state = len(strs)
		}
	}
	states[len(literal)] = state
	return states, strs
}
