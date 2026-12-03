package stream

import (
	"bytes"
	"errors"
	"testing"

	"google.golang.org/protobuf/encoding/prototext"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"

	"github.com/tfkr-ae/marasi/protoscope"
)

// userFile defines test.User { string name = 1; int32 role = 2; }, the
// type of both directions of /test.Users/Get.
const userFile = `
name: "user.proto" package: "test" syntax: "proto3"
message_type { name: "User"
  field { name: "name" number: 1 label: LABEL_OPTIONAL type: TYPE_STRING json_name: "name" }
  field { name: "role" number: 2 label: LABEL_OPTIONAL type: TYPE_INT32 json_name: "role" }
}
`

// userSchemas defines test.User for the method /test.Users/Get.
type userSchemas struct {
	user protoreflect.MessageDescriptor
}

func (s userSchemas) MessageType(path, _ string) (protoreflect.MessageDescriptor, *dynamicpb.Types, bool) {
	return s.user, nil, path == "/test.Users/Get"
}

func newUserSchemas(t *testing.T) userSchemas {
	t.Helper()
	var fd descriptorpb.FileDescriptorProto
	if err := prototext.Unmarshal([]byte(userFile), &fd); err != nil {
		t.Fatal(err)
	}
	file, err := protodesc.NewFile(&fd, nil)
	if err != nil {
		t.Fatal(err)
	}
	return userSchemas{user: file.Messages().ByName("User")}
}

func TestTextSubjectPayloadForm(t *testing.T) {
	t.Parallel()

	schemas := newUserSchemas(t)
	matched := TextSubject{Path: "/test.Users/Get", Direction: "request", ContentType: "application/grpc", ProtoSchemas: schemas}
	unmatched := TextSubject{Path: "/other.Svc/Call", Direction: "request", ContentType: "application/grpc", ProtoSchemas: schemas}
	json := TextSubject{Path: "/test.Users/Get", Direction: "request", ContentType: "application/grpc+json", ProtoSchemas: schemas}
	cases := []struct {
		name    string
		subject TextSubject
		text    string
		form    Form
		want    []byte
		wantErr error
	}{
		{"should read text as the named form when a schema matches and no form is given", matched, `name: "a" role: 2`, "", []byte{0x0a, 0x01, 'a', 0x10, 0x02}, nil},
		{"should read text as the named form when it is asked for", matched, `role: 2`, FormNamed, []byte{0x10, 0x02}, nil},
		{"should read text as protoscope when it is asked for, though a schema matches", matched, `2:VARINT 2`, FormProtoscope, []byte{0x10, 0x02}, nil},
		{"should read text as protoscope when no schema matches and no form is given", unmatched, `2:VARINT 2`, "", []byte{0x10, 0x02}, nil},
		{"should refuse the named form when no schema matches", unmatched, `role: 2`, FormNamed, nil, ErrNoSchema},
		{"should refuse a named form that names a field the type does not have", matched, `admin: true`, "", nil, protoscope.ErrSyntax},
		{"should take a JSON codec's text as it is, whatever the form", json, `{"role":2}`, FormNamed, []byte(`{"role":2}`), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := c.subject.Payload(c.text, c.form)
			if !errors.Is(err, c.wantErr) || !bytes.Equal(got, c.want) {
				t.Fatalf("\nwanted:\n%x %v\ngot:\n%x %v", c.want, c.wantErr, got, err)
			}
		})
	}
}

func TestTextSubjectEdit(t *testing.T) {
	t.Parallel()

	subject := TextSubject{Path: "/test.Users/Get", Direction: "request", ContentType: "application/grpc", ProtoSchemas: newUserSchemas(t)}
	// role before name, and role's varint one byte longer than it needs:
	// re-encoding would change both.
	original := []byte{0x10, 0x82, 0x00, 0x0a, 0x01, 'a'}
	unparsable := []byte("reply")

	t.Run("should keep the original bytes for its named form submitted unchanged", func(t *testing.T) {
		text, _ := subject.Text(original)
		got, err := subject.Edit(original, text, "")
		if err != nil || !bytes.Equal(got, original) {
			t.Fatalf("\nwanted:\n%x\ngot:\n%x %v", original, got, err)
		}
	})

	t.Run("should re-encode an edited named form from the schema", func(t *testing.T) {
		got, err := subject.Edit(original, "name: \"a\"\nrole: 3\n", FormNamed)
		want := []byte{0x0a, 0x01, 'a', 0x10, 0x03}
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("\nwanted:\n%x\ngot:\n%x %v", want, got, err)
		}
	})

	t.Run("should re-encode a named form whose whitespace alone changed", func(t *testing.T) {
		got, err := subject.Edit(original, `name: "a" role: 2`, FormNamed)
		want := []byte{0x0a, 0x01, 'a', 0x10, 0x02}
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("\nwanted:\n%x\ngot:\n%x %v", want, got, err)
		}
	})

	t.Run("should read an edit as protoscope when the message's text fell back to it", func(t *testing.T) {
		got, err := subject.Edit(unparsable, `1:VARINT 1`, "")
		if err != nil || !bytes.Equal(got, []byte{0x08, 0x01}) {
			t.Fatalf("\nwanted:\n0801\ngot:\n%x %v", got, err)
		}
	})
}
