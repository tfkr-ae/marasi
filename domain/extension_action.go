package domain

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// MaxExtensionActionIDs is the most ids one Extension action run can act on.
const MaxExtensionActionIDs = 1000

// ExtensionEventNotify is the reserved Extension event name whose payload is an
// ExtensionActionResult with a message, for a client to show as a notification.
const ExtensionEventNotify = "notify"

// ExtensionEventBadge is the reserved Extension event name whose payload sets
// or clears the emitting rig's rail tile badge.
const ExtensionEventBadge = "badge"

// ExtensionActionInput is what a client sends to an action's Extension route.
// IDs is empty for the project.
type ExtensionActionInput struct {
	Type ExtensionActionTarget `json:"type"`
	IDs  []string              `json:"ids,omitempty"`
}

// ExtensionOpenType names what a client opens for an ExtensionOpen.
type ExtensionOpenType string

// Every type an ExtensionOpen can have.
const (
	ExtensionOpenPair      ExtensionOpenType = "pair"
	ExtensionOpenFinding   ExtensionOpenType = "finding"
	ExtensionOpenTestCase  ExtensionOpenType = "test_case"
	ExtensionOpenLaunchpad ExtensionOpenType = "launchpad"
	ExtensionOpenQuery     ExtensionOpenType = "query"
	ExtensionOpenInterface ExtensionOpenType = "interface"
)

// ExtensionOpen names where an action's result or a notification can take the
// researcher: an entity by ID, a Ledger query, or the rig's own interface.
type ExtensionOpen struct {
	Type  ExtensionOpenType `json:"type"`
	ID    string            `json:"id,omitempty"`
	Query string            `json:"query,omitempty"`
	Focus string            `json:"focus,omitempty"`
}

// ExtensionActionResult is what clients read from an Extension action's return
// value, and the payload of a notify event.
type ExtensionActionResult struct {
	Message string         `json:"message,omitempty"`
	Open    *ExtensionOpen `json:"open,omitempty"`
}

// ParseExtensionActionResult reads the message and open of raw, the JSON an
// Extension route returned. Extensions return anything, so a part that is not in
// the documented form is left out rather than refused.
func ParseExtensionActionResult(raw []byte) ExtensionActionResult {
	var value struct {
		Message any `json:"message"`
		Open    any `json:"open"`
	}
	if err := json.Unmarshal(raw, &value); err != nil {
		return ExtensionActionResult{}
	}
	var result ExtensionActionResult
	if message, ok := value.Message.(string); ok && strings.TrimSpace(message) != "" {
		result.Message = message
	}
	if open, ok := value.Open.(map[string]any); ok {
		result.Open = parseExtensionOpen(open)
	}
	return result
}

// parseExtensionOpen returns nil for an open that names nothing Marasi can show,
// such as a web address.
func parseExtensionOpen(open map[string]any) *ExtensionOpen {
	kind, _ := open["type"].(string)
	switch openType := ExtensionOpenType(kind); openType {
	case ExtensionOpenPair, ExtensionOpenFinding, ExtensionOpenTestCase, ExtensionOpenLaunchpad:
		text, _ := open["id"].(string)
		id, err := uuid.Parse(text)
		if err != nil {
			return nil
		}
		return &ExtensionOpen{Type: openType, ID: id.String()}
	case ExtensionOpenQuery:
		query, _ := open["query"].(string)
		if strings.TrimSpace(query) == "" {
			return nil
		}
		return &ExtensionOpen{Type: openType, Query: query}
	case ExtensionOpenInterface:
		// An interface open always targets the emitting/invoked rig's own
		// interface; reject any extra field (such as id, rig_id, or target)
		// so a rig can never direct clients to another rig's interface.
		for key := range open {
			if key != "type" && key != "focus" {
				return nil
			}
		}
		var focus string
		if rawFocus, present := open["focus"]; present {
			text, ok := rawFocus.(string)
			if !ok || strings.TrimSpace(text) == "" {
				return nil
			}
			focus = text
		}
		return &ExtensionOpen{Type: openType, Focus: focus}
	default:
		return nil
	}
}

// ExtensionBadgeTone names the visual tone of a rig's rail tile badge.
type ExtensionBadgeTone string

// Every tone an ExtensionBadge can have.
const (
	ExtensionBadgeToneNeutral ExtensionBadgeTone = "neutral"
	ExtensionBadgeToneWarning ExtensionBadgeTone = "warning"
	ExtensionBadgeToneError   ExtensionBadgeTone = "error"
)

// ExtensionBadge is the normalized payload of a badge reserved rig event.
// When Count is 0 and Dot is false, the badge is cleared (encoded as {}).
type ExtensionBadge struct {
	Count int                `json:"count,omitempty"`
	Dot   bool               `json:"dot,omitempty"`
	Tone  ExtensionBadgeTone `json:"tone,omitempty"`
}

// Cleared reports whether b clears the emitting rig's rail tile badge.
func (b ExtensionBadge) Cleared() bool {
	return b.Count == 0 && !b.Dot
}

// ParseExtensionBadge validates and normalizes raw, the JSON payload of a
// badge reserved rig event. null and {} clear the badge. A payload whose count
// is 0 (or omitted) and whose dot is false (or omitted) clears the badge and
// normalizes to the zero ExtensionBadge (encoded as {}).
func ParseExtensionBadge(raw []byte) (ExtensionBadge, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ExtensionBadge{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return ExtensionBadge{}, errors.New("badge payload must be an object or nil")
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return ExtensionBadge{}, errors.New("badge payload must be a single JSON object")
	}
	if obj == nil {
		return ExtensionBadge{}, nil
	}

	var badge ExtensionBadge
	for key, val := range obj {
		switch key {
		case "count":
			count, err := parseBadgeCount(val)
			if err != nil {
				return ExtensionBadge{}, err
			}
			badge.Count = count
		case "dot":
			dot, ok := val.(bool)
			if !ok {
				return ExtensionBadge{}, errors.New("badge dot must be a boolean")
			}
			badge.Dot = dot
		case "tone":
			tone, ok := val.(string)
			if !ok {
				return ExtensionBadge{}, errors.New(`badge tone must be "neutral", "warning", or "error"`)
			}
			switch ExtensionBadgeTone(tone) {
			case ExtensionBadgeToneNeutral, ExtensionBadgeToneWarning, ExtensionBadgeToneError:
				badge.Tone = ExtensionBadgeTone(tone)
			default:
				return ExtensionBadge{}, errors.New(`badge tone must be "neutral", "warning", or "error"`)
			}
		default:
			return ExtensionBadge{}, fmt.Errorf("badge has unknown field %q", key)
		}
	}

	if badge.Cleared() {
		return ExtensionBadge{}, nil
	}
	return badge, nil
}

func parseBadgeCount(val any) (int, error) {
	num, ok := val.(json.Number)
	if !ok {
		return 0, errors.New("badge count must be a non-negative integer")
	}
	text := num.String()
	if n, err := strconv.ParseInt(text, 10, 64); err == nil {
		if n < 0 || n > math.MaxInt32 {
			return 0, errors.New("badge count must be a non-negative integer")
		}
		return int(n), nil
	}
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f || f < 0 || f > float64(math.MaxInt32) {
		return 0, errors.New("badge count must be a non-negative integer")
	}
	return int(f), nil
}

const jsonSchemaDraft = "https://json-schema.org/draft/2020-12/schema"

// ExtensionActionInputSchema returns a JSON Schema (draft 2020-12) describing
// the input a client sends to an action's Extension route.
func ExtensionActionInputSchema() map[string]any {
	return map[string]any{
		"$schema": jsonSchemaDraft,
		"$id":     "https://marasi.app/schemas/rig-action-input.schema.json",
		"title":   "Marasi Rig Action Input",
		"oneOf": []any{
			map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"type", "ids"},
				"properties": map[string]any{
					"type": map[string]any{"enum": []ExtensionActionTarget{ExtensionActionOnPair, ExtensionActionOnFinding, ExtensionActionOnTestCase}},
					"ids": map[string]any{
						"type":     "array",
						"minItems": 1,
						"maxItems": MaxExtensionActionIDs,
						"items":    map[string]any{"type": "string", "format": "uuid"},
					},
				},
			},
			map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"type"},
				"properties": map[string]any{
					"type": map[string]any{"const": ExtensionActionOnProject},
				},
			},
		},
	}
}

// ExtensionActionResultSchema returns a JSON Schema (draft 2020-12) describing
// the parts of an action's return value that clients read.
func ExtensionActionResultSchema() map[string]any {
	return map[string]any{
		"$schema":     jsonSchemaDraft,
		"$id":         "https://marasi.app/schemas/rig-action-result.schema.json",
		"title":       "Marasi Rig Action Result",
		"description": "What clients read from an action's return value. They ignore everything else, including an open in another form.",
		"type":        "object",
		"properties":  extensionActionResultProperties(),
	}
}

// ExtensionNotifySchema returns a JSON Schema (draft 2020-12) describing the
// payload of a notify event as clients receive it.
func ExtensionNotifySchema() map[string]any {
	return map[string]any{
		"$schema":              jsonSchemaDraft,
		"$id":                  "https://marasi.app/schemas/rig-notify.schema.json",
		"title":                "Marasi Rig Notification",
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"message"},
		"properties":           extensionActionResultProperties(),
	}
}

// ExtensionBadgeSchema returns a JSON Schema (draft 2020-12) describing the
// payload of a badge event as clients receive it.
func ExtensionBadgeSchema() map[string]any {
	return map[string]any{
		"$schema":              jsonSchemaDraft,
		"$id":                  "https://marasi.app/schemas/rig-badge.schema.json",
		"title":                "Marasi Rig Badge",
		"description":          "Sets or clears the emitting rig's rail badge. A payload with count 0 (or omitted) and dot false (or omitted) clears the badge and is delivered as {}.",
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"count": map[string]any{
				"type":        "integer",
				"minimum":     0,
				"maximum":     math.MaxInt32,
				"description": "Non-negative integer count to show on the rail tile; 0 clears the count.",
			},
			"dot": map[string]any{
				"type":        "boolean",
				"description": "Show a status dot on the rail tile when true.",
			},
			"tone": map[string]any{
				"enum":        []ExtensionBadgeTone{ExtensionBadgeToneNeutral, ExtensionBadgeToneWarning, ExtensionBadgeToneError},
				"description": "Visual tone of the badge; clients default to neutral.",
			},
		},
	}
}

func extensionActionResultProperties() map[string]any {
	return map[string]any{
		"message": map[string]any{
			"type":        "string",
			"pattern":     `\S`,
			"description": "Shown to the researcher.",
		},
		"open": map[string]any{
			"description": "Where the client can take the researcher.",
			"oneOf": []any{
				map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"type", "id"},
					"properties": map[string]any{
						"type": map[string]any{"enum": []ExtensionOpenType{ExtensionOpenPair, ExtensionOpenFinding, ExtensionOpenTestCase, ExtensionOpenLaunchpad}},
						"id":   map[string]any{"type": "string", "format": "uuid"},
					},
				},
				map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"type", "query"},
					"properties": map[string]any{
						"type":  map[string]any{"const": ExtensionOpenQuery},
						"query": map[string]any{"type": "string", "pattern": `\S`, "description": "A Ledger query, as traffic list --query takes."},
					},
				},
				map[string]any{
					"type":                 "object",
					"additionalProperties": false,
					"required":             []string{"type"},
					"properties": map[string]any{
						"type":  map[string]any{"const": ExtensionOpenInterface, "description": "Opens this rig's own interface; cannot target another rig."},
						"focus": map[string]any{"type": "string", "pattern": `\S`, "description": "Optional focus value delivered to this rig's interface."},
					},
				},
			},
		},
	}
}
