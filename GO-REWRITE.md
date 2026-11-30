# Marzgo implementation and verification

Marzgo ports Marznude at `27d2952` to Go. The default deployment runs the Go node with Xray as an external process. The inherited Python node remains the behavior reference and rollback image. The original milestone plan below gives the scope of the comparisons. The repository includes standalone checks with the unchanged panel and a disposable database. [Deployment and rollback](README.md)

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

The panel and node proto files matched byte for byte at the start of this fork. The initial Python reference suite passed 51 tests on that baseline. The Python suite remains part of CI. Compare the same fixture on both implementations, including invalid snapshots that must leave prior state intact.

The local integration workspace beside this checkout has three useful starting points:

- `../diagnose-large-save.py` exercises 3,000 users on three inbounds. Earlier Python runs missed the five-second panel deadline. The harness observed the last user accessible at 5.63 seconds over plaintext and 5.31 seconds over TLS. Adapt its Python-specific launcher and turn its reported timeout into a failing assertion for the Go candidate. Time restart, discovery, panel snapshot creation and backend replay separately.
- `../panel_vless.py` and `../panel_reconnect.py` exercise the panel clients and local node. Run them for plaintext and mutual TLS, with a real proxy connection after recovery.
- `../check-panel-db.py` verifies database-side discovery effects. Use it to catch missing tags and changed host or service associations before any canary.

These harnesses live outside the fork. Reproduce the fixtures in the fork or document their exact revisions before using them as release gates.

For protocol parity, include the standard gRPC Health service, client-stream half-close, unknown-backend status, destructive stats reads across cancellation, and duplicate or unknown inbound tags. For credential parity, pin vectors for both XXH128 and PLAIN generation. A UUID built from the XXH128 digest must preserve its bytes, including the version and variant bits that UUID constructors sometimes overwrite.

Go tests pin eight serialized VLESS, VMess, Trojan and Shadowsocks account messages from the reference across PLAIN and XXH128. The integration fixture covers both panel transports with matching subscription credentials, and the TLS tests reject missing or untrusted client certificates. CI checks the entrypoint of each image, authenticates to the node, calls discovery, registers a PLAIN or XXH128 account as configured, and reaches a loopback origin through a fresh WebSocket/TLS proxy connection. Both images use the same Compose service and mounts.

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

The incremental user stream skips a rejected update and continues with the next user. `TestPanelMembership` sends a retired tag before a quota reset and verifies restored proxy access through both panel clients. Full snapshots retain their validation and error reporting.

The panel adapter schedules retries for uncertain operations and finishes accepted updates after cancellation. Before retrying an uncertain add, the reconciler removes the possibly installed account. This matters for Shadowsocks, whose validator permits duplicate adds for the same email. `TestShadowsocksLostAddReply` verifies one account after repair and zero after revocation against the real Xray process.

The Xray adapter uses the Python descriptors shipped with this fork. To refresh those descriptors and the two Python management service stubs, run `uv run marznode/backends/xray/api/proto/compile.py` with Go installed. The generator pins the schema version that matches the inherited wire contract. The Xray executable version is pinned separately in the Dockerfiles. To regenerate them, install `protoc`, Python protobuf and `protoc-gen-go` at the version of `google.golang.org/protobuf` in `go.mod`. With both executables on PATH, run `python internal/xray/wire/generate.py` and inspect the generated diff.

On the local Xray 26.11.9 fixture, the medians of three runs were 0.777 s for the Go cold load and 1.93 ms for unchanged replay. The inherited Python service measured 1.976 s and 19.33 ms for the same 5,000 users, tags and seeds. Both timers excluded inventory assertions, panel transport and proxy probes. Repeat the Python comparison in this workspace with `PYTHONPATH=. ../test-env/bin/python ../marzgo-python-reference.py` from this checkout. These are local wall times. Node CPU, backend CPU, RSS and panel-to-proxy latency need separate comparisons before deployment.

## Panel membership RPCs

The Go panel adapter registers the upstream `marznode.MarzService` wire contract. It serves backend discovery (`FetchBackends`), full user snapshots (`RepopulateUsers`), streamed updates (`SyncUsers`) and traffic deltas (`FetchUsersStats`). Discovery receives explicit backend metadata and inbound configurations at construction. A deployable node must build that inventory from its actual running configuration before serving the panel, which removes absent tags from its database.

Verification uses the unmodified Marzneshin clients from panel revision `d3b25e23` and disposable SQLite state. The default Go executable implements all eight RPCs, including config read/restart, backend status, streaming logs and destructive traffic accounting.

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

The Go node parses the original source and derives both panel discovery and protocol-specific account profiles for each generation. It injects its private loopback API and usage counters into the process configuration. The panel reads back the saved source. A config save can change transport settings, add or retire tags, and change the protocol on an existing tag.

Each generation snapshots its TLS certificate and key material during preflight where applicable. When renewing files at the same mounted paths, restart Xray from the panel. A failed launch or user replay attempts to restore the last working runtime and its users.

A valid replacement must pass Xray's config test, start its management API and restore user access before the source file is replaced. If launch, replay or persistence fails after the old core stops, the backend attempts to restore the old config and users. Open proxy connections can drop on restart. Draining Xray counters before shutdown preserves the observed deltas. Traffic that arrives between the final read and process exit can still escape accounting.

The integration fixture runs the upstream config-save route handler, both panel transports and a disposable database. It checks source readback, panel health and fresh proxy access independently.

An empty restart reloads the current file from disk. A nonempty panel edit checks for an intervening external edit before replacing the file. If an externally written config is invalid, the editor's bytes stay on disk and the last working generation stays active. A healthy Xray instance also stays in service while a user's desired state is unresolved, since replacing it would require replaying that same unresolved change on both the candidate and rollback generations.

Config reads show the source currently on disk. After an external edit, fetch the file again before saving a correction from the panel. Xray resolves relative certificate and log paths from the node process’s working directory. Go’s `DEBUG` setting controls logging verbosity. The Python reference also writes a runtime configuration file in debug mode.

With `XRAY_BIN` set, `go test -race -count=1 -v ./integration -run '^TestStandaloneInventoryAndRecovery$'` exercises changes to live tags, ports and VLESS flow. The fixture forces a candidate replay failure, verifies proxy access on the restored generation, then commits a replacement. It inspects the Vision flow installed inside Xray, disconnects the only panel client and kills the child. Fresh connections on both retained memberships must succeed after automatic recovery.

A rejected save can cause the unchanged panel to label the node unhealthy even while the old config is serving traffic. The TLS monitor periodically resyncs. The plaintext monitor waits for a channel-state change. A successful corrected save triggers discovery and synchronization through the existing connection.

With the panel and Xray fixture variables set as above, repeat this gate with `go test -count=1 -v ./integration -run '^TestPanelConfigEdit$'`. It creates 3,000 SQLite users on three inbounds. An invalid outbound tests preflight rejection. An occupied metrics address passes preflight but fails at startup, exercising rollback. The fixture checks all three membership counts, the final snapshot user's traffic, drained traffic totals and recovery of the panel's healthy status after a corrected edit.


## Standalone Go deployment

The default Go service preflights the configured inventory before serving and registers the standard gRPC health service. TLS requires the trusted panel certificate. Startup loads or generates the server keypair. Compose enables automatic recovery when Xray exits, with user replay from memory. A full node restart requires the panel to restore its users. [Run the node](README.md#run-the-node)

Test the discovery contract with `MARZNODE_PYTHON=/path/to/reference/venv/bin/python go test -count=1 ./internal/discovery`. Run `TestStandaloneNode` from `./integration` with the panel and Xray fixture variables above to exercise the real executable.

### Live subscriptions

Discovery normalizes TCP/raw to `tcp`. An omitted WS host or path is JSON null, an explicit empty string stays empty, and ordinary TLS reports `tls: "tls"` with `sni: []`. Configured WS hosts become whole hostnames in the panel’s random-choice logic. REALITY exposes its public key, SNI and first short ID. Client registration uses the matching flow. [Xray configuration](README.md#xray-configuration-and-subscriptions)

Run `go test -race -count=1 -v ./integration -run '^TestStandaloneTransports$'` with the panel and Xray fixture variables above. Both unmodified panel monitors discover VLESS TCP+TLS, WS, WS+TLS, VMess, Trojan, Shadowsocks and VLESS REALITY/Vision. The fixture checks the saved service and host associations and uses subscriptions from the panel to request a unique path from a local HTTP origin. The REALITY target, TLS certificates and proxy clients run locally. Correct credentials must work, and an unregistered user or mismatched TLS server name must fail.

## Panel backend logs

`StreamBackendLogs` records stdout and stderr from each managed Xray generation. A buffered request gets the most recent 100 records in capture order, then receives live output. A live-only request starts at subscription. Backend replacement preserves the tail and existing subscriptions. Full node restart clears both. Logs that Xray writes directly to a configured file stay in that file.

The Go node retains at most 100 pending live records per viewer. If a viewer falls behind, it misses new records until its queue has room. Lines longer than 65,536 bytes before the newline are discarded so a single line cannot consume unbounded memory. An unknown backend returns `NOT_FOUND`.

With the fixture variables above, run `go test -count=1 -v ./integration -run '^TestStandaloneNode$'`. Both panel clients read a retained startup banner and authenticated access log, receive matching live output, close a viewer, follow a backend restart, and verify fresh proxy access. The same fixture checks recovery after restarting the entire Go node.
