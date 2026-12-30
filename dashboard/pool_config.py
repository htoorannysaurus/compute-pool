"""The settings file every part of the pool shares: KEY=VALUE lines in ~/.config/compute-pool/config.env (or COMPUTE_POOL_CONFIG).
The environment wins. Import this before anything reads os.environ."""
import json, os
from pathlib import Path

HOME = Path.home()
DIR = HOME / ".config/compute-pool"


def _load():
    try: lines = Path(os.environ.get("COMPUTE_POOL_CONFIG") or DIR / "config.env").read_text().splitlines()
    except OSError: return
    for l in lines:
        k, eq, v = l.strip().partition("=")
        if eq and k.strip() and not k.startswith("#"): os.environ.setdefault(k.strip(), v.strip().strip("\"'"))


_load()


def words(key, default=""):
    """A comma-separated setting."""
    return [w.strip() for w in os.environ.get(key, default).split(",") if w.strip()]


def path(key, default):
    return Path(os.path.expandvars(os.path.expanduser(os.environ.get(key) or str(default))))


def from_json(key, name, default):
    """A list or table from ~/.config/compute-pool/NAME, or the example that comes with the code."""
    try: return json.loads(path(key, DIR / name).read_text())
    except OSError: return default


def groups():
    """COMPUTE_PROJECT_GROUPS="ml-project=ml-,train-;my-app=": [(project, folder-name prefixes)]"""
    out = []
    for part in os.environ.get("COMPUTE_PROJECT_GROUPS", "").split(";"):
        name, _, pre = part.partition("=")
        if name.strip(): out.append((name.strip(), tuple(p.strip().lower() for p in pre.split(",") if p.strip())))
    return out


PRIVATE = ["private", "personal", "finance", "health", *(w.lower() for w in words("COMPUTE_PRIVATE_DIRS"))]      # jobs from these folders show only a neutral name
