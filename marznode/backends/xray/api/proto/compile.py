# /// script
# requires-python = ">=3.12"
# dependencies = ["protoc-wheel-0==26.1", "protobuf==4.25.2", "grpclib==0.4.7"]
# ///
"""Regenerate the Python Xray bindings with Go and `uv run path/to/compile.py`."""

import json
import re
import subprocess
import tempfile
from pathlib import Path

from google.protobuf.descriptor_pb2 import FileDescriptorSet

# This version matches the descriptors used by both the Python node and the Go generator.
XRAY = "github.com/xtls/xray-core@v1.8.13"
XRAY_SUM = "h1:x1wG7iC8xjVnlayGA+S4c7EUobx6Gg0ttSm2SFwLrik="
PACKAGE = "marznode.backends.xray.api.proto"
SERVICES = ("app/proxyman/command/command.proto", "app/stats/command/command.proto")
ACCOUNTS = (
    "proxy/shadowsocks/config.proto",
    "proxy/trojan/config.proto",
    "proxy/vless/account.proto",
    "proxy/vmess/account.proto",
)


def generate():
    destination = Path(__file__).resolve().parent
    with tempfile.TemporaryDirectory() as tmp:
        stage = Path(tmp)
        module = json.loads(
            subprocess.check_output(["go", "mod", "download", "-json", XRAY], cwd=stage)
        )
        if module["Sum"] != XRAY_SUM:
            raise ValueError(f"unexpected source checksum for {XRAY}")

        protoc = ["protoc", f"-I{module['Dir']}"]
        schema = stage / "closure.pb"
        subprocess.run(
            [*protoc, f"--descriptor_set_out={schema}", "--include_imports", *SERVICES, *ACCOUNTS],
            check=True,
        )
        files = [f.name for f in FileDescriptorSet.FromString(schema.read_bytes()).file]
        subprocess.run([*protoc, f"--python_out={stage}", *files], check=True)
        subprocess.run([*protoc, f"--grpclib_python_out={stage}", *SERVICES], check=True)

        roots = "|".join(sorted({name.split("/")[0] for name in files}))
        for path in stage.rglob("*.py"):
            code = path.read_text()
            if path.name.endswith("_grpc.py"):
                # Imports, message constructors and stream annotations all use these names.
                code = re.sub(rf"(?<![\w.])(?:{roots})\.[\w.]+_pb2\b", rf"{PACKAGE}.\g<0>", code)
            else:
                # protoc uses importlib for packages with Python keywords, e.g. transport.global.
                code = re.sub(
                    rf"(^from |importlib\.import_module\(')(?=(?:{roots})\b)",
                    rf"\1{PACKAGE}.", code, flags=re.MULTILINE,
                )
            target = destination / path.relative_to(stage)
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text(code)
            for directory in path.relative_to(stage).parents:
                (destination / directory / "__init__.py").touch(exist_ok=True)


if __name__ == "__main__":
    generate()
