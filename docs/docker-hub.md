# Deploy Marzgo with Docker

This is the default way to run Marzgo, and the [README](../README.md) summarizes it. This guide needs only Docker and the public image [`amiramini/marzgo`](https://hub.docker.com/r/amiramini/marzgo). It does not need access to the Git repository. The image runs on amd64 and arm64 hosts.

Everything lives in two places on the node:

- `/opt/marzgo` holds `compose.yml` and `.env`.
- The data directory (`/var/lib/marznode` for a new node) holds the Xray config, the panel certificate and the node's management keys. It is mounted into the container at `/var/lib/marznode`.

Run all commands in a root shell (`sudo -i`). Then pick one:

- [New node](#new-node)
- [Migrate from the Python Marznode](#migrate-from-the-python-marznode)
- [Move an existing Marzgo checkout to this layout](#move-an-existing-marzgo-checkout-to-this-layout)
- [Update, pin or roll back](#update-pin-or-roll-back)

## Shared setup

### Install Docker

Skip this if `docker compose version` already works.

```sh
apt-get update
apt-get install -y ca-certificates curl nano
curl -fsSL https://get.docker.com -o /tmp/get-docker.sh && sh /tmp/get-docker.sh
systemctl enable --now docker
docker compose version
```

### Create the Compose file

This is the same service definition the repository uses. The values in `${...}` come from `/opt/marzgo/.env`, and the defaults apply when a value is missing.

```sh
mkdir -p /opt/marzgo && cd /opt/marzgo
cat > compose.yml <<'EOF'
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
      DEBUG: ${DEBUG:-false}
    volumes:
      - ${MARZGO_DATA_DIR:-/var/lib/marznode}:/var/lib/marznode
EOF
```

The Compose project is named `marzgo-go`, so every `docker compose` command below works from `/opt/marzgo` without `-p`.

## New node

### 1. Save the panel's public certificate

In Marzneshin, open **Settings → Certificate** and copy the whole public certificate, including the `BEGIN CERTIFICATE` and `END CERTIFICATE` lines. Paste it into the file below, then save with Ctrl+O, Enter and Ctrl+X. The panel keeps its private key.

```sh
umask 077
nano /root/panel.pem
```

### 2. Prepare the Xray config

Use your own Xray config, or start from this minimal example: VMess over plain TCP on port `2086`. Every inbound you want the panel to manage needs a unique `tag`.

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

If the config references files outside the data directory, such as TLS certificates, mount them into the container and make them readable by UID `10001`. [Configuration details](../OPERATIONS.md#xray-configuration-and-subscriptions)

### 3. Create the data directory

The container runs as UID and GID `10001`, so it must own the data directory. Use a new, empty directory.

```sh
install -d -o 10001 -g 10001 -m 0700 /var/lib/marznode
install -o 10001 -g 10001 -m 0600 /root/xray_config.json /var/lib/marznode/xray_config.json
install -o 10001 -g 10001 -m 0600 /root/panel.pem /var/lib/marznode/client.pem
```

### 4. Choose the management port

The panel connects to this port. This example uses `5566`.

```sh
printf '%s\n' 'SERVICE_PORT=5566' > /opt/marzgo/.env
```

Allow TCP `5566` from the panel host in the node firewall and in any provider firewall. Also allow clients to reach your proxy ports, for example TCP `2086` for the example config. The container uses host networking.

### 5. Check and start

```sh
cd /opt/marzgo
docker compose pull
docker compose run --rm --no-deps marznode -check
docker compose up -d
docker compose logs --tail=50 marznode
```

The check validates the config and the TLS files without starting the node. Continue only after it prints `node preflight passed`. On first start, Marzgo creates its server certificate and key in `/var/lib/marznode`. Allow at least 13 seconds before the management port opens.

### 6. Connect the panel and test

1. In **Nodes → Add Node**, enter the node's address and set **Port** to `5566` and **Connection Backend** to `grpclib`. The node should become healthy and show your inbound tags.
2. In **Hosts**, set the discovered inbound's address to the hostname or IP that clients use.
3. Assign the inbound to a service and the service to a test user.
4. Import that user's subscription in a client and open a page through a fresh proxy connection.

If the node stays disconnected, check the logs, the panel certificate and the firewall for TCP `5566`.

## Migrate from the Python Marznode

This replaces a running Python node, such as a `dawsh/marznode:latest` container with host networking on port `5566`, while keeping the **same panel entry, address and inbound tags**. The panel removes inbound tags that disappear, along with their host and service settings, so do not rename tags. Stopping the old node closes active proxy connections, so plan a maintenance window. The Python container is kept for rollback.

### 1. Record and back up

In the panel, record the node's address, port, connection backend, exact inbound tags and each tag's host and service assignments. Back up the panel database. Move any sing-box or Hysteria users to Xray inbounds first: Marzgo runs Xray only.

On the node, find the Python container and record its settings. Keep this shell open until you are done, because the rollback uses these variables.

```sh
docker ps
old_container=REPLACE_WITH_THE_PYTHON_CONTAINER
docker inspect --format 'Image={{.Config.Image}} WorkDir={{.Config.WorkingDir}} Restart={{json .HostConfig.RestartPolicy}}' "$old_container"
docker inspect --format '{{json .Mounts}}' "$old_container"
docker inspect --format '{{json .Config.Env}}' "$old_container"
old_restart=$(docker inspect -f '{{.HostConfig.RestartPolicy.Name}}{{if .HostConfig.RestartPolicy.MaximumRetryCount}}:{{.HostConfig.RestartPolicy.MaximumRetryCount}}{{end}}' "$old_container")
```

Save the old image and data. These commands assume the old container mounts `/var/lib/marznode` from the host and keeps its keys in `/app`; substitute the paths shown by `docker inspect`.

```sh
backup_dir=$(mktemp -d /root/marzgo-migration.XXXXXXXX)
docker image save -o "$backup_dir/python-image.tar" "$(docker inspect --format '{{.Image}}' "$old_container")"
cp -a /var/lib/marznode "$backup_dir/data"
docker cp "$old_container:/app/server.cert" "$backup_dir/server.cert"
docker cp "$old_container:/app/server.key" "$backup_dir/server.key"
```

### 2. Stage a separate data directory

Copy the data into a new directory so the Python node keeps its own. If `/var/lib/marzgo` already exists, pick another path and use it below and in `MARZGO_DATA_DIR`. The Xray config must end up at `/var/lib/marzgo/xray_config.json`, and the panel's public certificate at `client.pem`. Reusing the old `server.cert` and `server.key` keeps the panel's trust in the node unchanged.

```sh
install -d -m 0700 /var/lib/marzgo
cp -a "$backup_dir/data/." /var/lib/marzgo/
install -m 0600 "$backup_dir/server.cert" "$backup_dir/server.key" /var/lib/marzgo/
ls -l /var/lib/marzgo
chown -hR 10001:10001 /var/lib/marzgo
```

If the config or panel certificate has a different file name, rename it to `xray_config.json` or `client.pem`. If you need a fresh copy of the panel certificate, export it from **Settings → Certificate**. If the config references files outside the data directory, mount them into the container and make them readable by UID `10001`.

### 3. Match the old node's settings

Do the [shared setup](#shared-setup) if you haven't yet. Then write `.env` with the old node's values from `docker inspect`. This example is for a TLS (`grpclib`) node on all interfaces with the default credential algorithm.

```sh
cat > /opt/marzgo/.env <<'EOF'
MARZGO_DATA_DIR=/var/lib/marzgo
SERVICE_ADDRESS=0.0.0.0
SERVICE_PORT=5566
INSECURE=false
AUTH_GENERATION_ALGORITHM=xxh128
EOF
```

Use `INSECURE=true` only if the old node ran plaintext `grpcio`, and then keep its bind address. Copy any custom `XRAY_VLESS_REALITY_FLOW` or certificate paths too.

### 4. Check while the Python node still serves

```sh
cd /opt/marzgo
docker compose pull
docker compose run --rm --no-deps marznode -check
```

Continue only after `node preflight passed`. The image bundles Xray **26.11.9**. Compare the inbound tags in `/var/lib/marzgo/xray_config.json` with the ones you recorded; the inbound count in the preflight output cannot catch a renamed tag.

### 5. Switch

Pause any automation that could start the old node. Then turn off its restart policy, stop it and start Marzgo:

```sh
docker update --restart=no "$old_container" &&
  docker stop "$old_container" &&
  docker compose up -d
docker compose logs --tail=50 marznode
```

Wait for the same panel entry to reconnect on `5566` and become healthy. Then check that:

- the original tags and their host and service assignments are unchanged,
- an existing subscription opens a fresh connection on every transport in use,
- a newly assigned test user can connect and their traffic increases in the panel.

If a new or reset user fails, save the username, tag, time and `docker compose logs` output **before** restarting anything. A restart sends a full user snapshot that can hide the original failure.

### 6. Roll back if needed

From `/opt/marzgo`, in the same shell:

```sh
docker compose rm --stop --force marznode &&
  docker start "$old_container" &&
  docker update --restart="$old_restart" "$old_container"
docker logs --tail=50 "$old_container"
```

The staged data in `/var/lib/marzgo` stays on disk. If the panel already removed host or service assignments, restore them from the panel backup after the old node is healthy again. If the old container is gone, load the saved image with `docker image load -i "$backup_dir/python-image.tar"` and recreate it from your old deployment files.

## Move an existing Marzgo checkout to this layout

For a node already running Marzgo from a Git checkout with Compose project `marzgo-go`, such as `/root/marzgo`. The data directory stays where it is. Only the deployment files move.

```sh
cd /opt/marzgo   # after the shared setup
cp /root/marzgo/.env /opt/marzgo/.env
docker compose pull
docker compose run --rm --no-deps marznode -check
docker compose up -d
```

`up -d` replaces the running `marzgo-go` container, which restarts Xray and closes open proxy connections. If the data directory is not yet owned by UID `10001`, follow the [ownership step](migration.md#upgrade-an-existing-marzgo-container) first. After this, the checkout is no longer needed on the node.

## Update, pin or roll back

Every update restarts Xray and closes open proxy connections.

```sh
cd /opt/marzgo
docker compose pull
docker compose run --rm --no-deps marznode -check
docker compose up -d
```

`latest` follows the newest tested build. To stay on one build, add a tag from [Docker Hub](https://hub.docker.com/r/amiramini/marzgo/tags) to `.env`, for example `MARZGO_IMAGE=amiramini/marzgo:sha-049d55b`. To roll back, set `MARZGO_IMAGE` to the previous tag and run the same commands. Find the tag that is running now with `docker compose images`.
