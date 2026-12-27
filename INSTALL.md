# Marzgo install guide

Short, copy-paste steps for a Marzgo node. Each step is one sentence and one command block. Run everything as root (`sudo -i`). These examples use the panel port **5566**.

Pick one:

| | New node | Replace an old Python Marznode |
| --- | --- | --- |
| **With Docker** (recommended) | [A. Docker: new node](#a-docker-new-node) | [B. Docker: migrate](#b-docker-migrate-from-python-marznode) |
| **Without Docker** | [C. No Docker: new node](#c-no-docker-new-node) | [D. No Docker: migrate](#d-no-docker-migrate-from-python-marznode) |

After that: [Connect the panel](#connect-the-panel) · [Update](#update) · [Troubleshooting](#troubleshooting)

> ⚠️ **Migrating?** Never rename an inbound `tag`. The panel deletes a tag that disappears, together with its host and service settings. Back up the panel database first.

---

## A. Docker: new node

1️⃣ Install Docker. Skip this if `docker compose version` already works.

```sh
apt-get update -y && apt-get install -y ca-certificates curl nano && curl -fsSL https://get.docker.com | sh && systemctl enable --now docker
```

2️⃣ Create the Compose file in `/opt/marzgo`. Copy the whole block at once.

```sh
mkdir -p /opt/marzgo && cd /opt/marzgo && cat > compose.yml <<'EOF'
name: marzgo-go
services:
  marznode:
    image: ${MARZGO_IMAGE:-docker.io/amiramini/marzgo:latest}
    restart: always
    network_mode: host
    cap_drop: [ALL]
    cap_add: [NET_BIND_SERVICE]
    logging:
      driver: json-file
      options:
        max-size: "50m"
        max-file: "3"
    environment:
      XRAY_EXECUTABLE_PATH: /usr/local/bin/xray
      XRAY_ASSETS_PATH: /usr/local/lib/xray
      XRAY_CONFIG_PATH: /var/lib/marznode/xray_config.json
      XRAY_ENABLED: ${XRAY_ENABLED:-true}
      HYSTERIA_ENABLED: ${HYSTERIA_ENABLED:-false}
      SING_BOX_ENABLED: ${SING_BOX_ENABLED:-false}
      SERVICE_ADDRESS: ${SERVICE_ADDRESS:-0.0.0.0}
      SERVICE_PORT: ${SERVICE_PORT:-53042}
      INSECURE: ${INSECURE:-false}
      AUTH_GENERATION_ALGORITHM: ${AUTH_GENERATION_ALGORITHM:-xxh128}
      XRAY_VLESS_REALITY_FLOW: ${XRAY_VLESS_REALITY_FLOW-xtls-rprx-vision}
      XRAY_API_ADDRESS: ${XRAY_API_ADDRESS:-}
      XRAY_RESTART_ON_FAILURE: ${XRAY_RESTART_ON_FAILURE:-true}
      XRAY_RESTART_ON_FAILURE_INTERVAL: ${XRAY_RESTART_ON_FAILURE_INTERVAL:-2}
      SSL_KEY_FILE: ${SSL_KEY_FILE:-/var/lib/marznode/server.key}
      SSL_CERT_FILE: ${SSL_CERT_FILE:-/var/lib/marznode/server.cert}
      SSL_CLIENT_CERT_FILE: ${SSL_CLIENT_CERT_FILE:-/var/lib/marznode/client.pem}
      SSL_CERT_HOSTS: ${SSL_CERT_HOSTS:-}
      DEBUG: ${DEBUG:-false}
    volumes:
      - ${MARZGO_DATA_DIR:-/var/lib/marznode}:/var/lib/marznode
EOF
```

3️⃣ Copy the panel certificate from Marzneshin (**Settings → Certificate**), paste it here, then save with Ctrl+O, Enter, Ctrl+X.

```sh
nano /root/panel.pem
```

4️⃣ Put your Xray config at `/root/xray_config.json`. Every inbound needs a unique `tag`. To start with a simple VMess inbound on port 2086, run this:

```sh
cat > /root/xray_config.json <<'EOF'
{
  "log": {"loglevel": "warning"},
  "inbounds": [
    {"tag": "vmess TCP", "listen": "0.0.0.0", "port": 2086, "protocol": "vmess",
     "settings": {}, "streamSettings": {"network": "tcp", "security": "none"}}
  ],
  "outbounds": [
    {"protocol": "freedom", "tag": "direct"},
    {"protocol": "blackhole", "tag": "block"}
  ],
  "routing": {"rules": [{"type": "field", "ip": ["geoip:private"], "outboundTag": "block"}]}
}
EOF
```

5️⃣ Copy both files into the data folder. The container runs as user `10001`, so that user owns it.

```sh
install -d -o 10001 -g 10001 -m 0700 /var/lib/marznode && install -o 10001 -g 10001 -m 0600 /root/xray_config.json /var/lib/marznode/xray_config.json && install -o 10001 -g 10001 -m 0600 /root/panel.pem /var/lib/marznode/client.pem
```

6️⃣ Set the panel port to 5566.

```sh
echo 'SERVICE_PORT=5566' > /opt/marzgo/.env
```

7️⃣ Check the setup. Continue only when it prints `node preflight passed`.

```sh
cd /opt/marzgo && docker compose pull && docker compose run --rm --no-deps marznode -check
```

8️⃣ Start the node and watch the log. The panel port opens about 13 seconds after start.

```sh
docker compose up -d && sleep 15 && docker compose logs --tail=50 marznode
```

✅ Now [connect the panel](#connect-the-panel).

---

## B. Docker: migrate from Python Marznode

### Option 1. Run the migration script

For a standard host-network Docker node, [check the prerequisites](docs/migration.md#interactive-migration), back up the panel database, record exact tags and associations, and pause edits and automation. Run on the node in Bash.

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/amirmohamadamini/marzgo/marzgo/migrate.sh)
```

The script detects the running Python node automatically. If it finds several, choose one by number. It pauses the old node for a moment while it copies the data, which freezes proxy traffic briefly. Check the displayed tags and settings before typing `SWITCH`. Verify panel health and client traffic afterward. To undo, run `sudo python3 /opt/marzgo/scripts/migrate --rollback`.

### Option 2. Manual migration for custom deployments

This replaces a running `dawsh/marznode` container and keeps the same panel entry, port and tags. Stopping the old node drops active connections, so pick a quiet time. The old container stays on the server for rollback. **Keep this shell open until the end**, because later steps use the variables set here.

1️⃣ In the panel, back up the database and write down the node's address, port, connection backend and every inbound tag. Move any Hysteria or sing-box users to Xray first, because Marzgo runs Xray only.

2️⃣ Find the old container name with `docker ps`, put it in the first line, and record its settings.

```sh
old_container=marznode-marznode-1
docker inspect -f '{{json .Config.Env}}' "$old_container"; docker inspect -f '{{json .Mounts}}' "$old_container"
old_restart=$(docker inspect -f '{{.HostConfig.RestartPolicy.Name}}{{if .HostConfig.RestartPolicy.MaximumRetryCount}}:{{.HostConfig.RestartPolicy.MaximumRetryCount}}{{end}}' "$old_container"); echo "restart=$old_restart"
```

Note `SERVICE_PORT`, `SERVICE_ADDRESS`, `INSECURE`, `AUTH_GENERATION_ALGORITHM` and any `XRAY_VLESS_REALITY_FLOW` from the output.

3️⃣ Back up the old image, data and server keys. If the mounts in step 2 show another host folder or the env shows other key paths, use those. The old node is paused while its data is copied, so that it cannot change files during the copy. Proxy traffic freezes for that moment. The step also stops, and deletes its copy, if the data contains anything other than files, folders and links. A compromised container could have planted a device file there that gives access to the host's disk. Remove such an entry from the old data only after you know what created it. Continue only if no line starts with `STOP`.

```sh
backup_dir=$(mktemp -d /root/marzgo-migration.XXXXXXXX) && docker image save -o "$backup_dir/python-image.tar" "$(docker inspect -f '{{.Image}}' "$old_container")" && (
  docker pause "$old_container" || exit
  trap 'docker unpause "$old_container" || exit 1' EXIT
  trap 'exit 1' HUP INT TERM
  cp -a /var/lib/marznode "$backup_dir/data" || exit
  special=$(find "$backup_dir/data" ! -type f ! -type d ! -type l -print) || exit
  [ -z "$special" ] || { echo "Special files in the copy:" "$special" >&2; exit 1; }
) || {
  [ -z "$backup_dir" ] || rm -rf "$backup_dir/data"
  echo "STOP: the data was not copied. Fix the error above and repeat this step." >&2
}
for name in server.cert server.key; do
  docker cp "$old_container:/app/$name" "$backup_dir/$name" && [ -f "$backup_dir/$name" ] && [ ! -L "$backup_dir/$name" ] ||
    { rm -rf "$backup_dir/$name"; echo "STOP: $name is not a regular file in the old container." >&2; }
done; ls -l "$backup_dir"
```

A plaintext node (`INSECURE=true`) can lack the two key files. Then ignore their `STOP` lines and leave the second `install` command out of the step that copies the data.

4️⃣ Install Docker and create the Compose file: do [A 1️⃣](#a-docker-new-node) and [A 2️⃣](#a-docker-new-node) if you haven't yet.

5️⃣ Copy the old data into a new folder `/var/lib/marzgo`, with the old keys so the panel keeps trusting the node.

```sh
install -d -m 0700 /var/lib/marzgo && cp -a "$backup_dir/data/." /var/lib/marzgo/ && install -m 0600 "$backup_dir/server.cert" "$backup_dir/server.key" /var/lib/marzgo/ && chown -hR 10001:10001 /var/lib/marzgo && ls -l /var/lib/marzgo
```

The folder must contain `xray_config.json` and `client.pem` (the panel certificate). Rename them if they have other names.

6️⃣ Write the old node's settings. Change any value that differs from what step 2 showed.

```sh
cat > /opt/marzgo/.env <<'EOF'
MARZGO_DATA_DIR=/var/lib/marzgo
SERVICE_ADDRESS=0.0.0.0
SERVICE_PORT=5566
INSECURE=false
AUTH_GENERATION_ALGORITHM=xxh128
EOF
```

Use `INSECURE=true` only if the old node used the plaintext `grpcio` backend. If the panel's host also runs a node, [a firewall is not enough](OPERATIONS.md#panel-host-also-runs-a-node) to protect a remote node with `INSECURE=true`.

7️⃣ Check while the old node is still running. Continue only on `node preflight passed`, and make sure the tags in `/var/lib/marzgo/xray_config.json` match the ones you wrote down.

```sh
cd /opt/marzgo && docker compose pull && docker compose run --rm --no-deps marznode -check
```

8️⃣ Switch: stop the old node and start Marzgo.

```sh
docker update --restart=no "$old_container" && docker stop "$old_container" && docker compose up -d && sleep 15 && docker compose logs --tail=50 marznode
```

9️⃣ In the panel, wait for the same node to turn healthy. Check that the tags, hosts and services are unchanged, and that an existing user and a new test user can both connect.

🔟 If something is wrong, roll back to the old node:

```sh
cd /opt/marzgo && docker compose rm --stop --force marznode && docker start "$old_container" && docker update --restart="$old_restart" "$old_container"
```

---

## C. No Docker: new node

Marzgo runs as a Linux service under systemd. Install the latest Marzgo release for amd64 or arm64 and the tested Xray version **26.6.27**. Keep this shell open through step 3️⃣ to reuse the architecture settings.

1️⃣ Install the tools and select the release files for this CPU.

```sh
apt-get update -y && apt-get install -y ca-certificates curl unzip nano
case "$(uname -m)" in x86_64) ARCH=amd64 XRAY_ZIP=Xray-linux-64.zip ;; aarch64) ARCH=arm64 XRAY_ZIP=Xray-linux-arm64-v8a.zip ;; *) echo "unsupported CPU"; exit 1 ;; esac
```

2️⃣ Download the latest Marzgo binary into a fresh directory, verify its SHA-256 checksum and install it.

```sh
(
  set -e
  download_dir=$(mktemp -d)
  trap 'rm -rf "$download_dir"' EXIT
  cd "$download_dir"
  release=https://github.com/amirmohamadamini/marzgo/releases/latest/download
  curl -fsSLO "$release/marzgo-linux-$ARCH"
  curl -fsSLO "$release/SHA256SUMS"
  sha256sum --ignore-missing -c SHA256SUMS
  install -m 0755 "marzgo-linux-$ARCH" /usr/local/bin/marzgo
)
```

3️⃣ Download Xray 26.6.27 into a fresh directory, verify its SHA-256 checksum and install it.

```sh
(
  set -e
  download_dir=$(mktemp -d)
  trap 'rm -rf "$download_dir"' EXIT
  cd "$download_dir"
  url="https://github.com/XTLS/Xray-core/releases/download/v26.6.27/$XRAY_ZIP"
  curl -fsSLO "$url"
  curl -fsSLO "$url.dgst"
  echo "$(sed -n 's/^SHA2-256= //p' "$XRAY_ZIP.dgst")  $XRAY_ZIP" | sha256sum -c
  unzip -q "$XRAY_ZIP" -d xray
  install -m 0755 xray/xray /usr/local/bin/xray
  install -d /usr/local/share/xray
  install -m 0644 xray/geoip.dat xray/geosite.dat /usr/local/share/xray/
  xray version
)
```

4️⃣ Copy the panel certificate from Marzneshin (**Settings → Certificate**), paste it here, then save with Ctrl+O, Enter, Ctrl+X.

```sh
nano /root/panel.pem
```

5️⃣ Copy your tagged Xray config to `/root/xray_config.json`, or run the VMess example command in [A, step 4️⃣](#a-docker-new-node) to create it.

6️⃣ Create the `marzgo` user and its data folder.

```sh
id marzgo >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin marzgo
install -d -o marzgo -g marzgo -m 0700 /var/lib/marznode && install -o marzgo -g marzgo -m 0600 /root/xray_config.json /var/lib/marznode/xray_config.json && install -o marzgo -g marzgo -m 0600 /root/panel.pem /var/lib/marznode/client.pem
```

7️⃣ Write the settings file.

```sh
install -d -m 0755 /etc/marzgo && cat > /etc/marzgo/.env <<'EOF'
SERVICE_PORT=5566
XRAY_EXECUTABLE_PATH=/usr/local/bin/xray
XRAY_ASSETS_PATH=/usr/local/share/xray
XRAY_CONFIG_PATH=/var/lib/marznode/xray_config.json
SSL_CLIENT_CERT_FILE=/var/lib/marznode/client.pem
SSL_CERT_FILE=/var/lib/marznode/server.cert
SSL_KEY_FILE=/var/lib/marznode/server.key
SSL_CERT_HOSTS=
XRAY_RESTART_ON_FAILURE=true
XRAY_RESTART_ON_FAILURE_INTERVAL=2
EOF
chown root:marzgo /etc/marzgo/.env && chmod 0640 /etc/marzgo/.env
```

8️⃣ Create the systemd service.

```sh
cat > /etc/systemd/system/marzgo.service <<'EOF'
[Unit]
Description=Marzgo node
After=network-online.target
Wants=network-online.target

[Service]
User=marzgo
Group=marzgo
WorkingDirectory=/etc/marzgo
ExecStart=/usr/local/bin/marzgo
Restart=always
RestartSec=5
AmbientCapabilities=CAP_NET_BIND_SERVICE
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
NoNewPrivileges=true
PrivateTmp=true
PrivateDevices=true
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
```

9️⃣ Check the setup. Continue only when it prints `node preflight passed`.

```sh
cd /etc/marzgo && runuser -u marzgo -- /usr/local/bin/marzgo -check
```

🔟 Start the node and watch the log. The panel port opens about 13 seconds after start.

```sh
systemctl enable --now marzgo && sleep 15 && journalctl -u marzgo -n 50 --no-pager
```

✅ Now [connect the panel](#connect-the-panel).

If your Xray config uses TLS certificates (for example from `/etc/letsencrypt`), the `marzgo` user must be able to read them.

---

## D. No Docker: migrate from Python Marznode

This replaces a running `dawsh/marznode` container with Marzgo as a systemd service, keeping the same panel entry, port and tags. The old container stays on the server for rollback. **Keep this shell open until the end.**

1️⃣ to 3️⃣ Do [B 1️⃣, 2️⃣ and 3️⃣](#b-docker-migrate-from-python-marznode): back up the panel, record the old container and back up its image, data and keys.

4️⃣ Install the verified Marzgo and Xray binaries by following [C, steps 1️⃣ through 3️⃣](#c-no-docker-new-node).

5️⃣ Create the `marzgo` user and copy the old data into a new folder `/var/lib/marzgo`, with the old keys.

```sh
id marzgo >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin marzgo
install -d -m 0700 /var/lib/marzgo && cp -a "$backup_dir/data/." /var/lib/marzgo/ && install -m 0600 "$backup_dir/server.cert" "$backup_dir/server.key" /var/lib/marzgo/ && chown -hR marzgo:marzgo /var/lib/marzgo && ls -l /var/lib/marzgo
```

The folder must contain `xray_config.json` and `client.pem` (the panel certificate). Rename them if they have other names.

6️⃣ Write the old node's settings. Change any value that differs from what B 2️⃣ showed, and add `XRAY_VLESS_REALITY_FLOW` if the old node set it.

```sh
install -d -m 0755 /etc/marzgo && cat > /etc/marzgo/.env <<'EOF'
SERVICE_ADDRESS=0.0.0.0
SERVICE_PORT=5566
INSECURE=false
AUTH_GENERATION_ALGORITHM=xxh128
XRAY_EXECUTABLE_PATH=/usr/local/bin/xray
XRAY_ASSETS_PATH=/usr/local/share/xray
XRAY_CONFIG_PATH=/var/lib/marzgo/xray_config.json
SSL_CLIENT_CERT_FILE=/var/lib/marzgo/client.pem
SSL_CERT_FILE=/var/lib/marzgo/server.cert
SSL_KEY_FILE=/var/lib/marzgo/server.key
SSL_CERT_HOSTS=
XRAY_RESTART_ON_FAILURE=true
XRAY_RESTART_ON_FAILURE_INTERVAL=2
EOF
chown root:marzgo /etc/marzgo/.env && chmod 0640 /etc/marzgo/.env
```

7️⃣ Create the systemd service: do [C 8️⃣](#c-no-docker-new-node).

8️⃣ Check while the old node is still running. Continue only on `node preflight passed`, and make sure the tags in `/var/lib/marzgo/xray_config.json` match the ones you wrote down.

```sh
cd /etc/marzgo && runuser -u marzgo -- /usr/local/bin/marzgo -check
```

9️⃣ Switch: stop the old node and start Marzgo. Then check the panel as in [B 9️⃣](#b-docker-migrate-from-python-marznode).

```sh
docker update --restart=no "$old_container" && docker stop "$old_container" && systemctl enable --now marzgo && sleep 15 && journalctl -u marzgo -n 50 --no-pager
```

🔟 If something is wrong, roll back to the old node:

```sh
systemctl disable --now marzgo && docker start "$old_container" && docker update --restart="$old_restart" "$old_container"
```

---

## Connect the panel

1️⃣ Open TCP **5566** to the panel's IP, and your proxy ports (such as 2086) to clients, in the server firewall and the provider's firewall. If the panel's host also runs a node, read [these two rules](OPERATIONS.md#panel-host-also-runs-a-node) first.

2️⃣ In Marzneshin, go to **Nodes → Add Node**: enter the server IP (`127.0.0.1` if the node runs on the panel's host), **Port** `5566`, **Connection Backend** `grpclib`. It should turn healthy and show your inbound tags.

3️⃣ In **Hosts**, set each new inbound's address to the domain or IP clients use. Add the inbound to a service and the service to a test user.

4️⃣ Import the test user's subscription in a client and open a website through it.

---

## Update

Updating restarts Xray, which drops open connections for a few seconds.

**With Docker:**

```sh
cd /opt/marzgo && docker compose pull && docker compose run --rm --no-deps marznode -check && docker compose up -d
```

To stay on one version, add `MARZGO_IMAGE=amiramini/marzgo:<tag>` to `/opt/marzgo/.env` using a tag listed on [Docker Hub](https://hub.docker.com/r/amiramini/marzgo/tags). For example, use `MARZGO_IMAGE=amiramini/marzgo:0.1.4` once that tag is published. Use `docker compose images` to see the tag in use. To roll back, set the previous tag and run the same command. See the [changelog](CHANGELOG.md).

**Without Docker:**

Back up the installed binary with `cp /usr/local/bin/marzgo /usr/local/bin/marzgo.old`, then repeat [steps 1–2 in section C](#c-no-docker-new-node) to install the latest release. Run the preflight before restarting.

```sh
cd /etc/marzgo && runuser -u marzgo -- /usr/local/bin/marzgo -check && systemctl restart marzgo
```

To roll back, run `install -m 0755 /usr/local/bin/marzgo.old /usr/local/bin/marzgo && systemctl restart marzgo`.

### Move an existing Marzgo checkout to the Docker layout

If your checkout already uses Compose project `marzgo-go`, complete [steps 1–2 in section A](#a-docker-new-node). Copy the checkout's `.env` to `/opt/marzgo/.env` if present and carry over any custom mounts or settings. Keep the existing data path and [prepare its ownership](docs/migration.md#upgrade-an-existing-marzgo-container) if the old image ran as root. Run the Docker update command above to replace the running container with the published image.

---

## Troubleshooting

| Problem | What to check |
| --- | --- |
| Node stays disconnected in the panel | Port 5566 open to the panel? `client.pem` is the full panel certificate? Backend set to `grpclib`? |
| `cannot read this file` in the log | Run the `chown` command from the error line. After `marzneshin node-tls`, see [Marzgo as the local node](OPERATIONS.md#marzgo-as-the-local-node-of-the-panel). |
| Panel shows that the certificate changed | If you expected the change, [compare the fingerprint and accept the certificate](OPERATIONS.md#node-certificate). |
| `-check` fails | Read the error line. Usually a bad JSON config, a missing file or a file the node user can't read. |
| `Xray config test: exit status N` | [Show the reason](#show-why-xray-rejects-a-config) on the node. |
| `Xray exited before API readiness` | Read the `Xray output before startup exit` lines just above it in the node log, for example `address already in use`. |
| Node healthy but clients can't connect | Host address in the panel, proxy port open in the firewall, and the port in the Xray config all match? |
| See the logs | Docker: `cd /opt/marzgo && docker compose logs --tail=100 marznode` · No Docker: `journalctl -u marzgo -n 100 --no-pager` |

### Show why Xray rejects a config

The node log and the panel show only the exit status, because Xray's message can quote your config. To see the message, test the saved file on the node.

> ⚠️ The output may contain keys, passwords or other config values. Don't post it publicly.

**With Docker:**

```sh
cd /opt/marzgo && docker compose run --rm --no-deps -e XRAY_LOCATION_ASSET=/usr/local/lib/xray --entrypoint xray marznode run -test -config /var/lib/marznode/xray_config.json
```

**Without Docker:** after a migration (section D), use `/var/lib/marzgo/xray_config.json`.

```sh
cd /etc/marzgo && runuser -u marzgo -- env XRAY_LOCATION_ASSET=/usr/local/share/xray /usr/local/bin/xray run -test -config /var/lib/marznode/xray_config.json
```

A config that the panel failed to save is not in that file. To test it, put it in a separate `.json` file in the same folder, readable by the node user, and give that path instead.

More detail: [Settings](OPERATIONS.md#compose-settings) · [Xray config and subscriptions](OPERATIONS.md#xray-configuration-and-subscriptions)
