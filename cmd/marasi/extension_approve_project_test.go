package main

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestExtensionApproveProject(t *testing.T) {
	t.Parallel()
	binary := buildMarasi(t)

	for _, tc := range []struct {
		name string
		args []string
		want string // the project token of every request about the extension
	}{
		{"should not approve in a project that opened after the review", nil, "reviewed"},
		{"should require the project that --project-token names", []string{"--project-token", "named"}, "named"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir := serviceConfigDir(t)
			sent := startCannedControlAPIHandler(t, configDir, "approve", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/service/status":
					io.WriteString(w, `{"project_token":"reviewed"}`)
				case r.Method == http.MethodPost && r.Header.Get("X-Marasi-Project-Token") != "":
					// Another client opened a clone of the project after the review.
					w.WriteHeader(http.StatusConflict)
					io.WriteString(w, `{"error":"project_changed","message":"the open project changed"}`)
				case r.URL.Path == "/extensions":
					io.WriteString(w, `{"items":[`+settingsDetail+`]}`)
				default:
					io.WriteString(w, settingsDetail)
				}
			})

			args := append([]string{"--config-dir", configDir, "--instance", "approve", "extension", "approve", "tfkr/tuned"}, tc.args...)
			_, stderr, err := runMarasi(binary, args...)
			if err == nil || !strings.Contains(stderr, "project_changed") {
				t.Fatalf("\nwanted:\nproject_changed\ngot:\n%q, error %v", stderr, err)
			}
			var paths, tokens []string
			for _, request := range sent.requests() {
				if request.Path != "/service/status" {
					paths = append(paths, request.Method+" "+request.Path)
					tokens = append(tokens, request.Header.Get("X-Marasi-Project-Token"))
				}
			}
			wantPaths := []string{"GET /extensions", "GET /extensions/" + settingsExtID, "POST /extensions/" + settingsExtID + "/approve"}
			if !slices.Equal(paths, wantPaths) || !slices.Equal(tokens, []string{tc.want, tc.want, tc.want}) {
				t.Fatalf("\nwanted:\n%v, each for project %s\ngot:\n%v %v", wantPaths, tc.want, paths, tokens)
			}
		})
	}
}
