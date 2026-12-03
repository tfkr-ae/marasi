package protonamed_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/tfkr-ae/marasi/protonamed"
	"github.com/tfkr-ae/marasi/protoscope"
)

// legacyFile is legacy.proto, a proto2 file with a group, unpacked and
// packed repeated fields, every scalar kind and an extension:
//
//	syntax = "proto2";
//	package legacy;
//	message Kinds {
//	  optional int32 i32 = 1; optional int64 i64 = 2; optional uint32 u32 = 3;
//	  optional uint64 u64 = 4; optional sint32 s32 = 5; optional sint64 s64 = 6;
//	  optional fixed32 f32 = 7; optional fixed64 f64 = 8; optional sfixed32 sf32 = 9;
//	  optional sfixed64 sf64 = 10; optional float fl = 11; optional double db = 12;
//	  optional bool ok = 13; optional string s = 14; optional bytes b = 15;
//	  repeated int32 loose = 16; repeated int32 tight = 17 [packed = true];
//	  optional group Item = 18 { optional string label = 1; }
//	  extensions 100 to 199;
//	}
//	extend Kinds { optional string note = 100; }
const legacyFile = `
name: "legacy.proto" package: "legacy" syntax: "proto2"
message_type { name: "Kinds"
  field { name: "i32" number: 1 label: LABEL_OPTIONAL type: TYPE_INT32 }
  field { name: "i64" number: 2 label: LABEL_OPTIONAL type: TYPE_INT64 }
  field { name: "u32" number: 3 label: LABEL_OPTIONAL type: TYPE_UINT32 }
  field { name: "u64" number: 4 label: LABEL_OPTIONAL type: TYPE_UINT64 }
  field { name: "s32" number: 5 label: LABEL_OPTIONAL type: TYPE_SINT32 }
  field { name: "s64" number: 6 label: LABEL_OPTIONAL type: TYPE_SINT64 }
  field { name: "f32" number: 7 label: LABEL_OPTIONAL type: TYPE_FIXED32 }
  field { name: "f64" number: 8 label: LABEL_OPTIONAL type: TYPE_FIXED64 }
  field { name: "sf32" number: 9 label: LABEL_OPTIONAL type: TYPE_SFIXED32 }
  field { name: "sf64" number: 10 label: LABEL_OPTIONAL type: TYPE_SFIXED64 }
  field { name: "fl" number: 11 label: LABEL_OPTIONAL type: TYPE_FLOAT }
  field { name: "db" number: 12 label: LABEL_OPTIONAL type: TYPE_DOUBLE }
  field { name: "ok" number: 13 label: LABEL_OPTIONAL type: TYPE_BOOL }
  field { name: "s" number: 14 label: LABEL_OPTIONAL type: TYPE_STRING }
  field { name: "b" number: 15 label: LABEL_OPTIONAL type: TYPE_BYTES }
  field { name: "loose" number: 16 label: LABEL_REPEATED type: TYPE_INT32 }
  field { name: "tight" number: 17 label: LABEL_REPEATED type: TYPE_INT32 options { packed: true } }
  field { name: "item" number: 18 label: LABEL_OPTIONAL type: TYPE_GROUP type_name: ".legacy.Kinds.Item" }
  nested_type { name: "Item"
    field { name: "label" number: 1 label: LABEL_OPTIONAL type: TYPE_STRING }
  }
  extension_range { start: 100 end: 200 }
}
extension { name: "note" number: 100 label: LABEL_OPTIONAL type: TYPE_STRING extendee: ".legacy.Kinds" }
`

// legacy is legacy.proto's Kinds and the types that resolve its extension.
func legacy(t *testing.T) (protoreflect.MessageDescriptor, *dynamicpb.Types) {
	t.Helper()
	var fd descriptorpb.FileDescriptorProto
	if err := prototext.Unmarshal([]byte(legacyFile), &fd); err != nil {
		t.Fatal(err)
	}
	file, err := protodesc.NewFile(&fd, nil)
	if err != nil {
		t.Fatal(err)
	}
	return file.Messages().ByName("Kinds"), dynamicpb.NewTypes(newFiles(t, file))
}

func TestEncode(t *testing.T) {
	t.Parallel()

	all := message(t, "All")
	for _, test := range []struct {
		name string
		text string
		want []byte
	}{
		{
			name: "should encode nothing for empty text",
			text: "",
			want: nil,
		},
		{
			name: "should encode named scalars by their field numbers",
			text: "name: \"hi\"\nid: 150\nbig: 7\n",
			want: []byte{0x0a, 0x02, 'h', 'i', 0x10, 0x96, 0x01, 0x60, 0x07},
		},
		{
			name: "should take fields on one line, separated by commas or semicolons, in any order",
			text: `big: 7, id: 150; name: "hi"`,
			want: []byte{0x0a, 0x02, 'h', 'i', 0x10, 0x96, 0x01, 0x60, 0x07},
		},
		{
			name: "should encode a nested message with or without a colon, in braces or angle brackets",
			text: "inner: { ok: true next < ok: true > }",
			want: []byte{0x1a, 0x06, 0x08, 0x01, 0x12, 0x02, 0x08, 0x01},
		},
		{
			name: "should pack a repeated scalar of a proto3 type, written one per line or as a list",
			text: "nums: 1\nnums: [2, 3]",
			want: []byte{0x22, 0x03, 0x01, 0x02, 0x03},
		},
		{
			name: "should encode an enum value by name or by number",
			text: "color: GREEN",
			want: []byte{0x28, 0x01},
		},
		{
			name: "should encode an enum value the schema does not define by its number",
			text: "color: 9",
			want: []byte{0x28, 0x09},
		},
		{
			name: "should encode a map entry as a message with a key and a value",
			text: `counts { key: "a" value: 1 }`,
			want: []byte{0x32, 0x05, 0x0a, 0x01, 'a', 0x10, 0x01},
		},
		{
			name: "should read escapes, octal, adjacent strings and single quotes in a string",
			text: `data: "\x00\377" name: 'a"' "\n"`,
			want: []byte{0x0a, 0x03, 'a', '"', '\n', 0x3a, 0x02, 0x00, 0xff},
		},
		{
			name: "should encode a field the schema does not define as its protoscope text",
			text: "name: \"x\"\n99:VARINT 5\n",
			want: []byte{0x0a, 0x01, 'x', 0x98, 0x06, 0x05},
		},
		{
			name: "should keep an unknown field of a nested message at its depth",
			text: "inner { next { 7:LEN {\"q\"} } }",
			want: []byte{0x1a, 0x05, 0x12, 0x03, 0x3a, 0x01, 'q'},
		},
		{
			name: "should write a number as hex, negative, or a float with a suffix",
			text: "mask: 0x10 delta: -2 f: 0.25f ratio: -inf",
			want: append([]byte{0x41, 0, 0, 0, 0, 0, 0, 0xf0, 0xff},
				0x48, 0x03, 0x55, 0x10, 0, 0, 0, 0x5d, 0, 0, 0x80, 0x3e),
		},
		{
			name: "should skip a comment",
			text: "# the caller\nid: 1 # one\n",
			want: []byte{0x10, 0x01},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := protonamed.Encode(test.text, all)
			if err != nil || !bytes.Equal(got, test.want) {
				t.Fatalf("\nwanted:\n%x\ngot:\n%x %v", test.want, got, err)
			}
		})
	}
}

func TestEncodeRefusesText(t *testing.T) {
	t.Parallel()

	all := message(t, "All")
	for _, test := range []struct {
		name string
		text string
		// at is the "line L column C" of the error.
		at string
	}{
		{"should refuse a field the type does not have", "name: \"x\"\n  role: 1\n", "line 2 column 3"},
		{"should refuse a value of the wrong kind", "id: \"x\"", "line 1 column 5"},
		{"should refuse an integer out of range", "nums: 3000000000", "line 1 column 7"},
		{"should refuse an enum name the type does not define", "color: BLUE", "line 1 column 8"},
		{"should refuse an unterminated string", "name: \"x", "line 1 column 7"},
		{"should refuse a missing closing brace", "inner {\n  ok: true\n", "line 3 column 1"},
		{"should refuse an unmatched closing brace", "}", "line 1 column 1"},
		{"should refuse a scalar field given twice", "id: 1\nid: 2", "line 2 column 1"},
		{"should refuse a second member of a oneof", "word: \"a\"\nnested {}", "line 2 column 1"},
		{"should refuse a scalar without a colon", "id 1", "line 1 column 4"},
		{"should refuse a string that is not UTF-8 in a string field", `name: "\xff"`, "line 1 column 7"},
		{"should refuse an unknown field that is not protoscope", "99:VARINT {", "line 1 column 11"},
		{"should refuse a list for a field that is not repeated", "id: [1]", "line 1 column 5"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := protonamed.Encode(test.text, all)
			if !errors.Is(err, protoscope.ErrSyntax) || !strings.Contains(err.Error(), test.at) {
				t.Fatalf("\nwanted:\n%v at %s\ngot:\n%v", protoscope.ErrSyntax, test.at, err)
			}
		})
	}
}

// TestRoundTrip encodes the named form Decode writes and checks the bytes
// decode equal to the bytes it was written from, and give the same text.
func TestRoundTrip(t *testing.T) {
	t.Parallel()

	all := message(t, "All")
	kinds, types := legacy(t)
	for _, test := range []struct {
		name    string
		md      protoreflect.MessageDescriptor
		types   *dynamicpb.Types
		payload []byte
	}{
		{"should round-trip every scalar kind", kinds, types, mustMarshalText(t, kinds, types, `
			i32: -5 i64: -9000000000 u32: 4000000000 u64: 18000000000000000000 s32: -3 s64: -4
			f32: 7 f64: 8 sf32: -9 sf64: -10 fl: 1.5 db: -0.125 ok: true s: "hé\"\\" b: "\x00\x01\xfe"`)},
		{"should round-trip float specials", kinds, types, mustMarshalText(t, kinds, types, `fl: inf db: nan`)},
		{"should round-trip an unpacked and a packed repeated field", kinds, types, mustMarshalText(t, kinds, types, `loose: [1, 2] tight: [3, 4]`)},
		{"should round-trip a group", kinds, types, mustMarshalText(t, kinds, types, `Item { label: "x" }`)},
		{"should round-trip an extension", kinds, types, mustMarshalText(t, kinds, types, `[legacy.note]: "n"`)},
		{"should round-trip an unknown field of a group", kinds, types, []byte{0x93, 0x01, 0x10, 0x05, 0x94, 0x01}},
		{"should round-trip known and unknown enum values", all, nil, []byte{0x28, 0x01, 0x28, 0x09}},
		{"should round-trip nested, repeated and map fields", all, nil, mustMarshalText(t, all, nil, `
			inner { ok: true next { next { ok: true } } } nums: [1, 2, 300] tags: ["a", "b"]
			counts { key: "b" value: 2 } counts { key: "a" value: -1 }`)},
		{"should round-trip a oneof member", all, nil, mustMarshalText(t, all, nil, `nested { ok: true }`)},
		{"should round-trip unknown fields at every depth", all, nil, []byte{
			// 3:LEN { 2:LEN { 7:LEN {"q"} 50:I32 1i32 } 60:I64 2i64 } 99:VARINT 5 98:SGROUP 1:VARINT 1 98:EGROUP
			0x1a, 0x15, 0x12, 0x09, 0x3a, 0x01, 'q', 0x95, 0x03, 0x01, 0, 0, 0,
			0xe1, 0x03, 0x02, 0, 0, 0, 0, 0, 0, 0,
			0x98, 0x06, 0x05, 0x93, 0x06, 0x08, 0x01, 0x94, 0x06}},
		{"should round-trip a long-form varint in an unknown field", all, nil, []byte{0x98, 0x06, 0x85, 0x00}},
	} {
		t.Run(test.name, func(t *testing.T) {
			text, err := protonamed.DecodeWith(test.payload, test.md, test.types)
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := protonamed.EncodeWith(text, test.md, test.types)
			if err != nil {
				t.Fatalf("encoding\n%s\n%v", text, err)
			}
			if !equalMessages(t, test.md, test.types, test.payload, encoded) {
				t.Fatalf("\nwanted bytes that decode as:\n%x\ngot:\n%x\nfrom:\n%s", test.payload, encoded, text)
			}
			again, err := protonamed.DecodeWith(encoded, test.md, test.types)
			if err != nil || again != text {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s %v", text, again, err)
			}
		})
	}
}

// mustMarshalText is the bytes of text in protobuf's own text format, an
// independent encoder.
func mustMarshalText(t *testing.T, md protoreflect.MessageDescriptor, types *dynamicpb.Types, text string) []byte {
	t.Helper()
	m := dynamicpb.NewMessage(md)
	options := prototext.UnmarshalOptions{}
	if types != nil {
		options.Resolver = types
	}
	if err := options.Unmarshal([]byte(text), m); err != nil {
		t.Fatal(err)
	}
	data, err := proto.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// newFiles is a registry of file.
func newFiles(t *testing.T, file protoreflect.FileDescriptor) *protoregistry.Files {
	t.Helper()
	files := new(protoregistry.Files)
	if err := files.RegisterFile(file); err != nil {
		t.Fatal(err)
	}
	return files
}

// equalMessages reports whether a and b decode as equal messages of md,
// unknown fields included.
func equalMessages(t *testing.T, md protoreflect.MessageDescriptor, types *dynamicpb.Types, a, b []byte) bool {
	t.Helper()
	options := proto.UnmarshalOptions{}
	if types != nil {
		options.Resolver = types
	}
	x, y := dynamicpb.NewMessage(md), dynamicpb.NewMessage(md)
	if err := options.Unmarshal(a, x); err != nil {
		t.Fatal(err)
	}
	if err := options.Unmarshal(b, y); err != nil {
		t.Fatal(err)
	}
	return proto.Equal(x, y)
}
