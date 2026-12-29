package service

import (
	"context"

	"github.com/tfkr-ae/marasi/skills"
)

// guideInput is the input of guide. TestMCPGuide keeps its enum in step with
// skills.GuideTopics.
type guideInput struct {
	Topic string `json:"topic,omitempty" in:"tool" enum:"traffic,assessment,launching,streams,armory,remote,rigs,workshop" jsonschema:"topic to read; leave out to list them with when to read each"`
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
	text, ok := skills.Guide(input.Topic)
	if !ok {
		return guideResult{}, refuseTool("not_found", "the guide has no topic "+input.Topic)
	}
	return guideResult{Topic: input.Topic, Text: text}, nil
}))
