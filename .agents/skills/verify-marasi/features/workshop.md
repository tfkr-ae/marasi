# Workshop

Users run one-off Lua scripts against the open project, attach a live Bench hook to its traffic, keep snippets, and read the history of runs and hook sessions. Workshop code needs no rig package and no approval.

## Sub-features

- Run a script file, stdin (`-`) or a saved snippet with `workshop run` (`--snippet`, `--library`, `--name`, `--timeout`, default 30s, at most 5m).
- Attach a hook from a file, stdin or a snippet id with `workshop hook attach`, read it with `workshop hook status`, and remove it with `workshop hook detach`.
- Keep snippets in the open project, or on this machine with `--library`: `workshop snippet list [--kind script|hook]`, `get ID`, `save [FILE|-] [--id ID] [--name N] [--kind K]`, `delete ID`.
- Read or clear history with `workshop history [runs|hooks] [--limit N] [--clear]`.

## How to get to it (user POV)

Start a service first. Write a Lua file and run `dist/marasi --config-dir "$VERIFY_CONFIG_DIR" --instance "$VERIFY_INSTANCE" workshop run script.lua`.

## Driving it with shell and curl

1. Write `run.lua` as `print("ran")` then `return {ok=true}`. `workshop run run.lua` prints `[info] ran` and the result object; `--json` prints `{"run":{…}}` with `status` `ok`, `result` and `logs`. Piped `print("x")` to `workshop run -` prints `[info] x`. A script that calls `error("boom")` exits 1 with `workshop run <id> (error): workshop.lua:1: boom`.
2. `workshop snippet save run.lua --name s --json` and save `id`. `snippet list --kind script` lists it, `snippet get "$ID"` prints its code, `snippet save --id "$ID" --name s2` renames it, `workshop run --snippet "$ID"` runs it, and `snippet delete "$ID"` removes it.
3. Write `hook.lua` as `return { request = function(req) print("seen") end }`. `workshop snippet save --library --kind hook --name h --file hook.lua`, then `workshop hook attach "$HOOK_ID" --library`: `hook status` reads `STATUS  attached`, `SCOPE  library`, `HOOKS  request`, `HITS  0`.
4. `workshop hook attach hook.lua` replaces it. Send one proxied request and require `HITS  1`, `ERRORS  0`. `hook detach` prints `workshop hook detached`, again when nothing is attached, and `hook status` reads `STATUS  detached`.
5. `workshop history` lists the runs newest first, `history runs --limit 1` only the newest, and `history hooks` the hook sessions with their hits. `history runs --clear` and `history hooks --clear` print `cleared N workshop runs` and `cleared N workshop hook sessions`.

## Gotchas

- Runs and hooks have full project and network access. Run only scripts this run wrote.
- Detach the hook before driving other features; it stays on the open project's traffic until then.
