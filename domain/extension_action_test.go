package domain

import (
	"encoding/json"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestParseExtensionActionResult(t *testing.T) {
	t.Parallel()

	const validID = "01937d13-9632-7f84-add5-14ec2c2c7f43"

	for _, test := range []struct {
		name string
		raw  string
		want ExtensionActionResult
	}{
		{
			name: "pair open",
			raw:  `{"message":"Done","open":{"type":"pair","id":"` + validID + `"}}`,
			want: ExtensionActionResult{Message: "Done", Open: &ExtensionOpen{Type: ExtensionOpenPair, ID: validID}},
		},
		{
			name: "query open",
			raw:  `{"message":"Done","open":{"type":"query","query":"highlight = 3"}}`,
			want: ExtensionActionResult{Message: "Done", Open: &ExtensionOpen{Type: ExtensionOpenQuery, Query: "highlight = 3"}},
		},
		{
			name: "interface open without focus",
			raw:  `{"message":"Opened","open":{"type":"interface"}}`,
			want: ExtensionActionResult{Message: "Opened", Open: &ExtensionOpen{Type: ExtensionOpenInterface}},
		},
		{
			name: "interface open with focus",
			raw:  `{"message":"Opened","open":{"type":"interface","focus":"entry-42"}}`,
			want: ExtensionActionResult{Message: "Opened", Open: &ExtensionOpen{Type: ExtensionOpenInterface, Focus: "entry-42"}},
		},
		{
			name: "interface open alone",
			raw:  `{"open":{"type":"interface","focus":"row-7"}}`,
			want: ExtensionActionResult{Open: &ExtensionOpen{Type: ExtensionOpenInterface, Focus: "row-7"}},
		},
		{
			name: "interface open rejects extra id field",
			raw:  `{"message":"Nope","open":{"type":"interface","id":"` + validID + `"}}`,
			want: ExtensionActionResult{Message: "Nope"},
		},
		{
			name: "interface open rejects extra rig_id field",
			raw:  `{"message":"Nope","open":{"type":"interface","rig_id":"` + validID + `","focus":"entry-1"}}`,
			want: ExtensionActionResult{Message: "Nope"},
		},
		{
			name: "interface open rejects extra extension_id field",
			raw:  `{"message":"Nope","open":{"type":"interface","extension_id":"` + validID + `"}}`,
			want: ExtensionActionResult{Message: "Nope"},
		},
		{
			name: "interface open rejects extra target field",
			raw:  `{"message":"Nope","open":{"type":"interface","target":"tfkr/other"}}`,
			want: ExtensionActionResult{Message: "Nope"},
		},
		{
			name: "interface open rejects empty focus",
			raw:  `{"message":"Nope","open":{"type":"interface","focus":""}}`,
			want: ExtensionActionResult{Message: "Nope"},
		},
		{
			name: "interface open rejects blank focus",
			raw:  `{"message":"Nope","open":{"type":"interface","focus":"   "}}`,
			want: ExtensionActionResult{Message: "Nope"},
		},
		{
			name: "interface open rejects null focus",
			raw:  `{"message":"Nope","open":{"type":"interface","focus":null}}`,
			want: ExtensionActionResult{Message: "Nope"},
		},
		{
			name: "interface open rejects non-string focus",
			raw:  `{"message":"Nope","open":{"type":"interface","focus":42}}`,
			want: ExtensionActionResult{Message: "Nope"},
		},
	} {
		t.Run("should handle "+test.name, func(t *testing.T) {
			got := ParseExtensionActionResult([]byte(test.raw))
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", test.want, got)
			}
		})
	}
}

func TestParseExtensionBadge(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name     string
		raw      string
		want     ExtensionBadge
		wantJSON string
		cleared  bool
	}{
		{
			name:     "count and error tone",
			raw:      `{"count":3,"tone":"error"}`,
			want:     ExtensionBadge{Count: 3, Tone: ExtensionBadgeToneError},
			wantJSON: `{"count":3,"tone":"error"}`,
		},
		{
			name:     "count alone",
			raw:      `{"count":12}`,
			want:     ExtensionBadge{Count: 12},
			wantJSON: `{"count":12}`,
		},
		{
			name:     "dot and warning tone",
			raw:      `{"dot":true,"tone":"warning"}`,
			want:     ExtensionBadge{Dot: true, Tone: ExtensionBadgeToneWarning},
			wantJSON: `{"dot":true,"tone":"warning"}`,
		},
		{
			name:     "dot alone",
			raw:      `{"dot":true}`,
			want:     ExtensionBadge{Dot: true},
			wantJSON: `{"dot":true}`,
		},
		{
			name:     "count and dot and neutral tone",
			raw:      `{"count":5,"dot":true,"tone":"neutral"}`,
			want:     ExtensionBadge{Count: 5, Dot: true, Tone: ExtensionBadgeToneNeutral},
			wantJSON: `{"count":5,"dot":true,"tone":"neutral"}`,
		},
		{
			name:     "zero count with dot true keeps dot",
			raw:      `{"count":0,"dot":true,"tone":"warning"}`,
			want:     ExtensionBadge{Dot: true, Tone: ExtensionBadgeToneWarning},
			wantJSON: `{"dot":true,"tone":"warning"}`,
		},
		{
			name:     "positive count with dot false keeps count",
			raw:      `{"count":2,"dot":false,"tone":"error"}`,
			want:     ExtensionBadge{Count: 2, Tone: ExtensionBadgeToneError},
			wantJSON: `{"count":2,"tone":"error"}`,
		},
		{
			name:     "whole float count",
			raw:      `{"count":4.0}`,
			want:     ExtensionBadge{Count: 4},
			wantJSON: `{"count":4}`,
		},
		{
			name:     "scientific whole count",
			raw:      `{"count":1e2}`,
			want:     ExtensionBadge{Count: 100},
			wantJSON: `{"count":100}`,
		},
		{
			name:     "max int32 count",
			raw:      `{"count":` + strconv.Itoa(math.MaxInt32) + `}`,
			want:     ExtensionBadge{Count: math.MaxInt32},
			wantJSON: `{"count":` + strconv.Itoa(math.MaxInt32) + `}`,
		},
		{
			name:     "count zero clears",
			raw:      `{"count":0}`,
			want:     ExtensionBadge{},
			wantJSON: `{}`,
			cleared:  true,
		},
		{
			name:     "dot false clears",
			raw:      `{"dot":false}`,
			want:     ExtensionBadge{},
			wantJSON: `{}`,
			cleared:  true,
		},
		{
			name:     "count zero and dot false clears",
			raw:      `{"count":0,"dot":false}`,
			want:     ExtensionBadge{},
			wantJSON: `{}`,
			cleared:  true,
		},
		{
			name:     "count zero with valid tone clears",
			raw:      `{"count":0,"tone":"error"}`,
			want:     ExtensionBadge{},
			wantJSON: `{}`,
			cleared:  true,
		},
		{
			name:     "tone alone clears",
			raw:      `{"tone":"neutral"}`,
			want:     ExtensionBadge{},
			wantJSON: `{}`,
			cleared:  true,
		},
		{
			name:     "empty object clears",
			raw:      `{}`,
			want:     ExtensionBadge{},
			wantJSON: `{}`,
			cleared:  true,
		},
		{
			name:     "null clears",
			raw:      `null`,
			want:     ExtensionBadge{},
			wantJSON: `{}`,
			cleared:  true,
		},
		{
			name:     "empty bytes clears",
			raw:      ``,
			want:     ExtensionBadge{},
			wantJSON: `{}`,
			cleared:  true,
		},
	} {
		t.Run("should accept "+test.name, func(t *testing.T) {
			got, err := ParseExtensionBadge([]byte(test.raw))
			if err != nil {
				t.Fatalf("\nwanted:\n%+v\ngot error:\n%v", test.want, err)
			}
			if got != test.want {
				t.Fatalf("\nwanted:\n%+v\ngot:\n%+v", test.want, got)
			}
			if got.Cleared() != test.cleared {
				t.Fatalf("\nwanted:\ncleared=%v\ngot:\n%v", test.cleared, got.Cleared())
			}
			encoded, err := json.Marshal(got)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			if string(encoded) != test.wantJSON {
				t.Fatalf("\nwanted JSON:\n%s\ngot:\n%s", test.wantJSON, encoded)
			}
		})
	}

	for _, test := range []struct {
		name    string
		raw     string
		wantErr string
	}{
		{"negative count", `{"count":-1}`, "non-negative integer"},
		{"fractional count", `{"count":1.5}`, "non-negative integer"},
		{"overflow count", `{"count":2147483648}`, "non-negative integer"},
		{"huge scientific count", `{"count":1e30}`, "non-negative integer"},
		{"string count", `{"count":"3"}`, "non-negative integer"},
		{"bool count", `{"count":true}`, "non-negative integer"},
		{"null count", `{"count":null}`, "non-negative integer"},
		{"string dot", `{"dot":"true"}`, "boolean"},
		{"number dot", `{"dot":1}`, "boolean"},
		{"null dot", `{"dot":null}`, "boolean"},
		{"invalid tone", `{"count":1,"tone":"info"}`, "tone"},
		{"uppercase tone", `{"count":1,"tone":"ERROR"}`, "tone"},
		{"empty tone", `{"count":1,"tone":""}`, "tone"},
		{"number tone", `{"count":1,"tone":7}`, "tone"},
		{"null tone", `{"count":1,"tone":null}`, "tone"},
		{"invalid tone even when count is zero", `{"count":0,"tone":"bad"}`, "tone"},
		{"unknown rig_id field", `{"count":1,"rig_id":"01937d13-9632-7f84-add5-14ec2c2c7f43"}`, "unknown field"},
		{"unknown extra field", `{"count":1,"label":"hi"}`, "unknown field"},
		{"string payload", `"3"`, "object"},
		{"number payload", `3`, "object"},
		{"bool payload", `true`, "object"},
		{"empty array payload", `[]`, "object"},
		{"array payload", `[1,2]`, "object"},
		{"trailing JSON", `{}{}`, "single JSON object"},
	} {
		t.Run("should reject "+test.name, func(t *testing.T) {
			if got, err := ParseExtensionBadge([]byte(test.raw)); err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("\nwanted error containing %q\ngot:\n%+v err=%v", test.wantErr, got, err)
			}
		})
	}
}
