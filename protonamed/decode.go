// Package protonamed is Marasi's codec between protobuf's wire format and
// the protobuf named form (GLOSSARY): protobuf's text format, which names
// each field from the message type, extended so a field number the type
// does not define is written in protoscope syntax (`99:VARINT 5`) and kept.
//
// It is Marasi's own printer rather than prototext, whose output is
// deliberately unstable and which cannot write unknown fields so they can
// be edited and kept. See
// docs/adr/2026-12-03-protobuf-schemas-decode-by-name-per-project.md.
package protonamed

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/tfkr-ae/marasi/protoscope"
)

// ErrNotMessage means the bytes do not parse as a message of the type, so
// the caller shows the protobuf text form instead.
var ErrNotMessage = errors.New("the bytes are not a message of the type")

// indentUnit indents a nested message by one level, as protoscope does.
const indentUnit = "  "

// Decode is payload, a message of type md, in the named form: one field per
// line in declaration order, then extensions by number, then the fields md
// does not define in protoscope syntax; nested messages are indented in
// braces. Bytes that do not parse against md fail with ErrNotMessage.
func Decode(payload []byte, md protoreflect.MessageDescriptor) (string, error) {
	return DecodeWith(payload, md, nil)
}

// DecodeWith is Decode, resolving extensions through types, which may be
// nil.
func DecodeWith(payload []byte, md protoreflect.MessageDescriptor, types *dynamicpb.Types) (string, error) {
	message := dynamicpb.NewMessage(md)
	options := proto.UnmarshalOptions{}
	if types != nil {
		options.Resolver = types
	} else {
		options.Resolver = emptyResolver{}
	}
	if err := options.Unmarshal(payload, message); err != nil {
		return "", fmt.Errorf("%w: %w", ErrNotMessage, err)
	}
	var b strings.Builder
	writeMessage(&b, message, 0)
	return b.String(), nil
}

// emptyResolver resolves no extensions, so they stay unknown fields rather
// than being looked up in the program's own registry.
type emptyResolver struct{}

func (emptyResolver) FindExtensionByName(protoreflect.FullName) (protoreflect.ExtensionType, error) {
	return nil, protoregistry.NotFound
}

func (emptyResolver) FindExtensionByNumber(protoreflect.FullName, protoreflect.FieldNumber) (protoreflect.ExtensionType, error) {
	return nil, protoregistry.NotFound
}

// writeMessage writes m's fields at level.
func writeMessage(b *strings.Builder, m protoreflect.Message, level int) {
	fields := m.Descriptor().Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		if m.Has(fd) {
			writeField(b, fd, m.Get(fd), level)
		}
	}
	var extensions []protoreflect.FieldDescriptor
	m.Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		if fd.IsExtension() {
			extensions = append(extensions, fd)
		}
		return true
	})
	slices.SortFunc(extensions, func(a, b protoreflect.FieldDescriptor) int { return cmp.Compare(a.Number(), b.Number()) })
	for _, fd := range extensions {
		writeField(b, fd, m.Get(fd), level)
	}
	if unknown := m.GetUnknown(); len(unknown) > 0 {
		indent := strings.Repeat(indentUnit, level)
		for line := range strings.SplitSeq(strings.TrimSuffix(protoscope.Decode(unknown), "\n"), "\n") {
			b.WriteString(indent + line + "\n")
		}
	}
}

// writeField writes every value of fd, one line or block each.
func writeField(b *strings.Builder, fd protoreflect.FieldDescriptor, v protoreflect.Value, level int) {
	name := fieldName(fd)
	switch {
	case fd.IsMap():
		writeMap(b, fd, name, v.Map(), level)
	case fd.IsList():
		list := v.List()
		for i := range list.Len() {
			writeValue(b, fd, name, list.Get(i), level)
		}
	default:
		writeValue(b, fd, name, v, level)
	}
}

// fieldName is how the text format names fd: an extension by its full name
// in brackets, a group by its message's name, any other field by its name.
func fieldName(fd protoreflect.FieldDescriptor) string {
	switch {
	case fd.IsExtension():
		return "[" + string(fd.FullName()) + "]"
	case fd.Kind() == protoreflect.GroupKind && strings.ToLower(string(fd.Message().Name())) == string(fd.Name()):
		return string(fd.Message().Name())
	}
	return string(fd.Name())
}

// writeMap writes a map's entries sorted by key, each as a message with a
// key and a value field, as the text format does.
func writeMap(b *strings.Builder, fd protoreflect.FieldDescriptor, name string, m protoreflect.Map, level int) {
	type entry struct {
		key   protoreflect.MapKey
		value protoreflect.Value
	}
	entries := make([]entry, 0, m.Len())
	m.Range(func(key protoreflect.MapKey, value protoreflect.Value) bool {
		entries = append(entries, entry{key, value})
		return true
	})
	slices.SortFunc(entries, func(a, b entry) int { return compareKeys(a.key, b.key) })
	indent := strings.Repeat(indentUnit, level)
	keyField, valueField := fd.MapKey(), fd.MapValue()
	for _, e := range entries {
		b.WriteString(indent + name + " {\n")
		writeValue(b, keyField, string(keyField.Name()), e.key.Value(), level+1)
		writeValue(b, valueField, string(valueField.Name()), e.value, level+1)
		b.WriteString(indent + "}\n")
	}
}

// compareKeys orders map keys: false before true, numbers by value,
// strings by bytes.
func compareKeys(a, b protoreflect.MapKey) int {
	switch x := a.Interface().(type) {
	case bool:
		y := b.Bool()
		switch {
		case x == y:
			return 0
		case !x:
			return -1
		}
		return 1
	case int32, int64:
		return cmp.Compare(a.Int(), b.Int())
	case uint32, uint64:
		return cmp.Compare(a.Uint(), b.Uint())
	}
	return strings.Compare(a.String(), b.String())
}

// writeValue writes one value of fd as "name: value", or "name {…}" for a
// message.
func writeValue(b *strings.Builder, fd protoreflect.FieldDescriptor, name string, v protoreflect.Value, level int) {
	indent := strings.Repeat(indentUnit, level)
	if kind := fd.Kind(); kind == protoreflect.MessageKind || kind == protoreflect.GroupKind {
		b.WriteString(indent + name + " {\n")
		writeMessage(b, v.Message(), level+1)
		b.WriteString(indent + "}\n")
		return
	}
	b.WriteString(indent + name + ": " + scalarText(fd, v) + "\n")
}

// scalarText is a scalar value as the text format writes it.
func scalarText(fd protoreflect.FieldDescriptor, v protoreflect.Value) string {
	switch fd.Kind() {
	case protoreflect.BoolKind:
		return strconv.FormatBool(v.Bool())
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		return strconv.FormatInt(v.Int(), 10)
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind, protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		return strconv.FormatUint(v.Uint(), 10)
	case protoreflect.FloatKind:
		return floatText(v.Float(), 32)
	case protoreflect.DoubleKind:
		return floatText(v.Float(), 64)
	case protoreflect.StringKind:
		return protoscope.Quote([]byte(v.String()))
	case protoreflect.BytesKind:
		return protoscope.Quote(v.Bytes())
	case protoreflect.EnumKind:
		if value := fd.Enum().Values().ByNumber(v.Enum()); value != nil {
			return string(value.Name())
		}
		return strconv.FormatInt(int64(v.Enum()), 10)
	}
	return ""
}

// floatText is f as the text format writes a float of bits: the shortest
// decimal that reads back as f, or inf, -inf or nan.
func floatText(f float64, bits int) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsNaN(f):
		return "nan"
	}
	return strconv.FormatFloat(f, 'g', -1, bits)
}
