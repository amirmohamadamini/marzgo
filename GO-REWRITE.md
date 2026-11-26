# Marzgo rewrite plan

Marzgo starts from Marznude commit `27d2952`. The production target is a node that the existing Marzneshin panel can manage with the same configuration, credentials, subscriptions, and inbound tags. Keep the inherited Python implementation executable as the reference during the port. Xray and Hysteria2 remain external backend processes. Sing-box is outside the scope of this fork.

| Stage | Deliverable | Evidence needed to advance |
| --- | --- | --- |
| 1. Snapshot processing | Port one independently testable part of the full-snapshot path. | Compare accepted inputs, rejected inputs, and resulting state with the Python implementation. Benchmark in isolation before drawing conclusions about the whole node. |
| 2. Xray reconciliation | Apply full snapshots and streamed user changes to a real Xray process. Preserve account identifiers, credential derivation, inbound order where observable, and confirmed versus uncertain membership. | Cold-load 5,000 users, replay unchanged, rotate a key, remove a quota-limited account, then re-enable it. Verify actual connections, bounded retries and recovery after a lost backend reply. |
| 3. Panel protocol | Generate Go bindings from the inherited service.proto and implement its eight RPCs. Preserve field numbers, optional-field presence, stream directions and status codes. | Exercise both existing panel transports, TLS client authentication, discovery, logs, backend status, traffic counter collection, and reconnect-triggered full sync using an unchanged panel. |
| 4. Lifecycle and config | Supervise Xray startup/exit, config validation, rollback, user restoration and shutdown. Add and verify the optional Hysteria2 backend before declaring full fork parity. | Restart immediately with no operator sleep. Test valid and rejected configs, forced backend failure and cancellation during replay. Observe panel deadline, actual proxy readiness, user access and accounting independently. |
| 5. Whole-node performance and canary | Build a separately identifiable Go image after parity, then compare it with the pinned Python fork. | Use the same CPU allocation, panel, Xray binary, configs, user workload and host. Record repeated measurements for both node and backend CPU, peak RSS, requests to Xray, wall time to first and last usable account, and traffic deltas. Run one canary with a tested rollback before changing deployment defaults. |

## Compatibility traps

- Preserve the panel's reconnect behavior. With the TLS monitor a fast restart can be invisible to the panel. Time until a complete user snapshot arrives matters as much as startup time.
- Return a complete backend inventory. A missing inbound tag can cause the panel to delete hosts and service associations. Use a disposable panel database for integration runs.
- Include a config-save case whose replay exceeds the panel's five-second deadline. Capture whether the panel reported success, which config is active afterward and whether users can connect. Moving work past an acknowledgement requires its own correctness and recovery tests.
- Verify reset-on-read traffic counters and concurrent polls against the reference. A faster response that loses usage or bills it twice fails parity.
- Benchmarks of pure Go functions measure only that part of the path. An end-to-end speedup requires a comparison that includes protobuf decoding, transport, backend work and synchronization.

## Existing evidence and repeatable comparisons

The panel and node proto files matched byte for byte at the start of this fork. The Python reference suite passed 51 tests. Keep exercising that reference while Go grows. Compare the same fixture on both implementations, including invalid snapshots that must leave prior state intact.

The local integration workspace beside this checkout has three useful starting points:

- `../diagnose-large-save.py` exercises 3,000 users on three inbounds. Earlier Python runs missed the five-second panel deadline. The harness observed the last user accessible at 5.63 seconds over plaintext and 5.31 seconds over TLS. Adapt its Python-specific launcher and turn its reported timeout into a failing assertion for the Go candidate. Time restart, discovery, panel snapshot creation and backend replay separately.
- `../panel_vless.py` and `../panel_reconnect.py` exercise the panel clients and local node. Run them for plaintext and mutual TLS, with a real proxy connection after recovery.
- `../check-panel-db.py` verifies database-side discovery effects. Use it to catch missing tags and changed host or service associations before any canary.

These harnesses live outside the fork. Reproduce the fixtures in the fork or document their exact revisions before using them as release gates.

For protocol parity, include the standard gRPC Health service, client-stream half-close, unknown-backend status, destructive stats reads across cancellation, and duplicate or unknown inbound tags. For credential parity, pin vectors for both XXH128 and PLAIN generation. A UUID built from the XXH128 digest must preserve its bytes, including the version and variant bits that UUID constructors sometimes overwrite.

Exercise supported Xray account types (VLESS, VMess, Trojan and Shadowsocks), and verify Hysteria2 authentication and accounting when enabled. Record the serialized snapshot size alongside user count to catch gRPC receive-limit regressions. Include a mutual-TLS test with a missing or untrusted client certificate and a migration test with the actual Compose environment and mounted files.

## Running the first milestone

Run the following from the repository root with Go 1.21 or newer:

```sh
go test ./...
go test -bench=BenchmarkPlanCold -benchmem ./internal/snapshot
```

`internal/snapshot.PlanCold` takes decoded users and the current inbound tag inventory. It prepares desired memberships when both stored users and prior targets are empty. The benchmarks use 3,000 and 10,000 synthetic users with three memberships apiece. Stage 2 will need to reconcile those targets with a running backend.
