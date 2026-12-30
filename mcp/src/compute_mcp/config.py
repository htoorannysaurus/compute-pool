import os
from pathlib import Path

PORT = int(os.environ.get("COMPUTE_MCP_PORT", "8426"))
BIND_HOST = "127.0.0.1"  # the tunnel or reverse proxy connects from this machine
PUBLIC_HOSTNAME = os.environ.get("PUBLIC_HOSTNAME", "compute-mcp.example.com")
SESSION_IDLE_TIMEOUT = 86400.0

# Sign-in. MCP_TOKEN only signs tokens; it is not itself accepted as one.
MCP_TOKEN = os.environ.get("COMPUTE_MCP_TOKEN", "")
OAUTH_CLIENT_SECRET = os.environ.get("COMPUTE_OAUTH_CLIENT_SECRET", "")
OAUTH_TOKEN_TTL = int(os.environ.get("OAUTH_TOKEN_TTL", "2592000"))


def _words(name: str) -> set[str]:
    return {w.strip() for w in os.environ.get(name, "").split(",") if w.strip()}


REVOKED_OAUTH_CLIENT_IDS = _words("REVOKED_OAUTH_CLIENT_IDS")
ACCESS_TEAM_DOMAIN = os.environ.get("ACCESS_TEAM_DOMAIN", "").strip()
ACCESS_AUD = os.environ.get("ACCESS_AUD", "").strip()
ACCESS_ALLOWED_EMAILS = {w.lower() for w in _words("ACCESS_ALLOWED_EMAILS")}

RATE_LIMIT_READ = 120
RATE_LIMIT_WRITE = 20

# Jobs. Must be under the home folder: the MacBook and PC only take files from there.
JOBS = Path(os.environ.get("COMPUTE_MCP_JOBS", Path.home() / "compute-jobs"))
COMPUTE = os.environ.get("COMPUTE_BIN", str(Path.home() / ".local/bin/compute"))
COLAB_RUN = Path(os.environ.get("COLAB_RUN_FILE", Path.home() / ".local/bin/colab-run"))
PAGE = os.environ.get("COMPUTE_PAGE", "http://127.0.0.1:8845/api/state?view=now")

DEFAULT_UNITS = 5.0
MAX_UNITS = 20.0  # nobody can ask for more than this
DAY_UNITS = 20.0  # all connector jobs together, per day
DEFAULT_MINUTES = 30
MAX_MINUTES = 600
MAX_WAIT_MINUTES = 360  # give up a job that never got a machine
MAX_ACTIVE = 6
MAX_INPUT_CHARS = 1_000_000
MAX_LOG_BYTES = 50_000_000
KEEP_DAYS = 14
