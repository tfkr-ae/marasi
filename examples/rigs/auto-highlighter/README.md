# Auto Highlighter

An example rig to copy. Its `request` hook highlights each in-scope request that carries a header, `Authorization` by default.

From the root of this repository, with a service instance running:

```sh
marasi rig pack examples/rigs/auto-highlighter
marasi rig install --file examples/rigs/tfkr-auto-highlighter.marasi-rig
marasi rig approve tfkr/auto-highlighter
```

Then find the highlighted pairs:

```sh
marasi traffic list --query 'highlight = 3'
```

The header, the highlight (1 to 8) and an on/off switch are settings, declared in `manifest.json`. A change applies to the next request:

```sh
marasi rig settings set tfkr/auto-highlighter header=X-Api-Key highlight=5
marasi rig settings set tfkr/auto-highlighter enabled=false
```

It also has two actions. One highlights the requests you choose in the same colour, and one names a query for that colour, for a client to open:

```sh
marasi rig run tfkr/auto-highlighter highlight REQUEST_ID
marasi rig run tfkr/auto-highlighter show-highlighted
```

There is no `index.json` here because `rig pack` generates it. This README is left out of the package.
