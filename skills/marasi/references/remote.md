# Marasi: the control API over the network

The CLI reaches an instance through its control socket. To let a client that cannot open the socket reach it, such as a GUI in a webview or a CLI on another machine, give the control listener a network address. The socket keeps working whatever the network address does.

## Give an instance a network address

```sh
export MARASI_PASSWORD="$CONTROL_PASSWORD"
marasi --config-dir "$CONFIG_DIR" --instance "$INSTANCE" service start \
  --project-name "$PROJECT" --port 0 --control-address 127.0.0.1:0 --json
```

Read the bound address from `control_listener` in `service status --json`. Set the control password through `MARASI_PASSWORD`, never `--password` on the command line, where `ps` and shell history show it.

<!-- shared: network-exposure -->
- Show the control password only where the user asked for it.
- The address is plain HTTP. Put a TLS reverse proxy in front of it for anything beyond a trusted network.
<!-- /shared -->
- An address beyond loopback without a password is refused unless you pass `--no-password`. Pass it only when the user chose to run without one.
- A running instance changes its address with `service control start`, `update`, `stop` and `status`. `start` needs both `--address` and `--port`; `update` takes both or neither, so it can change only the password or the allowed origins.
- Rotate the password with `service control update --password`. Every connection that used the old one closes at once. `--no-password` removes it.
- `service restart` keeps the address and the current password.

<!-- shared: network-refusals -->
Without a password, the address refuses browser pages and DNS rebinding: a request whose `Origin` is not allowed gets 403 `origin_not_allowed`, and a `Host` that is a hostname rather than an IP or `localhost` gets 421 `host_mismatch`.
<!-- /shared -->

Allow a GUI's origin with `--allow-origin`, which `update` replaces as a whole.

## Pair a device

`service control pair` prints a QR code holding the address and the password. Run it only when the user asks to pair a device, because the password is in the output. `--host HOST` replaces the host in the URL, for an address the scanning device can reach, such as a VPN IP.

## Drive an instance on another machine

```sh
export MARASI_PASSWORD="$CONTROL_PASSWORD"
marasi --remote "http://$CONTROL_ADDRESS" service status --json
marasi --remote "http://$CONTROL_ADDRESS" traffic list --json
```

`--remote` replaces `--instance`; passing both is a usage error. Over a remote, `MARASI_PASSWORD` authenticates the command, so rotate a remote instance's password with:

```sh
MARASI_PASSWORD="$OLD_PASSWORD" marasi --remote "$URL" service control update --password "$NEW_PASSWORD"
```

Commands behave and print as they do through the socket, except:

- `service start` and `service list` act on this machine and refuse a remote.
<!-- shared: remote-paths -->
- Paths, project names and printed addresses are the instance machine's. A loopback proxy listener or CDP endpoint there is not reachable from here.
<!-- /shared -->
- `listener interfaces` lists the addresses the instance machine can bind.
- `wordlist add` and `report template add` upload the local file, then delete it once the instance accepts it.
- `project open --path` needs an absolute path on the instance machine.
- `service status` warns when this CLI's API level differs from the instance's. Update the side with the lower level if a command or field is missing.

`control password rejected` means a wrong or missing password; `no instance answers at URL` means nothing listens there.
