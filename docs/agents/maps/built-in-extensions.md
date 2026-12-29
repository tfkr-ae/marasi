# Built-in extensions

Where the Lua of Marasi's decoupled Checkpoint predicate script lives, what happened to the historical built-in Compass and Workshop rows, and how packaged extensions run in the request path. Names are functions and files, so search for them.

## Where the Lua lives

Fresh projects seed **zero** rows in `rigs` (renamed from `extensions` in `00051_rename_extensions_to_rigs.sql`):

- **Workshop** is no longer seeded in `rigs`: `db/migrations/00050_package_only_extensions.sql` deletes all legacy single-file rows (`package_id IS NULL`, including the historical `workshop` row seeded by `00001_db_setup.sql` / updated by `00045_workshop_comment.sql`) and rebuilds `extensions` as a package-only table without `lua_content`, `source_url`, or `settings`, and `00051_rename_extensions_to_rigs.sql` renames `extensions` → `rigs`, `extension_files` → `rig_files`, `logs.extension_id` → `logs.rig_id`, and `'extension'` owners in `documents` and `scope_rule` to `'rig'`.
- **Compass** (scope) is no longer a rig: `00040_stored_scope.sql` deletes its row from every project, and scope is stored data in the `scope_rule` and `scope_setting` tables (`scope/`, `docs/adr/2026-12-08-scope-is-stored-data-not-a-lua-extension.md`). The Chrome noise rules its script seeded are built-in global scope rules in `builtin_scope_rules.go`, given to each machine config once on project open (`service/global_scope.go`).
- **Checkpoint** is no longer a rig either: `00048_checkpoint_config.sql` migrates any existing `checkpoint` row out of `extensions` into the singleton `checkpoint_config` table and deletes it from `extensions`. The shipped default script lives in `domain.DefaultCheckpointScript` (`domain/checkpoint.go`) and runs in an isolated, read-only, time-bounded predicate VM (`extensions.CheckpointRuntime` in `extensions/checkpoint_vm.go`), separate from `Proxy.LoadedExtensions()`.

## What an edit reaches

The migrations are embedded and run by goose when a project opens. Existing projects that open after `00050_package_only_extensions.sql` and `00051_rename_extensions_to_rigs.sql` have their legacy rows removed and their tables/owners renamed while preserving packaged rigs, dormant `removed` rows, and their owned Documents and attachments. To change the default Checkpoint predicate script for existing projects, update `domain.DefaultCheckpointScript` and add a migration updating `checkpoint_config` where the stored script still matches the old default.

Tests that open a project with `db.New` run all migrations, so fresh test projects start with zero rows in `rigs` and the default `checkpoint_config` row.

## How each one runs

A project's packaged rigs load from `rigs` and `rig_files` when it opens (`GetExtensions` in `service/project.go`, trust/activation evaluation in `service/extension_manager.go`), while Checkpoint loads separately from `checkpoint_config` (`GetCheckpointConfig` and `prepareCheckpoint` in `service/project.go`). Checkpoint has a fixed place in the request path: `CheckpointRequestModifier` and `CheckpointResponseModifier` (see `request-path.md`), calling `proxy.CheckpointRuntime()`. `ExtensionsRequestModifier` and `ExtensionsResponseModifier` run the canonical `hooks.lua` exports (`request`, `response`) of every enabled packaged rig in `Proxy.LoadedExtensions()` inside its Hooks VM (`extensions/dual_vm.go`). None of them runs on an out-of-scope pair, which `ScopeRequestModifier` decides in Go before them. The Lua API that packaged rigs call is registered in `extensions/`; Checkpoint's read-only pure-helper predicate API is registered in `registerCheckpointPredicateAPI` (`extensions/checkpoint_vm.go`).

## On a streamed pair

A streamed pair's heads go through the same modifiers as any pair, so scope judges it and Checkpoint's `interceptRequest`/`interceptResponse` hold its heads. An out-of-scope pair gets nothing below: its messages and trailers are carried with no hook and no hold. Each stream message then runs the `stream_message` export of `hooks.lua` in every enabled packaged rig (`processStreamMessageExtensions`, `stream_message.go`). Checkpoint holds a message when the `stream_intercept` switch is on or `CheckpointRuntime.ShouldInterceptStreamMessage` returns true (`shouldInterceptStreamMessage`), and a direction's trailers only when the switch is on (`shouldInterceptTrailers`); a disabled Checkpoint holds neither. The default script's `interceptStreamMessage` returns false, so out of the box a message is held only through the switch (`marasi checkpoint stream-intercept`). Where these run in the path is in `request-path.md` ([Streamed pairs](request-path.md#streamed-pairs)).
