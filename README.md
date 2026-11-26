# Marzgo

Marzgo is an Xray node for the existing Marzneshin panel. It speaks the panel’s gRPC protocol and manages Xray as a child process. The default Compose service runs Go. The repository also ships an Xray-only Python image for rollback.

- [Deploy a new node](#run-the-node)
- [Migrate an existing Python node](#migrate-an-existing-python-node)
- [Roll back](#rollback)
- [Implementation and verification](GO-REWRITE.md)

## Run the node

You need a Linux node host with Docker Engine and the Compose plugin, access to this private repository, and a running Marzneshin panel with a sudo administrator account. Run the Compose commands on the node host from the checkout.

### 1. Get the code and prepare Xray

Authenticate Git to GitHub with an account that has repository access, then clone the deployment branch.

```sh
git clone --branch marzgo https://github.com/amirmohamadamini/marzgo.git
cd marzgo
sudo install -d -m 0750 /var/lib/marznode
sudo install -m 0600 xray_config.json /var/lib/marznode/xray_config.json
sudoedit /var/lib/marznode/xray_config.json
```

Use your Xray source configuration or adapt the [included example](xray_config.json), which defines the `vmess HTTP` inbound on TCP port `2086` without proxy TLS. Give each panel-managed inbound a unique tag and configure its listener, transport and security for your deployment. For TLS transports, mount the proxy certificates where Xray can read them inside the container. The image includes Xray and its geo assets.

Compose uses host networking. Make the Xray inbound ports reachable from clients and allow TCP `53042` from the panel host or network over the node’s management path. Choose ports that are free on the node host.

### 2. Install the panel certificate and start Marzgo

In Marzneshin, open **Settings → Certificate** and copy the panel’s public certificate. Save the full PEM block, including the `BEGIN CERTIFICATE` and `END CERTIFICATE` lines, to `/var/lib/marznode/client.pem` on the node host. The panel keeps its private key. Marzgo generates its own `server.cert` and `server.key` in the data directory on first startup. The management certificate files and Xray proxy TLS certificates serve different connections.

```sh
sudoedit /var/lib/marznode/client.pem
docker compose build marznode
docker compose run --rm --no-deps marznode -check
docker compose up -d --no-build marznode
docker compose logs --tail=50 marznode
```

Continue to `up` after `-check` reports `node preflight passed`. The check validates the Xray source, discoverable inbounds and TLS inputs without binding ports or persisting generated keys. In mutual TLS mode, allow at least 13 seconds from process startup for the `node service running` log. Use `docker compose ps marznode` and the logs if startup fails or the container keeps restarting.

### 3. Connect the panel and verify a subscription

1. In **Nodes → Add Node**, enter a name and a hostname or IP reachable from the panel process. Set **Port** to `53042` or your configured `SERVICE_PORT`, and set **Connection Backend** to **grpclib** for mutual TLS. Leave **Usage Coefficient** at `1` unless you need different accounting.
2. Wait for the node to become healthy and confirm that the panel discovered your Xray inbound tags. In **Hosts**, select the discovered inbound and set its host **Address** to the hostname or IP clients should use. The panel’s default `{SERVER_IP}` resolves to the panel’s public IP, which can differ from the node’s address.
3. Assign a discovered inbound to a service and the service to a test user. Import that user’s subscription and make a new request through the proxy. Check the proxy certificate and SNI for TLS inbounds.

### Compose settings

Set overrides in the checkout’s `.env` or export them before running Compose. If you use a custom `--env-file` or Compose override, pass it to every command that uses the deployment. Use an absolute host path for `MARZGO_DATA_DIR` and put the files in that directory. Both images mount it at `/var/lib/marznode` inside the container.

| Setting | Compose default | When to change it |
| --- | --- | --- |
| `MARZGO_DATA_DIR` | `/var/lib/marznode` | Use a different host data directory. |
| `SERVICE_ADDRESS`, `SERVICE_PORT` | `0.0.0.0`, `53042` | Choose the management bind address and port. Set the panel entry to the reachable address and port. |
| `INSECURE` | `false` | Set `true` with the panel’s `grpcio` backend for a deployment that uses plaintext on a trusted network path. Keep the listener restricted to that path. |
| `AUTH_GENERATION_ALGORITHM` | `xxh128` | Match the panel’s value. Set `plain` only if the panel uses PLAIN credentials. |
| `SSL_CERT_FILE`, `SSL_KEY_FILE`, `SSL_CLIENT_CERT_FILE` | `server.cert`, `server.key`, `client.pem` under `/var/lib/marznode` | Use a different path inside the container or preserve an existing certificate mount. |
| `XRAY_API_ADDRESS` | Auto-selected loopback address when the source omits `api.listen` | If set, use a loopback IP and port. It must agree with any `api.listen` in the source. |

The [Compose file](compose.yml) sets the Xray executable, asset and source paths under `environment`. Use a Compose override to change those container paths or add mounts. Keep the source in a writable mounted directory if operators will save edits from the panel.

## Migrate an existing Python node

Use a maintenance window. The cutover ends active proxy connections, and the panel needs to reconnect and send a full user snapshot. The procedure below keeps the original Python container and deployment files available for [rollback](#rollback). If you run Python directly, back up its effective configuration and credentials and use its process supervisor for the old node’s stop and start steps.

### 1. Record the live configuration and make backups

- Record the existing Compose project, files, environment, image tag and ID, mounts and service name. If the panel and Python node share a project, identify the node service so you can stop just that service during the cutover.
- Back up the panel database. Record the current Xray tags and their host and service associations. Marzneshin deletes missing tags and their associations during discovery, so preserve the full inventory and the exact tag names.
- Back up the original Xray source, mounted data, proxy certificate files and management keypair. In mutual TLS mode, preserve the trusted panel client certificate as well. Keep backups and private keys in access-restricted storage outside the checkout. Pause config edits while you stage and switch the node.
- If the node serves any Hysteria or sing-box services, move those users to working Xray inbounds, update subscription hosts as needed and verify client access before switching. Both images in this repository require Xray and reject enabled Hysteria or sing-box.

Use the original deployment’s Compose options for these commands. The example assumes the original service is `marznode` and has one container. Set `old_dir`, `old_project`, and the `-f` filename to its actual values. The bundled panel project uses `docker-compose.yml`. Include its override files or `--env-file` in the function if it uses them.

```sh
old_dir=/absolute/path/to/original/deployment
old_project=existing-project
old_node() {
  docker compose --project-directory "$old_dir" -p "$old_project" \
    -f "$old_dir/compose.yml" "$@"
}
old_node ps marznode
old_container=$(old_node ps -q marznode)
docker inspect --format 'Image={{.Config.Image}} ID={{.Image}} WorkDir={{.Config.WorkingDir}} Restart={{json .HostConfig.RestartPolicy}}' "$old_container"
docker inspect --format '{{json .Mounts}}' "$old_container"
```

For the default data mount, save the exact original image and copy the data as follows. Substitute the actual host path from the inspection if it differs. Back up any additional mounts separately.

```sh
backup_dir=$(mktemp -d "$HOME/marzgo-migration.XXXXXXXX")
old_image=$(docker inspect --format '{{.Image}}' "$old_container")
docker image save -o "$backup_dir/python-image.tar" "$old_image"
sudo cp -a /var/lib/marznode "$backup_dir/data"
```

### 2. Stage Go alongside the old project

Clone the `marzgo` branch into a separate checkout. Use a distinct Compose project, such as `marzgo-go`, and copy the backed-up data to a separate host directory.

```sh
sudo install -d -m 0750 /var/lib/marzgo
sudo cp -a "$backup_dir/data/." /var/lib/marzgo/
```

In the new checkout’s `.env`, set `MARZGO_DATA_DIR=/var/lib/marzgo`. Preserve the source file name `xray_config.json`, or supply a Compose override for `XRAY_CONFIG_PATH`. Recreate any extra mounts at the container paths referenced by the Xray source.

If the old Python container stored its keypair in its writable container layer, copy it out before recreating or removing that container. For the original `/app` paths, assuming the copied data is staged at `/var/lib/marzgo`, run this from the shell where `old_node` is defined. Substitute the effective paths if the old node used different ones.

```sh
old_node cp marznode:/app/server.cert "$backup_dir/server.cert"
old_node cp marznode:/app/server.key "$backup_dir/server.key"
chmod 0600 "$backup_dir/server.key"
sudo install -m 0600 "$backup_dir/server.cert" "$backup_dir/server.key" /var/lib/marzgo/
```

Carry over the management bind address and port, the panel connection mode, the credential algorithm and any custom VLESS REALITY flow. For example, a Python node bundled with Marzneshin can use `SERVICE_ADDRESS=127.0.0.1` and `INSECURE=true` with the panel’s `grpcio` backend. Set those values explicitly if that is your current setup. Keep the same panel node entry and address throughout the cutover.

From the new checkout, build and check the Go image while Python is still serving. Include any custom Compose options on every line. Compare the tagged Xray inbounds in the candidate source with the recorded inventory before proceeding. For a rehearsal, use an isolated panel and candidate node with separate data and unused ports. Verify discovery, service assignments and a fresh proxy connection there before using the existing panel entry.

```sh
project=marzgo-go
docker compose -p "$project" build marznode
docker compose -p "$project" run --rm --no-deps marznode -check
```

### 3. Switch and verify

Pause automation that starts the original node, including whole-project Compose starts. Disable its container restart policy at cutover so a Docker daemon restart cannot start both nodes.

```sh
old_node stop marznode &&
  docker update --restart=no "$old_container" &&
  docker compose -p "$project" up -d --no-build marznode
docker compose -p "$project" logs --tail=50 marznode
```

Confirm that the existing panel entry becomes healthy, the inbound tags and their host and service associations match your record, and an existing subscription can establish a fresh proxy connection. Check every transport in use before ending the maintenance window. If a check fails, use the original deployment rollback below. After accepting the cutover, update the original deployment’s automation to exclude the old node service.

## Rollback

### Return to the original Python deployment

From the migration shell, stop and remove the Go container before starting the retained Python container. This keeps the Go data directory and releases its ports. After Python starts, restore its recorded container restart policy with `docker update`, for example `docker update --restart=always "$old_container"` if it previously used `always`.

```sh
docker compose -p "$project" rm --stop --force marznode && old_node start marznode
old_node logs --tail=50 marznode
```

If the original container is gone, recreate that service using its saved deployment definition, original image and backed-up data and keypair. If needed, load the image with `docker image load -i "$backup_dir/python-image.tar"` and tag it with the image reference used by the original service. If a discovery changed panel inventory, bring the original node back first and recover the affected host and service associations from your backup. Confirm panel health, inventory and a fresh proxy connection.

### Switch to the bundled Python image

Use this option to run this repository’s Xray-only Python implementation. From the Marzgo checkout, keep the same Compose project name, data directory, environment, and equivalent custom mounts. Set `project` to the running Go project name. Include override files after `-f compose.python.yml` and verify they resolve to the Python image. Restore the matching pre-change Xray source backup if edits made under Go need to be reverted.

```sh
docker compose -p "$project" -f compose.python.yml build marznode
docker compose -p "$project" -f compose.python.yml up -d --no-build --force-recreate marznode
docker compose -p "$project" -f compose.python.yml logs --tail=50 marznode
```

Verify panel health, inventory and a fresh proxy connection once the panel resynchronizes. To switch back to Go, reuse the same project and its Go Compose files.

```sh
docker compose -p "$project" up -d --build --force-recreate marznode
```

## Xray configuration and subscriptions

The node manages tagged VLESS, VMess, Trojan and classic Shadowsocks inbounds. PLAIN and XXH128 produce the same UUIDs and passwords as the Python node. Dynamic Shadowsocks uses ChaCha20-IETF-Poly1305. Preflight rejects Shadowsocks 2022, VLESS decryption modes that require different subscriptions, and static Shadowsocks email addresses with the panel’s `<decimal user ID>.` prefix. Utility inbounds and routing stay in the running Xray configuration. Give static users their own email addresses and credentials.

The panel receives subscription settings for TCP/raw, WebSocket, gRPC, HTTP upgrade, split HTTP/XHTTP and other transport aliases recognized by the Python reference. Transport availability also depends on the bundled Xray binary and the subscription client. For REALITY, discovery derives the public key from the private key and publishes the configured server names and first short ID. VLESS over TCP/raw REALITY uses `XRAY_VLESS_REALITY_FLOW`, which defaults to `xtls-rprx-vision`. For WS+TLS, ensure the server can negotiate HTTP/1.1 for the WebSocket upgrade when a client also offers h2.

The panel config editor reads the original source, including any inline credentials. Discovery sends subscription metadata. Mount proxy certificate files inside the container and restart Xray after renewal. A successful panel config edit validates the candidate, starts Xray, replays existing users and publishes the new inventory. A failed replacement attempts to restore the previous Xray process and users. The panel gives a save five seconds, including rediscovery and its next snapshot. After a timeout, check the saved source, node status and a fresh proxy connection.

## Recovery, traffic and logs

Compose enables automatic Xray restart after two seconds. A running node replays users after an Xray child restart. After a full node restart, the panel must send a complete snapshot. In mutual TLS mode the management listener waits at least 13 seconds from startup so the `grpclib` monitor can observe the disconnect. The plaintext `grpcio` monitor can reconnect sooner.

Traffic reads reset Xray’s counters. The Go node serializes reads and keeps a batch for retry when it detects a response send failure. A crash or loss after the local send can still lose usage because the panel protocol has no database acknowledgment. Backend replacement drains available counters before process exit.

The panel log viewer can replay up to 100 recent Xray stdout/stderr records and follow new output across child replacement. A slow viewer can miss new records. A full node restart clears the history. Xray writes any access and error logs configured for file output to those files.

For direct execution, build `go build ./cmd/marzgo` using the toolchain in [go.mod](go.mod). Install Xray and set the runtime paths and connection settings in your environment or a local `.env`, using [.env.example](.env.example) as a starting point. For the Python reference, use Python 3.12 or newer, install with `pip install .` and run `python marznode.py`.
