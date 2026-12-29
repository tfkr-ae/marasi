## New features

A feature is planned across every surface before it is built: control API, CLI, MCP tools, Lua API, agent guidance (`skills/marasi` and `skills/guide`), and marasi-app. Add it to each one where a user or agent would need it, and name any you leave out, with the reason, in the PR. The app is a separate repo: when it needs work, say what in the PR.

## CLI skill

`skills/marasi/SKILL.md` and its references in `skills/marasi/references/` teach an agent to drive Marasi; `marasi skill` prints them. They hold what `--help` cannot say: workflow, safety rules and traps. Flags, fields, output shapes, routes and error codes belong in `--help`, and how the proxy works inside belongs in the code.

The MCP server's `guide` tool and server instructions are the same thing for MCP agents, in `skills/guide/`. They hold what tool descriptions cannot say, and name tools, never CLI commands. Text that both need stays in the skill between `<!-- shared: NAME -->` and `<!-- /shared -->`, naming neither, and a guide file includes it with `<!-- shared: NAME -->`.

When a change adds or changes a CLI command, flag or output, update its `--help`; for an MCP tool, update its description. Update the skill or the guide only when an agent would otherwise take a wrong step, and then replace text rather than add to it. Put material that only some sessions need in a reference, and name it in the skill's topic table, or in a guide topic listed in `skills.GuideTopics`.

## Before you commit

Run `make check` and fix what it reports. It runs gofmt, `go vet`, staticcheck and `go test -short ./...`, which skips only the capture benchmarks. CI runs the same static checks through `make lint`.

## Release

To cut a release, follow `docs/agents/release.md`.

## Code maps

Maps live in `docs/agents/maps/`. Read the map there before you change or ask about:

- `request-path.md`: how a request moves through the proxy: listener, modifier order, capture, upstream, the headers Marasi adds, or any `http.Client`.
- `built-in-extensions.md`: the Lua of Compass, Checkpoint or Workshop, which is seeded in a migration rather than kept in `.lua` files.

## Agent skills

### Issue tracker

Issues live as markdown files under `.scratch/<feature>/`. See `docs/agents/issue-tracker.md`.

### Domain docs

This is a single-context repo with `GLOSSARY.md` and `docs/adr/` at the root. See `docs/agents/domain.md`.
