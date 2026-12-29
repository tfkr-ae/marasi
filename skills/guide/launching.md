# Launch requests

1. Take a launchpad for this line of testing from `launchpad_list`, or create one.
2. Get the request. For an ordinary pair, decode `request.raw` from `traffic_get`; for a streamed one, use `traffic_request` (topic `streams`). Edit it and encode it again. Launching a captured request repeats its effect on the target, so check what it changes first.
3. Call `events_cursor`.
4. Call `launchpad_launch` with `scheme` (`http` or `https`, since `raw` carries the Host but not the scheme), and keep the `launch_id`.
5. Call `events_wait` with that cursor and the types `launch.completed`, `launch.failed` and `launch.cancelled`. Match `launch_id` in each event's data. If yours is not there, wait again with the returned `after`.
6. Read the pair with `traffic_get`, using the `launch_id` as its id.

The launch is done when you have read the response, or the `reason` it failed.

**Several launches:** take one cursor before the first, launch them all, then keep waiting with each returned `after` until every `launch_id` has ended. After a `reset`, ask `launchpad_status` for the ones still open.

**On one launch connection:** wait for each launch to end before you send the next, since the connection carries one at a time.

**Nothing ends:** Checkpoint may hold the launch. Look in `checkpoint_list`, or add `checkpoint.held` to the types when interception is on.

## Edit a request in Checkpoint

To change a request that a client sends, rather than resend it yourself:

1. Call `events_cursor`, then switch on `checkpoint_intercept`. To hold only some traffic, use `checkpoint_script_update` instead.
2. Trigger the request without waiting for its answer: the client is blocked while the item is held.
3. Call `events_wait` for `checkpoint.held`, and find the item that is yours. Other clients' traffic is held too, so forward what is not.
4. Read it with `checkpoint_get`, edit `raw`, and pass all of it to `checkpoint_forward`. To edit the answer as well, set `intercept_response` and wait again for the response.
5. Switch interception off, then forward whatever `checkpoint_list` still shows. It is done when that list is empty.
