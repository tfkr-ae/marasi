package main

import (
	"net/http"
	"strings"
	"testing"
)

func TestTrafficIndexCutOutput(t *testing.T) {
	t.Run("should print which bodies the search index cut, and no line when none was", func(t *testing.T) {
		id := "0193802f-f0e7-73d9-a764-06d21e367809"
		head := `{"id":"` + id + `","number":42,"note":"","metadata":{},"request":{"scheme":"https","method":"POST","host":"example.com","path":"/a","raw":"","requested_at":"2026-01-02T03:04:05Z"},"response":{"status":"200 OK","status_code":200,"content_type":"text/plain","length":"0","raw":"","responded_at":"2026-01-02T03:04:06Z"},"upstream_proxy":null,"client_protocol":"http/1.1","origin_protocol":"http/1.1"`
		for body, want := range map[string]string{
			head + `,"index_cut":{"request_body":true,"response_body":true}}`:   "responded_at: 2026-01-02T03:04:06Z\nindex_cut: request_body, response_body\n",
			head + `,"index_cut":{"request_body":false,"response_body":true}}`:  "responded_at: 2026-01-02T03:04:06Z\nindex_cut: response_body\n",
			head + `,"index_cut":{"request_body":false,"response_body":false}}`: "responded_at: 2026-01-02T03:04:06Z\n",
		} {
			configDir := serviceConfigDir(t)
			startCannedControlAPI(t, configDir, "work", http.StatusOK, body)
			stdout, _, err := executeRoot(t, "--config-dir", configDir, "--instance", "work", "traffic", "get", id)
			if err != nil {
				t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
			}
			if !strings.Contains(stdout, want) || (!strings.Contains(want, "index_cut") && strings.Contains(stdout, "index_cut")) {
				t.Fatalf("\nwanted:\n%s\ngot:\n%s", want, stdout)
			}
		}
	})
}
