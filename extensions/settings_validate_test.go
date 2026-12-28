package extensions

import (
	"context"
	"strings"
	"testing"
)

func settingsManifest(settings string) map[string][]byte {
	return map[string][]byte{
		"manifest.json": []byte(`{"id":"tfkr/tuned","name":"Tuned","version":"1.0.0","settings":` + settings + `}`),
	}
}

func TestValidateExtensionPackage_Settings(t *testing.T) {
	t.Run("should accept every setting type", func(t *testing.T) {
		result := ValidateExtensionPackage(context.Background(), settingsManifest(`[
			{"key":"header","label":"Header","type":"text","default":""},
			{"key":"highlight","label":"Colour","type":"number","default":3,"min":1,"max":8},
			{"key":"offset","label":"Offset","type":"number","default":-0.5},
			{"key":"enabled","label":"Enabled","type":"boolean","default":false},
			{"key":"mode","label":"Mode","type":"choice","default":"fast","choices":["fast","slow"]}
		]`), 1)
		if !result.Valid {
			t.Fatalf("\nwanted:\na valid package\ngot:\n%+v", result.Errors)
		}
	})

	t.Run("should name the file and the setting that is wrong", func(t *testing.T) {
		for _, tc := range []struct{ name, settings, want string }{
			{"duplicate key", `[{"key":"a","label":"A","type":"text","default":""},{"key":"a","label":"B","type":"boolean","default":true}]`, `duplicate setting key "a"`},
			{"bad key", `[{"key":"a b","label":"A","type":"text","default":""}]`, `"a b"`},
			{"blank label", `[{"key":"a","label":" ","type":"text","default":""}]`, `"a" label`},
			{"unknown type", `[{"key":"a","label":"A","type":"colour","default":""}]`, `unknown type "colour"`},
			{"missing default", `[{"key":"a","label":"A","type":"number"}]`, `"a" default`},
			{"null default", `[{"key":"a","label":"A","type":"number","default":null}]`, `"a" default`},
			{"default of another type", `[{"key":"a","label":"A","type":"number","default":"3"}]`, `"a" default`},
			{"default below min", `[{"key":"a","label":"A","type":"number","default":0,"min":1}]`, `at least 1`},
			{"default above max", `[{"key":"a","label":"A","type":"number","default":9,"max":8}]`, `at most 8`},
			{"min above max", `[{"key":"a","label":"A","type":"number","default":3,"min":4,"max":2}]`, `min`},
			{"range on text", `[{"key":"a","label":"A","type":"text","default":"","max":2}]`, `only a number`},
			{"choice without choices", `[{"key":"a","label":"A","type":"choice","default":"x"}]`, `choices`},
			{"blank choice", `[{"key":"a","label":"A","type":"choice","default":"x","choices":["x",""]}]`, `choices`},
			{"duplicate choice", `[{"key":"a","label":"A","type":"choice","default":"x","choices":["x","x"]}]`, `choices`},
			{"default not a choice", `[{"key":"a","label":"A","type":"choice","default":"z","choices":["x","y"]}]`, `one of`},
			{"choices on boolean", `[{"key":"a","label":"A","type":"boolean","default":true,"choices":["x"]}]`, `only a choice`},
		} {
			result := ValidateExtensionPackage(context.Background(), settingsManifest(tc.settings), 1)
			if result.Valid || len(result.Errors) != 1 || result.Errors[0].File != "manifest.json" || !strings.Contains(result.Errors[0].Message, tc.want) {
				t.Errorf("%s\nwanted:\none manifest.json error with %q\ngot:\n%+v", tc.name, tc.want, result.Errors)
			}
		}
	})
}
