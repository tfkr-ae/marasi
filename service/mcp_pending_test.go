package service

// pendingToolRoutes are the routes that have no tool yet, by the ticket that
// adds it. A ticket deletes its own lines and leaves the comments, so tickets
// done in parallel do not conflict.
var pendingToolRoutes = []string{
	// Ticket 03: artifacts and document attachments.
	"GET /artifact",
	"DELETE /artifact/{id}",
	"GET /artifact/{id}",
	"GET /artifact/{id}/content",
	"GET /documents/{owner_type}/{owner_id}/{id}/attachments",
	"POST /documents/{owner_type}/{owner_id}/{id}/attachments",
	"DELETE /documents/{owner_type}/{owner_id}/{id}/attachments/{attachment_id}",
	"GET /documents/{owner_type}/{owner_id}/{id}/attachments/{attachment_id}",
	"GET /documents/{owner_type}/{owner_id}/{id}/attachments/{attachment_id}/content",
	"POST /finding/{id}/artifact",
	"POST /test-case/{id}/artifact",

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
	"GET /finding",
	"POST /finding",
	"DELETE /finding/{id}",
	"GET /finding/{id}",
	"POST /finding/{id}",
	"POST /finding/{id}/traffic",
	"DELETE /finding/{id}/traffic/{request_id}",
	"POST /report",
	"GET /report/template",
	"POST /report/template",
	"POST /report/template/restore",
	"DELETE /report/template/{name}",
	"GET /test-case",
	"POST /test-case",
	"GET /test-case/checklist",
	"DELETE /test-case/{id}",
	"GET /test-case/{id}",
	"POST /test-case/{id}",
	"POST /test-case/{id}/traffic",
	"DELETE /test-case/{id}/traffic/{request_id}",

	// Ticket 08: scope, Checkpoint and routing.

	// Ticket 09: Armory and wordlists.

	// Ticket 10: rigs.
	"GET /rigs",
	"POST /rigs",
	"GET /rigs/contract",
	"GET /rigs/library",
	"POST /rigs/library",
	"DELETE /rigs/library/{author}/{slug}",
	"GET /rigs/library/{author}/{slug}",
	"POST /rigs/library/{author}/{slug}/auto-include",
	"GET /rigs/library/{author}/{slug}/secrets",
	"DELETE /rigs/library/{author}/{slug}/secrets/{key}",
	"PUT /rigs/library/{author}/{slug}/secrets/{key}",
	"GET /rigs/trust",
	"DELETE /rigs/trust/{digest}",
	"POST /rigs/validate",
	"DELETE /rigs/{id}",
	"GET /rigs/{id}",
	"POST /rigs/{id}/approve",
	"GET /rigs/{id}/archive",
	"GET /rigs/{id}/assets/{path...}",
	"POST /rigs/{id}/enable",
	"GET /rigs/{id}/files",
	"POST /rigs/{id}/fn/{name}",
	"GET /rigs/{id}/logs",

	// Ticket 11: Workshop, documents and client settings.

	// Ticket 12: service, listeners, pairing and updates.
	"/listener/interfaces",
	"/listener/start",
	"/listener/status",
	"/listener/stop",
	"/listener/update",
	"GET /service/control-listener/pairing",
	"POST /service/control-listener/start",
	"GET /service/control-listener/status",
	"POST /service/control-listener/stop",
	"POST /service/control-listener/update",
	"POST /service/restart",
	"POST /service/stop",
	"GET /update",
	"PUT /update/channel",
	"POST /update/check",
	"DELETE /update/install",
	"POST /update/install",
	"POST /update/reinstall",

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
