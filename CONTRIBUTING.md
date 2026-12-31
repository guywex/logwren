# Contributing

Bug reports and pull requests are welcome. Please open an issue before you start
on a large change, so that nobody works in vain. Report vulnerabilities in
private, see [SECURITY.md](SECURITY.md).

The README explains [how it works](README.md#how-it-works) and how to run it
[for development](README.md#development).

Before you open a pull request, run what CI runs. In `backend`:

```bash
gofmt -l . && go vet ./... && go test -race ./...
```

In `frontend`:

```bash
npm run lint && npm test && npm run build
```

What we look for:

- **Small and dependable.** logwren is one container that needs no
  configuration. A new setting or dependency needs a good reason.
- **Tests** for behavior that can break.
- **Nothing is lost in silence.** Data that is dropped must be counted in
  `GET /v1/stats`.
- **Every route needs a login or a key.** `TestAccess` in
  `backend/cmd/logwren` lists all of them. Add yours.

Contributions are licensed under the [Apache License 2.0](LICENSE), like the
rest of the project.
