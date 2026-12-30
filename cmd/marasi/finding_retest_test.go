package main

import (
	"net/http"
	"testing"
)

func TestFindingRetestCommands(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)
	findingID := "01938032-1b17-7243-b035-e6a9f4645904"
	retestID := "01938032-1b17-7243-b035-e6a9f4645905"
	pairA := "0193802f-f0e7-73d9-a764-06d21e367801"
	pairB := "0193802f-f0e7-73d9-a764-06d21e367802"

	t.Run("should send create fields and report on stderr", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		response := `{"id":"` + retestID + `","finding_id":"` + findingID + `","status":"Fixed","note":"Patched","tested_at":"2026-12-20T10:00:00Z","created_at":"2026-12-20T10:00:00Z"}` + "\n"
		sent := startCannedControlAPI(t, configDir, "work", http.StatusOK, response)

		stdout, stderr, err := runMarasi(binary, "--config-dir", configDir, "--instance", "work",
			"finding", "retest", "create", findingID,
			"--status", "Fixed", "--note", "Patched", "--tested-at", "2026-12-20T10:00:00Z",
			"--request", pairA, "--request", pairB)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		got := sent.snapshot()
		wantBody := `{"status":"Fixed","note":"Patched","tested_at":"2026-12-20T10:00:00Z","requests":["` + pairA + `","` + pairB + `"]}`
		if got.Method != http.MethodPost || got.Path != "/finding/"+findingID+"/retest" || got.Body != wantBody {
			t.Fatalf("\nwanted:\nPOST /finding/%s/retest %s\ngot:\n%s %s %s", findingID, wantBody, got.Method, got.Path, got.Body)
		}
		if stdout != "" || stderr != "finding retest "+retestID+" created successfully\n" {
			t.Fatalf("\nwanted:\nstderr confirmation\ngot:\nstdout=%q stderr=%q", stdout, stderr)
		}
	})

	runCannedCommandCases(t, binary, []cannedCommandCase{
		{
			name:     "list",
			args:     []string{"finding", "retest", "list", findingID},
			response: `{"items":[{"id":"` + retestID + `","finding_id":"` + findingID + `","status":"Partial","note":"Half fixed","tested_at":"2026-12-20T10:00:00Z","created_at":"2026-12-20T10:00:00Z","items":[{"id":"` + pairA + `"}]}]}` + "\n",
			method:   http.MethodGet,
			path:     "/finding/" + findingID + "/retest",
			stdout: "ID                                    STATUS   TESTED AT             REQUESTS  NOTE\n" +
				retestID + "  Partial  2026-12-20T10:00:00Z  1         Half fixed\n" +
				"ID                                    STATUS   TESTED AT             REQUESTS  NOTE\n",
		},
		{
			name:     "get",
			args:     []string{"finding", "retest", "get", findingID, retestID},
			response: `{"id":"` + retestID + `","finding_id":"` + findingID + `","status":"Fixed","note":"Verified","tested_at":"2026-12-20T10:00:00Z","created_at":"2026-12-20T10:01:00Z","items":[{"id":"` + pairA + `"}]}` + "\n",
			method:   http.MethodGet,
			path:     "/finding/" + findingID + "/retest/" + retestID,
			stdout:   "id: " + retestID + "\nfinding_id: " + findingID + "\nstatus: Fixed\ntested_at: 2026-12-20T10:00:00Z\ncreated_at: 2026-12-20T10:01:00Z\nrequests: 1\nnote: Verified\n",
		},
		{
			name:     "update",
			args:     []string{"finding", "retest", "update", findingID, retestID, "--status", "Vulnerable", "--note", "Still fails"},
			response: `{"id":"` + retestID + `","finding_id":"` + findingID + `","status":"Vulnerable","note":"Still fails","tested_at":"2026-12-20T10:00:00Z","created_at":"2026-12-20T10:01:00Z"}` + "\n",
			method:   http.MethodPost,
			path:     "/finding/" + findingID + "/retest/" + retestID,
			body:     `{"status":"Vulnerable","note":"Still fails"}`,
			stderr:   "finding retest " + retestID + " updated successfully\n",
		},
		{
			name:     "delete",
			args:     []string{"finding", "retest", "delete", findingID, retestID},
			response: `{"finding_id":"` + findingID + `","id":"` + retestID + `"}` + "\n",
			method:   http.MethodDelete,
			path:     "/finding/" + findingID + "/retest/" + retestID,
			stderr:   "finding retest " + retestID + " deleted successfully\n",
		},
		{
			name:     "link",
			args:     []string{"finding", "retest", "link", findingID, retestID, "--request", pairA},
			response: `{"finding_id":"` + findingID + `","retest_id":"` + retestID + `","id":"` + pairA + `"}` + "\n",
			method:   http.MethodPost,
			path:     "/finding/" + findingID + "/retest/" + retestID + "/traffic",
			body:     `{"id":"` + pairA + `"}`,
			stderr:   "request " + pairA + " linked to finding retest " + retestID + " successfully\n",
		},
		{
			name:     "unlink",
			args:     []string{"finding", "retest", "unlink", findingID, retestID, "--request", pairA},
			response: `{"finding_id":"` + findingID + `","retest_id":"` + retestID + `","id":"` + pairA + `"}` + "\n",
			method:   http.MethodDelete,
			path:     "/finding/" + findingID + "/retest/" + retestID + "/traffic/" + pairA,
			stderr:   "request " + pairA + " unlinked from finding retest " + retestID + " successfully\n",
		},
	})

	t.Run("should refuse missing flags before sending a request", func(t *testing.T) {
		assertUsageErrorsBeforeRequest(t, binary, usageArgs(
			[]string{"finding", "retest", "create", findingID},
			[]string{"finding", "retest", "create", findingID, "--status", ""},
			[]string{"finding", "retest", "update", findingID, retestID},
			[]string{"finding", "retest", "update", findingID, retestID, "--status", ""},
			[]string{"finding", "retest", "link", findingID, retestID},
			[]string{"finding", "retest", "unlink", findingID, retestID},
		))
	})
}
