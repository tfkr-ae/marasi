package service

import (
	"testing"

	"github.com/tfkr-ae/marasi/internal/update"
)

func TestMCPUpdateTools(t *testing.T) {
	t.Parallel()

	t.Run("should check for, cancel and install an update", func(t *testing.T) {
		github := newInstallGitHub(t)
		github.publish("18.10.2026", "new build 18.10.2026")
		release := github.hold()
		defer release()
		target := installedBuildFile(t)
		server := newUpdateServer(t, t.TempDir(), target, "work", github)
		client := newMCPTestClient(t, server)
		events := server.events.subscribe()

		if before := mcpCall[updateBody](t, client, "update", nil); before.LastCheck != nil || before.Available != nil || before.Installed.Version != "01.10.2026" {
			t.Fatalf("\nwanted:\n01.10.2026, never checked\ngot:\n%+v", before)
		}
		if checked := mcpCall[updateBody](t, client, "update_check", nil); checked.Available == nil || checked.Available.Version != "18.10.2026" || checked.LastCheck == nil {
			t.Fatalf("\nwanted:\n18.10.2026 available\ngot:\n%+v", checked)
		}
		client.refuse(t, "update_cancel", nil, "no_install")

		if started := mcpCall[installResponse](t, client, "update_install", nil); started.Joined || started.Install.State != installRunning || started.InstallPath != target {
			t.Fatalf("\nwanted:\nan install running at %s\ngot:\n%+v", target, started)
		}
		github.waitForDownload(t)
		if joined := mcpCall[installResponse](t, client, "update_install", nil); !joined.Joined {
			t.Fatalf("\nwanted:\nthe running install joined\ngot:\n%+v", joined)
		}
		if cancelled := mcpCall[cancelResponse](t, client, "update_cancel", nil); cancelled.Install.State != installFailed || cancelled.Install.Error == nil {
			t.Fatalf("\nwanted:\nfailed as cancelled\ngot:\n%+v", cancelled)
		}
		nextUpdateEvent(t, events, "update.failed")

		release()
		mcpCall[installResponse](t, client, "update_install", nil)
		nextUpdateEvent(t, events, "update.installed")
		if after := mcpCall[updateBody](t, client, "update", nil); !after.RestartRequired || after.Install.State != installInstalled || readFile(t, target) != "new build 18.10.2026" {
			t.Fatalf("\nwanted:\nthe new build, waiting for a restart\ngot:\n%+v", after)
		}
		client.refuse(t, "update_install", nil, "already_installed")
	})

	t.Run("should switch the channel and reinstall only when confirmed", func(t *testing.T) {
		github := newInstallGitHub(t)
		github.publish("20.09.2026", "old release 20.09.2026")
		target := installedBuildFile(t)
		server := newUpdateServer(t, t.TempDir(), target, "work", github)
		client := newMCPTestClient(t, server)
		events := server.events.subscribe()

		for _, channel := range []update.Channel{update.Nightly, update.Release} {
			if switched := mcpCall[updateBody](t, client, "update_channel", map[string]any{"channel": channel}); switched.Channel == nil || *switched.Channel != channel {
				t.Fatalf("\nwanted:\nthe %s channel\ngot:\n%+v", channel, switched)
			}
		}
		if off := mcpCall[updateBody](t, client, "update_auto_check", map[string]any{"auto_check": false}); off.AutoCheck {
			t.Fatalf("\nwanted:\nauto_check false\ngot:\n%+v", off)
		}
		if on := mcpCall[updateBody](t, client, "update_auto_check", map[string]any{"auto_check": true}); !on.AutoCheck {
			t.Fatalf("\nwanted:\nauto_check true\ngot:\n%+v", on)
		}
		client.refuse(t, "update_channel", map[string]any{"channel": "beta"}, "invalid_arguments")
		client.refuse(t, "update_install", nil, "no_update")
		client.refuse(t, "update_reinstall", nil, "invalid_arguments")
		client.refuse(t, "update_reinstall", map[string]any{"confirm": false}, "confirmation_required")
		mcpCall[installResponse](t, client, "update_reinstall", map[string]any{"confirm": true})
		nextUpdateEvent(t, events, "update.installed")
		if got := readFile(t, target); got != "old release 20.09.2026" {
			t.Fatalf("\nwanted:\nthe older build installed\ngot:\n%q", got)
		}
	})

	t.Run("should report a development build and refuse to update it", func(t *testing.T) {
		updates, err := NewUpdates(UpdatesConfig{ConfigDir: t.TempDir(), Version: "dev", Executable: installedBuildFile(t)})
		if err != nil {
			t.Fatal(err)
		}
		server := newTestServer(nil, func() {})
		server.SetUpdates(updates)
		client := newMCPTestClient(t, server)
		client.refuse(t, "update_check", nil, "development_build")
		client.refuse(t, "update_install", nil, "development_build")
	})
}
