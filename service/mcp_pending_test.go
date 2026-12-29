package service

// pendingToolRoutes are the routes that have no tool yet, by the ticket that
// adds it. A ticket deletes its own lines and leaves the comments, so tickets
// done in parallel do not conflict.
var pendingToolRoutes = []string{
	// Ticket 03: artifacts and document attachments.

	// Ticket 04: traffic and notes.

	// Ticket 05: streams, WebSockets and protobuf schemas.

	// Ticket 06: launchpads and launches.

	// Ticket 07: Logbook and reports.

	// Ticket 08: scope, Checkpoint and routing.

	// Ticket 09: Armory and wordlists.

	// Ticket 10: rigs.

	// Ticket 11: Workshop, documents and client settings.

	// Ticket 12: service, listeners, pairing and updates.

	// Ticket 13: projects, Chrome and diagnostics.

	// Ticket 14: events.
}
