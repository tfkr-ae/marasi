package extensions

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Shopify/go-lua"
	"github.com/Shopify/goluago/util"

	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

// streamMessageType is the Lua type of a stream message.
const streamMessageType = "streammsg"

// checkForm is the optional text form argument at index, "" when it is
// absent or nil.
func checkForm(l *lua.State, index int) stream.Form {
	if l.IsNoneOrNil(index) {
		return ""
	}
	form, err := stream.ParseForm(lua.CheckString(l, index))
	if err != nil {
		lua.ArgumentError(l, index, err.Error())
	}
	return form
}

func streamMessageReadOnlyMethods() ([]APIFunction, func(l *lua.State) int) {
	check := func(l *lua.State) *stream.LiveMessage {
		msg, _ := checkStreamMessageHandle(l, 1)
		return msg
	}
	funcs := []APIFunction{
		{Name: "id", Signature: "() -> string", Summary: "Returns the message's UUID.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			l.PushString(check(l).ID.String())
			return 1
		}},
		{Name: "pair_id", Signature: "() -> string", Summary: "Returns the UUID of the request/response pair whose body carries the message.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			l.PushString(check(l).PairID.String())
			return 1
		}},
		{Name: "direction", Signature: "() -> string", Summary: "Returns the direction that carries the message: \"request\" (from the client) or \"response\" (from the origin).", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			l.PushString(check(l).Direction)
			return 1
		}},
		{Name: "framing", Signature: "() -> string", Summary: "Returns the direction's message framing, such as \"grpc\".", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			l.PushString(string(check(l).Framing))
			return 1
		}},
		{Name: "flags", Signature: "() -> integer", Summary: "Returns the envelope's flags byte.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			l.PushInteger(int(check(l).Flags))
			return 1
		}},
		{Name: "payload", Signature: "() -> string", Summary: "Returns the message payload without its envelope, decompressed when compressed() is true and the encoding is gzip or deflate; as it is on the wire when editable() is false.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			l.PushString(string(check(l).Payload))
			return 1
		}},
		{Name: "text", Signature: "(form: string?) -> string?", Summary: "Returns the payload in its text form: a protobuf gRPC, gRPC-Web or Connect message in its protobuf named form (field names) when a protobuf schema of the project defines the pair's method and the payload parses against it, and in its protoscope text otherwise; the text of a JSON one. form \"protoscope\" asks for the protoscope text, and \"named\" for the named form, raising an error when no schema matches; a JSON message ignores form. Returns nil for a message with no text form, or one editable() is false for.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			form := checkForm(l, 2)
			text, ok, err := check(l).Text(form)
			if err != nil {
				lua.Errorf(l, "text: %s", err.Error())
			}
			if ok {
				l.PushString(text)
			} else {
				l.PushNil()
			}
			return 1
		}},
		{Name: "length", Signature: "() -> integer", Summary: "Returns the payload length in bytes.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			l.PushInteger(len(check(l).Payload))
			return 1
		}},
		{Name: "compressed", Signature: "() -> boolean", Summary: "Reports whether the envelope's compressed flag is set: the message is compressed on the wire with encoding().", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			l.PushBoolean(check(l).Compressed())
			return 1
		}},
		{Name: "encoding", Signature: "() -> string", Summary: "Returns the direction's per-message encoding from grpc-encoding (gRPC, gRPC-Web) or connect-content-encoding (Connect), such as \"gzip\"; \"\" when the head names none.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			l.PushString(check(l).Encoding)
			return 1
		}},
		{Name: "editable", Signature: "() -> boolean", Summary: "Reports whether set_payload and set_text can change the message: false for a message compressed with an encoding other than gzip or deflate, whose payload() is the compressed bytes.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			l.PushBoolean(!check(l).ReadOnly)
			return 1
		}},
		{Name: "metadata", Signature: "() -> table", Summary: "Returns the message metadata, keyed by extension name.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectRead, Function: func(l *lua.State) int {
			util.DeepPush(l, check(l).Metadata)
			return 1
		}},
	}
	toString := func(l *lua.State) int {
		message := check(l)
		l.PushString(fmt.Sprintf("StreamMessage { ID: %s, PairID: %s, Direction: %s, Framing: %s, Length: %d }",
			message.ID, message.PairID, message.Direction, message.Framing, len(message.Payload)))
		return 1
	}
	return funcs, toString
}

// RegisterStreamMessageType registers the stream message type and its
// methods with the Lua state. It mirrors wsmsg.
func RegisterStreamMessageType(extension *Runtime) {
	check := func(l *lua.State) *stream.LiveMessage {
		msg, _ := checkStreamMessageHandle(l, 1)
		return msg
	}
	funcs, toString := streamMessageReadOnlyMethods()
	funcs = append(funcs,
		APIFunction{Name: "set_payload", Signature: "(payload: string)", Summary: "Replaces the message payload; the envelope's length follows it. An edited compressed message goes out uncompressed with its compressed flag cleared. A change is ignored, and a proxy log says why, when editable() is false, or on a direction whose head declares a length when the message would go out at another length.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			message := check(l)
			message.Payload = []byte(lua.CheckString(l, 2))
			return 0
		}},
		APIFunction{Name: "set_text", Signature: "(text: string, form: string?)", Summary: "Replaces the message payload with what its text form encodes to: a protobuf named form is re-encoded from the schema, keeping fields written in protoscope syntax; protoscope text is encoded with every enclosing length following the edit; a JSON codec's text is the payload. form says which form text is in, \"named\" or \"protoscope\"; left out, it is the form text() shows by default. Text equal to that text is no change, so the message keeps its bytes. Raises an error, leaving the payload unchanged, for text that does not parse or names a field the type does not have, naming its line and column, for \"named\" when no schema matches, or for a message with no text form; pcall it to recover. Otherwise it is set_payload, and is ignored and logged where set_payload would be.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			message := check(l)
			text := lua.CheckString(l, 2)
			if err := message.SetText(text, checkForm(l, 3)); err != nil {
				lua.Errorf(l, "set_text: %s", err.Error())
			}
			return 0
		}},
		APIFunction{Name: "set_metadata", Signature: "(metadata: table)", Summary: "Merges a key-value table into this extension's metadata on the message.", VM: VMHooks, Permission: domain.PermissionHooksRead, Effect: EffectWrite, Function: func(l *lua.State) int {
			message := check(l)
			message.Metadata = mergeExtensionMetadata(l, extension.metadataKey(l), message.Metadata)
			return 0
		}},
		APIFunction{Name: "drop", Signature: "()", Summary: "Marks the message to be dropped instead of forwarded. On a direction whose head declares a length, the drop is ignored and a proxy log says why.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			check(l).Dropped = true
			return 0
		}},
		APIFunction{Name: "skip", Signature: "()", Summary: "Marks the message to skip later extensions while still forwarding it.", VM: VMHooks, Permission: domain.PermissionHooksWrite, Effect: EffectWrite, Function: func(l *lua.State) int {
			check(l).Skipped = true
			return 0
		}},
	)
	RegisterType(extension, streamMessageType, "A stream message of a streamed pair, such as one gRPC message, passed to processStreamMessage.", funcs, toString)
}

// CallStreamMessageHandler calls the stream message hook in the Lua runtime,
// passing the live stream message to be processed.
func (extension *Runtime) CallStreamMessageHandler(message *stream.LiveMessage) error {
	return extension.CallStreamMessageHandlerContext(context.Background(), message)
}

// CallStreamMessageHandlerContext calls the stream message hook in the Lua
// runtime under ctx.
func (extension *Runtime) CallStreamMessageHandlerContext(ctx context.Context, message *stream.LiveMessage) error {
	if extension.Data != nil && extension.Data.IsPackage() {
		return extension.callPackagedHook(ctx, domain.ExtensionHookStreamMessage, streamMessageType, message)
	}
	_, err := extension.callHook(ctx, hookProcessStreamMessage, "processStreamMessage", streamMessageType, message)
	if err != nil && !errors.Is(err, ErrExtensionVMNotLoaded) {
		extension.RecordLog(ExtensionLog{
			Time:   time.Now().UTC(),
			Level:  ExtensionLogLevelError,
			Source: ExtensionLogSourceHook,
			Text:   err.Error(),
		})
	}
	return err
}

// ShouldInterceptStreamMessage calls the `interceptStreamMessage` function in
// the Lua script to decide whether Checkpoint holds the stream message.
func (extension *Runtime) ShouldInterceptStreamMessage(message *stream.LiveMessage) (bool, error) {
	return extension.callHook(context.Background(), hookInterceptStreamMessage, "interceptStreamMessage", streamMessageType, message)
}
