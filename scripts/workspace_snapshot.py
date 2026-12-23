#!/usr/bin/env python3
"""External snapshot of a stopped workspace. Destination must always be new."""
import argparse
import gzip
import os
from pathlib import Path
import tarfile


def save(workspace, archive):
    if not (workspace / ".diablet" / "sessions").is_dir():
        raise ValueError("Expected a Diablet workspace")
    if archive.is_relative_to(workspace):
        raise ValueError("Save the archive outside the workspace")

    def include(member):
        # Chromium locks point to ephemeral host paths.
        if member.name.startswith(".diablet/chromium/Singleton"):
            return None
        # Also verify at save time that the archive can be safely extracted.
        tarfile.data_filter(member, workspace)
        return member

    with archive.open("xb") as target:
        try:
            with tarfile.open(fileobj=target, mode="w:gz", compresslevel=3) as tar:
                for path in sorted(workspace.iterdir()):
                    tar.add(path, arcname=path.name, filter=include)
            target.flush()
            os.fsync(target.fileno())
        except BaseException:
            archive.unlink(missing_ok=True)
            raise


def restore(archive, destination):
    with gzip.open(archive, "rb") as source, tarfile.open(fileobj=source, mode="r:") as tar:
        destination.mkdir(mode=0o700)
        tar.extractall(destination, filter="data")
        # Read to EOF to verify CRC and detect truncation.
        while source.read(1024 * 1024):
            pass
    if not (destination / ".diablet" / "sessions").is_dir():
        raise ValueError("Incomplete snapshot. Do not use the target directory.")


if __name__ == "__main__":
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action", choices=("save", "restore"))
    parser.add_argument("source", type=Path)
    parser.add_argument("destination", type=Path)
    args = parser.parse_args()
    try:
        if args.destination.is_symlink():
            raise ValueError("Destination cannot be a symlink")
        operation = save if args.action == "save" else restore
        operation(args.source.resolve(strict=True), args.destination.resolve())
    except (OSError, ValueError, tarfile.TarError, EOFError) as error:
        parser.exit(1, f"Snapshot failed. Discard any partial restore. {error}\n")
