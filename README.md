# Marzgo

Marzgo is a Go node for the existing Marzneshin panel. It manages Xray and speaks the panel's existing gRPC protocol. The default Docker image and Compose service run Go. The Python reference from Marznude remains available as a rollback image. [Verification and benchmark details](GO-REWRITE.md)

## Run the node

Place your Xray configuration at `/var/lib/marznode/xray_config.json` and the panel's trusted client certificate at `/var/lib/marznode/client.pem`. On a new node, startup generates the server identity in the same directory as `server.cert` and `server.key`. To use a different host directory, set `MARZGO_DATA_DIR` to its absolute path. Compose mounts it at `/var/lib/marznode` inside both images. The Xray executable and its geo assets ship in the image.

**For an existing installation, preserve the current identity and inventory before recreating the container.** Back up the configuration, the server keypair, trusted panel certificate, and panel host/service associations. Some earlier Python containers kept their server identity under `/app`. Inspect the current mounts and copy that container's actual keypair into the mounted directory when needed. Preserve custom certificate mounts and paths in your Compose overrides. Keep the same Compose project, service address, port, credential algorithm and panel entry.

```sh
docker compose build
docker compose run --rm --no-deps marznode -check
docker compose up -d --no-build
docker compose logs --tail=50 marznode
```

Preflight validates discovery, management TLS and the Xray process configuration without binding ports or persisting generated keys. The service uses host networking, mutual TLS, port 53042 and XXH128 credentials by default. An existing plaintext grpcio deployment can set `INSECURE=true`. Keep its existing network access controls. Supply environment values through the shell, Compose's `.env`, or an override with an additional `env_file`. Set `AUTH_GENERATION_ALGORITHM=plain` for a panel that uses PLAIN. `SERVICE_ADDRESS`, `SERVICE_PORT`, `SSL_KEY_FILE`, `SSL_CERT_FILE` and `SSL_CLIENT_CERT_FILE` configure the control connection. A configured Xray management address must use a loopback IP and agree with `XRAY_API_ADDRESS` if supplied.

If an earlier Go canary or a different project still owns the ports, stop that container before starting this service. Active proxy connections end during replacement. Wait for the existing panel entry to become healthy, compare its discovered tags and service/host associations with the backup, and verify a fresh connection using an existing subscription.

## Python rollback

Both Compose files define the same service, `marznode`. Run the rollback from the same project and data directory, with the same environment and custom mounts. Include any local override files explicitly when using `-f`. To restore an earlier source configuration, use the corresponding backup.

```sh
docker compose -f compose.python.yml build
docker compose -f compose.python.yml up -d --no-build --force-recreate
```

To return to Go, run `docker compose up -d --build --force-recreate`. For direct execution, build `go build ./cmd/marzgo` or install the Python reference with Python 3.12+ and `pip install .`, then run `python marznode.py`. Both read configuration from environment variables and a local `.env`. The example environment file lists the direct-runtime settings.

## Xray configuration and subscriptions

The node manages tagged VLESS, VMess, Trojan and classic Shadowsocks inbounds. PLAIN and XXH128 produce the same UUIDs and passwords as the Python node. Dynamic Shadowsocks accounts use ChaCha20-IETF-Poly1305. Preflight rejects Shadowsocks 2022, VLESS encryption modes requiring a different subscription, and static Shadowsocks email addresses with the panel’s `<decimal user ID>.` prefix. Utility inbounds and routing settings stay in the running Xray configuration. Xray validates the source against the bundled core version. Never reuse a panel-managed account's email or credentials for a static user on the same inbound.

The panel receives subscription settings for TCP/raw, WebSocket, gRPC, HTTP upgrade, split HTTP/XHTTP and the other transport aliases recognized by the reference resolver. Transport availability also depends on the pinned Xray binary and the subscription client. For REALITY, discovery derives the public key from the private key and publishes server names and the first short ID. VLESS over TCP/raw REALITY uses `XRAY_VLESS_REALITY_FLOW`, which defaults to `xtls-rprx-vision`. For ordinary TLS, set an appropriate subscription host address or SNI. The panel's clients must trust the proxy certificate. A WS+TLS server must negotiate HTTP/1.1 for the WebSocket upgrade when the client also offers h2.

The panel config editor reads the original source, including inline credentials. Discovery sends only subscription metadata. Mount proxy certificate files inside the container and restart Xray from the panel after renewing them. Keep the source file inside a writable mounted directory for atomic replacement.

A panel config edit preflights the candidate, starts Xray, replays retained user memberships and publishes the new inventory following a successful save. A failed replacement attempts to restore the previous process and memberships. Removing a tag can cause Marzneshin to delete its host and service associations. Back up the panel database before intentionally retiring tags. The existing panel gives a config save five seconds, including rediscovery and its next snapshot. Check actual proxy access after a timeout.

## Recovery, traffic and logs

Compose enables automatic Xray restart after two seconds. A running node restores its users after a child restart. After a full node restart, user restoration needs the panel's next complete snapshot. The mutual-TLS listener stays closed for at least 13 seconds at startup so the existing grpclib monitor can detect a fast restart. The plaintext grpcio monitor uses connection-state changes and can reconnect sooner.

Traffic reads reset Xray's counters. The Go node serializes reads and retains a batch for retry after a locally detected failure to send the response. A process crash or loss after the local send can still lose usage because the panel protocol has no database acknowledgement. Backend replacement drains available counters, with a short gap between the final read and process exit.

The panel log viewer can replay up to 100 recent Xray stdout/stderr records and follow new output across child replacement. A slow viewer can miss new records. A full node restart clears the history. Xray sends access and error logs configured for file output directly to those files.

## Moving from other backends

Both runtimes stop before serving the panel if `HYSTERIA_ENABLED=true`, `SING_BOX_ENABLED=true` or `XRAY_ENABLED=false`. Move services on the old backends to working Xray inbounds, update subscription hosts and credentials as needed, and verify a fresh connection before switching. Marzneshin removes missing inbound tags during discovery.
