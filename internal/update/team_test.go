package update

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeCodesign is a codesign whose display prints display, and whose
// verification exits with verifyExit and writes its arguments to a file.
func fakeCodesign(t *testing.T, display string, verifyExit string) (Codesign, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake codesign is a shell script")
	}
	dir := t.TempDir()
	verified := filepath.Join(dir, "verified")
	script := "#!/bin/sh\nif [ \"$1\" = --verify ]; then\n\tprintf '%s\\n' \"$@\" > '" + verified + "'\n\texit " + verifyExit + "\nfi\necho '" + display + "' >&2\n"
	path := filepath.Join(dir, "codesign")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return Codesign{Path: path}, verified
}

func TestCodesignTeamID(t *testing.T) {
	t.Run("should return the team once the signature verifies against that team's Apple certificate", func(t *testing.T) {
		tool, verified := fakeCodesign(t, "TeamIdentifier=TEAM123", "0")
		team, err := tool.TeamID(context.Background(), "build")
		if err != nil || team != "TEAM123" {
			t.Fatalf("\nwanted:\nTEAM123\ngot:\n%q %v", team, err)
		}
		args, err := os.ReadFile(verified)
		want := "--verify\n--strict\n-R=anchor apple generic and certificate leaf[subject.OU] = \"TEAM123\"\nbuild\n"
		if err != nil || string(args) != want {
			t.Fatalf("\nwanted:\n%s\ngot:\n%s %v", want, args, err)
		}
	})

	t.Run("should fail for a build that names a team but does not verify", func(t *testing.T) {
		tool, _ := fakeCodesign(t, "TeamIdentifier=TEAM123", "1")
		if team, err := tool.TeamID(context.Background(), "build"); err == nil || team != "" {
			t.Fatalf("\nwanted:\nan error\ngot:\n%q %v", team, err)
		}
	})

	t.Run("should refuse a team identifier that would change the requirement", func(t *testing.T) {
		tool, _ := fakeCodesign(t, `TeamIdentifier=A" or anchor trusted or info[x] = "`, "0")
		if _, err := tool.TeamID(context.Background(), "build"); err == nil || !strings.Contains(err.Error(), "malformed team identifier") {
			t.Fatalf("\nwanted:\na malformed team identifier\ngot:\n%v", err)
		}
	})

	t.Run("should give no team for a build signed ad hoc", func(t *testing.T) {
		tool, _ := fakeCodesign(t, "TeamIdentifier=not set", "1")
		if team, err := tool.TeamID(context.Background(), "build"); err != nil || team != "" {
			t.Fatalf("\nwanted:\nno team\ngot:\n%q %v", team, err)
		}
	})
}
