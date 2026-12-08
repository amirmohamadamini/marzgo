# Changelog

Marzgo follows [Semantic Versioning](https://semver.org/). Before 1.0.0, a minor release (0.x.0) may change operator-facing behavior; patch releases (0.x.y) only fix bugs. Wire compatibility with the unchanged Marzneshin panel is kept in every release.

To cut a release, add its section below, merge it to `marzgo`, then push a `vX.Y.Z` tag on that commit. CI tests the tag, publishes the `X.Y.Z` and `X.Y` Docker images, and creates the GitHub release with Linux binaries and the notes from this file.

## [Unreleased]

### Changed

- Source layout reorganized into layers (`internal/domain`, `service`, `transport`, `adapter`, `gen`, `app`) with live tests under `test/integration`. No behavior or wire changes; build with `go build ./cmd/marzgo` as before. See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).

### Fixed

- User changes made after the panel reconnects, such as re-enabling a user after a usage reset, reach Xray again. The node accepts the plaintext panel's keepalive pings instead of disconnecting it, and forces a mutual-TLS panel that reconnected without resyncing to send a full user snapshot. See [OPERATIONS.md](OPERATIONS.md#panel-reconnects).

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

[0.1.0]: https://github.com/amirmohamadamini/marzgo/releases/tag/v0.1.0
