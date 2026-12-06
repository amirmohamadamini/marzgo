# Marzgo

Marzgo is a Go node that connects the Marzneshin panel to Xray. Building and running the node requires no Python. The panel manages users, subscriptions and traffic limits. Marzgo applies those changes to Xray on the node. Choose **[fresh install](docs/installation.md)** for a new node or **[migration](docs/migration.md)** to keep an existing node’s subscriptions and panel entry. To deploy with only Docker and the Docker Hub image, without access to this repository, use **[Deploy from Docker Hub](docs/docker-hub.md)**.

## Get the code

On the Linux node host, use an account with Docker Engine and the Compose plugin. You also need private repository access and a Marzneshin administrator who can manage nodes and certificates. Run the remaining commands from the checkout.

```sh
docker compose version
git clone --branch marzgo https://github.com/amirmohamadamini/marzgo.git
cd marzgo
```

Use GitHub credentials with the HTTPS URL above. For an SSH deploy key, clone `git@github.com:amirmohamadamini/marzgo.git` with the same branch option. An operator with an authenticated checkout can also transfer the tracked source to the node.

## Run the node

1. **Prepare the two input files.** Use your Xray config with a unique tag on each managed inbound. The bundled `xray_config.json` is an editable example using unencrypted VMess on TCP `2086`. In the panel, open **Settings → Certificate** and save the complete public certificate as `panel.pem` outside the checkout. The panel keeps its private key.
2. **Initialize the data directory and start the node.** Substitute paths to your two files below. The helper creates a new directory and refuses to overwrite an existing one. If migrating an existing node, use the next section instead.

```sh
sudo ./scripts/marzgoctl init /var/lib/marznode /absolute/path/to/xray_config.json /absolute/path/to/panel.pem
./scripts/marzgoctl check -p marzgo-go && ./scripts/marzgoctl start -p marzgo-go
docker compose -p marzgo-go logs --tail=50 marznode
```

3. **Connect the panel.** Allow the panel host to reach the node on TCP `53042` and let clients reach the configured proxy ports. In **Nodes → Add Node**, enter the node address, set **Port** to `53042` and **Connection Backend** to **grpclib**. Allow at least 13 seconds for the management listener to start. Marzgo creates its server certificate and key in the data directory.
4. **Create a working subscription.** In **Hosts**, set the discovered inbound’s address to the public hostname clients will use. Assign the inbound to a service and the service to a test user. Import the subscription in a client and open a fresh connection through the proxy.

If Xray reads proxy certificates or other files outside the data directory, mount them at the paths the config references. For another data directory or management port, set `MARZGO_DATA_DIR` or `SERVICE_PORT` in the checkout’s `.env` before starting. The [settings table](OPERATIONS.md#compose-settings) covers custom paths and plaintext deployments.

## Migrate an existing Python node

**Keep the original panel entry and Xray tags.** The panel removes missing inbounds during discovery and can drop their host and service associations. Use this procedure for an Xray-only node. Move any sing-box or Hysteria users to working Xray inbounds first.

### 1. Prepare while the old node serves

- Back up the panel database and record the backend name, exact inbound tags and their host/service assignments.
- On the node, identify the **old node container**, image ID and restart policy. Save its image, original deployment files, mounted data, Xray source and certificates in private storage. Some Python images keep their server keypair inside the container. [Inspection and backup commands](OPERATIONS.md#1-record-the-live-configuration-and-make-backups)
- Copy the backed-up data to a separate directory such as `/var/lib/marzgo`. Put the original source at `xray_config.json`. For mutual TLS, copy the existing server certificate, private key and trusted panel certificate to `server.cert`, `server.key` and `client.pem` or configure their actual paths. The container runs as UID and GID `10001`. Grant it write access to the staged directory and read access to its credentials. Retain all additional Xray mounts. [Staging commands](OPERATIONS.md#2-stage-go-alongside-the-old-project)
- Set `MARZGO_DATA_DIR=/var/lib/marzgo` in the new checkout’s `.env`. Match the live `SERVICE_PORT`, `SERVICE_ADDRESS`, `INSECURE`, `AUTH_GENERATION_ALGORITHM` and any custom REALITY flow. For example, a node on port `5566` must keep that port. A localhost plaintext node must retain its loopback bind and `grpcio` mode.

Choose a Compose project name different from the original node’s project. The examples use `marzgo-go`. Pull the published image (`amiramini/marzgo` on Docker Hub) and validate the inputs with the original node still running:

```sh
./scripts/marzgoctl check -p marzgo-go
```

Continue after `node preflight passed`. Compare the candidate’s **exact** backend name and tags with the saved panel inventory. An inbound count alone cannot detect renames. To verify the actual discovery reply, rehearse on an isolated panel entry with separate data and unused listener ports. Compose uses host networking, so a different project name alone cannot isolate ports.

### 2. Switch during a maintenance window

The switch closes active proxy connections. Pause automation that starts the old service. Set `old_container` to the actual name shown by `docker ps` and keep this shell open for rollback. Use the same Compose project and options on every candidate command. For extra mounts, for example, append `-f compose.yml -f site.yml` to both helper commands and use the same files for logs and rollback.

```sh
old_container=REPLACE_WITH_OLD_NODE_CONTAINER
old_restart=$(docker inspect -f '{{.HostConfig.RestartPolicy.Name}}{{if .HostConfig.RestartPolicy.MaximumRetryCount}}:{{.HostConfig.RestartPolicy.MaximumRetryCount}}{{end}}' "$old_container")
docker update --restart=no "$old_container" &&
  docker stop "$old_container" &&
  ./scripts/marzgoctl start -p marzgo-go
docker compose -p marzgo-go logs --tail=50 marznode
```

### 3. Verify with a real user

Wait for the existing panel entry to reconnect and send its full user snapshot. Check the original tags, host addresses and service assignments. Test a **fresh connection** with an existing subscription, then create a test user assigned to this node and connect. For the quota-reset case, reset an exhausted test account and reconnect with its existing subscription. Confirm its traffic increases in the panel. A healthy status alone only proves management connectivity.

If a new or reset user still fails while existing clients work, record the username, inbound tag, time and node logs **before restarting**. A full snapshot can restore access and erase evidence of the missed update. Avoid sharing credentials or subscription links.

## Rollback

From the same shell and checkout, stop the Go container and return to the original container and restart policy:

```sh
docker compose -p marzgo-go rm --stop --force marznode &&
  docker start "$old_container" &&
  docker update --restart="$old_restart" "$old_container"
```

Verify panel health, inventory and a fresh client connection. Re-enable the original deployment automation. If discovery already removed host or service associations, recover those from the panel backup. For a missing original container or a rollback using the historical checkout, see [rollback options](OPERATIONS.md#rollback).

## Xray configuration and subscriptions

Marzgo supports tagged VLESS, VMess, Trojan and classic Shadowsocks inbounds. For transport details, config reloads, credential compatibility, logs, traffic accounting and direct execution, see the [operator reference](OPERATIONS.md#xray-configuration-and-subscriptions). Architecture and test results are in [the Go port notes](GO-REWRITE.md).
