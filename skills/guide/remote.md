# Instances on another machine

## When you are not on the instance machine

<!-- shared: remote-paths -->
- A tool that takes a path cannot read your files. Send the content instead: `content` for an upload, a wordlist or a report template, and `files` for a rig.
- `save_to` writes on the instance machine. Leave it out to get the file back in the result.
- `chrome_start` opens its window there, in front of whoever uses that machine.
- To send your own client's traffic through the proxy, the proxy listener needs an address you can reach. Choose one from `listener_interfaces`. The proxy has no password, so ask the user before you move it beyond loopback.

## Open a network address

<!-- shared: network-exposure -->

<!-- shared: network-refusals -->

Pick the address from `listener_interfaces`, open it with `service_control_start`, and pair a device with `service_control_pair` only when the user asks for one.

## Change the address or password you connect through

Changing either cuts you off after the result arrives, and you cannot reconnect by yourself. Before the call, tell the user the new address, and agree on how they will set the new password in your MCP settings. Finish or hand over anything you hold in Checkpoint first.

A restart keeps the address and password. Stopping the service forgets both, and no tool can start it again.
