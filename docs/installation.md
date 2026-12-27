# Install Marzgo on Ubuntu or Debian

This guide connects a fresh Linux node to an existing Marzneshin panel using a Git checkout and the `marzgoctl` helper. The panel connects to TCP `5566`. Clients connect to the proxy port in your Xray configuration. Run the node commands in a root shell (`sudo -i`). For the default setup using the published Docker image, follow the [Docker install guide](../INSTALL.md#a-docker-new-node).

## 1️⃣ Install Docker Engine and Compose

If Docker Engine and the Compose plugin are already installed, continue to step 2. On a fresh host, run the Docker installation script from the official Docker site.

```sh
apt-get update
apt-get install -y ca-certificates curl git nano
(
  set -e
  download_dir=$(mktemp -d)
  trap 'rm -rf "$download_dir"' EXIT
  curl -fsSL https://get.docker.com -o "$download_dir/get-docker.sh"
  sh "$download_dir/get-docker.sh"
)
systemctl enable --now docker
docker info >/dev/null
docker compose version
```

## 2️⃣ Get the deployment files

The node runs the published image `amiramini/marzgo` from Docker Hub, so the host does not compile anything. The checkout supplies the Compose file, the `marzgoctl` helper and an example Xray config. Run the remaining shell commands from `/root/marzgo`.

```sh
git clone --branch marzgo https://github.com/amirmohamadamini/marzgo.git /root/marzgo
cd /root/marzgo
```

## 3️⃣ Copy the panel’s public certificate

In Marzneshin, open **Settings → Certificate**. Copy the entire public certificate, including the `BEGIN CERTIFICATE` and `END CERTIFICATE` lines. On the node, open the file below, paste the certificate, then press Ctrl+O, Enter and Ctrl+X. The private key stays on the panel.

```sh
umask 077
nano /root/panel.pem
```

## 4️⃣ Prepare Xray and initialize the data directory

The bundled example accepts VMess over TCP on port `2086` without transport TLS. To use your own Xray configuration, substitute its absolute path below. Give each managed inbound a unique tag. If you reference files outside the data directory, add the required container mounts. [Configuration details](../OPERATIONS.md#xray-configuration-and-subscriptions)

```sh
./scripts/marzgoctl init /var/lib/marznode /root/marzgo/xray_config.json /root/panel.pem
```

The helper creates a new, private `/var/lib/marznode` directory and copies the inputs to `xray_config.json` and `client.pem`. It assigns the directory and files to the container user and group, both numbered `10001`. For an existing installation, see the [migration guide](migration.md#upgrade-an-existing-marzgo-container).

## 5️⃣ Set the management port to 5566

In this fresh checkout, create `/root/marzgo/.env` with the following command. If the file already exists, edit its `SERVICE_PORT` entry in place to preserve your other settings.

```sh
printf '%s\n' 'SERVICE_PORT=5566' > .env
```

Allow inbound TCP `5566` from the panel host in the node firewall and any provider firewall. Allow clients to reach the configured proxy ports, including TCP `2086` if you use the example. Compose uses host networking. If the panel's host also runs a node, read [these two rules](../OPERATIONS.md#panel-host-also-runs-a-node).

## 6️⃣ Check and start the node

```sh
./scripts/marzgoctl check -p marzgo-go && ./scripts/marzgoctl start -p marzgo-go
docker compose -p marzgo-go ps
docker compose -p marzgo-go logs --tail=50 marznode
```

The check pulls `amiramini/marzgo:latest` from Docker Hub for your CPU (amd64 or arm64) and validates your configuration. To pin a release, add `MARZGO_IMAGE=amiramini/marzgo:<tag>` to `.env`. Available tags are listed on Docker Hub. On first start, Marzgo creates its server certificate and key in `/var/lib/marznode`. Allow at least 13 seconds for the management listener to start. Docker retains up to three log files of about 50 MB each for the service.

## 7️⃣ Connect the existing panel

In **Nodes → Add Node**, enter a name and a node hostname or IP address reachable from the panel. Set **Port** to `5566` and **Connection Backend** to `grpclib`. Save the node and confirm that it becomes healthy and displays your inbound tags. If it stays disconnected, check the node logs, the panel certificate and network access to TCP `5566`.

## 8️⃣ Test a subscription

In **Hosts**, set the discovered inbound’s address to the public hostname or IP that clients can reach. Assign the inbound to a service and assign that service to a test user. Import or refresh the user’s subscription in a compatible client. Select the new node and load a page through a fresh proxy connection. If the node is healthy but the connection fails, check the advertised hostname and proxy port against the Xray configuration and firewall.

## 9️⃣ Update the node

Updating restarts Xray, which closes active proxy connections. From `/root/marzgo`, fetch the current deployment files, pull the newest image and validate it while the old container keeps serving, then replace the container.

```sh
git pull --ff-only
./scripts/marzgoctl check -p marzgo-go && ./scripts/marzgoctl start -p marzgo-go
```

If `MARZGO_IMAGE` pins a tag, change it in `.env` first. To go back, set `MARZGO_IMAGE` to the previous tag and run the same two commands.
