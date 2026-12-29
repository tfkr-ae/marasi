package db

import (
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/skills"
)

// TestGuideNamesEveryTrafficField checks the field table in the MCP guide,
// the only place an MCP agent can learn the fields from.
func TestGuideNamesEveryTrafficField(t *testing.T) {
	text, ok := skills.Guide("traffic")
	if !ok {
		t.Fatal("\nwanted:\nthe traffic topic\ngot:\nnone")
	}
	for field := range trafficFields {
		if !strings.Contains(text, "`"+field+"`") && !strings.Contains(text, "`"+field+":*`") {
			t.Errorf("\nwanted:\nthe query field %s in the traffic topic\ngot:\nnone", field)
		}
	}
}
