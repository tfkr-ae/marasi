# Built-in extensions

Where the Lua of Marasi's built-in Workshop extension and the decoupled Checkpoint predicate script lives, and what an edit to either reaches. Names are functions and files, so search for them.

## Where the Lua lives

There are no `.lua` files. Workshop is a SQL string literal in `db/migrations/00001_db_setup.sql`: an `INSERT INTO extensions` row with `source_url` `'marasi-internal'` and the script in `lua_content`. `00045_workshop_comment.sql` replaces the comment Workshop is seeded with, only where the source is still exactly the old default, so the text a project gets is the one there and not the one in `00001`; `TestWorkshopComment` checks it against the Lua API.

Compass, the scope, is no longer an extension: `00040_stored_scope.sql` deletes its row from every project, and scope is stored data in the `scope_rule` and `scope_setting` tables (`scope/`, docs/adr/2026-12-08-scope-is-stored-data-not-a-lua-extension.md). The Chrome noise rules its script seeded are built-in global scope rules in `builtin_scope_rules.go`, given to each machine config once on project open (`service/global_scope.go`).

Checkpoint is no longer an extension either: `00048_checkpoint_config.sql` migrates any existing `checkpoint` row out of `extensions` into the singleton `checkpoint_config` table and deletes it from `extensions`. The shipped default script lives in `domain.DefaultCheckpointScript` (`domain/checkpoint.go`) and runs in an isolated, read-only, time-bounded predicate VM (`extensions.CheckpointRuntime` in `extensions/checkpoint_vm.go`), separate from `Proxy.LoadedExtensions()`.

## What an edit reaches

The migrations are embedded and run by goose when a project opens. Goose applies `00001` once per project, so an edit to it reaches only projects created after the change. A project that already exists keeps the Lua it was created with. To reach existing projects, add a migration that updates the row (for Workshop in `extensions`, or for Checkpoint in `checkpoint_config`).

Tests that open a project with `db.New` and load its extensions run the migrations, so they run the edited Lua. `startLaunchHarness` in `launchpad_test.go` is an example, as is any `service` test that opens a project.

## How each one runs

A project's extensions load from `extensions` when it opens (`GetExtensions` in `service/project.go`), while Checkpoint loads separately from `checkpoint_config` (`GetCheckpointConfig` and `prepareCheckpoint` in `service/project.go`). Checkpoint has a fixed place in the request path: `CheckpointRequestModifier` and `CheckpointResponseModifier` (see `request-path.md`), calling `proxy.CheckpointRuntime()`. `ExtensionsRequestModifier` and `ExtensionsResponseModifier` run every enabled extension in `Proxy.LoadedExtensions()`, Workshop included. None of them runs on an out-of-scope pair, which `ScopeRequestModifier` decides in Go before them. The Lua API that extension scripts call is in `extensions/`; Checkpoint's read-only pure-helper predicate API is registered in `registerCheckpointPredicateAPI` (`extensions/checkpoint_vm.go`).

## On a streamed pair

A streamed pair's heads go through the same modifiers as any pair, so scope judges it and Checkpoint's `interceptRequest`/`interceptResponse` hold its heads. An out-of-scope pair gets nothing below: its messages and trailers are carried with no hook and no hold. Each stream message then runs `processStreamMessage` in every enabled extension (`processStreamMessageExtensions`, `stream_message.go`); Workshop does not define it, so only user extensions act on messages. Checkpoint holds a message when the `stream_intercept` switch is on or `CheckpointRuntime.ShouldInterceptStreamMessage` returns true (`shouldInterceptStreamMessage`), and a direction's trailers only when the switch is on (`shouldInterceptTrailers`); a disabled Checkpoint holds neither. The default script's `interceptStreamMessage` returns false, so out of the box a message is held only through the switch (`marasi checkpoint stream-intercept`). Where these run in the path is in `request-path.md` ([Streamed pairs](request-path.md#streamed-pairs)).
