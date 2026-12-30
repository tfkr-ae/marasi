# An Armory run is checked against scope but never held back

An Armory run is never out of scope, because the tester sent it on purpose ([Scope is stored data](2026-12-08-scope-is-stored-data-not-a-lua-extension.md)). That stays. But a payload in the host or path can take a run somewhere the tester did not mean, so a client can now ask, before it starts, which URLs a run would request that the scope puts out. `GET /armory/run/{id}/scope` answers for a saved run from its template snapshot, and `POST /armory/run/validate` for an unsaved one. Marasi works the URLs out with the generator the run itself uses, so no client has to copy payload expansion or attack types.

The answer counts distinct URLs without their query string, not requests. Scope never matches the query string, so counting by URL lets the check skip every payload position that cannot change the scheme, host, port or path. The most common runs, with payloads in the query or body, need one check and no wordlist.

The check stops at 100,000 requests or one second, because clients validate a run on each edit. It then answers `complete: false` with the reason, so a partial answer cannot pass for "all in scope". A wordlist that cannot be read is also a partial answer, not a refusal, since validating a run has never required its wordlists. Like a scope check, it gives the rules' answer even while scope is off, with `scope_enabled` saying so.

**Considered options:** refusing or confirming an out-of-scope start (rejected because it would break unattended use and the rule that launches and runs are always in scope); putting the answer in the start response (rejected because requests may already be going out); checking only the template with its original values (rejected because it misses the payloads that cause the problem).

**Consequences:** the template function `uuid` gives the check other values than the run will send, so a scope rule that tells one UUID from another can answer differently for the two.
