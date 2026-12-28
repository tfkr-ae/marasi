package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

const (
	// ExtensionSettingsDocumentKind is the reserved kind of the one Document
	// that holds an installation's saved Extension settings, as a JSON object
	// of setting keys and values.
	ExtensionSettingsDocumentKind = "marasi.settings"
	// ExtensionSettingsDocumentName is the name Marasi gives that Document.
	ExtensionSettingsDocumentName = "Extension settings"
)

var (
	// ErrInvalidExtensionSettings means a setting value is undeclared or does
	// not fit its declaration.
	ErrInvalidExtensionSettings = errors.New("invalid extension settings")
	// ErrExtensionSettingsExist means an installation already has its settings
	// Document, which has to be updated instead.
	ErrExtensionSettingsExist = errors.New("the extension already has a settings document; update it instead")
)

// ExtensionSettingType is the type of an Extension setting's value.
type ExtensionSettingType string

// Extension setting types.
const (
	ExtensionSettingText    ExtensionSettingType = "text"
	ExtensionSettingNumber  ExtensionSettingType = "number"
	ExtensionSettingBoolean ExtensionSettingType = "boolean"
	ExtensionSettingChoice  ExtensionSettingType = "choice"
)

// ExtensionSettingTypes returns a fresh copy of the setting types.
func ExtensionSettingTypes() []ExtensionSettingType {
	return []ExtensionSettingType{ExtensionSettingText, ExtensionSettingNumber, ExtensionSettingBoolean, ExtensionSettingChoice}
}

// ExtensionSetting declares one Extension setting in manifest.json. Min and Max
// belong to a number, and Choices to a choice.
type ExtensionSetting struct {
	Key     string               `json:"key"`
	Label   string               `json:"label"`
	Type    ExtensionSettingType `json:"type"`
	Default any                  `json:"default"`
	Min     *float64             `json:"min,omitempty"`
	Max     *float64             `json:"max,omitempty"`
	Choices []string             `json:"choices,omitempty"`
}

// CheckValue reports why value, as decoded from JSON, does not fit the setting.
func (s ExtensionSetting) CheckValue(value any) error {
	switch s.Type {
	case ExtensionSettingText:
		if _, ok := value.(string); !ok {
			return errors.New("must be text")
		}
	case ExtensionSettingNumber:
		number, ok := value.(float64)
		if !ok {
			return errors.New("must be a number")
		}
		if s.Min != nil && number < *s.Min {
			return fmt.Errorf("must be at least %v", *s.Min)
		}
		if s.Max != nil && number > *s.Max {
			return fmt.Errorf("must be at most %v", *s.Max)
		}
	case ExtensionSettingBoolean:
		if _, ok := value.(bool); !ok {
			return errors.New("must be true or false")
		}
	case ExtensionSettingChoice:
		choice, ok := value.(string)
		if !ok || !slices.Contains(s.Choices, choice) {
			return fmt.Errorf("must be one of %s", strings.Join(s.Choices, ", "))
		}
	default:
		return fmt.Errorf("has unknown type %q", s.Type)
	}
	return nil
}

// ParseText reads raw, as a person types it, as a value of the setting. A
// number and a boolean are written as in JSON, and text and choices as they are.
func (s ExtensionSetting) ParseText(raw string) (any, error) {
	var value any = raw
	if s.Type == ExtensionSettingNumber || s.Type == ExtensionSettingBoolean {
		// Anything that is not JSON stays text, which the check refuses.
		var decoded any
		if json.Unmarshal([]byte(raw), &decoded) == nil {
			value = decoded
		}
	}
	return value, s.CheckValue(value)
}

func (s ExtensionSetting) validate() error {
	if !manifestKeyPattern.MatchString(s.Key) {
		return fmt.Errorf("invalid setting key %q", s.Key)
	}
	if strings.TrimSpace(s.Label) == "" {
		return fmt.Errorf("setting %q label must be non-empty", s.Key)
	}
	if !slices.Contains(ExtensionSettingTypes(), s.Type) {
		return fmt.Errorf("setting %q has unknown type %q", s.Key, s.Type)
	}
	if s.Type != ExtensionSettingNumber && (s.Min != nil || s.Max != nil) {
		return fmt.Errorf("setting %q has min or max, which only a number takes", s.Key)
	}
	if s.Min != nil && s.Max != nil && *s.Min > *s.Max {
		return fmt.Errorf("setting %q min must not be above max", s.Key)
	}
	if s.Type != ExtensionSettingChoice && s.Choices != nil {
		return fmt.Errorf("setting %q has choices, which only a choice takes", s.Key)
	}
	if s.Type == ExtensionSettingChoice {
		seen := make(map[string]bool, len(s.Choices))
		for _, choice := range s.Choices {
			if strings.TrimSpace(choice) == "" || seen[choice] {
				return fmt.Errorf("setting %q choices must be non-empty and unique", s.Key)
			}
			seen[choice] = true
		}
		if len(s.Choices) == 0 {
			return fmt.Errorf("setting %q must list its choices", s.Key)
		}
	}
	if err := s.CheckValue(s.Default); err != nil {
		return fmt.Errorf("setting %q default: %w", s.Key, err)
	}
	return nil
}

// ExtensionSettings are the settings an extension package declares.
type ExtensionSettings []ExtensionSetting

func (s ExtensionSettings) validate() error {
	seen := make(map[string]bool, len(s))
	for _, setting := range s {
		if err := setting.validate(); err != nil {
			return err
		}
		if seen[setting.Key] {
			return fmt.Errorf("duplicate setting key %q", setting.Key)
		}
		seen[setting.Key] = true
	}
	return nil
}

// Lookup returns the setting declared under key.
func (s ExtensionSettings) Lookup(key string) (ExtensionSetting, bool) {
	for _, setting := range s {
		if setting.Key == key {
			return setting, true
		}
	}
	return ExtensionSetting{}, false
}

// Check refuses values with ErrInvalidExtensionSettings when one is undeclared
// or does not fit its declaration.
func (s ExtensionSettings) Check(values map[string]any) error {
	for _, key := range slices.Sorted(maps.Keys(values)) {
		value := values[key]
		setting, ok := s.Lookup(key)
		if !ok {
			return fmt.Errorf("%w: %q is not declared by the extension", ErrInvalidExtensionSettings, key)
		}
		if err := setting.CheckValue(value); err != nil {
			return fmt.Errorf("%w: %q: %w", ErrInvalidExtensionSettings, key, err)
		}
	}
	return nil
}

// Usable returns the saved values that are still declared and valid. Values
// saved under another version of the package may be neither.
func (s ExtensionSettings) Usable(saved map[string]any) map[string]any {
	usable := make(map[string]any, len(saved))
	for _, setting := range s {
		if value, ok := saved[setting.Key]; ok && setting.CheckValue(value) == nil {
			usable[setting.Key] = value
		}
	}
	return usable
}

// Current returns every declared setting's value: the saved one if it is
// usable, and the default otherwise.
func (s ExtensionSettings) Current(saved map[string]any) map[string]any {
	current := s.Usable(saved)
	for _, setting := range s {
		if _, ok := current[setting.Key]; !ok {
			current[setting.Key] = setting.Default
		}
	}
	return current
}

// ParseExtensionSettingValues decodes the body of a settings Document.
func ParseExtensionSettingValues(body []byte) (map[string]any, error) {
	if ensureJSONObject(body) != nil {
		return nil, fmt.Errorf("%w: expected a JSON object of setting keys and values", ErrInvalidExtensionSettings)
	}
	var values map[string]any
	if err := json.Unmarshal(body, &values); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidExtensionSettings, err)
	}
	return values, nil
}

func extensionSettingsSchema() map[string]any {
	types := ExtensionSettingTypes()
	typeEnum := make([]string, len(types))
	rules := make([]any, len(types))
	for i, settingType := range types {
		typeEnum[i] = string(settingType)
		properties := map[string]any{"default": map[string]any{"type": "string"}, "min": false, "max": false, "choices": false}
		then := map[string]any{"properties": properties}
		switch settingType {
		case ExtensionSettingNumber:
			properties["default"] = map[string]any{"type": "number"}
			delete(properties, "min")
			delete(properties, "max")
		case ExtensionSettingBoolean:
			properties["default"] = map[string]any{"type": "boolean"}
		case ExtensionSettingChoice:
			delete(properties, "choices")
			then["required"] = []string{"choices"}
		}
		rules[i] = map[string]any{
			"if":   map[string]any{"properties": map[string]any{"type": map[string]any{"const": string(settingType)}}},
			"then": then,
		}
	}
	return map[string]any{
		"type":        "array",
		"description": "Typed values the researcher sets per project and the extension reads with marasi:settings():get(key). Keys are unique, and each default must be valid for its own declaration.",
		"items": map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"key", "label", "type", "default"},
			"properties": map[string]any{
				"key":     map[string]any{"type": "string", "pattern": manifestKeyPattern.String()},
				"label":   map[string]any{"type": "string", "minLength": 1, "pattern": `.*\S.*`},
				"type":    map[string]any{"type": "string", "enum": typeEnum},
				"default": map[string]any{"type": []string{"string", "number", "boolean"}},
				"min":     map[string]any{"type": "number", "description": "Smallest value of a number."},
				"max":     map[string]any{"type": "number", "description": "Largest value of a number."},
				"choices": map[string]any{
					"type":        "array",
					"description": "The values of a choice.",
					"minItems":    1,
					"uniqueItems": true,
					"items":       map[string]any{"type": "string", "minLength": 1, "pattern": `.*\S.*`},
				},
			},
			"allOf": rules,
		},
	}
}
