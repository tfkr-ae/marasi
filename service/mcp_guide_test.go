package service

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/tfkr-ae/marasi"
	"github.com/tfkr-ae/marasi/skills"
)

func TestMCPGuide(t *testing.T) {
	t.Parallel()

	client := newMCPTestClient(t, newTestServer(&marasi.Proxy{}, func() {}))
	topics := []string{"traffic", "assessment", "launching", "streams", "armory", "remote", "rigs", "workshop"}

	t.Run("should list the topics with when to read each", func(t *testing.T) {
		got := mcpCall[guideResult](t, client, "guide", nil)
		var names []string
		for _, topic := range got.Topics {
			names = append(names, topic.Topic)
			if topic.ReadBefore == "" {
				t.Errorf("\nwanted:\nwhen to read %s\ngot:\nnothing", topic.Topic)
			}
		}
		if !slices.Equal(names, topics) || got.Topic != "" || got.Text != "" {
			t.Fatalf("\nwanted:\n%v and no text\ngot:\n%+v", topics, got)
		}
	})

	t.Run("should return one topic", func(t *testing.T) {
		seen := map[string]bool{}
		for _, topic := range topics {
			got := mcpCall[guideResult](t, client, "guide", map[string]any{"topic": topic})
			if got.Topic != topic || !strings.HasPrefix(got.Text, "# ") || got.Topics != nil || seen[got.Text] {
				t.Fatalf("\nwanted:\nthe text of %s alone\ngot:\n%+v", topic, got)
			}
			seen[got.Text] = true
		}
	})

	t.Run("should refuse an unknown topic with the ones there are", func(t *testing.T) {
		message := client.refuse(t, "guide", map[string]any{"topic": "bogus"}, "invalid_arguments")
		for _, topic := range topics {
			if !strings.Contains(message, topic) {
				t.Fatalf("\nwanted:\na message naming %s\ngot:\n%s", topic, message)
			}
		}
	})

	t.Run("should show only queries that are valid", func(t *testing.T) {
		text := mcpCall[guideResult](t, client, "guide", map[string]any{"topic": "traffic"}).Text
		_, block, _ := strings.Cut(text, "```\n")
		block, _, _ = strings.Cut(block, "\n```")
		queries := strings.Split(block, "\n")
		if len(queries) < 2 {
			t.Fatalf("\nwanted:\nexample queries\ngot:\n%q", queries)
		}
		for _, query := range queries {
			client.call(t, "traffic_validate", map[string]any{"q": query})
		}
	})

	t.Run("should cover the rig work that takes several calls", func(t *testing.T) {
		text := mcpCall[guideResult](t, client, "guide", map[string]any{"topic": "rigs"}).Text
		for _, want := range []string{"rig_install", "rig_logs", "marasi.settings", "if_match", "rig_token", "manifest.actions", "package_id", "marasi-rig-ui"} {
			if !strings.Contains(text, want) {
				t.Errorf("\nwanted:\n%s in the rigs topic\ngot:\n%s", want, text)
			}
		}
	})
}

func TestMCPInstructions(t *testing.T) {
	t.Parallel()

	client := newMCPTestClient(t, newTestServer(&marasi.Proxy{}, func() {}))
	text := client.session.InitializeResult().Instructions

	t.Run("should fit where Claude Code cuts instructions", func(t *testing.T) {
		if text == "" || len(text) >= 4096 {
			t.Fatalf("\nwanted:\nunder 4096 bytes\ngot:\n%d", len(text))
		}
	})

	t.Run("should state both ordering rules, in order", func(t *testing.T) {
		at := -1
		for _, want := range []string{"service_status", "project_token", "events_cursor", "events_wait"} {
			next := strings.Index(text, want)
			if next <= at {
				t.Fatalf("\nwanted:\n%s after the step before it\ngot:\n%s", want, text)
			}
			at = next
		}
	})

	t.Run("should name no area without tools", func(t *testing.T) {
		tools, err := builtMCPTools()
		if err != nil {
			t.Fatal(err)
		}
		_, list, _ := strings.Cut(text, "named after their area:")
		for _, line := range strings.Split(list, "\n") {
			areas, _, _ := strings.Cut(line, ": ")
			if !strings.HasPrefix(line, "- ") {
				continue
			}
			for _, area := range strings.Split(strings.TrimPrefix(areas, "- "), ", ") {
				area = strings.Trim(area, "`")
				if !slices.ContainsFunc(tools, func(tool *mcpTool) bool { return tool.name == area || strings.HasPrefix(tool.name, area+"_") }) {
					t.Errorf("\nwanted:\na tool of area %s\ngot:\nnone", area)
				}
			}
		}
	})

	t.Run("should name an area for every tool", func(t *testing.T) {
		tools, err := builtMCPTools()
		if err != nil {
			t.Fatal(err)
		}
		for _, tool := range tools {
			area, _, _ := strings.Cut(tool.name, "_")
			if !strings.Contains(text, "`"+area) {
				t.Errorf("\nwanted:\nan area for %s\ngot:\nnone", tool.name)
			}
		}
	})
}

// guideWordsNotTools are the words with underscores in the guide that are no
// tool, input, output or value of one, with what they are.
var guideWordsNotTools = map[string]string{
	"host_mismatch":      "a refusal of the control listener",
	"origin_not_allowed": "a refusal of the control listener",
	"launch_id":          "a field of a launch event",
	"project_changed":    "a refusal of a stale project_token",
	"revision_conflict":  "a refusal of a stale if_match",
	"rig_changed":        "a refusal of a stale rig_token",
	"grpc_status":        "a traffic query field",
	"add_rule":           "a Lua method",
	"request_body":       "a traffic query field",
	"request_head":       "a traffic query field",
	"request_framing":    "a traffic query field",
	"response_framing":   "a traffic query field",
	"response_head":      "a traffic query field",
	"stream_message":     "a traffic query field and a rig hook",
	"content_type":       "a traffic query field",
	"test_case":          "a traffic query field",
	"launchpad_id":       "a metadata key",
	"armory_run_id":      "a metadata key",
	"ws_message":         "a rig hook",
	"set_text":           "a Lua method",
	"send_async":         "a Lua method",
}

var (
	codeSpan        = regexp.MustCompile("`([a-z-]+(?: [a-z-]+)+)")
	underscoredWord = regexp.MustCompile(`\b[a-z][a-z0-9]*(?:_[a-z0-9]+)+\b`)
	cliMention      = regexp.MustCompile("(?:^|[`(\\s])marasi [a-z]+|(?:^|[`\\s])--?[a-z][a-z-]*")
)

// TestMCPGuideMatchesTools checks the server instructions and the guide as
// TestSkillProseMatchesCLI does the skill: a tool that is renamed or removed
// leaves a word here that nothing defines.
func TestMCPGuideMatchesTools(t *testing.T) {
	t.Parallel()

	tools, err := builtMCPTools()
	if err != nil {
		t.Fatal(err)
	}
	names, known := map[string]bool{}, map[string]bool{}
	for _, tool := range tools {
		names[tool.name], known[tool.name] = true, true
		collectSchemaWords(tool.input, known)
		output, err := schemaFor(tool.outputType)
		if err != nil {
			t.Fatal(err)
		}
		collectSchemaWords(output, known)
	}

	texts := map[string]string{"the server instructions": skills.ServerInstructions}
	for _, topic := range skills.GuideTopics {
		text, ok := skills.Guide(topic.Name)
		if !ok {
			t.Fatalf("\nwanted:\nthe text of topic %s\ngot:\nnone", topic.Name)
		}
		texts["topic "+topic.Name] = text
	}
	used := map[string]bool{}
	for name, text := range texts {
		t.Run("should name only real tools and fields, and no CLI command, in "+name, func(t *testing.T) {
			for _, word := range underscoredWord.FindAllString(text, -1) {
				if _, ok := guideWordsNotTools[word]; ok {
					used[word] = true
				} else if !known[word] {
					t.Errorf("\nwanted:\na tool or a field of one\ngot:\n%s", word)
				}
			}
			for _, span := range codeSpan.FindAllStringSubmatch(text, -1) {
				if command := strings.NewReplacer(" ", "_", "-", "_").Replace(span[1]); names[command] {
					t.Errorf("\nwanted:\nthe tool %s\ngot:\nthe CLI command %s", command, span[1])
				}
			}
			for _, mention := range cliMention.FindAllString(text, -1) {
				t.Errorf("\nwanted:\nno CLI command or flag\ngot:\n%q", mention)
			}
		})
	}
	t.Run("should use every listed word", func(t *testing.T) {
		for word := range guideWordsNotTools {
			if !used[word] {
				t.Errorf("\nwanted:\n%s in the guide, or its line deleted\ngot:\nnot in the guide", word)
			}
		}
	})
	t.Run("should name no tool in the skill", func(t *testing.T) {
		texts := []string{skills.Marasi}
		for _, topic := range skills.Topics {
			text, _ := skills.Reference(topic)
			texts = append(texts, text)
		}
		for _, word := range underscoredWord.FindAllString(strings.Join(texts, "\n"), -1) {
			if names[word] {
				t.Errorf("\nwanted:\nCLI commands only\ngot:\n%s", word)
			}
		}
	})
}

// collectSchemaWords adds the property names and enum values of schema, at
// any depth, to words.
func collectSchemaWords(schema *jsonschema.Schema, words map[string]bool) {
	if schema == nil {
		return
	}
	for name, property := range schema.Properties {
		words[name] = true
		collectSchemaWords(property, words)
	}
	for _, value := range schema.Enum {
		if text, ok := value.(string); ok {
			words[text] = true
		}
	}
	collectSchemaWords(schema.Items, words)
	collectSchemaWords(schema.AdditionalProperties, words)
}
