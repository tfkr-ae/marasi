# Scope check tests the rules when Compass is disabled

A scope check answers the live rule list even when Compass is disabled, and the result says whether Compass is enabled. Disabled Compass does not apply those rules to traffic. The check still returns the rule result so the operator can see what the rules would say.

**Considered options:** answer whether the proxy would skip or drop the request. Rejected because that hides the rule result when Compass is off, which is when the operator wants the feedback.

**Amended 2026-12-08 (the scope switch):** Compass is no longer an Extension that can be disabled. What turns scope off is the project's scope switch, and while it is off every request is in scope. A scope check still answers what the scope rules and default policy say when the switch is off, and the result reports the switch where it reported whether Compass was enabled. The reason stands: the operator wants the rule result most when scope is off. See [Scope is stored data, not a Lua extension](2026-12-08-scope-is-stored-data-not-a-lua-extension.md).
