package update

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

// TeamReader reads the Apple developer team that signed an executable, and
// fails when the signature does not verify. An unsigned executable has team "".
type TeamReader interface {
	TeamID(ctx context.Context, path string) (string, error)
}

// Codesign reads the team with the macOS codesign tool.
type Codesign struct {
	// Path is the codesign executable; "codesign" on PATH when empty.
	Path string
}

// teamIdentifier is the form of an Apple team ID. The requirement in TeamID
// quotes it, so nothing else may reach it.
var teamIdentifier = regexp.MustCompile(`^[A-Z0-9]+$`)

// TeamID returns path's TeamIdentifier once codesign has verified that its
// contents match its signature, and that Apple issued the signing
// certificate to that team: displaying a signature checks neither. An
// unsigned executable, or one signed ad hoc, has "".
func (c Codesign) TeamID(ctx context.Context, path string) (string, error) {
	tool := c.Path
	if tool == "" {
		tool = "codesign"
	}
	out, err := exec.CommandContext(ctx, tool, "-dv", "--verbose=2", path).CombinedOutput()
	team := parseTeamIdentifier(out)
	if err != nil && team == "" {
		if bytes.Contains(out, []byte("not signed")) {
			return "", nil
		}
		return "", fmt.Errorf("reading the code signature of %s: %w: %s", path, err, strings.TrimSpace(string(out)))
	}
	if team == "" {
		return "", nil
	}
	if !teamIdentifier.MatchString(team) {
		return "", fmt.Errorf("reading the code signature of %s: malformed team identifier %q", path, team)
	}
	requirement := fmt.Sprintf(`-R=anchor apple generic and certificate leaf[subject.OU] = "%s"`, team)
	if out, err := exec.CommandContext(ctx, tool, "--verify", "--strict", requirement, path).CombinedOutput(); err != nil {
		return "", fmt.Errorf("verifying the code signature of %s: %w: %s", path, err, strings.TrimSpace(string(out)))
	}
	return team, nil
}

func parseTeamIdentifier(out []byte) string {
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		if team, ok := strings.CutPrefix(strings.TrimSpace(scanner.Text()), "TeamIdentifier="); ok {
			if team == "not set" {
				return ""
			}
			return team
		}
	}
	return ""
}
