package main

import (
	"net/http"
	"testing"
)

func TestLaunchpadRenameCommand(t *testing.T) {
	t.Parallel()

	command := func(name, entryName string) cannedCommandCase {
		return cannedCommandCase{
			name: name, args: []string{"launchpad", "rename", bulkAsOf, bulkIDA, "--name", entryName},
			status: http.StatusOK, response: `{"launchpad_id":"` + bulkAsOf + `","request_id":"` + bulkIDA + `","name":"` + entryName + `"}`,
			method: http.MethodPost, path: "/launchpad/" + bulkAsOf + "/link/" + bulkIDA,
			body:   `{"name":"` + entryName + `"}`,
			stderr: "request " + bulkIDA + " renamed in launchpad " + bulkAsOf + " successfully\n",
		}
	}
	runCannedCommandCases(t, buildMarasi(t), []cannedCommandCase{
		command("launchpad rename", "Login as admin"),
		command("launchpad rename to an empty name", ""),
	})
}

func TestLaunchpadRenameUsage(t *testing.T) {
	t.Parallel()

	assertUsageErrorsBeforeRequest(t, buildMarasi(t), usageArgs(
		[]string{"launchpad", "rename", bulkAsOf, bulkIDA},
		[]string{"launchpad", "rename", bulkAsOf, "--name", "Named"},
		[]string{"launchpad", "rename", "junk", bulkIDA, "--name", "Named"},
		[]string{"launchpad", "rename", bulkAsOf, "junk", "--name", "Named"},
	))
}
