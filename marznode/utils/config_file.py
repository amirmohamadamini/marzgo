"""Replace a saved backend config only after writing its complete contents."""

import os
from pathlib import Path
from tempfile import NamedTemporaryFile


def write_config(path: str, content: str) -> None:
    target = Path(path).resolve()
    with NamedTemporaryFile(mode="w", encoding="utf-8", dir=target.parent,
                            delete=False) as tmp:
        try:
            if target.exists():
                os.fchmod(tmp.fileno(), target.stat().st_mode & 0o777)
            tmp.write(content)
            tmp.flush()
            os.fsync(tmp.fileno())
            os.replace(tmp.name, target)
        finally:
            Path(tmp.name).unlink(missing_ok=True)
