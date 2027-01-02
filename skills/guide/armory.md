# Armory

A template is a raw request with payload positions. A run sends one request for each payload, or combination of payloads, from its wordlists.

1. Make the template from a captured pair with `armory_template_create_from_pair`, mark the positions in `raw_template`, and save it with `armory_template_update`.
2. Choose wordlists from `wordlist_list`, and look inside with `wordlist_preview`. Multiply their sizes for `maelstrom`: it sends every combination.
<!-- shared: armory-harpoon -->
3. Check it with `armory_run_validate`, then create the run. Neither sends anything.
4. Call `armory_run_scope` on the run: payloads in the host or path can take it out of scope, and Marasi sends those requests all the same. When `scope_enabled` is true and either `out_of_scope.count` is above 0 or `complete` is false, tell the user and start only if they agree.
5. Call `events_cursor`, then `armory_run_start`. **This sends traffic to the target**, so do it only when the user asked for the attack.
6. Call `events_wait` for `armory.run.updated`, and wait again with the returned `after` until your run's `status` is `complete`, `failed` or `cancelled`. Pause it if the target starts to fail or limit requests.
7. Find the odd one out: call `traffic_count_by_field` with `q` set to `metadata.armory_run_id = "<run id>"`, by `status_code`, then by `length`, or by `grpc_status` for gRPC. Read the pairs that differ.
8. Read `armory_run_failed_attempts`: those payloads were never sent, and no traffic tool shows them.

The run is done when every payload is accounted for as a pair, a failed attempt, or a network error in `logs`.

## Content-Length

<!-- shared: armory-length -->

## Fuzz a gRPC, gRPC-Web or Connect call

A template made from a captured call has a message-form body and its framing. Use `form` `protoscope` for byte-level fuzzing. Topic `streams` explains the text forms and schemas.

<!-- shared: message-form -->
