# Architecture

Marzgo is one daemon that sits between the Marzneshin panel and one Xray
process. The panel speaks the inherited Marznode gRPC protocol; Xray is driven
through its private management API. The code is split into layers so each kind
of change has one obvious home.

```
cmd/marzgo/                   entrypoint: flags, .env, signals, version
internal/
  app/                        wiring: env, panel TLS, preflight, listener
  domain/                     core types (no gRPC, protobuf or Xray)
  service/
    discovery/                Xray config -> panel inbound inventory
    reconcile/                desired users -> ordered Xray membership changes
  transport/panel/            panel gRPC handlers, sessions, usage polls, mTLS
  adapter/xray/               Xray process supervisor, API client, stats, logs
  gen/panelpb/                generated panel bindings
  gen/xraypb/                 generated Xray bindings and their generator
api/proto/marznode/service/   canonical panel protocol (unchanged from Marznode)
test/integration/             live tests against real Xray, panel and Docker
```

## How this maps to MVC

Marzgo has no UI, so classic model-view-controller does not apply literally,
but the same separation holds:

| MVC role | Marzgo layer | What lives there |
| --- | --- | --- |
| Model | `internal/domain` | Plain data types and their invariants. |
| Controller | `internal/service/...` | Business rules: what the panel's inbound list is, how a user snapshot becomes Xray changes. |
| View | `internal/transport/panel` | How the panel sees the node: gRPC handlers, error mapping, response delivery. |
| (infrastructure) | `internal/adapter/xray` | The outside system Marzgo controls. MVC has no slot for it. |

## Import rules

Dependencies point inward, toward `domain`:

| Layer | May import |
| --- | --- |
| `domain` | the standard library only |
| `gen` | other generated packages |
| `service` | `domain`, `gen` |
| `adapter` | `domain`, `gen`, `service` |
| `transport` | `domain`, `gen`, `service` |
| `app` | everything |
| `cmd` | `app` only |

`transport` never imports `adapter`: the panel server talks to Xray through the
`panel.Backend` and `reconcile.Backend` interfaces, and `app` plugs the Xray
adapter into them. `go test ./internal` fails when a production file breaks
these rules. Tests may cross layers to build fixtures.

## Where to put a change

- A new panel RPC or a change to how a response is delivered: `transport/panel`.
- A new Xray inbound type or discovery field: `service/discovery`, with a
  recorded vector in its `testdata`.
- A change to how users are added, removed or retried: `service/reconcile`.
- Anything that starts, stops or talks to the Xray binary: `adapter/xray`.
- A new environment variable: `app`, plus README.md or OPERATIONS.md.

Unit tests live next to the code they test, as Go expects. Tests that need a
real Xray binary, the Marzneshin panel or Docker go in `test/integration`.

Read [GO-REWRITE.md](../GO-REWRITE.md) before changing any behavior: many odd
details are deliberate parity with the Python node.
