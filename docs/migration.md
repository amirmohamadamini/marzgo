# Migrate an existing Python Marznode to Go

This example replaces a Python service named `marznode`, running `dawsh/marznode:latest` with host networking and a management listener on TCP **5566**. Keep the same Marzneshin panel entry, address, connection backend and inbound tags. The panel keeps its database and sends the Go node its users after reconnecting. Plan a maintenance window because stopping the old node closes active proxy connections. The launcher downloads the migration files automatically. For the default setup using the published Docker image, follow the [Docker migration guide](../INSTALL.md#b-docker-migrate-from-python-marznode).

## Interactive migration

For a running standard host-network `dawsh/marznode` container with `/var/lib/marznode` bind-mounted, run on the Linux node host. Python 3.8+, Docker and Docker Compose v2 are required. The script expects one bind mount, Xray only, strict JSON and settings visible in Docker’s environment. Use the manual steps for additional mounts, internal dotenv overrides or remapped container UIDs.

Back up the panel database, record the exact tags and associations, and pause config edits and deployment automation. Both `/opt/marzgo` and `/var/lib/marzgo` must be absent.

### Option 1. Run from Bash

This runs the [launcher](../migrate.sh) and code from the current `marzgo` branch as root. It requires curl and tar and uses sudo if needed.

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/amirmohamadamini/marzgo/marzgo/migrate.sh)
```

The script detects the running Python node automatically. If it finds several, choose one by number. The launcher removes its temporary checkout on exit.

### Option 2. Run from a checkout

Clone outside the destination and review the files before running them. Replace `OLD_CONTAINER` with the Python container name.

```sh
git clone --branch marzgo https://github.com/amirmohamadamini/marzgo.git marzgo-migration
cd marzgo-migration
docker ps
sudo scripts/migrate OLD_CONTAINER
```

### Verify and switch

The script stages fresh `/opt/marzgo` and `/var/lib/marzgo` directories and keeps a private backup under `/root/marzgo-migration.*`. It pauses the Python container while it copies the data, so that a compromised container cannot swap files during the copy. Proxy traffic freezes for that moment and then continues. It runs preflight while the Python node is serving. Check the displayed inbound tags and settings against your records, confirm the panel backup, and type `SWITCH` when prompted. Any other answer cancels and removes staging while keeping the backup. Before stopping Python, the script rechecks the image, container settings, Xray config and management files. Keep edits and certificate renewal paused throughout the switch.

The script attempts rollback if startup fails, the container exits or restarts, or the management port is unreachable at the 15-second check. After switching, verify panel health, tag associations and fresh proxy connections for existing and newly assigned users. The startup check cannot verify panel health. Retain the backup and original container through verification. To roll back with the saved local script, run

```sh
sudo python3 /opt/marzgo/scripts/migrate --rollback
```

A dropped SSH session does not interrupt the switch: the script finishes it, or restores Python if Marzgo fails to start. Reconnect after about 30 seconds and check `docker ps`. If the script is killed another way after the rollback command appears, check which container is running and use the same rollback command to restore Python. If rollback fails, keep `/opt/marzgo/rollback.json`, correct the reported problem and retry. A completed rollback keeps the staged directories. Inspect them before planning another migration. Protect the backup because it contains Docker environment settings and may contain private keys.

The manual procedure below remains available for custom deployments or when you need to perform each step yourself.

## Upgrade an existing Marzgo container

Marzgo now ships as the published image `amiramini/marzgo` on Docker Hub instead of being built on the node. Pull the current checkout first so its Compose file names that image; `marzgoctl check` then pulls it. The image runs as UID and GID `10001`. If your existing image ran as root, back up the mounted data, pause edits and stop the old service before changing ownership. Run these commands from the existing checkout with its usual Compose options. Substitute your effective `MARZGO_DATA_DIR` when it differs from the default. With UID remapping, use the host IDs mapped to container UID and GID `10001`.

```sh
git pull --ff-only
docker compose stop marznode
sudo chown -hR 10001:10001 /var/lib/marznode
sudo chmod 0700 /var/lib/marznode
./scripts/marzgoctl check && ./scripts/marzgoctl start
```

If the data directory already belongs to `10001`, skip the `stop`, `chown` and `chmod` lines so the old container keeps serving until `start` replaces it.

For any additional mounts, grant the container user access to the config, certificate and key files and their mounted parent directories. The config directory and any directory where Marzgo generates management keys must be writable. Keep keys private and ensure any renewal job preserves the container's read access.

## 1️⃣ Record the live node

In **Nodes**, open the existing entry for this host and record its current address, management port and connection backend. Record the Xray backend name, exact inbound tags and each tag’s host and service assignments. Marzneshin removes tags that disappear during discovery, along with their associations. Move any sing-box or Hysteria users to working Xray inbounds and verify their connections before proceeding.

On the node host, use `docker ps` to identify the running Python container. Use its actual container name or ID below.

```sh
docker ps
old_container=REPLACE_WITH_THE_PYTHON_CONTAINER
docker inspect --format 'Image={{.Config.Image}} ID={{.Image}} WorkDir={{.Config.WorkingDir}} Restart={{json .HostConfig.RestartPolicy}}' "$old_container"
docker inspect --format '{{json .Mounts}}' "$old_container"
old_restart=$(docker inspect -f '{{.HostConfig.RestartPolicy.Name}}{{if .HostConfig.RestartPolicy.MaximumRetryCount}}:{{.HostConfig.RestartPolicy.MaximumRetryCount}}{{end}}' "$old_container")
```

Keep this shell open through verification so `old_container` and `old_restart` are available for rollback.

## 2️⃣ Back up the panel and Python deployment

Back up the panel database using the procedure for your database engine. Pause Xray config edits and save the old deployment files, effective environment, Xray source, mounted data, proxy certificates and management credentials. Keep this backup private and outside the checkout.

The copy below assumes the old container mounts `/var/lib/marznode` from the same host path. Substitute the host path from `docker inspect` and back up any other mounts separately. The container is paused during the copy so that it cannot change files meanwhile, which freezes proxy traffic briefly. Pause it for other mounts too, and check their copies in the same way. The step also stops, and deletes its copy, if the data contains anything other than files, folders and links. A compromised container could have planted a device file there that gives access to the host’s disk. Remove such an entry from the old data only after you know what created it. Continue only if no line starts with `STOP`.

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

## 3️⃣ Stage a separate Go checkout and data directory

Use the Linux node host and an account with Docker Compose. The checkout supplies the Compose file and helper; the Go node itself runs from the published Docker Hub image `amiramini/marzgo`, so nothing is compiled on the host. Use a new checkout directory and keep the original Python deployment available.

```sh
git clone --branch marzgo https://github.com/amirmohamadamini/marzgo.git marzgo-go
cd marzgo-go
sudo mkdir -m 0750 /var/lib/marzgo &&
  sudo cp -a "$backup_dir/data/." /var/lib/marzgo/
```

If `/var/lib/marzgo` already exists, choose a new path and substitute it in the staging commands above, the certificate installation below, and the `MARZGO_DATA_DIR` setting. With the default Compose file, the staged source must be `/var/lib/marzgo/xray_config.json`. Use the live Xray source from your backup. The host data directory appears inside the container at `/var/lib/marznode`. Recreate any additional mounts at the paths the source references, including proxy TLS certificate and key files. Use the same Compose override files in every command for the new project.

## 4️⃣ Carry over the management certificates

For **grpclib** with mutual TLS, put the existing node server certificate and private key at `/var/lib/marzgo/server.cert` and `/var/lib/marzgo/server.key`. Set the key to mode `0600`. Preserve the trusted panel client certificate as `/var/lib/marzgo/client.pem`. If you need a new copy of that public certificate, export it from **Settings → Certificate** in the existing panel. The panel keeps its private key.

The old example sets `SSL_CERT_FILE=./server.cert` and `SSL_KEY_FILE=./server.key`, so resolve those paths against the working directory from `docker inspect`. If the files are in the container’s writable layer, copy them out before recreating or removing it. These commands assume its working directory is `/app`. They install the files only if both are regular files, because a link in the container could point to another file on the host.

```sh
docker cp "$old_container:/app/server.cert" "$backup_dir/server.cert" &&
  docker cp "$old_container:/app/server.key" "$backup_dir/server.key" &&
  [ -f "$backup_dir/server.cert" ] && [ ! -L "$backup_dir/server.cert" ] &&
  [ -f "$backup_dir/server.key" ] && [ ! -L "$backup_dir/server.key" ] &&
  chmod 0600 "$backup_dir/server.key" &&
  sudo install -o 10001 -g 10001 -m 0600 "$backup_dir/server.cert" "$backup_dir/server.key" /var/lib/marzgo/ ||
  echo "STOP: server.cert and server.key must be regular files. Nothing was installed." >&2
```

For an existing **grpcio** plaintext deployment, retain the live bind address and plaintext mode. Keep access restricted to the existing trusted network path.

## 5️⃣ Match the live listener on port 5566

For a TLS deployment already listening on all interfaces with the default credential algorithm, use this `.env` in the Go checkout.

```dotenv
MARZGO_DATA_DIR=/var/lib/marzgo
SERVICE_ADDRESS=0.0.0.0
SERVICE_PORT=5566
INSECURE=false
AUTH_GENERATION_ALGORITHM=xxh128
```

Set `SERVICE_ADDRESS` to the live address if it differs. Use `INSECURE=true` only for the existing plaintext `grpcio` setup. If the panel's host also runs a node, [a firewall is not enough](../OPERATIONS.md#panel-host-also-runs-a-node) to protect a remote node in that mode. Match the old node’s effective credential algorithm and preserve any custom `XRAY_VLESS_REALITY_FLOW`. Carry over custom management certificate paths if you use them instead of the default names. See the [Compose settings](../OPERATIONS.md#compose-settings).

## 6️⃣ Pull and preflight while Python is serving

Give the container user access to the staged copy. These Linux host commands assume a Docker Engine with no UID remapping.

```sh
sudo chown -hR 10001:10001 /var/lib/marzgo
sudo chmod 0700 /var/lib/marzgo
```

For extra mounts, grant UID `10001` search access to mounted parent directories and read access to configs, certificates and keys. Keep private keys owner-only where possible. If a separate service renews proxy TLS files, arrange for renewed files to be readable by the same container user.

Use a different Compose project name from the Python deployment. This example uses `marzgo-go`. The check pulls `amiramini/marzgo:latest` for the host's CPU (amd64 or arm64). To pin a release, add `MARZGO_IMAGE=amiramini/marzgo:<tag>` to `.env`.

```sh
./scripts/marzgoctl check -p marzgo-go
```

Wait for `node preflight passed`. The published Go image bundles Xray **26.6.27**. The old example installed **1.8.21** manually. Preflight checks your staged source with the bundled version. Compare the staged config’s exact managed inbound tags with the inventory you recorded. The preflight’s inbound count cannot identify renames. Compose uses host networking. If you rehearse with a running Go node, use separate data, an isolated panel entry and unused management and proxy ports.

## 7️⃣ Switch the node and test existing subscriptions

During the maintenance window, pause any automation that starts the old Python node, including commands that start its entire Compose project. Disable the old container’s restart policy, then stop only that container. Keep it available for rollback.

```sh
docker update --restart=no "$old_container" &&
  docker stop "$old_container" &&
  ./scripts/marzgoctl start -p marzgo-go
docker compose -p marzgo-go logs --tail=50 marznode
```

Wait for the existing node entry to reconnect on **5566** and become healthy. Confirm its original Xray tags, hosts and service assignments. Open a fresh proxy connection with an existing subscription for each transport in use. Test a newly assigned user and confirm traffic increases in the panel. If you use quotas, reset an exhausted test account and reconnect with its existing subscription. If a newly assigned or reset user fails, record the username, inbound tag, time and node logs before restarting. A restart triggers a full snapshot that can hide the original failure. Once the cutover passes, keep the old node excluded from automatic starts.

## 8️⃣ Roll back if verification fails

From the Go checkout and the same shell, remove the Go container so it releases its ports. Start the retained Python container and restore its previous restart policy. The staged Go data stays on disk.

```sh
docker compose -p marzgo-go rm --stop --force marznode &&
  docker start "$old_container" &&
  docker update --restart="$old_restart" "$old_container"
docker logs --tail=50 "$old_container"
```

Confirm the existing panel entry is healthy again and test a fresh connection with an existing subscription. If discovery removed associations, recover the affected records from the panel backup after the original node is back. Re-enable the original startup automation after verification. If the Python container is gone, follow the [operator rollback instructions](../OPERATIONS.md#rollback) to restore it from the saved deployment and image.
