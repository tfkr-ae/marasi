# A development push is approved by the person running it, and everything else prompts

Trust resets on any byte change ([Extension trust binds canonical package digest, project identity, and data fingerprint](2026-12-27-extension-trust-binds-digest-project-and-data-fingerprint.md)), so an author saving a file every few seconds would face an approval prompt each time. `marasi extension push --watch` is therefore never prompted for: starting it is the approval, for a person or an agent, and each save hot reloads even when it adds a permission. An extension that arrives any other way (`install`, a one-off `push`, a library update, a shared project) needs an approval before any of its code loads. The one exception is a version whose digest is already approved on this instance machine and that comes with no saved data.

The watch sends the package and its approval in one request (`POST /extensions?replace=true&approve=true`). `approve=true` is refused for anything but an uploaded package file, so an install or update from the library can never carry its own approval.

Every other approval names the digest that was reviewed. If the package changed while the prompt was open, the request is refused with `409 extension_changed` and nothing is approved.

**Considered options:**

- **Prompting on every save.** Rejected because it makes `--watch` unusable, and people would learn to approve without reading.
- **Prompting only when a save adds a permission.** Rejected because the author chose to run the code in that folder; the CLI prints new permissions instead.
- **Separate push and approve requests.** Rejected because clients would see an unapproved extension between the two and flash the prompt, and the extension would stop briefly on every save.

**Consequences:**

- Approval protects against code that arrives from elsewhere, not against a client that can already reach the control listener: such a client could always approve an extension. An agent running `--watch` can give its own extension `network`.
- `--watch` runs whatever lands in the folder, including code from a `git pull`.
- A save that fails to load leaves the previous version running.
- A replacement (`replace=true`) reports the permissions of the last approved version it replaced as `replaced_permissions`, so a client can mark new ones. They are kept on the instance machine, never in the project, where a shared file could forge them.
- A version that came with `approve=true` is marked `development: true`, so a client can tell a watched push from any other install. Any other install, update or replacement clears the mark, even one with the same bytes. It is kept on the instance machine with the digest it was set for, never in the project, where a shared file could forge it.
- An install can ask to wait for approval (`await_approval=true`) even when the digest is already approved and there is no saved data, so a client can offer **Not now**, or settings to review, before anything starts. It can only make Marasi ask more often, and it can't be combined with `approve`.
- `POST /extensions/{id}/update-from-library` is removed, since installing a library package with `replace` does the same.
- `POST /extensions/{id}/activate` is removed, since approving already activates, along with its option to clear saved data. Saved data stays with the project, and uninstalling is where it can be deleted.
