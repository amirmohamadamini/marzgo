# Marzgo implementation and verification

Marzgo ports Marznude at `27d2952` to Go. The default deployment runs the Go node with Xray as an external process. The historical checkout at `5e24fd0007dde9082b980d41a6a2ac1d8f84a81e` preserves the Python behavior reference and its rollback image definition. The repository includes standalone checks with the unchanged panel and a disposable database. [Deployment and rollback](README.md)

## Compatibility traps

- Preserve the panel's reconnect behavior. With the TLS monitor a fast restart can be invisible to the panel. Time until a complete user snapshot arrives matters as much as startup time.
- Return a complete backend inventory. A missing inbound tag can cause the panel to delete hosts and service associations. Use a disposable panel database for integration runs.
- Include a config-save case whose replay exceeds the panel's five-second deadline. Capture whether the panel reported success, which config is active afterward and whether users can connect. Moving work past an acknowledgement requires its own correctness and recovery tests.
- Verify reset-on-read traffic counters and concurrent polls against the reference. A faster response that loses usage or bills it twice fails parity.
- Benchmarks of pure Go functions measure only that part of the path. An end-to-end speedup requires a comparison that includes protobuf decoding, transport, backend work and synchronization.

## Existing evidence and repeatable comparisons

The panel and node proto files matched byte for byte at the start of this fork. Go tests check recorded discovery and credential vectors and verify that invalid snapshots leave prior state intact.

The checked-in [config-save test](test/integration/config_test.go) exercises 3,000 users on three inbounds. Earlier Python runs observed the last user accessible after 5.63 seconds over plaintext and 5.31 seconds over TLS. The [standalone tests](test/integration/standalone_test.go) cover panel reconnect, database-backed discovery and live proxy requests over both transports.

For protocol parity, include the standard gRPC Health service, client-stream half-close, unknown-backend status, destructive stats reads across cancellation, and duplicate or unknown inbound tags. For credential parity, pin vectors for both XXH128 and PLAIN generation. A UUID built from the XXH128 digest must preserve its bytes, including the version and variant bits that UUID constructors sometimes overwrite.

Go tests pin eight serialized VLESS, VMess, Trojan and Shadowsocks account messages from the reference across PLAIN and XXH128. The integration fixture covers both panel transports with matching subscription credentials, and the TLS tests reject missing or untrusted client certificates. CI builds the Go image, authenticates to the node, registers a user and reaches a loopback origin through a fresh WebSocket/TLS proxy connection.

## Testing decoded snapshots

Run the following from the repository root with the Go version specified in `go.mod` or newer:

```sh
go test ./...
go test -bench=BenchmarkPlan -benchmem ./internal/service/reconcile
```

`reconcile.Plan` validates decoded user updates and full snapshots against the current inbound tags before membership changes begin. Cold snapshots apply independent users with up to eight workers. Each worker preserves the order of changes for one user. A rejected account leaves other users eligible to run. The benchmarks use 3,000 and 10,000 synthetic users with three memberships apiece. The reconciliation package applies those targets to a running backend.

## Running VLESS membership integration

From this checkout, point `XRAY_BIN` at the Xray executable used on the target node. For the local workspace:

```sh
XRAY_BIN="$(realpath ../xray)" go test -count=1 -v ./test/integration
```

The test starts its own loopback Xray process and HTTP origin. It populates 5,000 accounts on one inbound, checks the backend's account count, and exchanges traffic using existing Marznude credentials. It checks the exact mutations for an unchanged snapshot, rotation, revocation and reactivation. It also discards one successful add acknowledgement and exercises explicit retry. Each probe uses a fresh connection. Elapsed times begin with decoded targets in memory.

A rejected inbound does not stop the user's remaining inbounds. The Python reference stops at the first rejection, but only because the exception leaves its loop. The incremental user stream continues with the next user after a rejected update. If an update names an unknown inbound tag, the node logs and drops that tag and applies the rest, so a rotated key or a removed inbound still takes effect. If every tag is unknown, the user loses all memberships. The Python reference rejects the whole update. `TestPanelMembership` sends a retired tag before a quota reset and verifies restored proxy access through both panel clients. Full snapshots retain their validation and error reporting.

The panel adapter schedules retries for uncertain operations and finishes accepted updates after cancellation. Before retrying an uncertain add, the reconciler removes the possibly installed account. If Xray answers that removal with "not found", the reconciler removes again at least a second later before it forgets the add. grpc-go (checked in v1.81.1) runs each call in its own goroutine and does not stop a handler at the deadline, and Xray's `AlterInbound` (read in 26.3.27) does not check it, so the timed-out add can still run after that first answer. This matters for Shadowsocks, whose validator permits duplicate adds for the same email. `TestShadowsocksLostAddReply` verifies one account after repair and zero after revocation against the real Xray process.

The checked-in descriptor set at `internal/gen/xraypb/xray.prototxt` captures the Xray v1.8.13 wire subset. Run `go generate ./internal/gen/xraypb` to regenerate the bindings with the protobuf module version in `go.mod`. Check reproducibility with `git diff --exit-code -- internal/gen/xraypb`. The Dockerfile pins the Xray runtime separately.

On the local Xray 26.11.9 fixture, the medians of three runs were 0.777 s for the Go cold load and 1.93 ms for unchanged replay. The inherited Python service measured 1.976 s and 19.33 ms for the same 5,000 users, tags and seeds. Both timers excluded inventory assertions, panel transport and proxy probes. These are local wall times. Node CPU, backend CPU, RSS and panel-to-proxy latency need separate comparisons before deployment. The Docker image, CI live tests and the install guide now pin Xray 26.6.27. The live Xray tests pass on 26.6.27; these timings have not been re-measured on it. As a proxy *client* (HTTP inbound to a VLESS WS+TLS outbound), 26.6.27 dropped 75 of 300 local requests with `failed to read response > io: read/write on closed pipe`, while a 26.11.9 client dropped none of 400 and a 26.6.27 server served all 100 requests from a 26.11.9 client. `TestComposeImage` and the standalone panel tests therefore run their proxy client from `XRAY_CLIENT_BIN` (26.11.9 in CI) and keep the image's Xray or `XRAY_BIN` as the server. The standalone tests give the node `XRAY_BIN` through a wrapper, because the pinned legacy fixture starts its client from `XRAY_EXECUTABLE_PATH` and the node inherits that environment.

With `XRAY_BIN` set, `go test -count=1 -v ./test/integration -run '^TestLargeLiveSnapshot$'` measures a cold snapshot of 10,000 users across three VLESS inbounds and checks the installed count on each inbound. The timing covers node-to-Xray reconciliation. Panel transport and subscription connections run in separate tests.

## Panel membership RPCs

The Go panel adapter registers the upstream `marznode.MarzService` wire contract. It serves backend discovery (`FetchBackends`), full user snapshots (`RepopulateUsers`), streamed updates (`SyncUsers`) and traffic deltas (`FetchUsersStats`). Discovery publishes the managed Xray inventory. The panel removes absent tags from its database.

Verification uses the unmodified Marzneshin clients from panel revision `d3b25e23` and disposable SQLite state. The default Go executable implements all eight RPCs, including config read/restart, backend status, streaming logs and destructive traffic accounting.

Run the panel membership fixture from this checkout. Check out the legacy node repository at `5e24fd0007dde9082b980d41a6a2ac1d8f84a81e` in `../marzgo-legacy`. The compatibility fixtures use its panel clients alongside the pinned Marzneshin checkout and its installed dependencies.

```sh
PANEL_FIXTURES_DIR="$(realpath ../marzgo-legacy/integration)" \
PANEL_ROOT="$(realpath ../marzneshin)" \
PANEL_PYTHON="$(realpath -s ../panel-db-env/bin/python)" \
XRAY_BIN="$(realpath ../xray)" \
go test -count=1 -v ./test/integration -run '^TestPanelMembership$'
```

To regenerate the panel bindings from the unchanged proto, install the plugin versions recorded at the top of the generated files and run `go generate ./internal/gen/panelpb`.

The integration test runs the panel’s plaintext grpcio and mutual-TLS grpclib monitors. The latter omits ALPN, so the Go server accepts authenticated HTTP/2 connections with either negotiated h2 or no advertised protocol. The tests reject untrusted or missing client certificates.

The Marzneshin fork verifies node certificates, by stored fingerprint or, with `NODE_TLS_CA_FILE`, by trusted certificate and host name. `TestPanelCertificateCheck` runs its client against the real program and generated certificates. It covers a node restart, a replaced and then accepted certificate, matching and wrong names, and an untrusted client certificate. It skips on the original panel, so CI runs it against the fork at `b6d5e01`. The four other panel tests also passed against that commit with both clients.

Both panel monitors lose user updates when their `SyncUsers` stream dies while the monitor still believes it is synced. Two cases were reproduced against the Go node with the monitors' code from Marzneshin `master` (grpcio 1.86, grpclib) and a TCP proxy that cuts the connection:

- grpcio sends HTTP/2 keepalive pings every eight seconds, even without calls. grpc-go's default enforcement policy (five-minute minimum, no pings without streams) answered with a `too_many_pings` GOAWAY after about 25 idle seconds. The node now permits pings every five seconds, with or without streams.
- grpclib's monitor reconnects silently when an outage ends between its ten-second checks. Writes to the old stream raise nothing and never arrive, and the stream opens on the node only with its next update. The node treats a `SyncUsers` stream that ended, followed by 20 seconds of usage polls without `RepopulateUsers`, as stale. It then closes panel connections and refuses them for 13 seconds, so the monitor's next two-second connect fails and it resyncs. `TestStalePanelStreamForcesResync` covers this state machine. Only a `RepopulateUsers` call outside a config save ends the stale state. The quarantine does not start while such a call is running, and one that fails starts a new 20-second period. A second `SyncUsers` stream does not, because it cannot repair what the first one lost.
- After a config save, both panel clients call `RestartBackend`, `FetchBackends` and `RepopulateUsers`, mark themselves synced and keep their `SyncUsers` stream, even a dead one. The monitor's resync has no `RestartBackend` call and opens a new stream. The node uses this difference and the panel's five-second save deadline to tell them apart. A new node process counts as stale until the first resync, because a save can come before it.
- Marzneshin fork builds from `8ce5831` on cancel their `SyncUsers` stream between `RestartBackend` and `FetchBackends`, and open a new one after the snapshot. The node treats a stream that ends on the save's own connection in that window as replaced, so the save does not cause a resync. A stream that was already lost before the save still does. `TestConfigSaveThatReopensStream` covers this.
- When a save is rejected or times out, grpclib's `restart_backend` sets `synced = False` but does not cancel `_streaming_task`, so the monitor's resync starts a second update task next to the old one. After a later connection drop, the old task takes the next user change, writes it to its dead stream and stops, and that change is lost. The node cannot detect this; the fix belongs in the panel, which should cancel `self._streaming_task` when `restart_backend` fails. The fork does so from `609c6fb` (v0.8.2) on: with a stub node that rejects a save, one update task stays alive there, and two at `609c6fb^` and on the original panel at `d3b25e23`.

The node orders user updates and snapshots by when it received them, not by when they got the reconciler's lock. A snapshot counts from the start of its `RepopulateUsers` call, before its body arrives, because the panel has read its database by then. Updates received during the upload win over the snapshot, including removed and added users. Updates that arrived before the upload never override it. Updates from connections older than the snapshot's are obsolete and canceled. The node numbers connections when it accepts them, and refuses snapshots and user streams that arrive on a connection older than the one that sent the newest snapshot. A snapshot that started before one that is already applied is rejected. The node cannot see when the panel read its database, so it cannot order an update that arrived between that read and the start of the call.

## Traffic accounting

`FetchUsersStats` reads Xray's per-user counters once with reset enabled and sums them by numeric user ID. Static accounts with nonnumeric identifiers, malformed rows and totals outside the panel's numeric range are skipped with a count-only diagnostic. Marzgo retains valid usage when another row is malformed.

Create the serving gRPC instance with `Server.GRPCServer`. It tracks when grpc-go finishes writing each stats response. One poll owns the batch at a time. Panel cancellation lets the bounded Xray read finish. After a locally detected failed response, the next poll receives the retained batch before the node reads newer counters. Retained batches live in memory. The protocol has no acknowledgement of a panel database commit, so a lost Xray reply after reset, a node crash or a failure after a successful local send can still lose accounting data.

The live panel fixture measures both directions of fresh VLESS traffic and compares those byte counts with the panel database. It invokes the upstream recording, quota-review and due daily-reset jobs directly for both transports. It checks a zero-delta second read, denial after quota exhaustion, continued access for a control account and successful reactivation with the original key. Scheduler timing and config-save recovery are separate tests.

## Xray config edits

The panel allows five seconds for the entire save, including the Xray restart, backend discovery, database update and subsequent complete user snapshot. A panel timeout can occur after Xray accepted the candidate. Inspect the active config and test a fresh client connection when diagnosing one.

The Go node parses the original source and derives both panel discovery and protocol-specific account profiles for each generation. It injects its private Unix-socket API and usage counters into the process configuration. With `INSECURE=true` it also injects a first routing rule that sends traffic for `SERVICE_PORT` to a reserved blackhole outbound, and rejects outbounds whose `addressPortStrategy` could change the port after routing. The Python node did neither. The panel reads back the saved source. A config save can change transport settings, add or retire tags, and change the protocol on an existing tag.

Each generation snapshots its TLS certificate and key material during preflight where applicable. The node polls watched certificate and key files every minute. When file metadata changes, it compares the file content with the active generation. A certificate-only reload uses the committed source and leaves the editable file on disk intact. It validates the candidate before replacing Xray, so a partially written pair leaves the working generation serving. A failed launch or user replay attempts to restore the last working runtime and its users.

A valid replacement must pass Xray's config test, start its management API and restore user access before the source file is replaced. If launch, replay or persistence fails after the old core stops, the backend attempts to restore the old config and users. Open proxy connections can drop on restart. Draining Xray counters before shutdown preserves the observed deltas. Traffic that arrives between the final read and process exit can still escape accounting.

The integration fixture runs the upstream config-save route handler, both panel transports and a disposable database. It checks source readback, panel health and fresh proxy access independently.

An empty restart reloads the current file from disk. A nonempty panel edit checks for an intervening external edit before replacing the file. If an externally written config is invalid, the editor's bytes stay on disk and the last working generation stays active. Uncertain or deferred user changes hold a config save until they settle. An empty restart, or a save whose config equals the active one apart from formatting and comments, skips that check, because a frozen Xray can never settle them and the new process has no dynamic accounts. A definite credential rejection allows the save to proceed. After a child crash, an unreadable or invalid disk configuration triggers replay against the last working in-memory generation.

Config reads show the source currently on disk. After an external edit, fetch the file again before saving a correction from the panel. Xray resolves relative certificate and log paths from the node process’s working directory. Go’s `DEBUG` setting controls logging verbosity.

With `XRAY_BIN` set, `go test -race -count=1 -v ./test/integration -run '^TestStandaloneInventoryAndRecovery$'` exercises changes to live tags, ports and VLESS flow. The fixture forces a candidate replay failure, verifies proxy access on the restored generation, then commits a replacement. It inspects the Vision flow installed inside Xray, disconnects the only panel client and kills the child. Fresh connections on both retained memberships must succeed after automatic recovery.

A rejected save can cause the unchanged panel to label the node unhealthy even while the old config is serving traffic. The TLS monitor periodically resyncs. The plaintext monitor waits for a channel-state change. A successful corrected save triggers discovery and synchronization through the existing connection.

With the panel and Xray fixture variables set as above, repeat this gate with `go test -count=1 -v ./test/integration -run '^TestPanelConfigEdit$'`. It creates 3,000 SQLite users on three inbounds. An invalid outbound tests preflight rejection. An occupied metrics address passes preflight but fails at startup, exercising rollback. The fixture checks all three membership counts, the final snapshot user's traffic, drained traffic totals and recovery of the panel's healthy status after a corrected edit.


## Standalone Go deployment

The standard gRPC health service reports Xray availability, including while automatic recovery is disabled. TLS requires the trusted panel certificate. Startup loads or generates the server keypair. Compose enables automatic recovery when Xray exits, with user replay from memory. A full node restart requires the panel to restore its users. [Install a new node](README.md#install-a-new-node)

Test the recorded discovery vectors with `go test -count=1 ./internal/service/discovery`. Run `TestStandaloneNode` from `./test/integration` with the panel and Xray fixture variables above to exercise the real executable.

### Live subscriptions

Discovery normalizes TCP/raw to `tcp`. An omitted WS host or path is JSON null, an explicit empty string stays empty, and ordinary TLS reports `tls: "tls"` with `sni: []`. Configured WS hosts become whole hostnames in the panel’s random-choice logic. REALITY exposes its public key, SNI and first short ID. Client registration uses the matching flow. [Xray configuration](README.md#xray-configuration-and-subscriptions)

Run `go test -race -count=1 -v ./test/integration -run '^TestStandaloneTransports$'` with the panel and Xray fixture variables above. Both unmodified panel monitors discover VLESS TCP+TLS, WS, WS+TLS, VMess, Trojan, Shadowsocks and VLESS REALITY/Vision. The fixture checks the saved service and host associations and uses subscriptions from the panel to request a unique path from a local HTTP origin. The REALITY target, TLS certificates and proxy clients run locally. Correct credentials must work, and an unregistered user or mismatched TLS server name must fail.

## Panel backend logs

`StreamBackendLogs` records stdout and stderr from each managed Xray generation. A buffered request gets the most recent 100 records in capture order, then receives live output. A live-only request starts at subscription. Backend replacement preserves the tail and existing subscriptions. Full node restart clears both. Logs that Xray writes directly to a configured file stay in that file.

The Go node retains at most 100 pending live records per viewer. If a viewer falls behind, it misses new records until its queue has room. Lines longer than 65,536 bytes before the newline are discarded so a single line cannot consume unbounded memory. An unknown backend returns `NOT_FOUND`.

With the fixture variables above, run `go test -count=1 -v ./test/integration -run '^TestStandaloneNode$'`. Both panel clients read a retained startup banner and authenticated access log, receive matching live output, close a viewer, follow a backend restart, and verify fresh proxy access. The same fixture checks recovery after restarting the entire Go node.
