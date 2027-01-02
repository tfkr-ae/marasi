package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExtensionAPICommand(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	// The reference needs no instance, so an unusable instance name must not stop it.
	run := func(args ...string) (string, string, error) {
		return runMarasi(binary, append([]string{"--config-dir", t.TempDir(), "--instance", "../bad", "rig", "api"}, args...)...)
	}

	t.Run("should list every part and Phase 3 libraries and types in the overview", func(t *testing.T) {
		stdout, stderr, err := run()
		if err != nil || stderr != "" {
			t.Fatalf("\nwanted:\nthe overview\ngot:\nstderr %q, error %v", stderr, err)
		}
		for _, want := range []string{
			"marasi.strings:upper(s)",
			"marasi.regex",
			"marasi.crypto.aes.gcm",
			"documents",
			"state",
			"secrets",
			"settings",
			"traffic",
			"websocket",
			"streams",
			"logbook",
			"launchpad",
			"RequestBuilder",
			"no string library",
			"hooks:read",
			"hooks:write",
			"marasi rig api NAME",
		} {
			if !strings.Contains(stdout, want) {
				t.Errorf("\nwanted:\n%q in the overview\ngot:\n%s", want, stdout)
			}
		}
	})

	t.Run("should omit removed marasi.repo from help", func(t *testing.T) {
		stdout, _, err := run("--help")
		if err != nil {
			t.Fatalf("rig api --help: %v", err)
		}
		if strings.Contains(stdout, "marasi.repo") {
			t.Errorf("\nwanted:\nno marasi.repo in help\ngot:\n%s", stdout)
		}
	})

	t.Run("should list a library's functions with vm and effect metadata", func(t *testing.T) {
		stdout, _, err := run("marasi.regex")
		if err != nil {
			t.Fatalf("\nwanted:\nthe library\ngot:\n%v", err)
		}
		for _, want := range []string{"marasi.regex:compile(", "marasi.regex:match(", "vm: both", "effect: pure"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("\nwanted:\n%q\ngot:\n%s", want, stdout)
			}
		}
	})

	t.Run("should name a library's sub-libraries", func(t *testing.T) {
		stdout, _, err := run("marasi.crypto.aes")
		if err != nil {
			t.Fatalf("\nwanted:\nthe library\ngot:\n%v", err)
		}
		for _, want := range []string{"marasi.crypto.aes:generate_key(", "marasi.crypto.aes.gcm", "marasi.crypto.aes.cbc"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("\nwanted:\n%q\ngot:\n%s", want, stdout)
			}
		}
	})

	t.Run("should list sub-libraries for a table with only sub-libraries", func(t *testing.T) {
		stdout, _, err := run("marasi.encoding")
		if err != nil {
			t.Fatalf("\nwanted:\nthe library\ngot:\n%v", err)
		}
		if !strings.Contains(stdout, "marasi.encoding.hex") || !strings.Contains(stdout, "marasi.encoding.json") {
			t.Errorf("\nwanted:\nmarasi.encoding.hex and marasi.encoding.json\ngot:\n%s", stdout)
		}
		stdout, _, err = run("marasi")
		if err != nil || !strings.Contains(stdout, "  marasi.encoding\n") {
			t.Errorf("\nwanted:\nmarasi to list marasi.encoding\ngot:\n%s %v", stdout, err)
		}
	})

	t.Run("should accept dot or colon form for one function and print vm and effect", func(t *testing.T) {
		for _, name := range []string{"marasi.strings:upper", "marasi.strings.upper"} {
			stdout, _, err := run(name)
			if err != nil {
				t.Fatalf("\nwanted:\n%s\ngot:\n%v", name, err)
			}
			if !strings.HasPrefix(stdout, "marasi.strings:upper(") {
				t.Errorf("\nwanted:\nthe signature first\ngot:\n%s", stdout)
			}
			if !strings.Contains(stdout, "vm: both") || !strings.Contains(stdout, "effect: pure") {
				t.Errorf("\nwanted:\nvm and effect metadata\ngot:\n%s", stdout)
			}
			if strings.Contains(stdout, "lower(") {
				t.Errorf("\nwanted:\nonly upper\ngot:\n%s", stdout)
			}
		}
	})

	t.Run("should list a type's methods with permissions and effects", func(t *testing.T) {
		stdout, _, err := run("traffic")
		if err != nil {
			t.Fatalf("\nwanted:\nthe type\ngot:\n%v", err)
		}
		for _, want := range []string{"traffic:set_metadata(", "permission: traffic:write", "vm: routes", "effect: write"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("\nwanted:\n%q\ngot:\n%s", want, stdout)
			}
		}
	})

	t.Run("should print all permissions for a method with multiple permissions", func(t *testing.T) {
		stdout, _, err := run("launchpad:launch")
		if err != nil {
			t.Fatalf("\nwanted:\nthe method\ngot:\n%v", err)
		}
		for _, want := range []string{"launchpad:launch(", "permissions: launchpad:write, network", "vm: routes", "effect: network"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("\nwanted:\n%q\ngot:\n%s", want, stdout)
			}
		}
	})

	t.Run("should print one method and its summary", func(t *testing.T) {
		stdout, _, err := run("wsmsg:direction")
		if err != nil {
			t.Fatalf("\nwanted:\nthe method\ngot:\n%v", err)
		}
		if !strings.HasPrefix(stdout, "wsmsg:direction() -> string\n") || !strings.Contains(stdout, `"client" or "server"`) {
			t.Errorf("\nwanted:\nwsmsg:direction and its summary\ngot:\n%s", stdout)
		}
	})

	t.Run("should list hooks", func(t *testing.T) {
		stdout, _, err := run("hooks")
		if err != nil {
			t.Fatalf("\nwanted:\nthe hooks\ngot:\n%v", err)
		}
		if strings.TrimSpace(stdout) == "" {
			t.Fatalf("\nwanted:\nnon-empty hooks listing\ngot:\n%q", stdout)
		}
	})

	t.Run("should describe actions and reserved events", func(t *testing.T) {
		for _, test := range []struct {
			args []string
			want []string
		}{
			{nil, []string{"\nACTIONS\n", "\nEVENTS\n  notify", "\n  badge("}},
			{[]string{"actions"}, []string{"input: {type:", "result: {message?: string, open?: open}", "open: {type:", "1000", `"launchpad"`, `{type: "interface", focus?: string}`}},
			{[]string{"events"}, []string{"notify", "message: string", "badge", `count?: integer`, `"warning"`, `"error"`}},
			{[]string{"notify"}, []string{"message: string", "vm: both", "effect: emit"}},
			{[]string{"badge"}, []string{"count?: integer", "dot?: boolean", `"neutral"|"warning"|"error"`, "vm: both", "effect: emit"}},
		} {
			stdout, _, err := run(test.args...)
			if err != nil {
				t.Fatalf("%v: %v", test.args, err)
			}
			for _, want := range test.want {
				if !strings.Contains(stdout, want) {
					t.Errorf("%v\nwanted:\n%q\ngot:\n%s", test.args, want, stdout)
				}
			}
		}
	})

	t.Run("should fail for an unknown name", func(t *testing.T) {
		stdout, stderr, err := run("marasi.nope")
		if err == nil || stdout != "" || !strings.Contains(stderr, `no Lua API entry named "marasi.nope"`) {
			t.Errorf("\nwanted:\nan error naming marasi.nope\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
		}
	})

	t.Run("should return the whole reference as json overview", func(t *testing.T) {
		stdout, _, err := run("--json")
		if err != nil {
			t.Fatalf("\nwanted:\nJSON\ngot:\n%v", err)
		}
		var ref struct {
			Hooks     []struct{ Name string } `json:"hooks"`
			Libraries []struct{ Name string } `json:"libraries"`
			Types     []struct{ Name string } `json:"types"`
		}
		if err := json.Unmarshal([]byte(stdout), &ref); err != nil {
			t.Fatalf("\nwanted:\none JSON value\ngot:\n%v", err)
		}
		if len(ref.Hooks) == 0 || len(ref.Libraries) == 0 || len(ref.Types) == 0 {
			t.Errorf("\nwanted:\nhooks, libraries, and types\ngot:\n%+v", ref)
		}
	})

	t.Run("should include vm, effect, and permissions in json for one function", func(t *testing.T) {
		stdout, _, err := run("marasi.strings.upper", "--json")
		if err != nil {
			t.Fatalf("\nwanted:\nJSON\ngot:\n%v", err)
		}
		var entry struct {
			Kind      string `json:"kind"`
			Name      string `json:"name"`
			Signature string `json:"signature"`
			Summary   string `json:"summary"`
			VM        string `json:"vm"`
			Effect    string `json:"effect"`
		}
		if err := json.Unmarshal([]byte(stdout), &entry); err != nil {
			t.Fatalf("\nwanted:\none JSON object\ngot:\n%v", err)
		}
		if entry.Kind != "function" || entry.Name != "marasi.strings:upper" || entry.Signature == "" || entry.Summary == "" || entry.VM != "both" || entry.Effect != "pure" {
			t.Errorf("\nwanted:\nfunction marasi.strings:upper with vm=both effect=pure\ngot:\n%+v", entry)
		}

		stdout, _, err = run("launchpad:launch", "--json")
		if err != nil {
			t.Fatalf("\nwanted:\nJSON\ngot:\n%v", err)
		}
		var method struct {
			Kind        string   `json:"kind"`
			Name        string   `json:"name"`
			VM          string   `json:"vm"`
			Effect      string   `json:"effect"`
			Permissions []string `json:"permissions"`
		}
		if err := json.Unmarshal([]byte(stdout), &method); err != nil {
			t.Fatalf("\nwanted:\none JSON object\ngot:\n%v", err)
		}
		if method.Kind != "method" || method.Name != "launchpad:launch" || method.VM != "routes" || method.Effect != "network" || len(method.Permissions) != 2 {
			t.Errorf("\nwanted:\nmethod launchpad:launch with 2 permissions\ngot:\n%+v", method)
		}
	})
}
