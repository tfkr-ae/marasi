# Auto Highlighter

An example extension to copy. Its `request` hook highlights each in-scope request that carries an `Authorization` header.

From the root of this repository, with a service instance running:

```sh
marasi extension pack examples/extensions/auto-highlighter
marasi extension install --file examples/extensions/tfkr-auto-highlighter.marasi-ext
marasi extension approve tfkr/auto-highlighter
```

Then find the highlighted pairs:

```sh
marasi traffic list --query 'highlight = 3'
```

It also has two actions. One highlights the requests you choose, and one names the query above for a client to open:

```sh
marasi extension run tfkr/auto-highlighter highlight REQUEST_ID
marasi extension run tfkr/auto-highlighter show-highlighted
```

There is no `index.json` here because `extension pack` generates it. This README is left out of the package.
