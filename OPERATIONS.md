# Marzgo operator reference

The default deployment uses Docker and the published image, as described in the [README](README.md) and the [Docker install guide](INSTALL.md#a-docker-new-node). This reference covers settings, the checkout-based Compose commands behind each migration step, and rollback details.

## Compose settings

Set overrides in the checkout’s `.env` or export them before running Compose. If you use a custom `--env-file` or Compose override, pass it to every command that uses the deployment. Use an absolute host path for `MARZGO_DATA_DIR` and put the files in that directory. The Go image mounts it at `/var/lib/marznode` inside the container.

| Setting | Compose default | When to change it |
| --- | --- | --- |
| `MARZGO_IMAGE` | `docker.io/amiramini/marzgo:latest` | Pin a release, for example `amiramini/marzgo:0.1.4` or `amiramini/marzgo:sha-1a2b3c4`. |
| `MARZGO_DATA_DIR` | `/var/lib/marznode` | Use a different host data directory. |
| `SERVICE_ADDRESS`, `SERVICE_PORT` | `0.0.0.0`, `53042` | Choose the management bind address and port. Set the panel entry to the reachable address and port. |
| `INSECURE` | `false` | Set `true` with the panel’s `grpcio` backend for a deployment that uses plaintext on a trusted network path. Keep the listener restricted to that path. |
| `AUTH_GENERATION_ALGORITHM` | `xxh128` | Match the panel’s value. Set `plain` only if the panel uses PLAIN credentials. |
| `SSL_CERT_FILE`, `SSL_KEY_FILE`, `SSL_CLIENT_CERT_FILE` | `server.cert`, `server.key`, `client.pem` under `/var/lib/marznode` | Use a different path inside the container or preserve an existing certificate mount. |
| `SSL_CERT_HOSTS` | Empty | DNS names and IP addresses for a newly generated node certificate, separated by commas. Needed only for a panel with `NODE_TLS_CA_FILE`. See [Node certificate](#node-certificate). |
| `XRAY_API_ADDRESS` | Obsolete | Marzgo generates an owner-only directory for the internal Xray Unix socket. Existing loopback addresses in the source are replaced in memory. Remove this environment setting when upgrading. |

CI publishes the image for `linux/amd64` and `linux/arm64` to Docker Hub after all checks pass. Each push to `marzgo` updates `latest` and adds a `sha-<commit>` tag. A `v1.2.3` Git tag publishes `1.2.3` and `1.2`, and creates a GitHub release with static Linux amd64 and arm64 binaries, a `SHA256SUMS` file and that version's notes from [CHANGELOG.md](CHANGELOG.md). Run `marzgo -version` (or `docker run --rm amiramini/marzgo:<tag> -version`) to see which release a binary is; the startup log reports it too. `scripts/marzgoctl check` pulls `MARZGO_IMAGE`. To run a local build instead, use `docker compose build marznode` followed by `scripts/marzgoctl start`. Publishing requires a `DOCKERHUB_TOKEN` repository secret holding a Docker Hub access token with write access.

The [Compose file](compose.yml) sets the Xray executable, asset and source paths under `environment`. Use a Compose override to change those container paths or add mounts. Keep the source in a writable mounted directory if operators will save edits from the panel.

The image runs as UID and GID `10001`. This identity needs write access to the data directory for atomic config saves and for initial key generation, and read access to the mounted config, management PEM files and proxy TLS files. Mount directories containing private keys with restricted permissions and ensure certificate renewal preserves that access. See the [ownership steps for existing installations](docs/migration.md#upgrade-an-existing-marzgo-container).

Compose gives Marzgo and Xray only `NET_BIND_SERVICE` so they can listen on ports below 1024. The Docker `json-file` driver rotates container logs at 50 MB and retains at most three files. For direct Xray file logging, ensure the destination directory permits UID `10001` to write and configure separate rotation for those files.

The management gRPC server accepts incoming messages up to 256 MiB. A plaintext listener outside loopback logs a warning on startup because any client reaching it can issue management requests.

The panel port closes a connection that has not finished its TLS and HTTP/2 handshake after 10 seconds. It accepts at most 64 open connections from one IPv4 address or one IPv6 /64 network and logs a warning when it refuses more. A panel normally uses one. If the panel reaches the node through a proxy or NAT, everything behind that address shares the limit.

With `INSECURE=true`, Marzgo also keeps proxy users away from the panel port. Xray runs on the same host, so a user could otherwise connect through the proxy to the node's own address and control the node. Marzgo adds a routing rule to the running Xray config, ahead of your own rules, that drops TCP and UDP traffic to `SERVICE_PORT`. It matches the port alone, so proxy users cannot reach that port number on any host, not only on the node. Choose a `SERVICE_PORT` that your users do not need. The saved config and the panel editor do not show the rule. The outbound tag `marzgo-panel-port-blocked` is reserved in this mode, and a config that uses it is rejected. So is a balancer whose `selector` is a prefix of that tag, such as `""` or `"marz"`, because it would send part of its traffic to the blocked outbound. List your outbound tags in the selector instead. An outbound is also rejected if its `streamSettings.sockopt.addressPortStrategy` takes the port from a DNS record (`SrvPortOnly`, `SrvPortAndAddress`, `TxtPortOnly` or `TxtPortAndAddress`), because Xray applies it after routing. `SrvAddressOnly` and `TxtAddressOnly` are allowed. With TLS, routing and outbounds stay as you wrote them. The rule does not replace the firewall: other clients that reach the port still have full control.

<a id="panel-host-also-runs-a-node"></a>If the panel's host also runs a node, that node's proxy users connect to other servers from the panel's IP address. A firewall that allows only the panel's IP cannot tell them from the panel.

- **Remote nodes:** use TLS (`INSECURE=false` with the `grpclib` backend). The firewall alone does not protect a remote node with `INSECURE=true` in this setup. If TLS is not possible, run the node on the panel's host with `INSECURE=true` and the same `SERVICE_PORT` as the remote node, because each node blocks only its own port number for its proxy users.
- **The node on the panel's host:** enter `127.0.0.1` as its address in the panel, not the public address. With the public address, the panel shares its limit of 64 connections with that node's proxy users, who can delay its reconnect. This needs a panel that uses host networking or runs outside Docker.

## Node certificate

This section applies to nodes that use mutual TLS (`INSECURE=false` with the `grpclib` backend). On the first start, Marzgo creates its certificate and private key at `SSL_CERT_FILE` and `SSL_KEY_FILE`. It never replaces an existing pair.

The original Marzneshin panel accepts any node certificate. The [Marzneshin fork](https://github.com/amirmohamadamini/marzneshin) checks it, from commit `8ce5831` on. On the first connection it stores the SHA-256 fingerprint of the certificate. If the node later shows another certificate, the panel sends it nothing until an admin accepts the new one.

- Keep `server.cert` and `server.key` on a mounted path, as the default Compose file does. Otherwise each new container creates a new certificate.
- Back up both files. If you reinstall the server, restore them before the first start, owned by the user that runs the node. The panel then recognizes the node.
- After a deliberate change, open **Nodes**, choose the node and accept the new certificate under **Info**. First compare the fingerprint with the one on the node. If you did not expect a change, check the server and the network path before you accept anything.

```sh
sudo openssl x509 -in /var/lib/marznode/server.cert -noout -fingerprint -sha256
```

### Certificate with a host name

With `NODE_TLS_CA_FILE` set, the fork checks each node against the certificates in that file instead of a stored fingerprint. It then also requires that the certificate contains the address from the node's panel entry. The certificate that Marzgo generates by default contains no names, so this panel refuses it. Set `SSL_CERT_HOSTS` to the address from the panel entry, for example `SSL_CERT_HOSTS=node.example.com` or `SSL_CERT_HOSTS=node.example.com,192.0.2.10,2001:db8::10`. Leave out ports and wildcards. You do not need this setting without `NODE_TLS_CA_FILE`, or if you install your own certificate that contains the address.

`SSL_CERT_HOSTS` affects only a certificate that Marzgo generates. If the existing certificate lacks one of the names, Marzgo keeps it and logs a warning. To move an existing node to a certificate with a host name, use the steps below. The node restarts, and without a panel that accepts its certificate it has no users. Clients cannot connect until step 4 is done.

1. Set `SSL_CERT_HOSTS` in the `.env` of the deployment. If you created `compose.yml` from an older [INSTALL.md](INSTALL.md#a-docker-new-node), also add the line `SSL_CERT_HOSTS: ${SSL_CERT_HOSTS:-}` below `SSL_CLIENT_CERT_FILE`. In a checkout, update the checkout.
2. Move the old certificate away. Leave `server.key` in place, because Marzgo reuses it.

   ```sh
   sudo mv /var/lib/marznode/server.cert /var/lib/marznode/server.cert.old
   ```

3. Apply the change with `docker compose up -d`, or with `systemctl restart marzgo` for an installation without Docker. Marzgo creates the new certificate before it opens the panel port.
4. Accept the new certificate in the panel as described above. If the panel already uses `NODE_TLS_CA_FILE`, there is nothing to accept. Replace the old certificate in that file with the new one and restart the panel instead.

To turn on `NODE_TLS_CA_FILE`, first do this on every `grpclib` node. Then put the `server.cert` files of all nodes one after another into one PEM file, set `NODE_TLS_CA_FILE` to its path inside the panel container and restart the panel. The panel refuses every `grpclib` node that is missing from the file. To turn the check off again, remove the variable. An empty value stops the panel from connecting to these nodes. Never copy `server.key` to the panel.

To undo the change on the node, move `server.cert.old` back, remove `SSL_CERT_HOSTS` and repeat steps 3 and 4.

### Marzgo as the local node of the panel

In the fork, `sudo marzneshin node-tls` optionally turns on mutual TLS between the panel and the node on the same server. The plain connection on `127.0.0.1` keeps working without it. The command writes `/var/lib/marznode/client.pem`, changes the `marznode` service in the panel's `docker-compose.yml` and restarts both.

The command can save `client.pem` for root only (mode `0600`). The Marzgo image runs as UID `10001`, so it stops with an error that names the file. Give the file to that user after each run of the command. The node also needs write access to the directory to create its certificate:

```sh
sudo chown 10001:10001 /var/lib/marznode /var/lib/marznode/client.pem
```

Docker then starts the node again by itself. Do not make the files readable for everyone, and do not run the container as root.

If the panel uses `NODE_TLS_CA_FILE`, add `SSL_CERT_HOSTS: "127.0.0.1"` to the environment of the `marznode` service before you run the command. Use the address from the node's panel entry if it differs. Afterwards add the new `server.cert` to the file and restart the panel.

## Migrate an existing Python node

For a standard Docker deployment, follow the [interactive migration guide](docs/migration.md#interactive-migration). Use the Bash launcher or run `sudo scripts/migrate OLD_CONTAINER` from a checkout outside `/opt/marzgo` on the node host. Python 3.8+, Docker and Compose v2 are required. The script expects a running host-network `dawsh/marznode` with one bind mount at `/var/lib/marznode`, Xray only and strict JSON. Both destination paths must be fresh. The script pauses the container while it copies the data, which freezes proxy traffic briefly. Back up the panel database, record tags and pause config edits and deployment automation before starting. Keep the private backup and original container until verification is complete.

### Manual migration

Use a maintenance window. The cutover ends active proxy connections, and the panel needs to reconnect and send a full user snapshot. The procedure below keeps the original Python container and deployment files available for [rollback](#rollback). If you run Python directly, back up its effective configuration and credentials and use its process supervisor for the old node’s stop and start steps.

### 1. Record the live configuration and make backups

- Record the existing Compose project, files, environment, image tag and ID, mounts and service name. If the panel and Python node share a project, identify the node service so you can stop just that service during the cutover.
- Back up the panel database. Record the current Xray tags and their host and service associations. Marzneshin deletes missing tags and their associations during discovery, so preserve the full inventory and the exact tag names.
- For the Python fallback, check the permissions on the existing management private key. The key must be owner-only (typically mode 0600). If other users could read an older key, rotate the management identity and update any clients that pin its certificate. The stock grpclib panel client has no server-certificate pin. If an earlier Python node ran REALITY with untrusted local processes or exposed debug configuration, rotate its REALITY keypair, refresh subscriptions and remove any retained `xray_config_debug.json` after reviewing exposure.
- Back up the original Xray source, mounted data, proxy certificate files and management keypair. In mutual TLS mode, preserve the trusted panel client certificate as well. Keep backups and private keys in access-restricted storage outside the checkout. Pause config edits while you stage and switch the node.
- If the node serves any Hysteria or sing-box services, move those users to working Xray inbounds, update subscription hosts as needed and verify client access before switching. Marzgo requires Xray and rejects enabled Hysteria or sing-box.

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

For the default data mount, save the exact original image and copy the data as follows. Substitute the actual host path from the inspection if it differs. Back up any additional mounts separately. The container is paused during the copy so that it cannot change files meanwhile, which freezes proxy traffic briefly. Pause it for other mounts too, and check their copies in the same way. The step also stops, and deletes its copy, if the data contains anything other than files, folders and links. A compromised container could have planted a device file there that gives access to the host’s disk. Remove such an entry from the old data only after you know what created it. Continue only if no line starts with `STOP`.

```sh
backup_dir=$(mktemp -d "$HOME/marzgo-migration.XXXXXXXX")
old_image=$(docker inspect --format '{{.Image}}' "$old_container")
docker image save -o "$backup_dir/python-image.tar" "$old_image"
[ -n "$backup_dir" ] && sudo -v && (
  docker pause "$old_container" || exit
  trap 'docker unpause "$old_container" || exit 1' EXIT
  trap 'exit 1' HUP INT TERM
  sudo cp -a /var/lib/marznode "$backup_dir/data" || exit
  special=$(sudo find "$backup_dir/data" ! -type f ! -type d ! -type l -print) || exit
  [ -z "$special" ] || { echo "Special files in the copy:" "$special" >&2; exit 1; }
) || {
  [ -z "$backup_dir" ] || sudo rm -rf "$backup_dir/data"
  echo "STOP: the data was not copied. Fix the error above and repeat this step." >&2
}
```

### 2. Stage Go alongside the old project

Clone the `marzgo` branch into a separate checkout. Use a distinct Compose project, such as `marzgo-go`, and copy the backed-up data to a separate host directory.

```sh
sudo install -d -m 0750 /var/lib/marzgo
sudo cp -a "$backup_dir/data/." /var/lib/marzgo/
```

In the new checkout’s `.env`, set `MARZGO_DATA_DIR=/var/lib/marzgo`. Preserve the source file name `xray_config.json`, or supply a Compose override for `XRAY_CONFIG_PATH`. Recreate any extra mounts at the container paths referenced by the Xray source.

If the old Python container stored its keypair in its writable container layer, copy it out before recreating or removing that container. For the original `/app` paths, assuming the copied data is staged at `/var/lib/marzgo`, run this from the shell where `old_node` is defined. Substitute the effective paths if the old node used different ones. The files are installed only if both are regular files, because a link in the container could point to another file on the host.

```sh
old_node cp marznode:/app/server.cert "$backup_dir/server.cert" &&
  old_node cp marznode:/app/server.key "$backup_dir/server.key" &&
  [ -f "$backup_dir/server.cert" ] && [ ! -L "$backup_dir/server.cert" ] &&
  [ -f "$backup_dir/server.key" ] && [ ! -L "$backup_dir/server.key" ] &&
  chmod 0600 "$backup_dir/server.key" &&
  sudo install -o 10001 -g 10001 -m 0600 "$backup_dir/server.cert" "$backup_dir/server.key" /var/lib/marzgo/ ||
  echo "STOP: server.cert and server.key must be regular files. Nothing was installed." >&2
```

Assign the staged copy to the container user with `sudo chown -hR 10001:10001 /var/lib/marzgo` and protect it with `sudo chmod 0700 /var/lib/marzgo`. Grant the same container user access to any separate credential mounts.

Carry over the management bind address and port, the panel connection mode, the credential algorithm and any custom VLESS REALITY flow. For example, a Python node bundled with Marzneshin can use `SERVICE_ADDRESS=127.0.0.1` and `INSECURE=true` with the panel’s `grpcio` backend. Set those values explicitly if that is your current setup. Keep the same panel node entry and address throughout the cutover.

From the new checkout, pull and check the Go image while Python is still serving. Include any custom Compose options on every line. Compare the tagged Xray inbounds in the candidate source with the recorded inventory before proceeding. For a rehearsal, use an isolated panel and candidate node with separate data and unused ports. Verify discovery, service assignments and a fresh proxy connection there before using the existing panel entry.

```sh
project=marzgo-go
docker compose -p "$project" pull marznode
docker compose -p "$project" run --rm --no-deps marznode -check
```

### 3. Switch and verify

Pause automation that starts the original node, including whole-project Compose starts. Disable its container restart policy at cutover so a Docker daemon restart cannot start both nodes.

```sh
docker update --restart=no "$old_container" &&
  old_node stop marznode &&
  docker compose -p "$project" up -d --no-build marznode
docker compose -p "$project" logs --tail=50 marznode
```

Confirm that the existing panel entry becomes healthy, the inbound tags and their host and service associations match your record, and an existing subscription can establish a fresh proxy connection. Check every transport in use before ending the maintenance window. If a check fails, use the original deployment rollback below. After accepting the cutover, update the original deployment’s automation to exclude the old node service.

## Rollback

If you used the [interactive migration script](docs/migration.md#interactive-migration), run `sudo python3 /opt/marzgo/scripts/migrate --rollback` on the node. It uses `/opt/marzgo/rollback.json` to restore the retained container and its restart policy. Keep the deployment directory intact until verification is complete.

### Return to the original Python deployment

From the migration shell, stop and remove the Go container before starting the retained Python container. This keeps the Go data directory and releases its ports. After Python starts, restore its recorded container restart policy with `docker update`, for example `docker update --restart=always "$old_container"` if it previously used `always`.

```sh
docker compose -p "$project" rm --stop --force marznode && old_node start marznode
old_node logs --tail=50 marznode
```

If the original container is gone, recreate that service using its saved deployment definition, original image and backed-up data and keypair. If needed, load the image with `docker image load -i "$backup_dir/python-image.tar"` and tag it with the image reference used by the original service. If a discovery changed panel inventory, bring the original node back first and recover the affected host and service associations from your backup. Confirm panel health, inventory and a fresh proxy connection.

### Restore the historical Marzgo Python deployment

The last checkout containing the Xray-only Python service and its Compose file is `5e24fd0007dde9082b980d41a6a2ac1d8f84a81e`. Use its archived image and saved environment. Keep the Go project name and absolute data paths, and restore the matching pre-change Xray source if needed. From the Go checkout, create an adjacent historical checkout:

```sh
git worktree add --detach ../marzgo-legacy 5e24fd0007dde9082b980d41a6a2ac1d8f84a81e
```

From that historical directory, supply your saved environment and custom mounts. Load the archived image and tag its recorded image ID as `marzgo-python:local` for the historical Compose file. If you have no saved image, the historical checkout can rebuild it with `docker compose -f compose.python.yml build marznode`.

```sh
docker compose -p "$project" -f compose.python.yml up -d --no-build --force-recreate marznode
docker compose -p "$project" -f compose.python.yml logs --tail=50 marznode
```

Verify panel health, inventory and a fresh proxy connection once the panel resynchronizes. To switch back to Go, return to the Go checkout and reuse the same project and its Go Compose files.

```sh
docker compose -p "$project" pull marznode &&
  docker compose -p "$project" up -d --no-build --force-recreate marznode
```

## Xray configuration and subscriptions

The node manages tagged VLESS, VMess, Trojan and classic Shadowsocks inbounds. PLAIN and XXH128 produce the same UUIDs and passwords as the Python node. Dynamic Shadowsocks uses ChaCha20-IETF-Poly1305. Preflight rejects Shadowsocks 2022, VLESS decryption modes that require different subscriptions, and static Shadowsocks email addresses with the panel’s `<decimal user ID>.` prefix. Utility inbounds and routing stay in the running Xray configuration. Give static users their own email addresses and credentials.

The panel receives subscription settings for TCP/raw, WebSocket, gRPC, HTTP upgrade, split HTTP/XHTTP and other transport aliases recognized by the Python reference. Transport availability also depends on the bundled Xray binary and the subscription client. For REALITY, discovery derives the public key from the private key and publishes the configured server names and first short ID. VLESS over TCP/raw REALITY uses `XRAY_VLESS_REALITY_FLOW`, which defaults to `xtls-rprx-vision`. For WS+TLS, ensure the server can negotiate HTTP/1.1 for the WebSocket upgrade when a client also offers h2.

The panel config editor reads the original source, including any inline credentials. Discovery sends subscription metadata. Mount the certificate directory so renewed files remain visible inside the container. Marzgo checks the TLS files used by managed inbounds every minute and reloads Xray when their contents change and validate. Touching or re-copying identical files keeps connections open. Renewal uses the last committed configuration and preserves any pending edits on disk. A mismatched pair leaves the current certificates in use. Mount the parent directory of the editable Xray configuration. A single-file bind mount prevents the atomic rename used to save edits. A successful panel config edit validates the candidate, starts Xray, replays existing users and publishes the new inventory. A failed replacement attempts to restore the previous Xray process and users. The panel gives a save five seconds, including rediscovery and its next snapshot. After a timeout, check the saved source, node status and a fresh proxy connection.

## Recovery, traffic and logs

Compose enables automatic Xray restart after two seconds. If the disk configuration cannot be read or validated after a child crash, Marzgo restores its last working generation from memory. The gRPC health service reports when Xray is down. When Xray exits at startup, the node log shows its last 20 output lines, and a running Xray that stops is logged once as `Xray stopped running`. A running node replays users after an Xray child restart. After a full node restart, the panel must send a complete snapshot. In mutual TLS mode the management listener waits at least 13 seconds from startup so the `grpclib` monitor can observe the disconnect. The plaintext `grpcio` monitor can reconnect sooner.

### Panel reconnects

After a short network outage the `grpclib` (mutual TLS) panel can reconnect without noticing it. It keeps polling traffic but sends user changes, such as re-enabling a user after a usage reset, into the stream of the lost connection, where they are dropped. When Marzgo sees the panel's user stream end and the panel keep polling for 20 seconds without a full resync, it closes the panel connection and refuses new ones for 13 seconds. The panel then marks the node unhealthy, reconnects and resends every user. Traffic is not lost: the refused poll does not read Xray's counters. Expect a `grpclib` node to show unhealthy for about half a minute after such an outage. A panel that already sent a full snapshot on a new connection is not refused when its old connection times out later.

The snapshot that the panel sends after a config save does not count as a resync, because the panel does not open a new user stream after it. If you save a config shortly after an outage or a node restart, the node can therefore still show unhealthy once for about half a minute. A save on a working connection does not cause this. While the panel is sending a snapshot, Marzgo waits for it to finish. Calls that arrive late on an older connection are refused, so do not connect two panels to one node.

With the original Marzneshin panel, restart the panel after it reports an error for a config save on a `grpclib` node, whether the node rejected the save or it timed out. This panel has a bug: each such save can cause one later user change to be lost after a connection drop, even if everything seems to work until then. A user disabled at that moment keeps access until the panel resends all users. The node cannot detect the lost change. Earlier Marzgo versions are affected too. The [Marzneshin fork](https://github.com/amirmohamadamini/marzneshin) fixed the bug in commit `609c6fb`, first released in v0.8.2, and needs no restart.

### Xray runs but does not answer

If Xray is alive but its management API hangs, user changes stay pending and Marzgo retries them in passes of at most five seconds. To recover, open the node's Xray config in the panel and press **Save** without changing anything. Marzgo then stops the old process, starts a new one and restores users from memory. The restart takes about ten seconds, longer than the panel waits, so the panel can report an error while the restart still completes. Check the node status after half a minute. If it is still down, press **Save** again. Once the node is healthy and a save reported an error on a `grpclib` node, [restart the panel if it has the bug described above](#panel-reconnects).

If the new Xray freezes as well, restoring users stops after 30 seconds at most. Users that were already waiting for a retry stay queued. If working users could not be restored, the restart counts as failed and Marzgo starts the last working config again.

A save with real edits is refused while user changes are pending. An API call with an empty config also counts as a plain restart; it loads the file from disk.

### Keepalive

Marzgo accepts the `grpcio` (plaintext) panel's keepalive pings every eight seconds. Earlier versions answered them with a `too_many_pings` GOAWAY, which disconnected the panel and delayed user changes until its next traffic poll. Marzgo also pings idle panel connections after 30 seconds and closes them after 10 more seconds without a reply, so a panel connection that vanished without a TCP close is noticed.

Traffic reads reset Xray’s counters. The Go node serializes reads and keeps a batch for retry when it detects a response send failure. A crash or loss after the local send can still lose usage because the panel protocol has no database acknowledgment. Backend replacement attempts a final counter read before process exit. If it fails, Marzgo logs the error and continues the restart. Uncollected usage can be lost.

The panel log viewer can replay up to 100 recent Xray stdout/stderr records and follow new output across child replacement. A slow viewer can miss new records. A full node restart clears the history. Xray writes any access and error logs configured for file output to those files.

On Linux, Marzgo requests SIGTERM for its Xray child if Marzgo dies. Linux clears that setting when Xray starts with file capabilities. For direct deployments, keep the Xray executable free of file capabilities. If low ports require a capability, set `AmbientCapabilities=CAP_NET_BIND_SERVICE` in the Marzgo systemd unit. [Linux parent-death signal](https://man7.org/linux/man-pages/man2/PR_SET_PDEATHSIG.2const.html) · [systemd execution settings](https://man7.org/linux/man-pages/man5/systemd.exec.5.html#CAPABILITIES)

For a ready systemd setup without Docker, follow [INSTALL.md](INSTALL.md#c-no-docker-new-node). For direct execution, build `go build ./cmd/marzgo` using the toolchain in [go.mod](go.mod). Install Xray and set the runtime paths and connection settings in your environment or a local `.env`, using [.env.example](.env.example) as a starting point.
