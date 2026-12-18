"""Translate a running Python Marznode's Docker inspect record for migration."""

import posixpath
import re

PYTHON_IMAGE = re.compile(r"(?:(?:index\.)?docker\.io/)?dawsh/marznode"
                          r"(?::[\w.-]+)?(?:@sha256:[a-f0-9]{64})?")


def source(info):
    """Return host data directory, Compose settings, files to copy and restart policy."""
    try:
        return _source(info)
    except (KeyError, TypeError, AttributeError) as exc:
        raise ValueError("Incomplete Docker inspect record") from exc


def _source(info):
    config, host = info["Config"], info["HostConfig"]
    if not PYTHON_IMAGE.fullmatch(config["Image"]):
        raise ValueError("Expected a dawsh/marznode image")
    state = info["State"]
    if not state["Running"] or state.get("Paused") or state.get("Restarting"):
        raise ValueError("The Python container must be running")
    if host["NetworkMode"] != "host" or host.get("AutoRemove"):
        raise ValueError("Expected host networking and a container retained after stop")

    mounts = info["Mounts"]
    if (host.get("Tmpfs") or len(mounts) != 1 or mounts[0]["Type"] != "bind"
            or mounts[0]["Destination"] != "/var/lib/marznode"):
        raise ValueError("Expected a single bind mount at /var/lib/marznode")
    data = mounts[0]["Source"]
    if not data.startswith("/") or not posixpath.normpath(data).strip("/") or ".." in data.split("/"):
        raise ValueError("Invalid host data directory")

    policy = host["RestartPolicy"]
    restart = policy["Name"] or "no"
    if restart not in ("no", "always", "unless-stopped", "on-failure"):
        raise ValueError("Unsupported Docker restart policy")
    retries = policy.get("MaximumRetryCount", 0)
    if type(retries) is not int or retries < 0 or (retries and restart != "on-failure"):
        raise ValueError("Invalid Docker restart retry count")
    if retries:
        restart += f":{retries}"

    env = {}
    for item in config["Env"]:
        name, separator, value = item.partition("=")
        if not separator or name in env:
            raise ValueError("Missing or duplicate environment assignment")
        env[name] = value

    # Python decouple defaults differ from the Go Compose restart settings.
    def flag(name, default="false"):
        value = env.get(name, default).lower()
        if value in ("true", "1", "y", "yes", "on", "t"):
            return "true"
        if value in ("false", "0", "n", "no", "off", "f", ""):
            return "false"
        raise ValueError(f"Invalid boolean for {name}")

    settings = dict(XRAY_ENABLED="true", HYSTERIA_ENABLED="false", SING_BOX_ENABLED="false")
    for name, required in settings.items():
        if flag(name, required) != required:
            raise ValueError(f"Xray-only migration requires {name}={required}")
    for name in ("INSECURE", "DEBUG", "XRAY_RESTART_ON_FAILURE"):
        settings[name] = flag(name)

    address = env.get("SERVICE_ADDRESS", "0.0.0.0")
    port = int(env.get("SERVICE_PORT", "53042"))
    interval = int(env.get("XRAY_RESTART_ON_FAILURE_INTERVAL", "0"))
    algorithm = env.get("AUTH_GENERATION_ALGORITHM", "xxh128")
    flow = env.get("XRAY_VLESS_REALITY_FLOW", "xtls-rprx-vision")
    if not re.fullmatch(r"[a-zA-Z0-9_.:%-]+", address) or not 1 <= port <= 65535:
        raise ValueError("Invalid SERVICE_ADDRESS or SERVICE_PORT")
    # Go converts seconds to a signed 64-bit time.Duration in nanoseconds.
    if not 0 <= interval <= (2**63 - 1) // 10**9:
        raise ValueError("Invalid XRAY_RESTART_ON_FAILURE_INTERVAL")
    if algorithm not in ("plain", "xxh128"):
        raise ValueError("Unsupported AUTH_GENERATION_ALGORITHM")
    if not re.fullmatch(r"[a-zA-Z0-9_.-]*", flow):
        raise ValueError("Unsupported XRAY_VLESS_REALITY_FLOW")
    settings.update(SERVICE_ADDRESS=address, SERVICE_PORT=str(port),
                    XRAY_RESTART_ON_FAILURE_INTERVAL=str(interval),
                    AUTH_GENERATION_ALGORITHM=algorithm, XRAY_VLESS_REALITY_FLOW=flow)

    def path(name, default=""):
        value = env.get(name, default)
        absolute = posixpath.join(config.get("WorkingDir") or "/", value)
        if (not value or posixpath.basename(value) in ("", ".", "..")
                or not absolute.startswith("/") or ".." in absolute.split("/")):
            raise ValueError(f"Missing or unsupported {name}")
        return posixpath.normpath(absolute)

    files = {"xray_config.json": path("XRAY_CONFIG_PATH", "/etc/xray/config.json")}
    if settings["INSECURE"] == "false":
        files["client.pem"] = path("SSL_CLIENT_CERT_FILE")
        files["server.cert"] = path("SSL_CERT_FILE", "./ssl_cert.pem")
        files["server.key"] = path("SSL_KEY_FILE", "./ssl_key.pem")
    return data, settings, files, restart
