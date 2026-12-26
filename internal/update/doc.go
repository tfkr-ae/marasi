// Package update finds, verifies, and installs updates of the installed
// build (GLOSSARY "Updates"). It has no service dependency; the service
// wraps it with channels, scheduling, events, and the control API.
//
// New takes the build's version, embedded minisign public key, and GitHub
// base URL, and refuses development builds with ErrDevBuild. Latest
// returns the latest build on a channel even when older, for a reinstall;
// IsUpdate says whether it is an update (docs/adr/2026-10-06-date-release-tags.md, docs/adr/2026-10-18-switching-channel-never-downgrades.md).
//
// Install runs download, verify, install (docs/adr/2026-10-18-updates-are-signed-with-an-embedded-key.md, docs/adr/2026-10-18-service-instances-install-updates.md):
//
//  1. refuse an unwritable install directory before downloading
//  2. fetch checksums.txt and checksums.txt.minisig and verify the signature;
//     the build is never fetched when it fails
//  3. download the platform archive beside the target, check its SHA-256,
//     unpack it fail-closed, and on macOS check that the installed build's
//     Apple team signed the executable
//  4. replace the target: rename over it on Unix; on Windows rename the
//     running executable aside, and CleanupAside removes it on next start
//
// AcquireLock holds one install per installed build across instances and
// names its holder.
package update
