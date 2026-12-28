# Extension settings are declared in the manifest and read-only from Lua

Phase 3 removed `extensions.settings` and left configuration to Documents. Marasi can't tell configuration from other saved JSON, so no client could show a form for it, and `hooks.lua` can't read Documents at all, so a hook lost its configuration on every reload. An extension package now declares its settings in `manifest.json` (`key`, `label`, `type` of text, number, boolean or choice, and `default`), and both Lua VMs read them from memory with `marasi:settings():get(key)`.

Lua can read a setting but never write one, so a value is always one the researcher chose and an extension can't quietly change its own webhook address. What an extension changes itself belongs in `marasi:state()` or its own Documents.

**Considered options:**

- **Configuration as ordinary Documents.** Rejected because their shape is private to the extension, so the approval prompt could only offer to keep or delete everything, not show a webhook address that arrived with a shared project.
- **Bringing back a settings column.** Rejected because values saved as one of the extension's Documents are already covered by its data fingerprint, events and revision checks.
- **Letting Lua write settings.** Rejected because the form would no longer show what the researcher set.

**Consequences:**

- `get` returns the saved value or the declared default, and reading an undeclared key is an error, so a typo shows up in the extension's logs.
- Settings are read inside a hook or extension route, not at the top of a module, because `marasi` doesn't exist during module evaluation. A changed setting applies on the next read, without a reload.
- After an update, a saved value is kept when its key is still declared and the value is still valid. Otherwise the new default applies.
- Adding an extension to the library copies its package only, never its settings or saved data.
