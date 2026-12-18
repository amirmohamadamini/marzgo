"""Docker inspect compatibility checks, independent of Docker and host paths."""

import unittest

if __package__:
    from .migration_source import source
else:
    from migration_source import source


class SourceTests(unittest.TestCase):
    def setUp(self):
        self.info = {
            "Config": {"Image": "dawsh/marznode:latest", "WorkingDir": "/app",
                       "Env": ["SSL_CLIENT_CERT_FILE=/var/lib/marznode/panel.pem"]},
            "HostConfig": {"NetworkMode": "host", "RestartPolicy": {"Name": "always"}},
            "State": {"Running": True},
            "Mounts": [{"Type": "bind", "Source": "/srv/node",
                        "Destination": "/var/lib/marznode"}],
        }

    def test_upstream_defaults(self):
        data, settings, files, restart = source(self.info)
        self.assertEqual((data, restart), ("/srv/node", "always"))
        self.assertEqual(files, {
            "xray_config.json": "/etc/xray/config.json",
            "server.cert": "/app/ssl_cert.pem", "server.key": "/app/ssl_key.pem",
            "client.pem": "/var/lib/marznode/panel.pem",
        })
        self.assertEqual(settings, {
            "SERVICE_ADDRESS": "0.0.0.0", "SERVICE_PORT": "53042",
            "AUTH_GENERATION_ALGORITHM": "xxh128", "INSECURE": "false",
            "XRAY_ENABLED": "true", "SING_BOX_ENABLED": "false",
            "HYSTERIA_ENABLED": "false", "DEBUG": "false",
            "XRAY_VLESS_REALITY_FLOW": "xtls-rprx-vision",
            "XRAY_RESTART_ON_FAILURE": "false", "XRAY_RESTART_ON_FAILURE_INTERVAL": "0",
        })

    def test_plaintext_keeps_explicit_empty_flow_and_omits_keys(self):
        self.info["Config"]["Env"] = [
            "INSECURE=Yes", "XRAY_CONFIG_PATH=./source.json", "SERVICE_ADDRESS=::1",
            "AUTH_GENERATION_ALGORITHM=plain", "XRAY_VLESS_REALITY_FLOW=",
            "XRAY_RESTART_ON_FAILURE=1", "XRAY_RESTART_ON_FAILURE_INTERVAL=7",
        ]
        self.info["HostConfig"]["RestartPolicy"] = {"Name": "on-failure", "MaximumRetryCount": 4}
        _, settings, files, restart = source(self.info)
        self.assertEqual(files, {"xray_config.json": "/app/source.json"})
        self.assertEqual(restart, "on-failure:4")
        self.assertEqual(settings["INSECURE"], "true")
        self.assertEqual(settings["SERVICE_ADDRESS"], "::1")
        self.assertEqual(settings["AUTH_GENERATION_ALGORITHM"], "plain")
        self.assertEqual(settings["XRAY_VLESS_REALITY_FLOW"], "")
        self.assertEqual(settings["XRAY_RESTART_ON_FAILURE"], "true")
        self.assertEqual(settings["XRAY_RESTART_ON_FAILURE_INTERVAL"], "7")

    def test_reject_unsafe_or_incompatible_settings(self):
        for setting in ("XRAY_ENABLED=off", "SING_BOX_ENABLED=on", "HYSTERIA_ENABLED=1",
                        "INSECURE=unknown", "SERVICE_ADDRESS=host\nINSECURE=true",
                        "SERVICE_PORT=65536", "AUTH_GENERATION_ALGORITHM=unknown",
                        "XRAY_VLESS_REALITY_FLOW=${SECRET}", "XRAY_CONFIG_PATH=/",
                        "SSL_KEY_FILE=../private.key", "XRAY_RESTART_ON_FAILURE_INTERVAL=-1",
                        "XRAY_RESTART_ON_FAILURE_INTERVAL=9223372037"):
            with self.subTest(setting=setting), self.assertRaises(ValueError):
                source(dict(self.info, Config=dict(self.info["Config"],
                                                   Env=self.info["Config"]["Env"] + [setting])))

    def test_reject_unsupported_sources(self):
        for section, patch in (
            ("Config", {"Image": "other/dawsh/marznode"}),
            ("Config", {"Env": []}),  # TLS without a trusted client certificate
            ("HostConfig", {"AutoRemove": True}),
            ("HostConfig", {"NetworkMode": "bridge"}),
            ("State", {"Paused": True}), ("State", {"Running": False}),
        ):
            with self.subTest(patch=patch), self.assertRaises(ValueError):
                source({**self.info, section: {**self.info[section], **patch}})
        with self.assertRaises(ValueError):
            source(dict(self.info, Mounts=self.info["Mounts"] * 2))
