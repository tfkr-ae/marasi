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
