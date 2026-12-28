package domain

import (
	"encoding/json"
	"strings"

	"github.com/google/uuid"
)

// MaxExtensionActionIDs is the most ids one Extension action run can act on.
const MaxExtensionActionIDs = 1000

// ExtensionEventNotify is the reserved Extension event name whose payload is an
// ExtensionActionResult with a message, for a client to show as a notification.
const ExtensionEventNotify = "notify"

// ExtensionActionInput is what a client sends to an action's Extension route.
// IDs is empty for the project.
type ExtensionActionInput struct {
	Type ExtensionActionTarget `json:"type"`
	IDs  []string              `json:"ids,omitempty"`
}

// ExtensionOpenType names what a client opens for an ExtensionOpen.
type ExtensionOpenType string

// Every type an ExtensionOpen can have. All but the query name an entity by id.
const (
	ExtensionOpenPair      ExtensionOpenType = "pair"
	ExtensionOpenFinding   ExtensionOpenType = "finding"
	ExtensionOpenTestCase  ExtensionOpenType = "test_case"
	ExtensionOpenLaunchpad ExtensionOpenType = "launchpad"
	ExtensionOpenQuery     ExtensionOpenType = "query"
)

// ExtensionOpen names where an action's result or a notification can take the
// researcher: an entity by ID, or a Ledger query.
type ExtensionOpen struct {
	Type  ExtensionOpenType `json:"type"`
	ID    string            `json:"id,omitempty"`
	Query string            `json:"query,omitempty"`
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
	default:
		return nil
	}
}

const jsonSchemaDraft = "https://json-schema.org/draft/2020-12/schema"

// ExtensionActionInputSchema returns a JSON Schema (draft 2020-12) describing
// the input a client sends to an action's Extension route.
func ExtensionActionInputSchema() map[string]any {
	return map[string]any{
		"$schema": jsonSchemaDraft,
		"$id":     "https://marasi.app/schemas/extension-action-input.schema.json",
		"title":   "Marasi Extension Action Input",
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
		"$id":         "https://marasi.app/schemas/extension-action-result.schema.json",
		"title":       "Marasi Extension Action Result",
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
		"$id":                  "https://marasi.app/schemas/extension-notify.schema.json",
		"title":                "Marasi Extension Notification",
		"type":                 "object",
		"additionalProperties": false,
		"required":             []string{"message"},
		"properties":           extensionActionResultProperties(),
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
			},
		},
	}
}
