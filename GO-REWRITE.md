# Marzgo rewrite plan

Marzgo starts from Marznude commit `27d2952`. The production target is a node that the existing Marzneshin panel can manage with the same configuration, credentials, subscriptions, and inbound tags. Keep the inherited Python implementation executable as the reference during the port. Xray is the only supported backend and runs as an external process.

| Stage | Deliverable | Evidence needed to advance |
| --- | --- | --- |
| 1. Snapshot processing | Port one independently testable part of the full-snapshot path. | Compare accepted inputs, rejected inputs, and resulting state with the Python implementation. Benchmark in isolation before drawing conclusions about the whole node. |
| 2. Xray reconciliation | Apply full snapshots and streamed user changes to a real Xray process. Preserve account identifiers, credential derivation, inbound order where observable, and confirmed versus uncertain membership. | Cold-load 5,000 users, replay unchanged, rotate a key, remove a quota-limited account, then re-enable it. Verify actual connections, bounded retries and recovery after a lost backend reply. |
| 3. Panel protocol | Generate Go bindings from the inherited service.proto and implement its eight RPCs. Preserve field numbers, optional-field presence, stream directions and status codes. | Exercise both existing panel transports, TLS client authentication, discovery, logs, backend status, traffic counter collection, and reconnect-triggered full sync using an unchanged panel. |
| 4. Lifecycle and config | Supervise Xray startup/exit, config validation, rollback, user restoration and shutdown. | Restart immediately with no operator sleep. Test valid and rejected configs, forced backend failure and cancellation during replay. Observe panel deadline, actual proxy readiness, user access and accounting independently. |
| 5. Whole-node performance and canary | Build a separately identifiable Go image after parity, then compare it with the pinned Python fork. | Use the same CPU allocation, panel, Xray binary, configs, user workload and host. Record repeated measurements for both node and backend CPU, peak RSS, requests to Xray, wall time to first and last usable account, and traffic deltas. Run one canary with a tested rollback before changing deployment defaults. |

## Compatibility traps

- Preserve the panel's reconnect behavior. With the TLS monitor a fast restart can be invisible to the panel. Time until a complete user snapshot arrives matters as much as startup time.
- Return a complete backend inventory. A missing inbound tag can cause the panel to delete hosts and service associations. Use a disposable panel database for integration runs.
- Include a config-save case whose replay exceeds the panel's five-second deadline. Capture whether the panel reported success, which config is active afterward and whether users can connect. Moving work past an acknowledgement requires its own correctness and recovery tests.
- Verify reset-on-read traffic counters and concurrent polls against the reference. A faster response that loses usage or bills it twice fails parity.
- Benchmarks of pure Go functions measure only that part of the path. An end-to-end speedup requires a comparison that includes protobuf decoding, transport, backend work and synchronization.

## Existing evidence and repeatable comparisons

The panel and node proto files matched byte for byte at the start of this fork. The initial Python reference suite passed 51 tests on that baseline. Keep exercising that reference while Go grows. Compare the same fixture on both implementations, including invalid snapshots that must leave prior state intact.

The local integration workspace beside this checkout has three useful starting points:

- `../diagnose-large-save.py` exercises 3,000 users on three inbounds. Earlier Python runs missed the five-second panel deadline. The harness observed the last user accessible at 5.63 seconds over plaintext and 5.31 seconds over TLS. Adapt its Python-specific launcher and turn its reported timeout into a failing assertion for the Go candidate. Time restart, discovery, panel snapshot creation and backend replay separately.
- `../panel_vless.py` and `../panel_reconnect.py` exercise the panel clients and local node. Run them for plaintext and mutual TLS, with a real proxy connection after recovery.
- `../check-panel-db.py` verifies database-side discovery effects. Use it to catch missing tags and changed host or service associations before any canary.

These harnesses live outside the fork. Reproduce the fixtures in the fork or document their exact revisions before using them as release gates.

For protocol parity, include the standard gRPC Health service, client-stream half-close, unknown-backend status, destructive stats reads across cancellation, and duplicate or unknown inbound tags. For credential parity, pin vectors for both XXH128 and PLAIN generation. A UUID built from the XXH128 digest must preserve its bytes, including the version and variant bits that UUID constructors sometimes overwrite.

Exercise the Python reference's Xray account types (VLESS, VMess, Trojan and Shadowsocks) as the Go profile expands. Record the serialized snapshot size alongside user count to catch gRPC receive-limit regressions. Include a mutual-TLS test with a missing or untrusted client certificate and a migration test with the actual Compose environment and mounted files.

## Running the first milestone

Run the following from the repository root with the Go version specified in `go.mod` or newer:

```sh
go test ./...
go test -bench=BenchmarkPlanCold -benchmem ./internal/snapshot
```

`internal/snapshot.PlanCold` takes decoded users and the current inbound tag inventory. It prepares desired memberships when both stored users and prior targets are empty. The benchmarks use 3,000 and 10,000 synthetic users with three memberships apiece. The reconciliation package applies those targets to a running backend.

## Running VLESS membership integration

From this checkout, point `XRAY_BIN` at the Xray executable used on the target node. For the local workspace:

```sh
XRAY_BIN="$(realpath ../xray)" go test -count=1 -v ./integration
```

The test starts its own loopback Xray process and HTTP origin. It populates 5,000 accounts on one inbound, checks the backend's account count, and exchanges traffic using existing Marznude credentials. It checks the exact mutations for an unchanged snapshot, rotation, revocation and reactivation. It also discards one successful add acknowledgement and exercises explicit retry. Each probe uses a fresh connection. Elapsed times begin with decoded targets in memory.

This milestone targets a running VLESS backend with a known inbound inventory. The panel adapter now schedules retries for uncertain operations and finishes accepted updates after cancellation. The managed config fixture now owns the Xray child. The standalone canary exits on unexpected child death so Compose can restart the node and the panel can replay its snapshot. A fresh backend process needs fresh reconciliation state followed by replay. The Python deployment instructions remain applicable for deployments outside the Go canary profile.

The Xray adapter uses the Python descriptors shipped with this fork. To refresh those descriptors and the two Python management service stubs, run `uv run marznode/backends/xray/api/proto/compile.py` with Go installed. The generator pins the schema version that matches the inherited wire contract. The Xray executable version is pinned separately in the Dockerfiles. To regenerate them, install `protoc`, Python protobuf and `protoc-gen-go` at the version of `google.golang.org/protobuf` in `go.mod`. With both executables on PATH, run `python internal/xray/wire/generate.py` and inspect the generated diff.

On the local Xray 26.11.9 fixture, the medians of three runs were 0.777 s for the Go cold load and 1.93 ms for unchanged replay. The inherited Python service measured 1.976 s and 19.33 ms for the same 5,000 users, tags and seeds. Both timers excluded inventory assertions, panel transport and proxy probes. Repeat the Python comparison in this workspace with `PYTHONPATH=. ../test-env/bin/python ../marzgo-python-reference.py` from this checkout. These are local wall times. Node CPU, backend CPU, RSS and panel-to-proxy latency need separate comparisons before deployment.

## Panel membership RPCs

The Go panel adapter registers the upstream `marznode.MarzService` wire contract. It serves backend discovery (`FetchBackends`), full user snapshots (`RepopulateUsers`), streamed updates (`SyncUsers`) and traffic deltas (`FetchUsersStats`). Discovery receives explicit backend metadata and inbound configurations at construction. A deployable node must build that inventory from its actual running configuration before serving the panel, which removes absent tags from its database.

Verification uses the unmodified Marzneshin clients from panel revision `d3b25e23` with disposable SQLite state. The integration listener and certificates belong to the test harness. The managed backend also implements config read, restart and running status. The opt-in Go Compose target provides startup and a listener for the VLESS TCP/raw and WebSocket profiles, with either plaintext or ordinary server TLS. The managed backend streams Xray logs. Wider inbound protocol support remains open.

Run the panel membership fixture from this checkout. Set the three paths to the panel source, an interpreter with its dependencies installed, and the Xray executable:

```sh
PANEL_ROOT="$(realpath ../marzneshin)" \
PANEL_PYTHON="$(realpath -s ../panel-db-env/bin/python)" \
XRAY_BIN="$(realpath ../xray)" \
go test -count=1 -v ./integration -run '^TestPanelMembership$'
```

To regenerate the panel bindings from the unchanged proto, install the plugin versions recorded at the top of the generated files and run `go generate ./internal/panel`.

The integration test runs the panel’s plaintext grpcio and mutual-TLS grpclib monitors. The latter omits ALPN, so the Go server accepts authenticated HTTP/2 connections with either negotiated h2 or no advertised protocol. The tests reject untrusted or missing client certificates.

## Traffic accounting

`FetchUsersStats` reads Xray's per-user counters once with reset enabled and sums them by numeric user ID. Static accounts with nonnumeric identifiers, malformed rows and totals outside the panel's numeric range are skipped with a count-only diagnostic. This differs from the Python reference so one malformed row cannot discard traffic already reset for other users.

Create the serving gRPC instance with `Server.GRPCServer`. It tracks when grpc-go finishes writing each stats response. One poll owns the batch at a time. Panel cancellation lets the bounded Xray read finish. After a locally detected failed response, the next poll receives the retained batch before the node reads newer counters. Retained batches live in memory. The protocol has no acknowledgement of a panel database commit, so a lost Xray reply after reset, a node crash or a failure after a successful local send can still lose accounting data.

The live panel fixture measures both directions of fresh VLESS traffic and compares those byte counts with the panel database. It invokes the upstream recording, quota-review and due daily-reset jobs directly for both transports. It checks a zero-delta second read, denial after quota exhaustion, continued access for a control account and successful reactivation with the original key. Scheduler timing and config-save recovery are separate tests.

## Xray config edits

The panel allows five seconds for the entire save, including the Xray restart, backend discovery, database update and subsequent complete user snapshot. A panel timeout can occur after Xray accepted the candidate. Inspect the active config and test a fresh client connection when diagnosing one.

The Go managed backend accepts JSON source with a fixed set of VLESS inbounds and empty static client lists. It injects its private loopback API and usage counters into the process configuration. The panel reads back the source it saved. Edits that change the published inbound inventory or effective management settings are rejected before stopping the old core. Adding/removing inbound tags and rebuilding discovery metadata is a later milestone.

The fixed-inbound check compares the complete canonical inbound configuration. To change the WS path, TLS certificate references or inline certificate bytes, preflight a separate node configuration and restart the full node. When renewing files at the same mounted paths, restart the Xray backend from the panel. Each backend generation uses the validated certificate and key bytes captured at startup or restart. An invalid renewal fails before the old core stops, and rollback can restore the previous bytes.

A valid replacement must pass Xray's config test, start its management API and restore user access before the source file is replaced. If launch, replay or persistence fails after the old core stops, the backend attempts to restore the old config and users. Open proxy connections can drop on restart. Draining Xray counters before shutdown preserves the observed deltas. Traffic that arrives between the final read and process exit can still escape accounting.

The opt-in integration case runs the upstream config-save route handler, transports, and database locally. It checks source readback, database health and real proxy access independently. The harness supplies the Go listener and inbound inventory. The default Compose deployment continues to run Python.

An empty restart reloads the current file from disk. A nonempty panel edit checks for an intervening external edit before replacing the file. If an externally written config is invalid, the editor's bytes stay on disk and the last working generation stays active. A healthy Xray instance also stays in service while a user's desired state is unresolved, since replacing it would require replaying that same unresolved change on both the candidate and rollback generations.

A rejected save can cause the unchanged panel to label the node unhealthy even while the old config is serving traffic. The TLS monitor periodically resyncs. The plaintext monitor waits for a channel-state change. A successful corrected save triggers discovery and synchronization through the existing connection.

With the panel and Xray fixture variables set as above, repeat this gate with `go test -count=1 -v ./integration -run '^TestPanelConfigEdit$'`. It creates 3,000 SQLite users on three inbounds. An invalid outbound tests preflight rejection. An occupied metrics address passes preflight but fails at startup, exercising rollback. The fixture checks all three membership counts, the final snapshot user's traffic, drained traffic totals and recovery of the panel's healthy status after a corrected edit.


## Standalone Go canary

Use the [canary guide](README.md#run-one-go-canary) for the separate Go Compose target. `cmd/marzgo` checks the complete source inventory before serving and registers the standard gRPC health service. The Go node requires an existing server keypair and trusted panel certificate in TLS mode. The TLS restart window lets the panel notice a fast restart and send a new snapshot. If Xray dies unexpectedly, the node exits and the Compose restart policy replaces the node. Recovery of in-memory users then depends on a reachable panel. A deliberate config replacement has its own replay and rollback path.

Test the discovery contract with `MARZNODE_PYTHON=/path/to/reference/venv/bin/python go test -count=1 ./internal/discovery`. Run `TestStandaloneNode` from `./integration` with the panel and Xray fixture variables above to exercise the real executable.

### VLESS subscription transports

The [canary profile](README.md#run-one-go-canary) lists the accepted transport, security and certificate settings. Discovery normalizes TCP/raw to `tcp` and reports `ws` for WebSocket. An omitted WS host or path is JSON null, an explicit empty string stays empty, and ordinary TLS reports `tls: "tls"` with `sni: []`. The node publishes only subscription metadata. The config editor separately returns the original source, including any inline PEM.

For the live transport check, run `go test -race -count=1 -v ./integration -run '^TestStandaloneTransports$'` with the panel and Xray fixture variables above. Both the plaintext grpcio and mutual-TLS grpclib monitors discover one TCP+TLS, one WS and one WS+TLS inbound. The test checks the existing host and service associations, obtains Xray subscriptions from the panel, and sends a fresh request through each subscription to a loopback origin. The fixture uses a private test CA and a matching panel host SNI for the TLS inbounds. The panel offers its default ALPN list and the WS+TLS server selects HTTP/1.1. A wrong server name or unregistered user must fail.

## Panel backend logs

`StreamBackendLogs` records stdout and stderr from each managed Xray generation. A buffered request gets the most recent 100 records in capture order, then receives live output. A live-only request starts at subscription. Backend replacement preserves the tail and existing subscriptions. Full node restart clears both. Logs that Xray writes directly to a configured file stay in that file.

The Go node retains at most 100 pending live records per viewer. If a viewer falls behind, it misses new records until its queue has room. Lines longer than 65,536 bytes before the newline are discarded so a single line cannot consume unbounded memory. An unknown backend returns `NOT_FOUND`.

With the fixture variables above, run `go test -count=1 -v ./integration -run '^TestStandaloneNode$'`. Both panel clients read a retained startup banner and authenticated access log, receive matching live output, close a viewer, follow a backend restart, and verify fresh proxy access. The same fixture checks recovery after restarting the entire Go node.
