"""Check that a native fixture's scratch drive is mounted."""
from pathlib import Path


def require_mounted_drive(base):
    for drive in (Path("/work"), Path("/data")):
        if base.is_relative_to(drive) and not drive.is_mount():
            raise RuntimeError(f"fixture destination drive {drive} is not mounted")
