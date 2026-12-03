package protonamed_test

import (
	"errors"
	"testing"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/tfkr-ae/marasi/protonamed"
)

// testFile is test.proto, written as its descriptor:
//
//	syntax = "proto3";
//	package test;
//	enum Color { RED = 0; GREEN = 1; }
//	message Inner { bool ok = 1; Inner next = 2; }
//	message All {
//	  string name = 1; int64 id = 2; Inner inner = 3; repeated int32 nums = 4;
//	  Color color = 5; map<string, int32> counts = 6; bytes data = 7;
//	  double ratio = 8; sint32 delta = 9; fixed32 mask = 10; float f = 11;
//	  uint64 big = 12; repeated string tags = 13;
//	  oneof choice { string word = 14; Inner nested = 15; }
//	}
const testFile = `
name: "test.proto" package: "test" syntax: "proto3"
enum_type { name: "Color" value { name: "RED" number: 0 } value { name: "GREEN" number: 1 } }
message_type { name: "Inner"
  field { name: "ok" number: 1 label: LABEL_OPTIONAL type: TYPE_BOOL json_name: "ok" }
  field { name: "next" number: 2 label: LABEL_OPTIONAL type: TYPE_MESSAGE type_name: ".test.Inner" json_name: "next" }
}
message_type { name: "All"
  field { name: "name" number: 1 label: LABEL_OPTIONAL type: TYPE_STRING json_name: "name" }
  field { name: "id" number: 2 label: LABEL_OPTIONAL type: TYPE_INT64 json_name: "id" }
  field { name: "inner" number: 3 label: LABEL_OPTIONAL type: TYPE_MESSAGE type_name: ".test.Inner" json_name: "inner" }
  field { name: "nums" number: 4 label: LABEL_REPEATED type: TYPE_INT32 json_name: "nums" }
  field { name: "color" number: 5 label: LABEL_OPTIONAL type: TYPE_ENUM type_name: ".test.Color" json_name: "color" }
  field { name: "counts" number: 6 label: LABEL_REPEATED type: TYPE_MESSAGE type_name: ".test.All.CountsEntry" json_name: "counts" }
  field { name: "data" number: 7 label: LABEL_OPTIONAL type: TYPE_BYTES json_name: "data" }
  field { name: "ratio" number: 8 label: LABEL_OPTIONAL type: TYPE_DOUBLE json_name: "ratio" }
  field { name: "delta" number: 9 label: LABEL_OPTIONAL type: TYPE_SINT32 json_name: "delta" }
  field { name: "mask" number: 10 label: LABEL_OPTIONAL type: TYPE_FIXED32 json_name: "mask" }
  field { name: "f" number: 11 label: LABEL_OPTIONAL type: TYPE_FLOAT json_name: "f" }
  field { name: "big" number: 12 label: LABEL_OPTIONAL type: TYPE_UINT64 json_name: "big" }
  field { name: "tags" number: 13 label: LABEL_REPEATED type: TYPE_STRING json_name: "tags" }
  field { name: "word" number: 14 label: LABEL_OPTIONAL type: TYPE_STRING oneof_index: 0 json_name: "word" }
  field { name: "nested" number: 15 label: LABEL_OPTIONAL type: TYPE_MESSAGE type_name: ".test.Inner" oneof_index: 0 json_name: "nested" }
  nested_type { name: "CountsEntry" options { map_entry: true }
    field { name: "key" number: 1 label: LABEL_OPTIONAL type: TYPE_STRING json_name: "key" }
    field { name: "value" number: 2 label: LABEL_OPTIONAL type: TYPE_INT32 json_name: "value" }
  }
  oneof_decl { name: "choice" }
}
`

// message is the message type name of testFile.
func message(t *testing.T, name protoreflect.Name) protoreflect.MessageDescriptor {
	t.Helper()
	var fd descriptorpb.FileDescriptorProto
	if err := prototext.Unmarshal([]byte(testFile), &fd); err != nil {
		t.Fatal(err)
	}
	file, err := protodesc.NewFile(&fd, nil)
	if err != nil {
		t.Fatal(err)
	}
	return file.Messages().ByName(name)
}

func TestDecode(t *testing.T) {
	t.Parallel()

	all := message(t, "All")
	for _, test := range []struct {
		name    string
		payload []byte
		want    string
	}{
		{
			name:    "should write nothing for an empty message",
			payload: nil,
			want:    "",
		},
		{
			name: "should name each scalar field in field order",
			// 1:LEN {"hi"} 2:VARINT 150 12:VARINT 7
			payload: []byte{0x0a, 0x02, 'h', 'i', 0x10, 0x96, 0x01, 0x60, 0x07},
			want:    "name: \"hi\"\nid: 150\nbig: 7\n",
		},
		{
			name: "should write a negative, a zigzag, a fixed and floating values as numbers",
			// 2:VARINT -1 9:VARINT 3 (zigzag -2) 10:I32 5 8:I64 1.5 11:I32 0.25
			payload: append(append([]byte{0x10, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01, 0x48, 0x03, 0x55, 0x05, 0, 0, 0},
				0x41, 0, 0, 0, 0, 0, 0, 0xf8, 0x3f), 0x5d, 0, 0, 0x80, 0x3e),
			want: "id: -1\nratio: 1.5\ndelta: -2\nmask: 5\nf: 0.25\n",
		},
		{
			name: "should nest a message in braces, indented",
			// 3:LEN { 1:VARINT 1 2:LEN { 1:VARINT 1 } }
			payload: []byte{0x1a, 0x06, 0x08, 0x01, 0x12, 0x02, 0x08, 0x01},
			want:    "inner {\n  ok: true\n  next {\n    ok: true\n  }\n}\n",
		},
		{
			name: "should write a packed repeated field one value per line",
			// 4:LEN {1 2 3}
			payload: []byte{0x22, 0x03, 0x01, 0x02, 0x03},
			want:    "nums: 1\nnums: 2\nnums: 3\n",
		},
		{
			name: "should write an unpacked repeated field one value per line",
			// 13:LEN {"a"} 13:LEN {"b"}
			payload: []byte{0x6a, 0x01, 'a', 0x6a, 0x01, 'b'},
			want:    "tags: \"a\"\ntags: \"b\"\n",
		},
		{
			name: "should write a known enum value by name and an unknown one by number",
			// 5:VARINT 1
			payload: []byte{0x28, 0x01},
			want:    "color: GREEN\n",
		},
		{
			name:    "should write an enum value the schema does not define as its number",
			payload: []byte{0x28, 0x09},
			want:    "color: 9\n",
		},
		{
			name: "should write map entries sorted by key",
			// 6:LEN { 1:"b" 2:2 } 6:LEN { 1:"a" 2:1 }
			payload: []byte{0x32, 0x05, 0x0a, 0x01, 'b', 0x10, 0x02, 0x32, 0x05, 0x0a, 0x01, 'a', 0x10, 0x01},
			want:    "counts {\n  key: \"a\"\n  value: 1\n}\ncounts {\n  key: \"b\"\n  value: 2\n}\n",
		},
		{
			name: "should quote bytes and escape what is not printable",
			// 7:LEN {`00ff`} 1:LEN {"a\"b\n"}
			payload: []byte{0x3a, 0x02, 0x00, 0xff, 0x0a, 0x04, 'a', '"', 'b', '\n'},
			want:    "name: \"a\\\"b\\n\"\ndata: \"\\x00\\xff\"\n",
		},
		{
			name: "should write the oneof member that is set",
			// 15:LEN { 1:VARINT 1 }
			payload: []byte{0x7a, 0x02, 0x08, 0x01},
			want:    "nested {\n  ok: true\n}\n",
		},
		{
			name: "should write a field the schema does not define in protoscope syntax after the named fields",
			// 99:VARINT 5 1:LEN {"x"}
			payload: []byte{0x98, 0x06, 0x05, 0x0a, 0x01, 'x'},
			want:    "name: \"x\"\n99:VARINT 5\n",
		},
		{
			name: "should write an unknown field of a nested message at its depth",
			// 3:LEN { 2:LEN { 7:LEN {"q"} } }
			payload: []byte{0x1a, 0x05, 0x12, 0x03, 0x3a, 0x01, 'q'},
			want:    "inner {\n  next {\n    7:LEN {\"q\"}\n  }\n}\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := protonamed.Decode(test.payload, all)
			if err != nil || got != test.want {
				t.Fatalf("\nwanted:\n%q\ngot:\n%q %v", test.want, got, err)
			}
		})
	}

	t.Run("should fail for bytes that do not parse against the message type", func(t *testing.T) {
		// "reply": tag 14 LEN with a length past the end.
		_, err := protonamed.Decode([]byte("reply"), all)
		if !errors.Is(err, protonamed.ErrNotMessage) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", protonamed.ErrNotMessage, err)
		}
	})

	t.Run("should fail for a string field that is not UTF-8", func(t *testing.T) {
		_, err := protonamed.Decode([]byte{0x0a, 0x01, 0xff}, all)
		if !errors.Is(err, protonamed.ErrNotMessage) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", protonamed.ErrNotMessage, err)
		}
	})
}
