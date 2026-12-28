# Auto Highlighter

An example extension to copy. Its `request` hook highlights each in-scope request that carries an `Authorization` header.

From the root of this repository, with a service instance running:

```sh
marasi extension pack examples/extensions/auto-highlighter
marasi extension install --file examples/extensions/tfkr-auto-highlighter.marasi-ext
marasi extension approve UUID
```

`install` prints the UUID. Then find the highlighted pairs:

```sh
marasi traffic list --query 'highlight = 3'
```

There is no `index.json` here because `extension pack` generates it. This README is left out of the package.
