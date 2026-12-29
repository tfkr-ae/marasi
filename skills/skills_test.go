package skills

import (
	"strings"
	"testing"
)

// TestSharedSections checks that text the guide takes from the skill reaches
// both, and that no marker does.
func TestSharedSections(t *testing.T) {
	texts := map[string]string{"SKILL.md": Marasi, "the server instructions": ServerInstructions}
	var skill, guide strings.Builder
	skill.WriteString(Marasi)
	guide.WriteString(ServerInstructions)
	for _, topic := range Topics {
		text, _ := Reference(topic)
		texts["reference "+topic] = text
		skill.WriteString(text)
	}
	for _, topic := range GuideTopics {
		text, ok := Guide(topic.Name)
		if !ok {
			t.Fatalf("\nwanted:\nthe text of guide topic %s\ngot:\nnone", topic.Name)
		}
		texts["guide "+topic.Name] = text
		guide.WriteString(text)
	}

	t.Run("should print no marker", func(t *testing.T) {
		for name, text := range texts {
			if strings.Contains(text, "<!--") {
				t.Errorf("\nwanted:\nno marker in %s\ngot:\n%s", name, text)
			}
		}
	})

	t.Run("should print every shared section in the skill and in the guide", func(t *testing.T) {
		if len(shared) == 0 {
			t.Fatal("\nwanted:\nshared sections\ngot:\nnone")
		}
		for name, text := range shared {
			if !strings.Contains(skill.String(), text) || !strings.Contains(guide.String(), text) {
				t.Errorf("\nwanted:\n%s in both\ngot:\nskill %v, guide %v", name, strings.Contains(skill.String(), text), strings.Contains(guide.String(), text))
			}
		}
	})
}
