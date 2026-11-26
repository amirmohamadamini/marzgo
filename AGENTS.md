# Working on Marzgo

Marzgo ports the Marznude node to Go while the existing Marzneshin panel stays unchanged. Read [GO-REWRITE.md](GO-REWRITE.md) for completed milestones, integration fixtures and outstanding work. Both implementations use Xray as their only backend. The inherited Python implementation is the behavior reference. The default Compose file launches Python. The opt-in `compose.go.yml` builds the Go canary.

## Code map

| Path | Responsibility |
| --- | --- |
| `marznode/service/service.proto` | Canonical panel protocol. Regenerate the Go panel bindings with `go generate ./internal/panel` after an intentional generator change. |
| `cmd/marzgo`, `internal/discovery` | Standalone node, config preflight, startup and normalized VLESS inventory. |
| `internal/panel` | Panel RPCs, transport compatibility, error mapping and response delivery. |
| `internal/snapshot`, `internal/reconcile` | Validate desired users, track confirmed and uncertain operations, and apply updates in order. |
| `internal/xray` | Xray management calls, account identity, managed process replacement, bounded stdout/stderr capture and generated wire types. The rewrite plan documents regeneration from the inherited descriptors. |
| `integration` | Real Xray traffic, panel client transports, and disposable panel database fixtures. |

## Contracts to preserve

- Both the plaintext grpcio monitor and the mutual-TLS grpclib monitor must work. The legacy TLS client omits ALPN. Client certificate verification still applies.
- The panel removes missing inbound tags from its database during discovery. Preserve tag identity and host/service associations. Reject invalid snapshots before changing membership.
- Keep PLAIN and XXH128 credentials compatible with existing clients. Distinguish a confirmed change from a lost backend reply, especially across quota resets, key rotation and backend replay.
- A config save has a five-second panel deadline that includes the follow-up discovery and full user snapshot. Test the stored source, backend readiness and fresh proxy access after a valid and a rejected edit.
- `StreamBackendLogs` must replay the requested history and keep delivering live Xray output across backend replacement. A slow or disconnected viewer must allow Xray and other viewers to keep running.
- A destructive traffic-counter read needs a single owner. Test what happens if two panel polls overlap or a caller disappears after the backend resets its counters.
- State which layer a measurement covers. A decoded-target benchmark and a panel-to-proxy recovery test answer different questions.

## Run checks

Use the Go toolchain from `go.mod`. Run from the repository root:

```sh
go vet ./...
go test -race ./...
```

For live checks, set `XRAY_BIN` to an absolute Xray executable path, `PANEL_ROOT` to an unchanged Marzneshin checkout and `PANEL_PYTHON` to its virtual environment's Python executable. Keep the virtual environment path intact when resolving symlinks.

```sh
go test -race -count=1 -v ./integration
```

Set `MARZNODE_PYTHON` to the Python reference interpreter to run the discovery parity test. Without the matching variables the corresponding live or parity tests skip. Read the verbose output before reporting a live result. If changing the Python reference or packaging, run `python -m unittest discover -s tests -v` in a Python 3.12+ environment with the package installed. Verify Compose changes with `docker compose build`.

The private publishing target is `amirmohamadamini/marzgo`. Check the tracked branch and remote before pushing. Keep deployment credentials and real user data out of fixtures. When a milestone changes runnable behavior, update the rewrite plan and indicate what still runs only in the integration harness.
