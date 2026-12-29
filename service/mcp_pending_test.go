package service

// pendingToolRoutes are the routes that have no tool yet, by the ticket that
// adds it. A ticket deletes its own lines and leaves the comments, so tickets
// done in parallel do not conflict.
var pendingToolRoutes = []string{
	// Ticket 03: artifacts and document attachments.

	// Ticket 04: traffic and notes.
	"GET /notes",
	"DELETE /notes/{id}",
	"GET /notes/{id}",
	"PUT /notes/{id}",
	"POST /traffic/bulk/delete",
	"POST /traffic/bulk/highlight",
	"POST /traffic/bulk/link",
	"POST /traffic/bulk/metadata",
	"POST /traffic/bulk/note",
	"POST /traffic/bulk/unlink",
	"GET /traffic/content-types",
	"GET /traffic/count",
	"GET /traffic/count/by-field",
	"GET /traffic/count/by-path",
	"GET /traffic/query",
	"GET /traffic/sitemap",
	"POST /traffic/sitemap/levels",
	"GET /traffic/{id}/metadata",
	"PUT /traffic/{id}/metadata",
	"GET /traffic/{id}/request/joined",
	"GET /traffic/{id}/response/joined",

	// Ticket 05: streams, WebSockets and protobuf schemas.

	// Ticket 06: launchpads and launches.

	// Ticket 07: Logbook and reports.

	// Ticket 08: scope, Checkpoint and routing.

	// Ticket 09: Armory and wordlists.

	// Ticket 10: rigs.

	// Ticket 11: Workshop, documents and client settings.

	// Ticket 12: service, listeners, pairing and updates.

	// Ticket 13: projects, Chrome and diagnostics.
	"GET /certificate",
	"DELETE /chrome/path",
	"GET /chrome/path",
	"POST /chrome/path",
	"GET /chrome/profile",
	"POST /chrome/profile",
	"DELETE /chrome/profile/{name}",
	"POST /chrome/start",
	"GET /dashboard",
	"GET /jobs",
	"POST /jobs/{name}/rebuild",
	"/logs",
	"/project/delete",
	"/project/duplicate",
	"/project/export",
	"/project/list",
	"/project/open",
	"/project/rename",

	// Ticket 14: events.
}
