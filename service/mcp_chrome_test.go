package service

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestMCPChromeTools(t *testing.T) {
	t.Parallel()

	t.Run("should add, list and remove executable paths", func(t *testing.T) {
		client := newMCPTestClient(t, newChromeHTTPServer(t, ListenerStatus{Status: ListenerInactive}))
		path := map[string]any{"os": "linux", "path": "/opt/chrome & co/chrome"}
		want := []chromePath{{OS: "linux", Path: "/opt/chrome & co/chrome"}}
		if added := mcpCall[chromePathList](t, client, "chrome_path_add", path); !slices.Equal(added.Items, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, added.Items)
		}
		if listed := mcpCall[chromePathList](t, client, "chrome_path_list", nil); !slices.Equal(listed.Items, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, listed.Items)
		}
		client.refuse(t, "chrome_path_add", path, "path_already_exists")
		if left := mcpCall[chromePathList](t, client, "chrome_path_remove", path); len(left.Items) != 0 {
			t.Fatalf("\nwanted:\nno paths\ngot:\n%v", left.Items)
		}
		client.refuse(t, "chrome_path_remove", path, "not_found")
		client.refuse(t, "chrome_path_add", map[string]any{"os": "linux", "path": ""}, "invalid_chrome_request")
		client.refuse(t, "chrome_path_add", map[string]any{"os": "plan9", "path": "/chrome"}, "invalid_arguments")
	})

	t.Run("should send an agent that adds a path to service_status for the operating system", func(t *testing.T) {
		client := newMCPTestClient(t, newChromeHTTPServer(t, ListenerStatus{Status: ListenerInactive}))
		if message := client.refuse(t, "chrome_path_add", map[string]any{"path": "/chrome"}, "invalid_arguments"); !strings.Contains(message, "service_status") {
			t.Fatalf("\nwanted:\na refusal that names service_status\ngot:\n%s", message)
		}
		if description := client.tools["chrome_path_add"].description; !strings.Contains(description, "os from service_status") {
			t.Fatalf("\nwanted:\na description that takes os from service_status\ngot:\n%s", description)
		}
	})

	t.Run("should add, list and remove profiles", func(t *testing.T) {
		client := newMCPTestClient(t, newChromeHTTPServer(t, ListenerStatus{Status: ListenerInactive}))
		want := []chromeProfile{{Name: "second user"}}
		if added := mcpCall[chromeProfileList](t, client, "chrome_profile_add", map[string]any{"name": "second user"}); !slices.Equal(added.Items, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, added.Items)
		}
		client.refuse(t, "chrome_profile_add", map[string]any{"name": "second user"}, "profile_already_exists")
		client.refuse(t, "chrome_profile_add", map[string]any{"name": "../up"}, "invalid_chrome_request")
		if listed := mcpCall[chromeProfileList](t, client, "chrome_profile_list", nil); !slices.Equal(listed.Items, want) {
			t.Fatalf("\nwanted:\n%v\ngot:\n%v", want, listed.Items)
		}
		if left := mcpCall[chromeProfileList](t, client, "chrome_profile_remove", map[string]any{"name": "second user"}); len(left.Items) != 0 {
			t.Fatalf("\nwanted:\nno profiles\ngot:\n%v", left.Items)
		}
		client.refuse(t, "chrome_profile_remove", map[string]any{"name": "second user"}, "not_found")
	})

	t.Run("should start Chrome, with a CDP endpoint only when asked", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("test executable is a shell script")
		}
		client := newMCPTestClient(t, newChromeHTTPServer(t, activeListenerStatus("127.0.0.1:43210")))
		const browserPath = "/devtools/browser/5d1c2b9e-0f7a-4f43-8a52-3e7b9c1d2a64"
		port := startCDPVersionServer(t, browserPath)
		// The registered path is tried first, so the test never starts a real Chrome.
		executable, argsPath := writeCDPFakeChrome(t, t.TempDir(), port+`\n`+browserPath)
		client.call(t, "chrome_path_add", map[string]any{"os": runtime.GOOS, "path": executable})
		client.call(t, "chrome_profile_add", map[string]any{"name": "pentest"})

		if started := mcpCall[chromeStartResponse](t, client, "chrome_start", nil); started != (chromeStartResponse{Status: "started", Profile: "default-profile"}) {
			t.Fatalf("\nwanted:\ndefault-profile started with no CDP endpoint\ngot:\n%+v", started)
		}
		// Each Chrome writes its arguments last, so waiting for them keeps it
		// from writing to the temp folder while the test removes it.
		readFakeChromeArgs(t, argsPath)
		if err := os.Remove(argsPath); err != nil {
			t.Fatal(err)
		}
		started := mcpCall[chromeStartResponse](t, client, "chrome_start", map[string]any{"profile": "pentest", "cdp": true})
		want := CDPEndpoint{HTTP: "http://127.0.0.1:" + port, WS: fmt.Sprintf("ws://127.0.0.1:%s%s", port, browserPath)}
		if started.Profile != "pentest" || started.CDP == nil || *started.CDP != want {
			t.Fatalf("\nwanted:\npentest at %+v\ngot:\n%+v, %+v", want, started, started.CDP)
		}
		readFakeChromeArgs(t, argsPath)
		client.refuse(t, "chrome_start", map[string]any{"profile": "missing"}, "not_found")
	})

	t.Run("should refuse to start Chrome without a proxy listener", func(t *testing.T) {
		client := newMCPTestClient(t, newChromeHTTPServer(t, ListenerStatus{Status: ListenerInactive}))
		client.refuse(t, "chrome_start", nil, "listener_inactive")
	})
}
