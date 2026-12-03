package protonamed

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/tfkr-ae/marasi/protoscope"
)

// maxDepth is how deep messages may nest in the text, protobuf's own
// recursion limit, so a text of many braces cannot exhaust the stack.
const maxDepth = 10000

// Encode is the bytes of text, a message of type md in the named form,
// re-encoded from md: the inverse of Decode, so encoding what Decode wrote
// gives bytes that decode equal. It reads protobuf's text format: fields
// by name, in any order, separated by whitespace, commas or semicolons; a
// message in braces or angle brackets, with an optional colon; a repeated
// field once per value or as a [list]; strings in double or single quotes
// with the text format's escapes, adjacent ones joined; numbers in decimal,
// 0x hex or 0 octal, floats with an optional f suffix, inf and nan; an enum
// value by name or number; # to the end of the line, a comment. A field md
// does not define is written in protoscope syntax (`99:VARINT 5`) and kept
// as the bytes it describes.
//
// Text that does not parse, or names a field or enum value md does not
// define, is refused with an error that wraps protoscope.ErrSyntax and
// names its line and column.
func Encode(text string, md protoreflect.MessageDescriptor) ([]byte, error) {
	return EncodeWith(text, md, nil)
}

// EncodeWith is Encode, resolving extensions through types, which may be
// nil.
func EncodeWith(text string, md protoreflect.MessageDescriptor, types *dynamicpb.Types) ([]byte, error) {
	p := &parser{text: text, line: 1, col: 1, types: types}
	message := dynamicpb.NewMessage(md)
	if err := p.fields(message, 0); err != nil {
		return nil, err
	}
	// AllowPartial lets a tester send a message without a required field.
	payload, err := proto.MarshalOptions{Deterministic: true, AllowPartial: true}.Marshal(message)
	if err != nil {
		return nil, p.errorf("%v", err)
	}
	return payload, nil
}

// parser reads the named form left to right.
type parser struct {
	text      string
	pos       int
	line, col int
	types     *dynamicpb.Types
	// depth is how many messages are open.
	depth int
}

// position is where a token starts.
type position struct{ line, col int }

func (p *parser) at() position { return position{p.line, p.col} }

func (p *parser) errorf(format string, args ...any) error {
	return p.at().errorf(format, args...)
}

func (at position) errorf(format string, args ...any) error {
	return fmt.Errorf("line %d column %d: %s: %w", at.line, at.col, fmt.Sprintf(format, args...), protoscope.ErrSyntax)
}

// advance moves past n bytes, keeping the line and column.
func (p *parser) advance(n int) {
	for _, c := range []byte(p.text[p.pos : p.pos+n]) {
		if c == '\n' {
			p.line, p.col = p.line+1, 1
		} else {
			p.col++
		}
	}
	p.pos += n
}

// skipSpace moves past whitespace and comments.
func (p *parser) skipSpace() {
	for p.pos < len(p.text) {
		switch c := p.text[p.pos]; {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
			p.advance(1)
		case c == '#':
			end := strings.IndexByte(p.text[p.pos:], '\n')
			if end < 0 {
				end = len(p.text) - p.pos
			}
			p.advance(end)
		default:
			return
		}
	}
}

// peek is the byte at the current position, 0 at the end.
func (p *parser) peek() byte {
	if p.pos == len(p.text) {
		return 0
	}
	return p.text[p.pos]
}

// consume moves past c when it is next, and reports whether it was.
func (p *parser) consume(c byte) bool {
	if p.peek() == c && c != 0 {
		p.advance(1)
		return true
	}
	return false
}

// word is the bare token at the current position: up to whitespace or a
// delimiter.
func (p *parser) word() string {
	end := p.pos
	for end < len(p.text) && !strings.ContainsRune(" \t\r\n\f\v,;:{}<>[]#\"'", rune(p.text[end])) {
		end++
	}
	return p.text[p.pos:end]
}

// protoscopeWord is the bare token at the current position as protoscope
// reads one.
func (p *parser) protoscopeWord() string {
	end := p.pos
	for end < len(p.text) && !strings.ContainsRune(" \t\r\n{}\"`#", rune(p.text[end])) {
		end++
	}
	return p.text[p.pos:end]
}

// closing is the byte that closes a message opened with open.
func closing(open byte) byte {
	if open == '<' {
		return '>'
	}
	return '}'
}

// fields reads m's fields until the end of the text, or until close when
// it is not 0.
func (p *parser) fields(m protoreflect.Message, close byte) error {
	set := map[protoreflect.FieldNumber]bool{}
	oneofs := map[protoreflect.FullName]bool{}
	for {
		p.skipSpace()
		switch c := p.peek(); {
		case p.pos == len(p.text):
			if close != 0 {
				return p.errorf("missing %c", close)
			}
			return nil
		case c == '}' || c == '>' || c == ']':
			if c != close {
				return p.errorf("unmatched %c", c)
			}
			p.advance(1)
			return nil
		}
		if err := p.field(m, set, oneofs); err != nil {
			return err
		}
		p.skipSpace()
		if !p.consume(',') {
			p.consume(';')
		}
	}
}

// field reads one field of m and its value. set holds the fields read so
// far and oneofs the oneofs with a member read, so neither is given twice.
func (p *parser) field(m protoreflect.Message, set map[protoreflect.FieldNumber]bool, oneofs map[protoreflect.FullName]bool) error {
	start := p.at()
	if c := p.peek(); c >= '0' && c <= '9' || strings.HasPrefix(p.text[p.pos:], "long-form:") {
		return p.unknown(m)
	}
	fd, err := p.fieldName(m.Descriptor())
	if err != nil {
		return err
	}
	if !fd.IsList() && !fd.IsMap() {
		if set[fd.Number()] {
			return start.errorf("%s is given twice", fd.TextName())
		}
		set[fd.Number()] = true
	}
	if od := fd.ContainingOneof(); od != nil && !od.IsSynthetic() {
		if oneofs[od.FullName()] {
			return start.errorf("%s is the second member of oneof %s given", fd.TextName(), od.Name())
		}
		oneofs[od.FullName()] = true
	}
	p.skipSpace()
	colon := p.consume(':')
	p.skipSpace()
	if kind := fd.Kind(); kind == protoreflect.MessageKind || kind == protoreflect.GroupKind {
		return p.messageValues(m, fd)
	}
	if !colon {
		return p.errorf("missing : after %s", fd.TextName())
	}
	if p.peek() == '[' {
		if !fd.IsList() {
			return p.errorf("%s is not repeated, so it takes no list", fd.TextName())
		}
		p.advance(1)
		list := m.Mutable(fd).List()
		return p.list(func() error {
			v, err := p.scalar(fd)
			if err == nil {
				list.Append(v)
			}
			return err
		})
	}
	v, err := p.scalar(fd)
	if err != nil {
		return err
	}
	if fd.IsList() {
		m.Mutable(fd).List().Append(v)
	} else {
		m.Set(fd, v)
	}
	return nil
}

// fieldName reads a field's name, an extension's full name in brackets,
// and finds the field md has by it.
func (p *parser) fieldName(md protoreflect.MessageDescriptor) (protoreflect.FieldDescriptor, error) {
	start := p.at()
	if p.consume('[') {
		end := strings.IndexByte(p.text[p.pos:], ']')
		if end < 0 {
			return nil, start.errorf("missing ]")
		}
		name := strings.TrimSpace(p.text[p.pos : p.pos+end])
		p.advance(end + 1)
		var xt protoreflect.ExtensionType
		if p.types != nil {
			xt, _ = p.types.FindExtensionByName(protoreflect.FullName(name))
		}
		if xt == nil || xt.TypeDescriptor().ContainingMessage().FullName() != md.FullName() {
			return nil, start.errorf("%s has no extension %s", md.FullName(), name)
		}
		return xt.TypeDescriptor(), nil
	}
	name := p.word()
	if name == "" {
		return nil, p.errorf("unexpected %q", p.peek())
	}
	fd := md.Fields().ByTextName(name)
	if fd == nil {
		// A group is also known by its field's lowercase name.
		if byName := md.Fields().ByName(protoreflect.Name(name)); byName != nil && byName.Kind() == protoreflect.GroupKind {
			fd = byName
		}
	}
	if fd == nil {
		return nil, p.errorf("%s has no field %s", md.FullName(), name)
	}
	p.advance(len(name))
	return fd, nil
}

// list reads a [list]'s comma-separated values with value, after its [.
func (p *parser) list(value func() error) error {
	p.skipSpace()
	if p.consume(']') {
		return nil
	}
	for {
		p.skipSpace()
		if err := value(); err != nil {
			return err
		}
		p.skipSpace()
		if p.consume(']') {
			return nil
		}
		if !p.consume(',') {
			return p.errorf("missing , or ] in a list")
		}
	}
}

// messageValues reads the message value, or [list] of them, of fd, a
// message, group or map field of m.
func (p *parser) messageValues(m protoreflect.Message, fd protoreflect.FieldDescriptor) error {
	if p.peek() == '[' {
		if !fd.IsList() && !fd.IsMap() {
			return p.errorf("%s is not repeated, so it takes no list", fd.TextName())
		}
		p.advance(1)
		return p.list(func() error { return p.messageValue(m, fd) })
	}
	return p.messageValue(m, fd)
}

// messageValue reads one message value of fd into m.
func (p *parser) messageValue(m protoreflect.Message, fd protoreflect.FieldDescriptor) error {
	open := p.peek()
	if open != '{' && open != '<' {
		return p.errorf("missing { after %s", fd.TextName())
	}
	if p.depth == maxDepth {
		return p.errorf("messages nested past %d levels", maxDepth)
	}
	p.advance(1)
	p.depth++
	defer func() { p.depth-- }()
	switch {
	case fd.IsMap():
		entry := dynamicpb.NewMessage(fd.Message())
		if err := p.fields(entry, closing(open)); err != nil {
			return err
		}
		keyField, valueField := fd.MapKey(), fd.MapValue()
		value := entry.Get(valueField)
		if valueField.Message() != nil {
			value = entry.Mutable(valueField)
		}
		m.Mutable(fd).Map().Set(entry.Get(keyField).MapKey(), value)
		return nil
	case fd.IsList():
		list := m.Mutable(fd).List()
		element := list.NewElement()
		if err := p.fields(element.Message(), closing(open)); err != nil {
			return err
		}
		list.Append(element)
		return nil
	}
	return p.fields(m.Mutable(fd).Message(), closing(open))
}

// unknown reads a field written in protoscope syntax, a tag and its value,
// and adds the bytes it describes to m's unknown fields.
func (p *parser) unknown(m protoreflect.Message) error {
	start, from := p.at(), p.pos
	p.longForm()
	tag := p.protoscopeWord()
	_, wire, ok := strings.Cut(tag, ":")
	if !ok {
		return p.errorf("bad tag %q", tag)
	}
	p.advance(len(tag))
	switch wire {
	case "VARINT", "I32", "I64":
		p.skipSpace()
		if wire == "VARINT" {
			p.longForm()
		}
		value := p.protoscopeWord()
		if value == "" {
			return p.errorf("missing the %s value", wire)
		}
		p.advance(len(value))
	case "LEN":
		p.skipSpace()
		p.longForm()
		if err := p.skipBraces(); err != nil {
			return err
		}
	}
	// protoscope reads the field where it stands, so its errors name
	// their line and column in the text.
	padded := strings.Repeat("\n", start.line-1) + strings.Repeat(" ", start.col-1) + p.text[from:p.pos]
	payload, err := protoscope.Encode(padded)
	if err != nil {
		return err
	}
	m.SetUnknown(append(m.GetUnknown(), payload...))
	return nil
}

// longForm moves past a protoscope long-form:N prefix and the space after
// it.
func (p *parser) longForm() {
	if word := p.protoscopeWord(); strings.HasPrefix(word, "long-form:") {
		p.advance(len(word))
		p.skipSpace()
	}
}

// skipBraces moves past a protoscope { ... } block, its strings, hex
// literals and comments included.
func (p *parser) skipBraces() error {
	if p.peek() != '{' {
		return p.errorf("missing { after LEN")
	}
	start, depth := p.at(), 0
	for p.pos < len(p.text) {
		switch c := p.text[p.pos]; c {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				p.advance(1)
				return nil
			}
		case '#':
			p.skipSpace()
			continue
		case '"', '`':
			end := p.pos + 1
			for end < len(p.text) && p.text[end] != c {
				if c == '"' && p.text[end] == '\\' {
					end++
				}
				end++
			}
			p.advance(min(end+1, len(p.text)) - p.pos)
			continue
		}
		p.advance(1)
	}
	return start.errorf("missing }")
}

// scalar reads one value of fd, a field that is not a message.
func (p *parser) scalar(fd protoreflect.FieldDescriptor) (protoreflect.Value, error) {
	start := p.at()
	switch fd.Kind() {
	case protoreflect.StringKind, protoreflect.BytesKind:
		s, err := p.strings()
		if err != nil {
			return protoreflect.Value{}, err
		}
		if fd.Kind() == protoreflect.BytesKind {
			return protoreflect.ValueOfBytes(s), nil
		}
		if enforceUTF8(fd) && !utf8.Valid(s) {
			return protoreflect.Value{}, start.errorf("%s is a string, which must be UTF-8", fd.TextName())
		}
		return protoreflect.ValueOfString(string(s)), nil
	}
	word := p.word()
	if word == "" {
		return protoreflect.Value{}, p.errorf("missing the value of %s", fd.TextName())
	}
	v, ok := scalarValue(fd, word)
	if !ok {
		return protoreflect.Value{}, start.errorf("%q is not a %s value of %s", word, kindName(fd), fd.TextName())
	}
	p.advance(len(word))
	return v, nil
}

// kindName is the kind of value fd takes, an enum's type name.
func kindName(fd protoreflect.FieldDescriptor) string {
	if fd.Kind() == protoreflect.EnumKind {
		return string(fd.Enum().FullName())
	}
	return fd.Kind().String()
}

// enforceUTF8 reports whether fd's strings must be UTF-8: a proto3 or
// editions field whose file says so.
func enforceUTF8(fd protoreflect.FieldDescriptor) bool {
	if fd, ok := fd.(interface{ EnforceUTF8() bool }); ok {
		return fd.EnforceUTF8()
	}
	return fd.ParentFile() != nil && fd.ParentFile().Syntax() == protoreflect.Proto3
}

// scalarValue is word as a value of fd, a field that is not a string,
// bytes or message.
func scalarValue(fd protoreflect.FieldDescriptor, word string) (protoreflect.Value, bool) {
	switch fd.Kind() {
	case protoreflect.BoolKind:
		switch word {
		case "true", "True", "t", "1":
			return protoreflect.ValueOfBool(true), true
		case "false", "False", "f", "0":
			return protoreflect.ValueOfBool(false), true
		}
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		if v, err := strconv.ParseInt(word, 0, 32); err == nil {
			return protoreflect.ValueOfInt32(int32(v)), true
		}
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		if v, err := strconv.ParseInt(word, 0, 64); err == nil {
			return protoreflect.ValueOfInt64(v), true
		}
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		if v, err := strconv.ParseUint(word, 0, 32); err == nil {
			return protoreflect.ValueOfUint32(uint32(v)), true
		}
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		if v, err := strconv.ParseUint(word, 0, 64); err == nil {
			return protoreflect.ValueOfUint64(v), true
		}
	case protoreflect.FloatKind:
		if f, ok := parseFloat(word, 32); ok {
			return protoreflect.ValueOfFloat32(float32(f)), true
		}
	case protoreflect.DoubleKind:
		if f, ok := parseFloat(word, 64); ok {
			return protoreflect.ValueOfFloat64(f), true
		}
	case protoreflect.EnumKind:
		if value := fd.Enum().Values().ByName(protoreflect.Name(word)); value != nil {
			return protoreflect.ValueOfEnum(value.Number()), true
		}
		if v, err := strconv.ParseInt(word, 0, 32); err == nil {
			return protoreflect.ValueOfEnum(protoreflect.EnumNumber(v)), true
		}
	}
	return protoreflect.Value{}, false
}

// parseFloat reads a float of bits: a decimal or integer with an optional
// f suffix, inf, infinity or nan in any case, negative or not.
func parseFloat(word string, bits int) (float64, bool) {
	number := word
	if lower := strings.ToLower(strings.TrimPrefix(word, "-")); !strings.HasPrefix(lower, "0x") && !strings.HasPrefix(lower, "inf") {
		number = strings.TrimSuffix(strings.TrimSuffix(word, "f"), "F")
	}
	// A finite number too large for bits is refused rather than read as
	// inf.
	f, err := strconv.ParseFloat(number, bits)
	return f, err == nil
}

// strings reads one or more adjacent quoted strings as the bytes they
// spell, joined.
func (p *parser) strings() ([]byte, error) {
	quote := p.peek()
	if quote != '"' && quote != '\'' {
		return nil, p.errorf("missing a quoted string")
	}
	var out []byte
	for quote == '"' || quote == '\'' {
		s, err := p.quoted(quote)
		if err != nil {
			return nil, err
		}
		out = append(out, s...)
		p.skipSpace()
		quote = p.peek()
	}
	return out, nil
}

// Unquote is the bytes s spells, one string in double or single quotes
// with the text format's escapes (Encode). A string that is not one
// quoted string is refused with an error wrapping protoscope.ErrSyntax.
func Unquote(s string) ([]byte, error) {
	p := &parser{text: s, line: 1, col: 1}
	if p.peek() != '"' && p.peek() != '\'' {
		return nil, p.errorf("missing a quoted string")
	}
	out, err := p.quoted(p.peek())
	if err != nil {
		return nil, err
	}
	if p.pos != len(s) {
		return nil, p.errorf("text after the string")
	}
	return out, nil
}

// Quote is s as a double-quoted text-format string that Unquote and
// Encode read back to s, in either quote: protoscope's quoting, which the
// text format reads, with a single quote escaped too.
func Quote(s []byte) string {
	return strings.ReplaceAll(protoscope.Quote(s), "'", `\'`)
}

// quoted reads the string in quote at the current position.
func (p *parser) quoted(quote byte) ([]byte, error) {
	start := p.at()
	var out []byte
	i := p.pos + 1
	for i < len(p.text) {
		c := p.text[i]
		switch c {
		case quote:
			p.advance(i + 1 - p.pos)
			return out, nil
		case '\n':
			return nil, start.errorf("unterminated string")
		case '\\':
			s, n, ok := unescape(p.text[i:])
			if !ok {
				p.advance(i - p.pos)
				return nil, p.errorf("bad escape in a string")
			}
			out = append(out, s...)
			i += n
		default:
			out = append(out, c)
			i++
		}
	}
	return nil, start.errorf("unterminated string")
}

// unescape is the bytes the escape at the start of s spells and its
// length: \a \b \f \n \r \t \v \\ \' \" \?, \NNN octal, \xH or \xHH hex,
// and \uXXXX or \UXXXXXXXX as UTF-8.
func unescape(s string) ([]byte, int, bool) {
	if len(s) < 2 {
		return nil, 0, false
	}
	switch c := s[1]; c {
	case 'a':
		return []byte{'\a'}, 2, true
	case 'b':
		return []byte{'\b'}, 2, true
	case 'f':
		return []byte{'\f'}, 2, true
	case 'n':
		return []byte{'\n'}, 2, true
	case 'r':
		return []byte{'\r'}, 2, true
	case 't':
		return []byte{'\t'}, 2, true
	case 'v':
		return []byte{'\v'}, 2, true
	case '\\', '\'', '"', '?':
		return []byte{c}, 2, true
	case '0', '1', '2', '3', '4', '5', '6', '7':
		n := 2
		for n < 4 && n < len(s) && s[n] >= '0' && s[n] <= '7' {
			n++
		}
		v, err := strconv.ParseUint(s[1:n], 8, 16)
		if err != nil || v > 0xff {
			return nil, 0, false
		}
		return []byte{byte(v)}, n, true
	case 'x', 'X':
		n := 2
		for n < 4 && n < len(s) && isHex(s[n]) {
			n++
		}
		if n == 2 {
			return nil, 0, false
		}
		v, _ := strconv.ParseUint(s[2:n], 16, 8)
		return []byte{byte(v)}, n, true
	case 'u', 'U':
		digits := 4
		if c == 'U' {
			digits = 8
		}
		if len(s) < 2+digits {
			return nil, 0, false
		}
		v, err := strconv.ParseUint(s[2:2+digits], 16, 32)
		if err != nil || !utf8.ValidRune(rune(v)) {
			return nil, 0, false
		}
		return utf8.AppendRune(nil, rune(v)), 2 + digits, true
	}
	return nil, 0, false
}

func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}
