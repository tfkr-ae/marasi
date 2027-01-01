# Rigs

A rig (also called an extension) is a Lua package installed into the open project. None of its code runs until its digest is approved on this machine and any saved project data is reviewed.

<!-- shared: rig-approval -->

`rig_get` holds both, and `rig_files` the source. When the user agrees, call `rig_approve`.

## Build one

Work in a folder on the instance machine and install it with `dir`. From another machine, send `files`.

<!-- shared: rig-files -->
2. Look up what you call with `rig_api`: the names first, then each one you use.
3. After every edit, call `rig_install` with `replace` and `approve`. This runs the code at once with every permission it declares, so keep only code you wrote or have read in the folder. A refusal lists what to fix, and the previous version keeps running.
4. Exercise the change: `rig_call` for a route, traffic through the proxy for a hook. Hooks see only in-scope traffic.
5. Read `rig_logs`. An error in a hook shows nowhere else.

Repeat from step 3. The rig works when the change does what you meant and the log shows no new error.

<!-- shared: lua-calls -->
<!-- shared: rig-hooks -->

<!-- shared: rig-interfaces -->

## Save one setting

No tool sets a single value. All of a rig's saved settings are one document, and saving replaces it whole.

1. Read `manifest.settings` in `rig_get` for the keys, types and limits. `settings` there shows the current values, defaults included.
2. Call `document_list` with `owner_type` `rig`, `owner_id` the rig's installation id, `kind` `marasi.settings` and `include_body`.
3. If it returns a document, change the one key in its `body` and send the whole body to `document_update`, with its `revision` as `if_match`. Drop keys that the manifest no longer declares, or the save is refused. Remove a key to go back to its default. After `revision_conflict`, start again from step 2.
4. If it returns none, nothing has been saved yet: call `document_create` with that `kind`, the name `Rig settings`, and a `body` that holds only the keys you set.

The rig uses the new value the next time it reads it, with no reload or approval.

## Run an action

1. Find the action in `manifest.actions` of `rig_get`, and keep the `rig_token`.
2. If it has `confirm`, tell the user what it will act on and ask first.
3. Call `rig_call` with the action's `route` as `name`, that `rig_token`, and `input` `{"type": <the action's on>, "ids": [...]}`. An action on `project` takes no ids.
4. Show the user `message` from the result. `open` names what the action wants to show them.

`rig_changed` means the rig was replaced since you read it: start again from step 1.

## Update from the library

`differs_from_library` in `rig_get` says whether the library holds another version, and `library_version` which. It can be older. Call `rig_install` with `package_id` and `replace`. Documents and settings stay. The old version stops, and the new one waits for approval unless it is already approved on the machine and the rig has no saved data in the project. Compare its `permissions` with `replaced_permissions` and show the user what changed.
