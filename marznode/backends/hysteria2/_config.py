import yaml

from marznode.models import Inbound


class HysteriaConfig:
    def __init__(self, config: str):
        try:
            loaded_config = yaml.safe_load(config)
        except yaml.YAMLError as error:
            raise ValueError("Invalid Hysteria YAML") from error
        if not isinstance(loaded_config, dict):
            raise ValueError("Hysteria config must be a YAML mapping")
        self._config = loaded_config

        port = 443
        if "listen" in loaded_config:
            try:
                port = int(str(loaded_config["listen"]).split(":")[-1])
            except ValueError:
                pass
        obfs_type, obfs_password = None, None

        if "obfs" in loaded_config:
            try:
                obfs_type = loaded_config["obfs"]["type"]
                obfs_password = loaded_config["obfs"][obfs_type]["password"]
            except (KeyError, TypeError):
                pass

        self._inbound = {
            "tag": "hysteria2",
            "protocol": "hysteria2",
            "port": port,
            "tls": "tls",
        }
        if obfs_type and obfs_password:
            self._inbound.update({"path": obfs_password, "header_type": obfs_type})

    def get_inbound(self):
        return Inbound(
            tag=self._inbound["tag"],
            protocol=self._inbound["protocol"],
            config=self._inbound,
        )

    def render(self, auth_port: int, stats_port: int, stats_secret: str):
        return {
            **self._config,
            "auth": {"type": "http", "http": {"url": f"http://127.0.0.1:{auth_port}"}},
            "trafficStats": {"listen": f"127.0.0.1:{stats_port}", "secret": stats_secret},
        }
