package main

import (
	"strings"
	"testing"

	"github.com/tfkr-ae/marasi/skills"
)

func TestSkillCommandPrintsSkill(t *testing.T) {
	t.Parallel()

	binary := buildMarasi(t)

	// The skill needs no instance, so an unusable instance name must not stop it.
	stdout, stderr, err := runMarasi(binary, "--config-dir", t.TempDir(), "--instance", "../bad", "skill")
	if err != nil || stderr != "" || stdout != skills.Marasi {
		t.Fatalf("\nwanted:\nthe embedded skill\ngot:\nstdout %q, stderr %q, error %v", stdout, stderr, err)
	}
	if !strings.HasPrefix(stdout, "---\nname: marasi\n") {
		t.Fatalf("\nwanted:\nskill frontmatter\ngot:\n%q", stdout[:min(len(stdout), 40)])
	}

	stdout, stderr, err = runMarasi(binary, "skill", "--json")
	assertJSONCommandError(t, stdout, stderr, err, "skill does not support --json")

	stdout, stderr, err = runMarasi(binary, "skill", "--version")
	if err != nil || stderr != "" || stdout != skills.Version+"\n" {
		t.Fatalf("\nwanted:\n%q\ngot:\nstdout %q, stderr %q, error %v", skills.Version+"\n", stdout, stderr, err)
	}

	for _, topic := range skills.Topics {
		want, _ := skills.Reference(topic)
		stdout, stderr, err = runMarasi(binary, "skill", topic)
		if err != nil || stderr != "" || stdout != want {
			t.Fatalf("\nwanted:\nthe %s reference\ngot:\nstdout %q, stderr %q, error %v", topic, stdout[:min(len(stdout), 80)], stderr, err)
		}
	}

	_, stderr, err = runMarasi(binary, "skill", "bogus")
	if err == nil || !strings.Contains(stderr, `unknown skill topic "bogus"`) {
		t.Fatalf("\nwanted:\nan unknown topic error\ngot:\nstderr %q, error %v", stderr, err)
	}
}

// TestSkillNamesItsVersion checks that the printed skill carries its version
// in the frontmatter and in the body, where the agent reads it, and that every
// reference the skill points at exists.
func TestSkillNamesItsVersion(t *testing.T) {
	if len(skills.Version) != 12 {
		t.Fatalf("\nwanted:\na 12-digit version\ngot:\n%q", skills.Version)
	}
	if !strings.Contains(skills.Marasi, "metadata:\n  version: "+skills.Version+"\n---\n") {
		t.Fatalf("\nwanted:\nmetadata.version %s in the frontmatter\ngot:\n%q", skills.Version, skills.Marasi[:min(len(skills.Marasi), 300)])
	}
	if !strings.Contains(skills.Marasi, "This is skill version `"+skills.Version+"`") {
		t.Fatal("\nwanted:\nthe version in the skill body\ngot:\nnone")
	}
	if strings.Contains(skills.Marasi, "SKILL_VERSION") {
		t.Fatal("\nwanted:\nevery version placeholder filled in\ngot:\nSKILL_VERSION left in the skill")
	}
	if len(skills.Topics) == 0 {
		t.Fatal("\nwanted:\nreferences\ngot:\nnone")
	}
	for _, topic := range skills.Topics {
		if !strings.Contains(skills.Marasi, "| `"+topic+"` |") {
			t.Errorf("\nwanted:\nthe skill's topic table to name %s\ngot:\nno row", topic)
		}
	}
}

// skillDocs returns the printed skill and its references, keyed by their
// path in the repository.
func skillDocs() map[string]string {
	docs := map[string]string{"skills/marasi/SKILL.md": skills.Marasi}
	for _, topic := range skills.Topics {
		text, _ := skills.Reference(topic)
		docs["skills/marasi/references/"+topic+".md"] = text
	}
	return docs
}

// TestSkillCommandsExist checks every marasi command line in the skill's
// shell examples against the CLI, so the skill cannot drift from it.
func TestSkillCommandsExist(t *testing.T) {
	var lines []string
	for _, doc := range skillDocs() {
		lines = append(lines, skillCommandLines(doc)...)
	}
	if len(lines) == 0 {
		t.Fatal("\nwanted:\nmarasi commands in the skill\ngot:\nnone")
	}
	for _, line := range lines {
		args := strings.Fields(line)[1:]
		command, _, err := rootCmd.Find(args)
		if err != nil || command == rootCmd {
			t.Errorf("\nwanted:\na marasi command\ngot:\n%q: %v", line, err)
			continue
		}
		for _, arg := range args {
			if !strings.HasPrefix(arg, "-") || arg == "-" {
				continue
			}
			var flag string
			if name, ok := strings.CutPrefix(arg, "--"); ok {
				name, _, _ = strings.Cut(name, "=")
				if command.Flag(name) != nil {
					continue
				}
				flag = "--" + name
			} else {
				if command.Flags().ShorthandLookup(arg[1:2]) != nil || command.InheritedFlags().ShorthandLookup(arg[1:2]) != nil {
					continue
				}
				flag = arg[:2]
			}
			t.Errorf("\nwanted:\n%s to accept %s\ngot:\nunknown flag in %q", command.CommandPath(), flag, line)
		}
	}
}

// skillCommandLines returns the marasi command lines in skill's sh blocks,
// with backslash continuations joined.
func skillCommandLines(skill string) []string {
	var lines []string
	inBlock := false
	pending := ""
	for _, line := range strings.Split(skill, "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "```sh":
			inBlock = true
			continue
		case strings.HasPrefix(trimmed, "```"):
			inBlock = false
			continue
		case !inBlock:
			continue
		}
		pending += " " + strings.TrimSuffix(trimmed, `\`)
		if strings.HasSuffix(trimmed, `\`) {
			continue
		}
		if command := strings.TrimSpace(pending); strings.HasPrefix(command, "marasi ") {
			lines = append(lines, command)
		}
		pending = ""
	}
	return lines
}
