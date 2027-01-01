# Finding

Users record findings in the open project, optionally point them at a test case, and attach captured traffic as evidence.

## Sub-features

- Create with `finding create --title`.
- Link evidence at creation with `finding create --request UUID` (repeatable). An unknown request refuses the create with `not_found` and a message naming the pair, and leaves no finding; each link publishes `finding.linked` after `finding.created`.
- List newest first with `finding list`. Order is by creation time to the second; findings created in the same second keep creation order.
- List every finding as `finding get` returns it, with linked traffic and artifacts, with `finding list --full`.
- Read one finding and its linked traffic with `finding get`.
- List linked traffic oldest-first with `finding list-requests UUID`.
- Change title, severity, CVSS fields, writeup, treatment plan, or related test case with `finding update`.
- Delete with `finding delete`.
- Attach an existing request UUID with `finding link --request`.
- Remove a link with `finding unlink --request`.
- Record retests of a finding, each with a status, note, time and its own evidence, with `finding retest create|list|get|update|delete|link|unlink`.
- Cite the finding's own files in `--writeup`, `--treatment-plan` and retest notes as `artifact:<id>`.
- Choose human-readable or `--json` output.

## How to get to it (user POV)

Start a service first. Run `dist/marasi --config-dir "$VERIFY_CONFIG_DIR" --instance "$VERIFY_INSTANCE" finding create --title "Broken access control"`. Pass `--test-case` with a test case id when the finding belongs to one. Link a traffic id from `traffic list`.

## Driving it with shell and curl

Run `finding create --title "Broken access control" --severity High --test-case "$TEST_CASE_ID" --json` and save `id`. Run `finding list --json` and require that id. Run `finding update "$FINDING_ID" --severity Medium --json`. Link a captured request with `finding link "$FINDING_ID" --request "$TRAFFIC_ID" --json`. Run `finding get "$FINDING_ID" --json` and require `severity` `Medium`, `test_case_id` equal to `$TEST_CASE_ID`, and that traffic id in `items`. Unlink with `finding unlink "$FINDING_ID" --request "$TRAFFIC_ID" --json`, then `finding delete "$FINDING_ID" --json`.

For retests, run `finding retest create "$FINDING_ID" --status partial --note n --tested-at 2026-01-10T12:00:00+05:45 --request "$TRAFFIC_ID" --json` and require `status` `Partial` and `tested_at` `2026-01-10T06:15:00Z`. `retest list` prints `ID  STATUS  TESTED AT  REQUESTS  NOTE` with 1 request. `retest update "$FINDING_ID" "$RETEST_ID" --status Fixed --json` changes the status, and `retest get --json` holds the pair in `items`. `retest unlink` then `retest link` with `--request` succeed; a second `link` fails with `already_linked`. `--status Done` fails with `invalid_retest_status`. A retest's requests stay out of the finding's `items` and `list-requests`. Finish with `retest delete`.

## Gotchas

After linking, run `finding list-requests "$FINDING_ID" --json` and require the traffic id in `items`, with no finding fields or artifacts. Check human output includes the request id, method, host, path, status code, and length. After unlinking, require `{"items":[]}`.

- `--title` is required on create and must be non-empty. Update requires at least one changed flag.
- `--cvss-vector` must be a CVSS 3.1 base vector. Marasi trims it, adds `CVSS:3.1/` when only the eight base metrics are given, writes the metrics in the specification's order, and works out `cvss_score` from it; `--cvss-score` is optional and must match that score. An empty vector stores score 0. A vector that is not a 3.1 base vector (another version, a missing, repeated or extra metric, a bad value) is refused with `invalid_cvss_vector` naming the problem, and a score that does not match, or a non-zero score with no vector, with `invalid_cvss_score`; nothing is written. A score alone on update is checked against the stored vector. To prove it, run `finding create --title t --cvss-vector 'AV:N/AC:L/PR:L/UI:N/S:U/C:L/I:N/A:N' --json` and require `cvss_vector` `CVSS:3.1/AV:N/AC:L/PR:L/UI:N/S:U/C:L/I:N/A:N` and `cvss_score` 4.3, then `--cvss-vector 'AV:X/foo'` and require `creating finding: invalid_cvss_vector: …` with `finding list` unchanged.
- `--severity` is `Critical`, `High`, `Medium`, `Low`, `Informational`, or empty. Matching ignores case. The stored value uses that spelling. `--test-case` and `--clear-test-case` cannot be used together on update.
- A related test case id must already exist in the open project.
- Duplicate link of the same request to the same finding returns a conflict.
- Link, unlink, get, and delete look up ids in the currently open project. After opening a different project, previous finding and request ids are not visible. Opening the current path does not hide them.
- `finding list --full --json` items each equal that finding's `finding get --json`, with `items`, `artifacts` and `retests`; plain `finding list` items have none. Human `--full` adds `REQUESTS`, `ARTIFACTS` and `RETESTS` count columns. `--full --links ids` lists `items` as pair ids instead of summaries; `--links` without `--full` fails with `--links requires --full`.
- Human `finding get` prints scalar fields only. Linked traffic (`items`) and `artifacts` appear in `--json`.
- `finding get --json` includes an `artifacts` array filled by `artifact upload --finding`.
