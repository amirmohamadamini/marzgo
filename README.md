# Marzgo

Marzgo is a Go port in development, based on [Marznude](https://github.com/amirmohamadamini/marznude) at `27d2952`.
Both implementations manage Xray only. Use `compose.go.yml` for the opt-in Go canary. The default `compose.yml` runs the Python reference.

## Run one Go canary

**Check every inbound before choosing a node.** The Go canary accepts JSON with uniquely tagged VLESS inbounds, a single numeric port per inbound, `decryption: "none"` and empty or omitted static account lists. An unsupported inbound fails the whole preflight. The existing Marzneshin panel may delete hosts and service associations when a node reports a partial inventory.

| Xray proxy transport | Accepted inbound settings |
| --- | --- |
| TCP/raw | Omit `streamSettings.network` or use `tcp` or `raw`. The matching transport settings may omit the header or set its type to `none`. |
| WebSocket | Use `network: "ws"`. The optional `wsSettings.path` accepts a plain absolute path such as `/vpn/ws` or an empty string. Omit `host` or set it to `""`. Custom hosts, headers, early data, escaped paths and query strings are outside the profile. |
| Security on either transport | Omit `security` or use `none` for plaintext. For ordinary server TLS, set `security: "tls"` and supply `tlsSettings.certificates`. Each entry takes an absolute `certificateFile` and `keyFile` pair or inline `certificate` and `key` arrays of PEM lines. Both transports accept an optional `tlsSettings.serverName`. |
| WebSocket over TLS | Also set `tlsSettings.alpn` to exactly `["http/1.1"]`. The panel's default Xray subscription offers HTTP/2 first, and the WebSocket upgrade requires HTTP/1.1. For TCP/raw TLS, omit `alpn`. |

The panel's subscription host supplies the public address. For TLS, clients must trust the proxy certificate and its name must match the address or the SNI configured on that host. Python discovery leaves SNI empty for ordinary TLS, including when the Xray source contains `serverName`. For WS the panel uses the discovered path unless the subscription host overrides it. REALITY, Vision flow, fallbacks, client-certificate authentication on proxy inbounds and other proxy protocols remain outside this canary. The Go **management** connection to Marzneshin uses a separate mutual-TLS setup by default.

From the Marzgo checkout on the node host:

1. Record the existing container ID, management address/port, authentication algorithm, inbound tags, and volume mounts. Back up the config, node TLS keypair and trusted panel certificate. Keep the old container available for rollback. Discovery can remove hosts and service associations from the panel database if a previously published tag disappears.
2. Prepare a **separate copy** of the working data directory. The Go Compose file expects `xray_config.json`, `server.key`, `server.cert` and `client.pem` there. Copy the actual server keypair from the old container if it lives under `/app`. Include any assets referenced by the configuration and reproduce any extra mounts. Set `MARZGO_DATA_DIR` to the absolute host path. Match the old `SERVICE_ADDRESS`, `SERVICE_PORT` and `AUTH_GENERATION_ALGORITHM` if they differ from the defaults. For an existing plaintext grpcio connection, explicitly set `INSECURE=true` and retain its network access controls. An explicit Xray API listener in the source must use loopback. If you set `XRAY_API_ADDRESS` as well, both addresses must match.

   For proxy TLS file pairs, use paths visible **inside the Go container**. For example, put `proxy/fullchain.pem` and `proxy/key.pem` under `MARZGO_DATA_DIR` and reference `/var/lib/marznode/proxy/fullchain.pem` and `/var/lib/marznode/proxy/key.pem` in Xray. If your certificate manager uses symlinks, the resolved files must also be readable inside the container. File references keep the key bytes out of the source returned by the panel's config editor. Inline PEM is part of that source. After renewing files at the same paths, restart the Xray backend from the panel to load the new pair.

3. Build and check the candidate while Python is still serving. These commands use a separate Compose project. Preflight checks the inventory, keypairs and Xray configuration without binding the service or proxy ports. The fresh subscription connection in step 5 verifies the public address, certificate trust and routing.

   ```sh
   export MARZGO_DATA_DIR=/var/lib/marzgo-canary
   docker compose -p marzgo-canary -f compose.go.yml build &&
   docker compose -p marzgo-canary -f compose.go.yml run --rm --no-deps marzgo -check
   ```

4. After preflight succeeds, stop the old container, then start the canary on the same endpoint. Replace `OLD_CONTAINER_ID` with the ID recorded in step 1.

   ```sh
   docker stop OLD_CONTAINER_ID &&
   docker compose -p marzgo-canary -f compose.go.yml up -d --no-build
   docker compose -p marzgo-canary -f compose.go.yml logs --tail=50 marzgo
   ```

5. Wait for the existing panel entry to turn healthy. Compare its backend and tags with step 1, then make a fresh connection using an existing subscription. In TLS mode allow for the node's 13-second startup window, the next panel poll and user replay. The cutover interrupts active connections.

To roll back, stop the canary before starting the original container. The two processes use the same ports. Edits made to the canary's copied config stay in that copy.

```sh
docker compose -p marzgo-canary -f compose.go.yml stop marzgo &&
docker start OLD_CONTAINER_ID
```

See the [Go rewrite plan](GO-REWRITE.md) for supported panel operations, known limits and integration checks.

### Viewing Xray logs

Open the Xray backend log viewer in the existing panel. With buffering enabled the Go node replays up to 100 recent records and follows new output. With buffering disabled the viewer starts with new output. It follows Xray across a panel-triggered backend restart. Restarting Marzgo clears the history and closes the stream.

The viewer reads the managed Xray process's standard output and standard error. Xray writes any access or error logs configured with file paths to those files. Marzgo's own service diagnostics appear in the container logs.

## Migrating a Hysteria2 or sing-box node

Before switching either Compose deployment, move services on the old backends to working Xray inbounds, update subscription hosts and credentials as needed, and test a fresh client connection. Marzneshin removes missing inbound tags and their host and service associations during discovery. Keep the old deployment and a backup until the migrated services have been verified. Both runtimes stop before serving the panel if they receive `HYSTERIA_ENABLED=true`, `SING_BOX_ENABLED=true` or `XRAY_ENABLED=false`. Check the old inventory even when these flags are absent.

## Running the Python reference

Use Python 3.12 or newer.

Create a virtual environment
```sh
python -m venv .venv/
source .venv/bin/activate
```

Install the requirements

```sh
pip install -r requirements.txt
```

Set the Xray executable, assets and config paths in the environment file.

```sh
cp .env.example .env
```


Set your certificate for the node by saving the certificate in a file and providing address of the certificate
file using `SSL_CLIENT_CERT_FILE`. And then execute and start the node:

```sh
python marznode.py
```

## Restart and user recovery

With the supplied Compose setup, put the panel's client certificate and Xray configuration in `/var/lib/marznode/client.pem` and `/var/lib/marznode/xray_config.json` on the host. Run `docker compose up -d --build` from this checkout to run the fork. To supply extra environment variables, add an `env_file` entry for your local settings in a Compose override. Entries under `environment` take precedence. Mount runtime configurations and certificates under `/var/lib/marznode`.

The Compose setup enables automatic Xray restarts after a two-second delay. If only Xray exits, the running node can restore its managed accounts from memory. For a direct Python deployment, set `XRAY_RESTART_ON_FAILURE=true` and `XRAY_RESTART_ON_FAILURE_INTERVAL=2` to enable the same behavior.

On a full node restart, the panel restores its managed accounts from its database with `RepopulateUsers`. The node keeps those accounts in memory. A panel that is offline at startup can restore accounts when it reconnects.

In TLS mode the node keeps its control port closed for at least 13 seconds from process initialization. This gives Marzneshin's grpclib monitor, which checks the connection every 10 seconds, time to notice a fast restart and send a fresh snapshot. Backend initialization counts toward the 13 seconds. The next panel poll and the time to apply the snapshot also count toward the total recovery time. A stalled panel monitor or a proxy that still accepts TLS connections can prevent the panel from seeing the disconnect.

In insecure mode Marzneshin's grpcio client watches gRPC connectivity changes, so the node opens its control port as soon as Xray starts. If the channel is idle, its next RPC can trigger reconnection. Restarting Xray within the running node skips the startup delay in both modes.

### Checking synchronization

Run `docker compose logs marznode` and look for `Received user snapshot` and `User snapshot applied`. The first line includes the number of users, total inbound memberships, and the age of the node service when it received the snapshot. The second shows elapsed time and Python process CPU seconds for applying it. Xray runs in a separate process. If the first line is missing, check the panel connection before investigating user-load performance.

For an initially empty node, the first snapshot can load up to 32 users concurrently. Operations for a single user stay ordered. A newer panel update waits for that snapshot to finish, including any in-flight Xray calls.


### Backend configuration and reporting

An empty restart request reuses the saved configuration. When the panel supplies a replacement, the node checks the management API before saving it. Keep writable configuration files inside a mounted directory so the node can replace a file atomically. A read-only or individually bind-mounted file can still be used at startup; saving a new configuration requires a writable, replaceable path.

Inbound tags must be unique on a node. A snapshot containing an unknown tag is rejected before it changes users. If the panel disconnects while Xray resets its traffic counters, the Python node lets the read finish and retains collected readings in memory for the next poll. The panel protocol has no per-report acknowledgment, and stopping the node discards pending readings.
