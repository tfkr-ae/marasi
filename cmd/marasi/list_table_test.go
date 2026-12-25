package main

import (
	"net/http"
	"testing"
)

func TestListTableNamesItsColumns(t *testing.T) {
	t.Run("an empty list prints no header or footer", func(t *testing.T) {
		configDir := serviceConfigDir(t)
		startCannedControlAPI(t, configDir, "work", http.StatusOK, `{"items":[]}`)

		stdout, stderr, err := executeRoot(t, "--config-dir", configDir, "--instance", "work", "finding", "list")
		if err != nil {
			t.Fatalf("\nwanted:\nnil\ngot:\n%v", err)
		}
		if stdout != "" || stderr != "" {
			t.Fatalf("\nwanted:\nempty stdout and stderr\ngot:\nstdout %q stderr %q", stdout, stderr)
		}
	})
}
