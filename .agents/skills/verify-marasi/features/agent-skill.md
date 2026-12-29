# Agent skill

Users print the agent skill file that ships with this build, so a coding agent can install the copy that matches the installed `marasi`. The skill names its version, and the agent compares it with `skill --version` to notice a newer one. Areas only some sessions need are references, printed by topic.

## Sub-features

- Print the embedded skill with `skill`, its version filled in.
- Print the skill's version with `skill --version`.
- Print a reference with `skill TOPIC`.

## How to get to it (user POV)

Run `dist/marasi skill > ~/.agents/skills/marasi/SKILL.md`. No service instance is needed.

## Driving it with shell and curl

Run `dist/marasi skill` and require exit zero, stdout equal to `skills/marasi/SKILL.md` without its `<!-- shared: NAME -->` and `<!-- /shared -->` lines and with every `SKILL_VERSION` replaced by the output of `dist/marasi skill --version`, and that version (12 hex digits) both in the frontmatter as `metadata.version` and in the body line `This is skill version`. Run it again with `--config-dir /nonexistent --instance ../bad` and require the same output, because the command never resolves an instance. For each file in `skills/marasi/references/`, run `dist/marasi skill NAME` (the file name without `.md`) and require stdout byte-identical to the file without its `<!-- shared: NAME -->` and `<!-- /shared -->` lines. Require `dist/marasi skill bogus` to exit 1 naming the topics, and `dist/marasi skill --json` to exit 1 with stdout `{"error":"skill does not support --json"}`. Edit the printed text of any skill or reference file, rebuild, and require `skill --version` to change. Require `dist/marasi --help` to list `skill`.

## Gotchas

- The text is built into the binary from `skills/marasi/`. A binary built before a skill edit prints the old text and version. Rebuild before checking a change to those files.
- The version is a hash of the skill file and every reference, as printed, so it changes with any edit to them and never needs bumping by hand.
- `--json` is rejected rather than wrapping the Markdown.
- `go test ./cmd/marasi -run 'TestSkill'` checks every `marasi` command and flag in the skill and its references against the CLI, and that the skill's topic table names every reference. Run it after changing either.
