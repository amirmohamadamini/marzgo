# marznude

A fork of [Marznode](https://github.com/marzneshin/marznode) for use with the Marzneshin panel.

- [X] xray-core
- [X] hysteria
- [X] sing-box

## Setup Guide for Development
Python versions older than 3.12 are not supported.

Setup python virtual environment
```sh
python -m venv .venv/
source .venv/bin/activate
```

Install the requirements

```sh
pip install -r requirements.txt
```

Configure the node. you should provide the correct path to your xray binary and your xray config file.

```sh
cp .env.example .env
```


Set your certificate for the node by saving the certificate in a file and providing address of the certificate
file using `SSL_CLIENT_CERT_FILE`. And then execute and start the node:

```sh
python marznode.py
```

## Restart and user recovery

With the supplied Compose setup, put the panel's client certificate and Xray configuration in `/var/lib/marznode/client.pem` and `/var/lib/marznode/xray_config.json` on the host. Run `docker compose up -d --build` from this checkout to run the fork.

The Compose setup enables automatic Xray restarts after a two-second delay. If only Xray exits, the running node can restore its managed accounts from memory. For a direct Python deployment, set `XRAY_RESTART_ON_FAILURE=true` and `XRAY_RESTART_ON_FAILURE_INTERVAL=2` to enable the same behavior.

On a full node restart, the panel restores its managed accounts from its database with `RepopulateUsers`. The node keeps those accounts in memory. A panel that is offline at startup can restore accounts when it reconnects.

In TLS mode the node keeps its control port closed for at least 13 seconds from process initialization. This gives Marzneshin's grpclib monitor, which checks the connection every 10 seconds, time to notice a fast restart and send a fresh snapshot. Backend initialization counts toward the 13 seconds. The next panel poll and the time to apply the snapshot also count toward the total recovery time. A stalled panel monitor or a proxy that still accepts TLS connections can prevent the panel from seeing the disconnect.

In insecure mode Marzneshin's grpcio client watches gRPC connectivity changes, so the node opens its control port as soon as its backends start. If the channel is idle, its next RPC can trigger reconnection. Restarting an individual backend within the running node skips the startup delay in both modes.

### Checking synchronization

Run `docker compose logs marznode` and look for `Received user snapshot` and `User snapshot applied`. The first line includes the number of users, total inbound memberships, and the age of the node service when it received the snapshot. The second shows elapsed time and Python process CPU seconds for applying it. Xray runs in a separate process. If the first line is missing, check the panel connection before investigating user-load performance.

For an initially empty Xray-only node, the first snapshot can load up to 32 users concurrently. Operations for a single user stay ordered. A newer panel update waits for that snapshot to finish, including any in-flight Xray calls. Mixed-backend nodes keep sequential synchronization.
