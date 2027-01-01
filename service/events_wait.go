package service

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
)

// How long events_wait waits.
const (
	eventsWaitDefault = 30 * time.Second
	eventsWaitMax     = 5 * time.Minute
)

// eventType is the name of an event that events_wait can wait for.
type eventType string

// eventTypes are the events the instance publishes, except stream.connected,
// stream.reset and stream.dropped, which concern one stream. TestEventTypes
// keeps the list complete.
var eventTypes = []eventType{
	"armory.failed_attempt.created",
	"armory.run.created", "armory.run.deleted", "armory.run.updated",
	"armory.template.created", "armory.template.deleted", "armory.template.updated",
	"artifact.created", "artifact.deleted",
	"checkpoint.dropped", "checkpoint.forwarded", "checkpoint.held", "checkpoint.script.updated", "checkpoint.updated",
	"chrome.path.added", "chrome.path.removed",
	"chrome.profile.added", "chrome.profile.removed",
	"client_setting.deleted", "client_setting.updated",
	"control_listener.started", "control_listener.stopped", "control_listener.updated",
	"document.attachment.created", "document.attachment.deleted",
	"document.created", "document.deleted", "document.updated",
	"finding.created", "finding.deleted", "finding.linked", "finding.unlinked", "finding.updated",
	"finding.retest.created", "finding.retest.deleted", "finding.retest.linked", "finding.retest.unlinked", "finding.retest.updated",
	"job.complete", "job.progress",
	"launch.cancelled", "launch.completed", "launch.failed", "launch.started",
	"launch.connection.closed", "launch.connection.opened",
	"launchpad.created", "launchpad.deleted", "launchpad.entries_moved", "launchpad.entry_renamed",
	"launchpad.linked", "launchpad.unlinked", "launchpad.updated",
	"listener.started", "listener.stopped", "listener.updated",
	"log.added",
	"metadata.updated",
	"note.deleted", "note.updated",
	"project.backing_up", "project.deleted", "project.duplicated", "project.opened", "project.opening", "project.opening_failed",
	"project.renamed", "project.upgrading", "project.waiting",
	"proto.schema.changed",
	"report.template.added", "report.template.removed", "report.template.restored",
	"rig.added", "rig.enabled", "rig.event", "rig.log", "rig.removed", "rig.resync", "rig.updated",
	"rig.library.added", "rig.library.removed", "rig.library.settings.updated", "rig.library.updated",
	"rig.secret.removed", "rig.secret.updated",
	"scope.globals.updated", "scope.updated",
	"service.restart_failed", "service.restarting", "service.settings.updated",
	"sitemap.changed",
	"stream_message.progress",
	"streamed_pair.ended", "streamed_pair.started", "streamed_pair.updated",
	"traffic.changed", "traffic.index_complete", "traffic.request", "traffic.response",
	"update.available", "update.failed", "update.installed", "update.progress",
	"upstream_proxy.added", "upstream_proxy.removed", "upstream_proxy.selected", "upstream_proxy.updated",
	"waypoint.added", "waypoint.removed", "waypoint.updated",
	"websocket.closed", "websocket.handshake_ended", "websocket.message", "websocket.opened", "websocket.progress",
	"wordlist.added", "wordlist.removed",
	"workshop.hook.attached", "workshop.hook.detached", "workshop.hook.log", "workshop.hook.pending",
	"workshop.run.completed",
	"workshop.snippet.created", "workshop.snippet.deleted", "workshop.snippet.updated",
}

var _ = typeSchema[eventType](enumSchema(eventTypes...))

// eventsCursorResult is the result of events_cursor.
type eventsCursorResult struct {
	After string `json:"after"`
}

var _ = declareTool(customTool(toolSpec{
	name:   "events_cursor",
	route:  "GET /events",
	effect: toolReads,
	description: `Current event id: mark a point in the event stream before you trigger something, so that events_wait cannot miss what follows. ` +
		`The order is always cursor, trigger, wait: call events_cursor, then do what causes the event (launch, send traffic, start a run), then pass the returned after to events_wait. ` +
		`An id taken after the trigger can already be past the event.`,
}, func(_ context.Context, call *toolCall, _ noInput) (eventsCursorResult, error) {
	return eventsCursorResult{After: call.server.events.currentID()}, nil
}))

// eventsWaitInput is the input of events_wait.
type eventsWaitInput struct {
	After     string      `json:"after" in:"tool" jsonschema:"event id to wait from. Get it before the trigger, in this order: 1. cursor: call events_cursor. 2. trigger: do what causes the event. 3. wait: call events_wait with the after that events_cursor returned. To wait again, pass the after of the last events_wait"`
	Types     []eventType `json:"types" in:"tool" jsonschema:"event types to return, at least one; every other event is skipped"`
	TimeoutMS *int64      `json:"timeout_ms,omitempty" in:"tool" jsonschema:"longest wait in milliseconds, 30000 by default and 300000 at most; 0 only checks what has already happened"`
}

// waitedEvent is one event, in the shape marasi events --json prints.
type waitedEvent struct {
	Event string `json:"event"`
	// ID is left out for a live-only event.
	ID   string          `json:"id,omitempty"`
	Data json.RawMessage `json:"data"`
}

// eventsWaitResult is the result of events_wait.
type eventsWaitResult struct {
	Events []waitedEvent `json:"events"`
	// After is the id of the newest event looked at, whatever its type.
	After    string `json:"after"`
	TimedOut bool   `json:"timed_out"`
	// Reset is the stream.reset reason when the wait could not start from
	// the id it was given.
	Reset string `json:"reset,omitempty"`
}

var _ = declareTool(customTool(toolSpec{
	name:   "events_wait",
	route:  "GET /events",
	effect: toolReads,
	description: `Wait for an event instead of polling: a request held in Checkpoint (checkpoint.held), a finished launch (launch.completed, launch.failed, launch.cancelled), an Armory run changing status (armory.run.updated), a WebSocket message, a project opening and more. ` +
		`The order is always cursor, trigger, wait: call events_cursor before you trigger anything, then trigger it, then call events_wait with that after. It returns at once if a matching event was published since. ` +
		`Ask for every outcome, not only success, or a failed launch looks like a timeout. ` +
		`Events of the same type from other work match too, so check the id in data, and if it is not yours wait again with the returned after. ` +
		`timed_out means nothing matched; wait again with the returned after. ` +
		`reset (expired, restarted or invalid) means events since after cannot be recovered: nothing was waited for, so read the current state again, then continue from the returned after. ` +
		`rig.event, rig.log, rig.resync and workshop.hook.log are live only: they have no id and are returned only if they arrive while the call is waiting, so start the wait before the trigger for those. ` +
		`traffic events can arrive just before the pair can be read.`,
}, func(ctx context.Context, call *toolCall, input eventsWaitInput) (eventsWaitResult, error) {
	after := strings.TrimSpace(input.After)
	if after == "" {
		return eventsWaitResult{}, refuseTool("invalid_arguments", "after is required: "+call.tool.input.Properties["after"].Description)
	}
	if len(input.Types) == 0 {
		return eventsWaitResult{}, refuseTool("invalid_arguments", fmt.Sprintf("types needs at least one of: %s", eventTypes))
	}
	timeout := eventsWaitDefault
	if input.TimeoutMS != nil {
		if *input.TimeoutMS < 0 || *input.TimeoutMS > eventsWaitMax.Milliseconds() {
			return eventsWaitResult{}, refuseTool("invalid_arguments", fmt.Sprintf("timeout_ms must be from 0 to %d; to wait longer, call events_wait again with the after it returns", eventsWaitMax.Milliseconds()))
		}
		timeout = time.Duration(*input.TimeoutMS) * time.Millisecond
	}
	return call.server.events.wait(ctx, after, input.Types, timeout)
}))

// errEventsStopped refuses a wait that the instance's stop ended.
var errEventsStopped = refuseTool("service_stopping", "the instance is stopping or restarting, so the wait ended; once it runs again, call events_cursor and read the current state, since event ids do not outlive a restart")

// EndEventWaits ends every events_wait call. POST /service/stop and a restart
// end them by closing the event streams; a shutdown that a signal starts
// calls this, or it would wait for them until its grace period ran out.
func (s *Server) EndEventWaits() {
	s.events.endWaits()
}

// currentID returns the id of the newest published event.
func (b *eventBroadcaster) currentID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.formatID(b.seq)
}

// formatID returns the event id of seq.
func (b *eventBroadcaster) formatID(seq uint64) string {
	return fmt.Sprintf("%s.%d", b.runID, seq)
}

// wait returns the events of types published after the event id after, as
// soon as there is one. It ends without any after timeout, and with an error
// when ctx ends, b closes or endWaits is called. It holds no admission, so a project switch does
// not wait for it.
func (b *eventBroadcaster) wait(ctx context.Context, after string, types []eventType, timeout time.Duration) (eventsWaitResult, error) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	result := eventsWaitResult{Events: []waitedEvent{}, After: after}
	for {
		overflowed, err := b.waitOnce(ctx, &result, types, timer.C)
		if err != nil || !overflowed {
			return result, err
		}
		// The queue filled faster than it was read. The replay buffer is
		// larger, so it still holds what the queue lost.
	}
}

// waitOnce subscribes after result.After and adds the matching events to
// result. It reports whether the subscriber's queue overflowed before one
// arrived.
func (b *eventBroadcaster) waitOnce(ctx context.Context, result *eventsWaitResult, types []eventType, timeout <-chan time.Time) (overflowed bool, err error) {
	subscriber, resume := b.resume(result.After)
	defer b.unsubscribe(subscriber)
	if resume.reset != "" {
		result.Reset, result.After = resume.reset, b.formatID(resume.seq)
		return false, nil
	}
	add := func(event serviceEvent) {
		waited := waitedEvent{Event: event.name, Data: event.bytes(nil)}
		if event.seq != 0 {
			waited.ID = b.formatID(event.seq)
			result.After = waited.ID
		}
		if slices.Contains(types, eventType(event.name)) {
			result.Events = append(result.Events, waited)
		}
	}
	for _, event := range resume.replay {
		add(event)
	}
	for len(result.Events) == 0 {
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-b.stopping:
			return false, errEventsStopped
		case event, open := <-subscriber.events:
			if !open {
				return false, errEventsStopped
			}
			if event.name == droppedEvent.name {
				return true, nil
			}
			add(event)
			continue
		case <-timeout:
			result.TimedOut = true
		}
		break
	}
	// Take what is already queued, since a live-only event is not replayed.
	for range len(subscriber.events) {
		if event, open := <-subscriber.events; open {
			add(event)
		}
	}
	result.TimedOut = result.TimedOut && len(result.Events) == 0
	return false, nil
}
