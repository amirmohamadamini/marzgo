# Contributing to Marzgo

Thanks for helping. Marzgo is a Go port of the Marznode node, and the existing Marzneshin panel must keep working unchanged. Wire compatibility with the panel comes before everything else.

## Before you start

- Read [AGENTS.md](AGENTS.md) for the code map and the contracts every change must keep.
- Read [GO-REWRITE.md](GO-REWRITE.md) before changing anything that looks odd. Many odd behaviors are deliberate parity with the Python node, such as repr-style tag quoting, `int()`-style ID parsing and the generic "Internal Server Error" message.
- For a larger change, open an issue first so we can agree on the approach.

## Development

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the package layout and which layer a change belongs in.

Use the Go toolchain version from `go.mod`. From the repository root:

```sh
go vet ./...
go test -race ./...
```

Both must pass before a pull request is merged. The live tests in `test/integration` also need `XRAY_BIN` and a Marzneshin checkout. [AGENTS.md](AGENTS.md#run-checks) lists the variables, and [.github/workflows/checks.yml](.github/workflows/checks.yml) pins the Xray versions and checksums that CI uses in its top-level `env` block. CI fails if `XRAY_VERSION` there differs from the Dockerfile or [INSTALL.md](INSTALL.md). Pull requests that change only Markdown files skip CI, except `docs/ARCHITECTURE.md`, which a test reads; merges to `marzgo` always run every check.

## Pull requests

- Keep each pull request to one change, and explain what it changes and why.
- Never drop or rename an inbound tag in discovery: the panel deletes missing tags and their host and service links.
- Document operator-facing changes in [README.md](README.md) or [OPERATIONS.md](OPERATIONS.md).
- Never put real user data, keys or credentials in tests or fixtures.

## Reporting bugs

Open an issue with the bug report form. For a security problem, follow [SECURITY.md](SECURITY.md) instead.
