package main

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestMatchedInJSONPassthrough(t *testing.T) {
	pairID := "0193802f-f0e7-73d9-a764-06d21e367809"
	lpID := "0193802f-f0e7-73d9-a764-06d21e367810"
	itemJSON := `{"id":"` + pairID + `","number":7,"scheme":"https","method":"POST","host":"api.example.com","path":"/v1/login","status":"200 OK","status_code":200,"content_type":"application/json","length":"42","metadata":{},"requested_at":"2026-01-02T03:04:05Z","responded_at":"2026-01-02T03:04:06Z","highlight":null,"upstream_proxy":null,"client_protocol":"http/1.1","origin_protocol":"http/1.1","streamed":null,"index_cut":{"request_body":false,"response_body":false},"matched_in":["finding","response_body"]}`

	t.Run("should pass matched_in through in traffic list --json and keep human output readable", func(t *testing.T) {
		body := `{"items":[` + itemJSON + `],"index":{"complete":true}}` + "\n"
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

		stdout, _, err := executeRoot(t, "--config-dir", configDir, "--instance", "work", "traffic", "list", "-q", "token", "--json")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		var page struct {
			Items []struct {
				ID        string   `json:"id"`
				MatchedIn []string `json:"matched_in"`
			} `json:"items"`
		}
		if err := json.Unmarshal([]byte(stdout), &page); err != nil {
			t.Fatalf("decoding traffic list --json: %v\nstdout: %s", err, stdout)
		}
		want := []string{"finding", "response_body"}
		if len(page.Items) != 1 || page.Items[0].ID != pairID || !reflect.DeepEqual(page.Items[0].MatchedIn, want) {
			t.Fatalf("\nwanted:\n%s %v\ngot:\n%+v", pairID, want, page.Items)
		}

		human, _, err := executeRoot(t, "--config-dir", configDir, "--instance", "work", "traffic", "list", "-q", "token")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if !strings.Contains(human, pairID) {
			t.Fatalf("\nwanted pair id in human output:\n%s\ngot:\n%s", pairID, human)
		}
	})

	t.Run("should pass matched_in through in launchpad get --json", func(t *testing.T) {
		body := `{"id":"` + lpID + `","name":"triage","description":"","items":[` + itemJSON + `],"index":{"complete":true}}` + "\n"
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, body)

		stdout, _, err := executeRoot(t, "--config-dir", configDir, "--instance", "work", "launchpad", "get", lpID, "-q", "token", "--json")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		var detail struct {
			Items []struct {
				ID        string   `json:"id"`
				MatchedIn []string `json:"matched_in"`
			} `json:"items"`
		}
		if err := json.Unmarshal([]byte(stdout), &detail); err != nil {
			t.Fatalf("decoding launchpad get --json: %v\nstdout: %s", err, stdout)
		}
		want := []string{"finding", "response_body"}
		if len(detail.Items) != 1 || detail.Items[0].ID != pairID || !reflect.DeepEqual(detail.Items[0].MatchedIn, want) {
			t.Fatalf("\nwanted:\n%s %v\ngot:\n%+v", pairID, want, detail.Items)
		}
	})
}

func TestTrafficCountMatchedIn(t *testing.T) {
	body := `{"count":250,"capped":false,"index":{"complete":true},"matched_in":[` +
		`{"sources":["request_body","request_head"],"count":120,"capped":false},` +
		`{"sources":["metadata","note"],"count":0,"capped":false}]}` + "\n"
	run := func(t *testing.T, body string, args ...string) (string, string, *cannedControlRequest) {
		t.Helper()
		t.Cleanup(func() { trafficCountGroups = nil })
		configDir := serviceConfigDir(t)
		got := startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
		stdout, stderr, err := executeRoot(t, append([]string{"--config-dir", configDir, "--instance", "work", "traffic", "count"}, args...)...)
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		return stdout, stderr, got
	}

	t.Run("should send each --matched-in group as one matched_in parameter", func(t *testing.T) {
		_, _, got := run(t, body, "-q", "zephyr", "--matched-in", "request_head,request_body", "--matched-in", "note,metadata")
		got.mu.Lock()
		defer got.mu.Unlock()
		want := "matched_in=request_head%2Crequest_body&matched_in=note%2Cmetadata&q=zephyr"
		if got.Path != "/traffic/count" || got.RawQuery != want {
			t.Fatalf("\nwanted:\n/traffic/count?%s\ngot:\n%s?%s", want, got.Path, got.RawQuery)
		}
	})

	t.Run("should print the total and a table of group counts", func(t *testing.T) {
		stdout, _, _ := run(t, body, "-q", "zephyr", "--matched-in", "request_head,request_body", "--matched-in", "note,metadata")
		lines := strings.Split(strings.TrimSpace(stdout), "\n")
		if len(lines) != 5 || lines[0] != "250" || !strings.HasPrefix(lines[1], "MATCHED IN") ||
			strings.Join(strings.Fields(lines[2]), " ") != "request_body,request_head 120" ||
			strings.Join(strings.Fields(lines[3]), " ") != "metadata,note 0" || !strings.HasPrefix(lines[4], "MATCHED IN") {
			t.Fatalf("\nwanted:\nthe total, then a MATCHED IN table\ngot:\n%s", stdout)
		}
	})

	t.Run("should pass matched_in through with --json", func(t *testing.T) {
		stdout, _, _ := run(t, body, "-q", "zephyr", "--matched-in", "request_head,request_body", "--matched-in", "note,metadata", "--json")
		var count struct {
			MatchedIn []struct {
				Sources []string `json:"sources"`
				Count   int      `json:"count"`
			} `json:"matched_in"`
		}
		if err := json.Unmarshal([]byte(stdout), &count); err != nil {
			t.Fatal(err)
		}
		if len(count.MatchedIn) != 2 || count.MatchedIn[0].Count != 120 || !reflect.DeepEqual(count.MatchedIn[1].Sources, []string{"metadata", "note"}) {
			t.Fatalf("\nwanted:\nboth groups\ngot:\n%s", stdout)
		}
	})

	t.Run("should explain a count with no matched_in", func(t *testing.T) {
		stdout, stderr, _ := run(t, `{"count":3,"capped":false,"index":{"complete":true}}`+"\n", "-q", `host = "a.test"`, "--matched-in", "note")
		if stdout != "3\n" || !strings.Contains(stderr, noMatchedInNotice) {
			t.Fatalf("\nwanted:\n3 and the notice\ngot:\n%q %q", stdout, stderr)
		}
	})
}
