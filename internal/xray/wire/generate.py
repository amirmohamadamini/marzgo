"""Generate membership messages from the checked-in Xray protobuf descriptors.

Run from any directory with Python protobuf, protoc and protoc-gen-go on PATH.
Regenerate with the protoc-gen-go version pinned in go.mod and compare the diff.
"""

import ast
import pathlib
import subprocess
import tempfile

from google.protobuf.descriptor_pb2 import FileDescriptorProto, FileDescriptorSet

here = pathlib.Path(__file__).resolve().parent
root = here.parents[2]
source = root / "marznode/backends/xray/api/proto"
subset = {
    "common/serial/typed_message": ("TypedMessage",),
    "common/protocol/user": ("User",),
    "proxy/vless/account": ("Account",),
    "app/proxyman/command/command": (
        "AddUserOperation", "RemoveUserOperation", "AlterInboundRequest", "AlterInboundResponse"
    ),
}

descriptors = FileDescriptorSet()
for path, names in subset.items():
    # Read the serialized file descriptor without importing the Python node.
    tree = ast.parse((source / f"{path}_pb2.py").read_bytes())
    call = next(c for c in ast.walk(tree) if isinstance(c, ast.Call)
                and getattr(c.func, "attr", None) == "AddSerializedFile")
    original = FileDescriptorProto.FromString(ast.literal_eval(call.args[0]))
    file = descriptors.file.add(name=original.name, package=original.package,
                                syntax=original.syntax)
    file.options.go_package = "marzgo/internal/xray/wire"
    file.message_type.extend(m for m in original.message_type if m.name in names)
    assert {m.name for m in file.message_type} == set(names)
    file.dependency.extend(d for d in original.dependency if d.removesuffix(".proto") in subset)

with tempfile.TemporaryDirectory() as tmp:
    schema = pathlib.Path(tmp) / "xray.pb"
    schema.write_bytes(descriptors.SerializeToString())
    subprocess.run(["protoc", f"--descriptor_set_in={schema}", f"--go_out={root}",
                    "--go_opt=module=marzgo", *(f.name for f in descriptors.file)], check=True)
