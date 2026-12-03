package marasi

import (
	"fmt"

	"github.com/google/uuid"
	"github.com/tfkr-ae/marasi/armory"
	"github.com/tfkr-ae/marasi/domain"
	"github.com/tfkr-ae/marasi/stream"
)

// CreateArmoryTemplateFromPair builds an Armory template from pair id's
// request and stores it. The template is named "METHOD host path" and holds
// the joined request, escaped so it renders back to the captured text
// (docs/adr/2026-11-23-armory-templates-name-their-framing-and-hold-messages-as-text-forms.md).
// A streamed request direction is built as a message-form body: each
// joined request message in its text form under a separator, with the
// framing the messages were sent in. One whose messages have no text form
// is built from the joined request as raw text, with no framing. A Connect
// unary request is built as a message-form body of its one message, with
// the framing connect (armory.ConnectUnaryTemplate).
// A protobuf message is written in its protobuf named form when one of the
// open project's schemas defines the pair's method, unless form is
// protoscope, and in the protobuf text form otherwise
// (docs/adr/2026-12-03-protobuf-schemas-decode-by-name-per-project.md).
// It has no payload positions until the tester adds them. A pair that is
// not stored returns an error wrapping domain.ErrPairNotFound.
func (proxy *Proxy) CreateArmoryTemplateFromPair(id uuid.UUID, form stream.Form) (*domain.ArmoryTemplate, error) {
	armoryService, err := proxy.GetArmory()
	if err != nil {
		return nil, err
	}
	repo := armoryService.Repo()
	if repo == nil {
		return nil, ErrArmoryRepoNotFound
	}
	trafficRepo, err := proxy.GetTrafficRepo()
	if err != nil {
		return nil, err
	}
	joined, err := proxy.JoinedRequest(id)
	if err != nil {
		return nil, err
	}
	row, err := trafficRepo.GetRequestResponseRow(id)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", domain.ErrPairNotFound, err)
	}
	templateID, err := uuid.NewV7()
	if err != nil {
		return nil, fmt.Errorf("creating an Armory template ID: %w", err)
	}
	template := &domain.ArmoryTemplate{
		ID:          templateID,
		Name:        fmt.Sprintf("%s %s %s", row.Request.Method, row.Request.Host, row.Request.Path),
		RawTemplate: armory.EscapeTemplate(string(joined.Raw)),
	}
	if body, framing, ok := joined.MessageForm(proxy.ProtoSchemas(), form); ok {
		template.RawTemplate = armory.EscapeTemplate(body)
		template.Framing = framing
	}
	if err := repo.CreateArmoryTemplate(template); err != nil {
		return nil, fmt.Errorf("storing the Armory template: %w", err)
	}
	return template, nil
}

// MessageForm is joined's request as a message-form body, unescaped, and
// the framing it is encoded with: a streamed request direction's joined
// messages, each in its text form under a separator naming that form, or
// a Connect unary request's one message with the framing connect. A
// protobuf message is in its protobuf named form when a schema in schemas
// defines the pair's method, unless form is protoscope, and in the
// protobuf text form otherwise. It reports false when the request's
// messages cannot be held in a message-form body (messageFormParts) or
// have no text form, and for any other request.
func (joined JoinedRequest) MessageForm(schemas stream.ProtoSchemas, form stream.Form) (string, stream.Framing, bool) {
	if framing, messages, ok := messageFormParts(joined); ok {
		body, ok := armory.MessageFormBody(string(joined.head), messages, schemas, form)
		return body, framing, ok
	}
	body, ok := armory.ConnectUnaryBody(string(joined.Raw), schemas, form)
	return body, stream.FramingConnect, ok
}

// messageFormParts is the framing and messages of joined's request messages,
// each uncompressed with its compressed flag,
// and false when they cannot be held in a message-form body: the request
// was not streamed, joined no message, or holds a message stored as
// compressed bytes Marasi does not decode.
func messageFormParts(joined JoinedRequest) (stream.Framing, []armory.TemplateMessage, bool) {
	if !joined.Streamed || len(joined.forwarded) == 0 {
		return "", nil, false
	}
	framing := stream.Framing(joined.forwarded[0].Framing)
	messages := make([]armory.TemplateMessage, 0, len(joined.forwarded))
	for _, message := range joined.forwarded {
		encoding, _ := message.Metadata["encoding"].(string)
		if stream.Framing(message.Framing) != framing || (message.Compressed && !stream.Decodable(encoding)) {
			return "", nil, false
		}
		messages = append(messages, armory.TemplateMessage{Payload: message.Payload, Compressed: message.Compressed})
	}
	return framing, messages, true
}
