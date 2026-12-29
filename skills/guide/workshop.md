# Workshop

- **Script:** Lua that runs once, with `workshop_run`.
- **Bench hook:** Lua that sees live traffic until it is detached, with `workshop_hook_attach`.
- To keep something running across projects, or to give it an interface, settings or limited permissions, build a rig instead (topic `rigs`).

Scripts and hooks use the same Lua API as rigs. Look up what you call with `rig_api`.

<!-- shared: lua-calls -->

## Attach a Bench hook

It acts on all of the user's in-scope traffic, with permission to change and drop it.

1. Read `workshop_hook_status`. If a hook is attached that you did not attach, ask the user before you replace it.
2. Attach yours and send traffic that it should match.
3. Read `workshop_hook_status` again. `session` shows whether it ran: `hits`, `errors` and `logs`.
4. Call `workshop_hook_detach` when you are done. Until then it stays attached, even after you disconnect.

<!-- shared: untrusted-hook -->
