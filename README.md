# Marzgo

[![Checks](https://github.com/amirmohamadamini/marzgo/actions/workflows/checks.yml/badge.svg?branch=marzgo)](https://github.com/amirmohamadamini/marzgo/actions/workflows/checks.yml)
[![Docker Pulls](https://img.shields.io/docker/pulls/amiramini/marzgo)](https://hub.docker.com/r/amiramini/marzgo)
[![Docker Image Size](https://img.shields.io/docker/image-size/amiramini/marzgo?sort=semver)](https://hub.docker.com/r/amiramini/marzgo)
[![Go version](https://img.shields.io/github/go-mod/go-version/amirmohamadamini/marzgo/marzgo)](go.mod)

Marzgo is a Go node that connects the Marzneshin panel to Xray. The panel manages users, subscriptions and traffic limits. Marzgo applies those changes to Xray on the node. The node needs no Python.

**New here? Follow the [step-by-step install guide](INSTALL.md).** It has short copy-paste steps for a new node or a migration, with Docker or without Docker.

The default way to run Marzgo is **Docker with the published image [`amiramini/marzgo`](https://hub.docker.com/r/amiramini/marzgo)** (amd64 and arm64). The node host needs only Docker and two small files, not a copy of this repository. Pick one:

- **[New node](#install-a-new-node)** for a fresh host.
- **[Migrate from the Python Marznode](#migrate-from-the-python-marznode)** to keep an existing node's panel entry, inbound tags and subscriptions.
- **[Update, pin or roll back](INSTALL.md#update)** for a node that already runs Marzgo.

The [Docker walkthrough](INSTALL.md#a-docker-new-node) has all the setup commands.

## Layout on the node

Run every command in a root shell (`sudo -i`).

- `/opt/marzgo` holds `compose.yml` and `.env`. The Compose project is named `marzgo-go`, so `docker compose` commands run from `/opt/marzgo` need no `-p`.
- The data directory (`/var/lib/marznode` for a new node) holds the Xray config, the panel certificate (`client.pem`) and the node's management keys. The container mounts it at `/var/lib/marznode` and runs as UID and GID `10001`.

First [install Docker and create `/opt/marzgo/compose.yml`](INSTALL.md#a-docker-new-node). Skip the Docker install if `docker compose version` already works.

## Install a new node

1. **Save the panel certificate.** In Marzneshin, open **Settings → Certificate** and save the complete public certificate as `/root/panel.pem`. The panel keeps its private key.
2. **Prepare the Xray config** at `/root/xray_config.json`. Give every inbound the panel should manage a unique `tag`. See step 4 of the [Docker walkthrough](INSTALL.md#a-docker-new-node) for a minimal VMess example.
3. **Create the data directory, choose the management port, check and start.** This example uses port `5566`.

```sh
install -d -o 10001 -g 10001 -m 0700 /var/lib/marznode
install -o 10001 -g 10001 -m 0600 /root/xray_config.json /var/lib/marznode/xray_config.json
install -o 10001 -g 10001 -m 0600 /root/panel.pem /var/lib/marznode/client.pem
printf '%s\n' 'SERVICE_PORT=5566' > /opt/marzgo/.env
cd /opt/marzgo
docker compose pull
docker compose run --rm --no-deps marznode -check
docker compose up -d
docker compose logs --tail=50 marznode
```

Continue only after the check prints `node preflight passed`. On first start, Marzgo creates its server certificate and key in the data directory. Allow at least 13 seconds before the management port opens.

4. **Connect the panel.** Allow the panel host to reach TCP `5566` and clients to reach your proxy ports. In **Nodes → Add Node**, enter the node address, set **Port** to `5566` and **Connection Backend** to **grpclib**.
5. **Test a subscription.** In **Hosts**, set the discovered inbound's address to the hostname clients use. Assign the inbound to a service and the service to a test user, then open a fresh connection through that user's subscription.

If Xray reads proxy certificates or other files outside the data directory, mount them into the container and make them readable by UID `10001`. Other settings, such as a plaintext `grpcio` listener, are in the [settings table](OPERATIONS.md#compose-settings).

## Migrate from the Python Marznode

**Keep the original panel entry, address and Xray tags.** The panel removes inbound tags that disappear during discovery, together with their host and service assignments. Marzgo runs Xray only, so move any sing-box or Hysteria users to Xray inbounds first. Stopping the old node closes active proxy connections, so plan a maintenance window. The Python container stays on the host for rollback.

For a standard Docker node, run `sudo scripts/migrate OLD_CONTAINER` from a fresh checkout. Read the [interactive migration guide](docs/migration.md#interactive-migration) for prerequisites and rollback.

For manual steps, follow [Migrate from the Python Marznode](INSTALL.md#b-docker-migrate-from-python-marznode) for the full procedure.

1. **Record and back up.** Back up the panel database and record the node's port, connection backend, exact inbound tags and their host and service assignments. On the node, record the old container's name, restart policy, mounts and environment, then save its image, data and server keypair.
2. **Stage a separate data directory**, such as `/var/lib/marzgo`, with `xray_config.json`, `client.pem` and the old `server.cert` and `server.key`, owned by UID `10001`.
3. **Match the old settings** in `/opt/marzgo/.env`: `MARZGO_DATA_DIR`, `SERVICE_ADDRESS`, `SERVICE_PORT`, `INSECURE`, `AUTH_GENERATION_ALGORITHM` and any custom `XRAY_VLESS_REALITY_FLOW`. A node on port `5566` must keep `5566`. A localhost plaintext node must keep its loopback bind and `INSECURE=true`.
4. **Check while the old node still serves**, then compare the exact tags in the staged config with your record. The inbound count cannot catch a renamed tag.

```sh
cd /opt/marzgo
docker compose pull
docker compose run --rm --no-deps marznode -check
```

5. **Switch.** Pause any automation that starts the old node. In the shell where `old_container` and `old_restart` are set from step 1:

```sh
docker update --restart=no "$old_container" &&
  docker stop "$old_container" &&
  docker compose up -d
docker compose logs --tail=50 marznode
```

6. **Verify with real users.** Wait for the same panel entry to reconnect. Check the original tags, hosts and services, open a fresh connection with an existing subscription on every transport in use, and confirm a newly assigned test user connects and its traffic increases. If a new or reset user fails, save the username, tag, time and logs **before** restarting anything, because a restart sends a full user snapshot that can hide the failure.

### Roll back

From `/opt/marzgo`, in the same shell:

```sh
docker compose rm --stop --force marznode &&
  docker start "$old_container" &&
  docker update --restart="$old_restart" "$old_container"
```

Verify panel health, inventory and a fresh client connection. If discovery already removed host or service assignments, restore them from the panel backup. For a missing old container, see [rollback options](OPERATIONS.md#rollback).

## Run from a source checkout

To build the image yourself or use the `marzgoctl` helper from a Git checkout, follow the checkout-based [installation](docs/installation.md) and [migration](docs/migration.md) guides. An existing checkout-based node can [move to the Docker layout](INSTALL.md#move-an-existing-marzgo-checkout-to-the-docker-layout) and keep its existing data path.

## Xray configuration and subscriptions

Marzgo supports tagged VLESS, VMess, Trojan and classic Shadowsocks inbounds. For transport details, config reloads, credential compatibility, logs, traffic accounting and direct execution, see the [operator reference](OPERATIONS.md#xray-configuration-and-subscriptions). Architecture and test results are in [the Go port notes](GO-REWRITE.md).

## Contributing and support

Bug reports and pull requests are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md) first, and report security problems privately as described in [SECURITY.md](SECURITY.md). Everyone taking part follows the [code of conduct](CODE_OF_CONDUCT.md).
