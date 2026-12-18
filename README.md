# Marzgo

Marzgo connects the Marzneshin panel to Xray. It’s a Go replacement for the Python Marznode.

## Install a new node

Follow the [Docker setup guide](INSTALL.md#a-docker-new-node) or [install without Docker](INSTALL.md#c-no-docker-new-node).

Already running Marzgo? [Update your node](INSTALL.md#update).

## Migrate from the Python Marznode

For an Xray-only Docker node, [check the prerequisites](docs/migration.md#interactive-migration), back up the panel database and pause config changes. Switching disconnects active clients.

Run this on the node host in Bash.

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/amirmohamadamini/marzgo/marzgo/migrate.sh)
```

The script finds your node automatically. **Check the settings and every inbound tag before typing `SWITCH`.** Missing tags can remove host and service assignments from the panel.

After switching, check panel health and test a client connection. To restore the Python node, run `sudo python3 /opt/marzgo/scripts/migrate --rollback`.

## Xray configuration and subscriptions

See the [operator guide](OPERATIONS.md#xray-configuration-and-subscriptions) for VLESS, VMess, Trojan and classic Shadowsocks.

[Troubleshooting](INSTALL.md#troubleshooting) · [Contributing](CONTRIBUTING.md) · [Report a security issue](SECURITY.md)
