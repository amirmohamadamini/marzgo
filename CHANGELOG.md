# Changelog

Marzgo follows [Semantic Versioning](https://semver.org/). Before 1.0.0, a minor release (0.x.0) may change operator-facing behavior; patch releases (0.x.y) only fix bugs. Wire compatibility with the unchanged Marzneshin panel is kept in every release.

To cut a release, add its section below, merge it to `marzgo`, then push a `vX.Y.Z` tag on that commit. CI tests the tag, publishes the `X.Y.Z` and `X.Y` Docker images, and creates the GitHub release with Linux binaries and the notes from this file.

## [Unreleased]

This release fixes recovery problems found in an audit of the node.

- Migration: a dropped SSH session no longer leaves both nodes stopped. The script finishes the switch, or restores the Python node if Marzgo does not start. `--rollback` also finishes after a dropped session.
- Logs the last 20 lines of Xray's output when Xray exits at startup, without lines from the process before it, and one warning when a running Xray stops. [INSTALL.md](INSTALL.md#show-why-xray-rejects-a-config) shows how to see why a config test fails.
- Keeps serving a panel that resynced after a silent network drop. The late end of its old connection no longer triggers the 13-second refusal.
- Limits each membership retry pass to five seconds, so an Xray that stops answering no longer blocks panel updates for hours. Pressing **Save** on an unchanged config now restarts such an Xray. Saves with edits still wait for pending user changes. See [OPERATIONS.md](OPERATIONS.md#xray-runs-but-does-not-answer).
- Restores users with eight parallel workers after a failed recovery too, instead of one at a time.
- Limits restoring users after an Xray restart to 30 seconds, so a new Xray that freezes too cannot block the node for many minutes. Users that were not reached are retried.
- Adds a user to every inbound that accepts it. One rejecting inbound no longer blocks the ones after it.
- Prints a stack trace if the node in the Docker image crashes.
- Updates `golang.org/x/net` to v0.65.0 and pins the GitHub Actions used in CI to commits.
- Builds the published images and release binaries without the CI cache that the test jobs share.
- The manual migration steps in INSTALL.md keep the retry count of an `on-failure` restart policy.
- Security: with `INSECURE=true`, proxy users can no longer reach the plaintext panel port through Xray. This blocks that port number on every host for proxy users. See [OPERATIONS.md](OPERATIONS.md#compose-settings).
- Security: the Xray install step in INSTALL.md downloads into a private directory and stops if a download or the checksum fails. It no longer trusts files that another local user could place in `/tmp`. The Docker install step in docs/installation.md does the same with its script.
- Security: the migration script and the manual guides pause the old container while its data is copied, so a compromised container can no longer make root copy other host files. Proxy traffic freezes for that moment. The guides also refuse a server certificate or key that is not a regular file.
- Security: a user update that names an unknown inbound tag no longer loses its other changes. The node logs and ignores that tag, so a rotated key or a removed inbound takes effect at once.
- Security: lost or late panel messages can no longer keep or restore a revoked user. A second panel stream does not hide lost updates, waiting updates of an old connection are canceled when the panel resyncs, and a slow user snapshot does not undo changes that arrived during its upload.
- Security: after a timed-out Xray call to add a user, Marzgo removes that user twice, with a delay, because Xray can still run the late call. Restoring such a user takes a few seconds longer.
- Security: the panel port closes connections that do not finish the handshake within 10 seconds, and accepts at most 64 open connections from one IP address. See [OPERATIONS.md](OPERATIONS.md#compose-settings).

## [0.1.2] - 2026-12-08

This patch rebuilds Marzgo with Go 1.26.12 to pick up the Go security fixes released on 2026-12-08. Marzgo's own code is unchanged.

- Builds the Docker image and release binaries with Go 1.26.12. Earlier releases could be built with an older 1.26 patch release. The Go fixes are mostly in `net/http`, proxies and multipart forms, which Marzgo barely uses since the panel connects over gRPC; the `encoding/json` fix covers JSON that Marzgo reads from the panel and Xray.
- Pins the exact Go patch release in `go.mod` (`toolchain`) and the Dockerfile builder image, so CI, release binaries and Docker builds all use the same compiler.

## [0.1.1] - 2026-12-08

This patch fixes user synchronization after a panel reconnect and reorganizes the source tree.

- Keeps user changes flowing after the panel reconnects: accepts the plaintext panel's keepalive pings and forces a mutual-TLS panel that reconnected without resyncing to send a full user snapshot. See [OPERATIONS.md](OPERATIONS.md#panel-reconnects).
- Source is organized in layers (`internal/domain`, `service`, `transport`, `adapter`, `gen`, `app`) with live tests under `test/integration`; see [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

## [0.1.0] - 2026-12-08

First official release of Marzgo, a Go port of the Marznode node that runs one managed Xray process for an unchanged Marzneshin panel.

### Highlights

- Drop-in node for the Marzneshin panel: discovery, user sync, traffic stats, config edits and backend log streaming, over both plaintext grpcio and mutual-TLS grpclib.
- Manages tagged VLESS (including Reality and WebSocket over TLS), VMess, Trojan and classic Shadowsocks inbounds with credentials compatible with the Python node (PLAIN and XXH128).
- Validates a full user snapshot before changing membership, and keeps the sync stream usable after a rejected update.
- Reports traffic deltas without losing or double-counting usage across overlapping polls, cancellation and Xray restarts.
- Applies panel config saves with preflight, bounded user replay and rollback inside the panel's five-second deadline.
- Recovers from Xray crashes and node restarts, and reloads changed TLS material without dropping connections when files are unchanged.
- Keeps the Xray management API on a private Unix socket, separate from the panel listener.

### Distribution

- Docker image `amiramini/marzgo:0.1.0` (also `0.1` and `latest`) for `linux/amd64` and `linux/arm64`, bundling Xray 26.6.27 and running as UID 10001.
- Static `marzgo` binaries for Linux amd64 and arm64 with SHA-256 checksums on the GitHub release.
- `marzgo -version` prints the release, and the startup log reports it.
- Install, migration and rollback guides in [INSTALL.md](INSTALL.md), [README.md](README.md) and [OPERATIONS.md](OPERATIONS.md).

[0.1.2]: https://github.com/amirmohamadamini/marzgo/releases/tag/v0.1.2
[0.1.1]: https://github.com/amirmohamadamini/marzgo/releases/tag/v0.1.1
[0.1.0]: https://github.com/amirmohamadamini/marzgo/releases/tag/v0.1.0
