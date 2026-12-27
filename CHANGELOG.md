# Changelog

Marzgo follows [Semantic Versioning](https://semver.org/). Before 1.0.0, a minor release (0.x.0) may change operator-facing behavior; patch releases (0.x.y) only fix bugs. Wire compatibility with the unchanged Marzneshin panel is kept in every release.

To cut a release, add its section below, merge it to `marzgo`, then push a `vX.Y.Z` tag on that commit. CI tests the tag, publishes the `X.Y.Z` and `X.Y` Docker images, and creates the GitHub release with Linux binaries and the notes from this file.

## [Unreleased]

Existing nodes need no new settings, no new certificate and no action in the panel.

### Added

- `SSL_CERT_HOSTS` puts DNS names and IP addresses into a newly generated node certificate. A panel with `NODE_TLS_CA_FILE` needs them. An existing certificate is never replaced. If it lacks a name, the node logs how to replace it. See [OPERATIONS.md](OPERATIONS.md#certificate-with-a-host-name).

### Fixes

- If the node's user may not read a management TLS file, the error names the file, the UID and the `chown` command that fixes it. This happens after `marzneshin node-tls`, which can save `client.pem` for root only.

### Documentation

- Explains how the Marzneshin fork checks node certificates, how to move a node to a certificate with a host name, and how to use `marzneshin node-tls` with Marzgo. See [OPERATIONS.md](OPERATIONS.md#node-certificate).
- The advice to restart the panel after a failed config save applies to the original Marzneshin panel. The fork fixed this bug in v0.8.2.

## [0.1.4] - 2026-12-27

This release fixes problems found in an independent audit of 0.1.3. The most important one could leave a disabled user with access. Update every node. Nodes that use TLS are affected too.

Before you update a node that runs with `INSECURE=true`, check its Xray config for `addressPortStrategy`. See the first item below.

### Changed behavior

- With `INSECURE=true`, the node rejects a config with an outbound whose `streamSettings.sockopt.addressPortStrategy` is `SrvPortOnly`, `SrvPortAndAddress`, `TxtPortOnly` or `TxtPortAndAddress`. A node with such a config does not start after the update. Remove the setting, or use `SrvAddressOnly` or `TxtAddressOnly`. Nodes that use TLS accept all values as before. See [OPERATIONS.md](OPERATIONS.md#compose-settings).
- The limit of 64 open connections to the panel port now counts all addresses of an IPv6 /64 network together. IPv4 addresses are still counted one by one.
- If you save the Xray config shortly after a network outage or a node restart, the node can show unhealthy once for about half a minute while the panel resends all users. See [OPERATIONS.md](OPERATIONS.md#panel-reconnects).
- A node accepts user changes only from the newest panel connection that sent a full user list. Do not connect two panels to one node: the one that connected first is now refused.

### Security

- A user who was disabled after a short network outage could keep access if the Xray config was saved before the panel resent all users. The node now makes the panel resend them.
- User data that arrives late from a lost panel connection can no longer restore a disabled user or stop newer user changes.
- With `INSECURE=true`, an outbound setting could weaken the protection of the panel port against proxy users. The node now rejects such a config.

### Fixes

- A slow transfer of the full user list is no longer interrupted after an outage, which could repeat without end.
- Migration: pressing Ctrl+\ while the data is copied no longer leaves the old container paused.

### Documentation

- If the panel's host also runs a node, a firewall that allows only the panel's IP does not protect a remote node with `INSECURE=true`. Use TLS for remote nodes, and let the panel reach the node on its own host at `127.0.0.1`. See [OPERATIONS.md](OPERATIONS.md#panel-host-also-runs-a-node).

### Known issue

- With the original Marzneshin panel and the `grpclib` backend, a rejected or timed-out config save can cause a later user change to be lost after a connection drop. A user disabled at that moment keeps access until the panel resends all users. This is a panel bug that also affects earlier Marzgo versions. Restart the panel after such a save. See [OPERATIONS.md](OPERATIONS.md#panel-reconnects).

## [0.1.3] - 2026-12-26

This release fixes security and recovery problems found in two audits of the node. Unlike a usual patch release, some fixes change how a node behaves, so read the next section before you update. Update every node, first those that run with `INSECURE=true`.

### Changed behavior

- With `INSECURE=true`, proxy users can no longer connect to the `SERVICE_PORT` number on any host. The outbound tag `marzgo-panel-port-blocked` is reserved in this mode. The node rejects a config that uses it, or that has a balancer whose `selector` is a prefix of it, such as `""`. See [OPERATIONS.md](OPERATIONS.md#compose-settings).
- The panel port accepts at most 64 open connections from one IP address, and closes connections that do not finish the handshake within 10 seconds. A panel normally uses one connection. See [OPERATIONS.md](OPERATIONS.md#compose-settings).
- A user update that names an unknown inbound tag is applied without that tag, instead of being rejected as a whole. If it names only unknown tags, the user loses access to every inbound.
- After a timed-out Xray call to add a user, restoring that user takes a few seconds longer.
- Migration pauses the old container while its data is copied, which freezes proxy traffic for that moment. It stops if the data contains device files or other special files.

### Security

- Proxy users can no longer reach the plaintext panel port of a node with `INSECURE=true` through Xray, which gave them full control of the node.
- The Xray install step in INSTALL.md downloads into a private directory and stops if a download or the checksum fails. It no longer trusts files that another local user could place in `/tmp`. The Docker install step in docs/installation.md does the same with its script.
- During migration, a compromised old container can no longer make root copy other host files, or pass on a device file that gives access to the host's disk. This covers the script and the manual guides. The guides also refuse a server certificate or key that is not a regular file.
- The systemd unit in INSTALL.md sets `PrivateDevices=true`. On an existing node without Docker, add that line below `PrivateTmp=true` in `/etc/systemd/system/marzgo.service`, then run `systemctl daemon-reload && systemctl restart marzgo`.
- A rotated key or a removed inbound takes effect at once, even if the same update names an unknown inbound tag.
- Fixes several ways in which lost or late panel messages could keep or restore a revoked user. A second panel stream does not hide lost updates, waiting updates of an old connection are canceled when the panel resyncs, and a slow user snapshot does not undo changes that arrived during its upload.
- After a timed-out Xray call to add a user, Marzgo removes that user twice, with a delay, because Xray can still run the late call.
- One address can no longer hold an unlimited number of connections to the panel port before login.

### Fixes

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

[0.1.4]: https://github.com/amirmohamadamini/marzgo/releases/tag/v0.1.4
[0.1.3]: https://github.com/amirmohamadamini/marzgo/releases/tag/v0.1.3
[0.1.2]: https://github.com/amirmohamadamini/marzgo/releases/tag/v0.1.2
[0.1.1]: https://github.com/amirmohamadamini/marzgo/releases/tag/v0.1.1
[0.1.0]: https://github.com/amirmohamadamini/marzgo/releases/tag/v0.1.0
