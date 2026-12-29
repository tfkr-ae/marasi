package service

import (
	"context"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/tfkr-ae/marasi/skills"
)

// guideTopicName is the name of a topic in skills.GuideTopics.
type guideTopicName string

var _ = typeSchema[guideTopicName](guideTopicSchema())

func guideTopicSchema() *jsonschema.Schema {
	var names []string
	for _, topic := range skills.GuideTopics {
		names = append(names, topic.Name)
	}
	return enumSchema(names...)
}

// guideInput is the input of guide.
type guideInput struct {
	Topic guideTopicName `json:"topic,omitempty" in:"tool" jsonschema:"topic to read; leave out to list them with when to read each"`
}

// guideTopic is one topic in the list guide returns.
type guideTopic struct {
	Topic      string `json:"topic"`
	ReadBefore string `json:"read_before"`
}

// guideResult is the list of topics, or one topic's text.
type guideResult struct {
	Topics []guideTopic `json:"topics,omitempty"`
	Topic  string       `json:"topic,omitempty"`
	Text   string       `json:"text,omitempty"`
}

var _ = declareTool(customTool(toolSpec{
	name:       "guide",
	noRoute:    "prints text built into marasi, as marasi skill does",
	effect:     toolReads,
	alwaysLoad: true,
	description: `Guide to working with Marasi: how the tools fit together, in what order to call them, and the traps between them, which their own descriptions leave out. ` +
		`Read the topic for an area before you first work in it. Without topic, it lists the topics and when to read each.`,
}, func(_ context.Context, _ *toolCall, input guideInput) (guideResult, error) {
	if input.Topic == "" {
		var result guideResult
		for _, topic := range skills.GuideTopics {
			result.Topics = append(result.Topics, guideTopic{Topic: topic.Name, ReadBefore: topic.ReadBefore})
		}
		return result, nil
	}
	text, ok := skills.Guide(string(input.Topic))
	if !ok {
		return guideResult{}, refuseTool("not_found", "the guide has no topic "+string(input.Topic))
	}
	return guideResult{Topic: string(input.Topic), Text: text}, nil
}))
