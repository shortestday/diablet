#!/usr/bin/env python3
"""One-shot idempotent migration from Diablet v1 (Spanish ontology) to v2 (English ontology).

Zero external dependencies (Python stdlib only).
Run with containers STOPPED (and with sudo if .sistema/sessions/state or /config are root-owned):

  python3 scripts/migrate_v2_workspace.py --workspace ./workspace --config ./config --dry-run
  python3 scripts/migrate_v2_workspace.py --workspace ./workspace --config ./config
"""
import argparse
import json
import os
from pathlib import Path
import shutil
import stat
import sys


# Ordered from most specific to least specific to avoid partial prefix clobbering.
TEXT_REPLACEMENTS = (
    (".sistema/sesiones/archivo/", ".diablet/sessions/archive/"),
    (".sistema/sesiones/estado/", ".diablet/sessions/state/"),
    (".sistema/sesiones/", ".diablet/sessions/"),
    (".sistema/memoria/", ".diablet/memory/"),
    (".sistema/salidas/", ".diablet/outputs/"),
    (".sistema/media/", ".diablet/media/"),
    (".sistema/oneshot/", ".diablet/scouts/"),
    (".sistema/puntos/", ".diablet/checkpoints/"),
    (".sistema/chromium/", ".diablet/chromium/"),
    (".sistema/historial.jsonl", ".diablet/history.jsonl"),
    (".recamara/comandos/", ".toolbox/commands/"),
    (".recamara/", ".toolbox/"),
    ("'.recamara'", "'.toolbox'"),
    ('".recamara"', '".toolbox"'),
    ("/workspace/.recamara", "/workspace/.toolbox"),
    ("/workspace/proyecto/", "/workspace/work/"),
    ('"/workspace/proyecto"', '"/workspace/work"'),
    ("'/workspace/proyecto'", "'/workspace/work'"),
    ("/workspace/adjuntos/", "/workspace/uploads/"),
    ("[Archivo adjunto guardado sin procesar en: adjuntos/", "[Uploaded file saved raw at: uploads/"),
    ("[Archivo adjunto guardado sin procesar en: ", "[Uploaded file saved raw at: "),
    ('"adjuntos/', '"uploads/'),
    ("/proyectos/", "/projects/"),
    ('"/proyectos"', '"/projects"'),
)


def _is_empty_dir(path: Path) -> bool:
    return path.is_dir() and not path.is_symlink() and not any(path.iterdir())


def _safe_move(src: Path, dst: Path, dry_run: bool, log: list) -> None:
    if not src.exists() and not src.is_symlink():
        return
    if src.is_symlink():
        log.append(f"SKIP symlink: {src}")
        return
    if dst.exists() or dst.is_symlink():
        if src.is_dir() and _is_empty_dir(dst):
            log.append(f"MOVE {src} -> {dst} (replacing empty dir)")
            if not dry_run:
                dst.rmdir()
                src.rename(dst)
            return
        if src.is_dir() and dst.is_dir() and not dst.is_symlink():
            for child in sorted(src.iterdir()):
                _safe_move(child, dst / child.name, dry_run, log)
            if not dry_run and _is_empty_dir(src):
                src.rmdir()
            elif dry_run:
                log.append(f"RMDIR {src} (after merge)")
            return
        raise RuntimeError(f"Conflict: both {src} and {dst} already exist")
    log.append(f"MOVE {src} -> {dst}")
    if not dry_run:
        dst.parent.mkdir(parents=True, exist_ok=True)
        src.rename(dst)


def _atomic_write_preserving_meta(path: Path, data: bytes, st: os.stat_result) -> None:
    tmp = path.with_name(f".{path.name}.v2tmp.{os.getpid()}")
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, stat.S_IMODE(st.st_mode))
    try:
        with os.fdopen(fd, "wb") as f:
            f.write(data)
            f.flush()
            os.fsync(f.fileno())
        os.chmod(tmp, stat.S_IMODE(st.st_mode))
        try:
            os.chown(tmp, st.st_uid, st.st_gid)
        except PermissionError:
            pass
        os.replace(tmp, path)
    except BaseException:
        tmp.unlink(missing_ok=True)
        raise


def _rewrite_text_file(path: Path, dry_run: bool, log: list) -> bool:
    if path.is_symlink() or not path.is_file():
        return False
    try:
        st = path.stat()
        raw = path.read_bytes()
    except PermissionError as err:
        log.append(f"WARN unreadable (run with sudo?): {path} ({err})")
        return False
    if b"\x00" in raw:
        return False
    try:
        text = raw.decode("utf-8")
    except UnicodeDecodeError:
        return False
    if "PRIVATE KEY-----" in text:
        return False

    updated = text
    for old, new in TEXT_REPLACEMENTS:
        updated = updated.replace(old, new)
    if updated == text:
        return False

    log.append(f"REWRITE {path}")
    if not dry_run:
        _atomic_write_preserving_meta(path, updated.encode("utf-8"), st)
    return True


def _migrate_sessions_index(index_path: Path, dry_run: bool, log: list) -> None:
    if index_path.is_symlink() or not index_path.is_file():
        return
    try:
        st = index_path.stat()
        raw = index_path.read_bytes()
    except PermissionError as err:
        log.append(f"WARN unreadable: {index_path} ({err})")
        return
    data = json.loads(raw.decode("utf-8"))
    changed = False
    for sess in data.get("sessions") or []:
        pp = sess.get("project_path")
        if not isinstance(pp, str) or not pp:
            continue
        new_pp = pp
        if new_pp.startswith("/proyectos/"):
            new_pp = "/projects/" + new_pp[len("/proyectos/"):]
        elif new_pp == "/proyectos":
            new_pp = "/projects"
        elif new_pp == "/workspace/proyecto":
            new_pp = "/workspace/work"
        elif new_pp.endswith("/proyecto") and sess.get("project_id") == "workspace":
            new_pp = new_pp[:-len("/proyecto")] + "/work"
        if new_pp != pp:
            sess["project_path"] = new_pp
            changed = True
    if changed:
        log.append(f"REWRITE {index_path} (project_path entries)")
        if not dry_run:
            out = (json.dumps(data, indent=2, ensure_ascii=False) + "\n").encode("utf-8")
            _atomic_write_preserving_meta(index_path, out, st)


def _migrate_checkpoint_branches(checkpoints_dir: Path, dry_run: bool, log: list) -> None:
    if not checkpoints_dir.is_dir() or checkpoints_dir.is_symlink():
        return
    for repo in sorted(checkpoints_dir.iterdir()):
        if not repo.is_dir() or repo.is_symlink():
            continue
        old_ref = repo / "refs" / "heads" / "puntos"
        new_ref = repo / "refs" / "heads" / "checkpoints"
        if old_ref.is_file() and not new_ref.exists():
            log.append(f"MOVE {old_ref} -> {new_ref}")
            if not dry_run:
                old_ref.rename(new_ref)
        head = repo / "HEAD"
        if head.is_file() and not head.is_symlink():
            st = head.stat()
            txt = head.read_text(encoding="utf-8")
            if txt.strip() == "ref: refs/heads/puntos":
                log.append(f"REWRITE {head} (refs/heads/checkpoints)")
                if not dry_run:
                    _atomic_write_preserving_meta(head, b"ref: refs/heads/checkpoints\n", st)


def _check_writable_dirs(paths: list) -> None:
    for p in paths:
        if p.exists() and not p.is_symlink() and not os.access(p, os.W_OK | os.X_OK):
            raise PermissionError(
                f"Directory {p} is not writable by current user (likely root-owned from Docker). "
                "Re-run this script with sudo while Diablet containers are stopped."
            )


def migrate_workspace(workspace: Path, dry_run: bool = False) -> list:
    log = []
    if not workspace.is_dir():
        raise FileNotFoundError(f"Workspace directory not found: {workspace}")

    if not dry_run:
        _check_writable_dirs([
            workspace,
            workspace / ".sistema",
            workspace / ".sistema" / "sesiones",
            workspace / ".diablet",
            workspace / ".diablet" / "sessions",
            workspace / ".diablet" / "sesiones",
        ])

    # 1. Top-level directory renames
    _safe_move(workspace / "proyecto", workspace / "work", dry_run, log)
    _safe_move(workspace / "adjuntos", workspace / "uploads", dry_run, log)
    _safe_move(workspace / ".recamara", workspace / ".toolbox", dry_run, log)
    _safe_move(workspace / ".sistema", workspace / ".diablet", dry_run, log)

    # 2. Subdirectory renames (works in both real mode and dry-run preview)
    toolbox = workspace / ".toolbox"
    if not toolbox.exists() and (workspace / ".recamara").exists():
        toolbox_scan = workspace / ".recamara"
    else:
        toolbox_scan = toolbox
    if (toolbox_scan / "comandos").exists():
        _safe_move(toolbox_scan / "comandos", toolbox / "commands", dry_run, log)

    diablet = workspace / ".diablet"
    diablet_scan = diablet if diablet.exists() else (workspace / ".sistema")
    if diablet_scan.is_dir():
        _safe_move(diablet_scan / "sesiones", diablet / "sessions", dry_run, log)
        sessions = diablet / "sessions"
        sessions_scan = sessions if sessions.exists() else (diablet_scan / "sesiones")
        if sessions_scan.is_dir():
            _safe_move(sessions_scan / "estado", sessions / "state", dry_run, log)
            _safe_move(sessions_scan / "archivo", sessions / "archive", dry_run, log)
        _safe_move(diablet_scan / "memoria", diablet / "memory", dry_run, log)
        _safe_move(diablet_scan / "salidas", diablet / "outputs", dry_run, log)
        _safe_move(diablet_scan / "puntos", diablet / "checkpoints", dry_run, log)
        _safe_move(diablet_scan / "oneshot", diablet / "scouts", dry_run, log)
        _safe_move(diablet_scan / "historial.jsonl", diablet / "history.jsonl", dry_run, log)

    # 3. Rewrite references inside sessions, memory, state, and toolbox text files
    sessions_root = (diablet / "sessions") if (diablet / "sessions").exists() else (diablet_scan / "sesiones")
    if sessions_root.is_dir():
        _migrate_sessions_index(sessions_root / "index.json", dry_run, log)
        for pattern in ("*.jsonl", "archive/*.jsonl", "archivo/*.jsonl", "state/*.json", "estado/*.json"):
            for p in sorted(sessions_root.glob(pattern)):
                _rewrite_text_file(p, dry_run, log)

    mem_root = (diablet / "memory") if (diablet / "memory").exists() else (diablet_scan / "memoria")
    if mem_root.is_dir():
        for p in sorted(mem_root.glob("*.jsonl")):
            _rewrite_text_file(p, dry_run, log)

    ckpt_root = (diablet / "checkpoints") if (diablet / "checkpoints").exists() else (diablet_scan / "puntos")
    _migrate_checkpoint_branches(ckpt_root, dry_run, log)

    if toolbox_scan.is_dir():
        for root, dirs, files in os.walk(toolbox_scan):
            dirs[:] = [d for d in dirs if d != "__pycache__"]
            for fname in sorted(files):
                _rewrite_text_file(Path(root) / fname, dry_run, log)

    return log


def migrate_config(config_dir: Path, dry_run: bool = False) -> list:
    log = []
    models_path = config_dir / "models.json"
    if not models_path.exists():
        return log
    if models_path.is_symlink():
        log.append(f"SKIP symlink: {models_path}")
        return log
    st = models_path.stat()
    data = json.loads(models_path.read_text(encoding="utf-8"))
    changed = False
    if "oneshot_profile_id" in data:
        val = data.pop("oneshot_profile_id")
        if "scout_profile_id" not in data:
            data["scout_profile_id"] = val
        changed = True
    if "oneshot_model" in data:
        val = data.pop("oneshot_model")
        if "scout_model" not in data:
            data["scout_model"] = val
        changed = True
    for prof in data.get("models") or []:
        if prof.get("id") == "default" and prof.get("name") == "Por defecto":
            prof["name"] = "Default"
            changed = True
    if changed:
        log.append(f"REWRITE {models_path} (v2 config fields)")
        if not dry_run:
            out = (json.dumps(data, indent=2, ensure_ascii=False) + "\n").encode("utf-8")
            _atomic_write_preserving_meta(models_path, out, st)
    return log


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--workspace", type=Path, required=True, help="Path to Diablet workspace directory")
    parser.add_argument("--config", type=Path, default=None, help="Optional path to Diablet config directory (models.json)")
    parser.add_argument("--dry-run", action="store_true", help="Print planned actions without modifying files")
    args = parser.parse_args()

    actions = migrate_workspace(args.workspace.resolve(), dry_run=args.dry_run)
    if args.config is not None:
        actions.extend(migrate_config(args.config.resolve(), dry_run=args.dry_run))

    prefix = "[dry-run] " if args.dry_run else ""
    if not actions:
        print(f"{prefix}Nothing to migrate (already v2).")
    else:
        for line in actions:
            print(f"{prefix}{line}")
        print(f"{prefix}Done ({len(actions)} actions).")
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception as exc:
        print(f"Migration failed: {exc}", file=sys.stderr)
        sys.exit(1)
