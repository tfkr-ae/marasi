# A project switch closes every upgraded connection

A project switch already closed the WebSockets Marasi records. An out of scope WebSocket, or an upgrade to another protocol such as h2c, is relayed opaquely and records nothing after its `101`, yet it held its response's project admission until its socket closed. One open browser tab could therefore hold `project open`, and every new request with it, for as long as the page stayed open.

An upgraded connection belongs to the project it was opened in, whatever its protocol or scope. An opaque relay is now registered, gives up its admission, and is closed by everything that closes the recorded WebSockets: a project switch, a listener stop, a service stop and a restart. No upgraded connection reaches the project opened next. Marasi does not read an opaque relay's bytes, so it closes the sockets without a close frame, and a WebSocket client sees an abnormal closure (1006).

**Considered options:** letting opaque relays outlive the switch, since they record nothing. Rejected because a connection opened under one project's scope and hooks would go on inside another, and in-scope and out of scope WebSockets would behave differently.
