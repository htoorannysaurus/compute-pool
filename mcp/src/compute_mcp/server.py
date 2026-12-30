"""The Compute connector: five tools over the job scheduler, behind a sign-in."""

import json
import logging
import subprocess
import sys
import time
import urllib.request
from functools import wraps
from typing import Annotated, Any, Literal

from mcp.server.fastmcp import FastMCP, Image
from mcp.server.fastmcp.exceptions import ToolError
from mcp.server.transport_security import TransportSecuritySettings
from mcp.types import ToolAnnotations
from pydantic import Field
from starlette.concurrency import run_in_threadpool
from starlette.requests import Request
from starlette.responses import JSONResponse
from starlette.routing import Route

from . import config, jobs
from .rate_limit import rate_limiter

logger = logging.getLogger(__name__)

INSTRUCTIONS = f"""Runs Python or bash scripts on the user's computers: a home server, PC, MacBook, and Google Colab machines (with a GPU when asked).
The scheduler picks the machine; you say what the job needs. job_run returns an ID at once; read it with job_check, then job_files.
- Test a new kind of job on a tiny piece first, then run the whole thing. Split long work into pieces of about 15 minutes.
- Colab is Google's. Never send it messages, health, money or confidential work, or passwords and keys. Set private=true for personal data: the job then stays on the home server. Ask the user before their photos, videos or recordings go to Colab.
- Not allowed on Colab: torrents, mining, password cracking, hosting files, serving other people.
- GPU jobs use up the user's paid units. The limit is {config.DEFAULT_UNITS:.0f} a job; go above it only when the user says so in this chat.
- When you tell the user about a job, use its title and plain words, not its ID or the machine's code name."""

mcp = FastMCP(
    "compute",
    instructions=INSTRUCTIONS,
    transport_security=TransportSecuritySettings(
        enable_dns_rebinding_protection=True,
        allowed_hosts=[config.PUBLIC_HOSTNAME, f"127.0.0.1:{config.PORT}", f"localhost:{config.PORT}"],
        allowed_origins=[f"https://{config.PUBLIC_HOSTNAME}", "https://claude.ai", "https://claude.com"],
    ),
)

JobId = Annotated[str, Field(description="The job_id job_run gave, like 1229-a1b2c3.")]


def tool(title: str, *, write: bool = False, destructive: bool = False):
    def wrap(fn):
        @wraps(fn)
        async def inner(*args, **kwargs):
            if not rate_limiter.check(write=write):
                raise ToolError("Too many calls in the last minute. Try again shortly.")
            try:
                return await run_in_threadpool(fn, *args, **kwargs)  # a waiting call must not hold up the others
            except jobs.JobError as e:
                raise ToolError(str(e)) from e
        return mcp.tool(title=title, structured_output=False,
                        annotations=ToolAnnotations(readOnlyHint=not write, destructiveHint=destructive, openWorldHint=write))(inner)
    return wrap


def _compute(*args: str) -> dict[str, Any]:
    r = subprocess.run([config.COMPUTE, *args, "--json"], capture_output=True, text=True, timeout=10)
    if r.returncode:
        raise jobs.JobError("The job scheduler isn't answering right now.")
    return json.loads(r.stdout)


@tool("See free machines and units")
def compute_status() -> dict[str, Any]:
    """What is free on the user's machines, what is running, Colab units left, and the last jobs started from Claude chats."""
    room = _compute("room")
    out: dict[str, Any] = dict(
        room_for_more_jobs={r["label"]: r["jobs"] or r.get("why", "full") for r in room["room"]},
        waiting=room["waiting"],
        running=len(_compute("status").get("running") or []),
    )
    try:
        with urllib.request.urlopen(config.PAGE, timeout=5) as h:
            page = json.load(h)
        out["colab_units"] = {a["name"]: dict(left=a.get("balance"), an_hour_now=a.get("rate")) for a in page["accounts"]}
    except (OSError, ValueError, KeyError):
        out["colab_units"] = "could not read them just now"
    out["jobs_from_claude_chats"] = jobs.recent(8)
    return out


@tool("Run a job", write=True)
def job_run(
    title: Annotated[str, Field(min_length=3, max_length=80, description="What it does, in a few plain words. Shown on the dashboard, so nothing private.")],
    script: Annotated[str, Field(description="The whole script. It starts in an empty results folder: write results there with plain file names. Input files are in the folder named by the IN environment variable.")],
    language: Annotated[Literal["python", "bash"], Field(description="Python 3 has numpy, pandas, scipy, pillow, matplotlib and torch on every machine but the home server.")] = "python",
    files: Annotated[dict[str, str] | None, Field(description="Text files for the job: name to content, like {'data/a.csv': '...'}. Up to 1 million characters.")] = None,
    results_from: Annotated[list[str] | None, Field(max_length=10, description="IDs of finished jobs whose results this one reads, in $IN/<job_id>/.")] = None,
    gpu_gb: Annotated[int, Field(ge=0, le=21, description="GPU memory needed, in GB. 0 means no GPU. Something slow doesn't need a GPU unless its code uses one.")] = 0,
    cpus: Annotated[int, Field(ge=1, le=8, description="Processor threads. The script reads how many it got from OFFLOAD_THREADS.")] = 4,
    minutes: Annotated[int, Field(ge=1, le=config.MAX_MINUTES, description="Stop it after this long. A few times what you expect it to take.")] = config.DEFAULT_MINUTES,
    max_units: Annotated[float, Field(gt=0, le=config.MAX_UNITS, description="Most Colab units it may use. Leave it at 5 unless the user said more in this chat.")] = config.DEFAULT_UNITS,
    internet: Annotated[bool, Field(description="The script needs to download something. It then runs on Colab.")] = False,
    private: Annotated[bool, Field(description="Set true when anything in it is personal (messages, health, money, confidential work). It then stays on the home server, with no internet or GPU.")] = False,
) -> dict[str, Any]:
    """Start a script on one of the user's machines and get a job ID right away. The scheduler picks the machine and keeps the line. The script can't see the user's own files, only what you pass in."""
    job_id = jobs.start(title=" ".join(title.split()), script=script, language=language, files=files or {}, results_from=results_from or [], gpu_gb=gpu_gb,
                        cpus=cpus, minutes=minutes, max_units=max_units, internet=internet, private=private)
    return dict(job_id=job_id, status="waiting", next="Call job_check with this ID; wait_seconds lets it wait for the end.")


@tool("Check a job")
def job_check(
    job_id: JobId,
    wait_seconds: Annotated[int, Field(ge=0, le=45, description="Wait up to this long for it to finish before answering.")] = 0,
    log_chars: Annotated[int, Field(ge=0, le=20000, description="How much of the end of its printed output to return.")] = 3000,
) -> dict[str, Any]:
    """How a job is doing: waiting, starting, running, done, failed or stopped, with the end of what it printed."""
    end = time.monotonic() + wait_seconds
    while jobs.state(job_id)["status"] in jobs.ACTIVE and time.monotonic() < end:
        time.sleep(1)
    out = jobs.describe(job_id)
    f = jobs.folder(job_id)
    if out["status"] not in jobs.ACTIVE:
        out["result_files"] = len(jobs.results(f))
    out["log"] = jobs.log_tail(job_id, log_chars) if log_chars else ""
    return out


PICTURES = {".png": "png", ".jpg": "jpeg", ".jpeg": "jpeg", ".gif": "gif", ".webp": "webp"}


@tool("Get a job's results")
def job_files(
    job_id: JobId,
    name: Annotated[str | None, Field(description="A file from the list, to read it. Leave out to get the list.")] = None,
    start: Annotated[int, Field(ge=0, description="For a long text file: the character to start at.")] = 0,
) -> Any:
    """The files a job wrote. Without a name: the list. With one: its text, or the picture itself. Files under out.partial come from a job that was cut off, and the newest may be incomplete."""
    f = jobs.folder(job_id)
    found = {str(p.relative_to(f)).removeprefix("out/"): p for p in jobs.results(f)}
    if name is None:
        out: dict[str, Any] = dict(files=[dict(name=n, bytes=p.stat().st_size) for n, p in list(found.items())[:200]], total=len(found))
        if jobs.state(job_id)["status"] in jobs.ACTIVE:
            out["note"] = "The job is still going. Results arrive when it ends."
        return out
    p = found.get(name)
    if p is None:
        raise ToolError("No such file in this job's results. Leave name out to see the list.")
    kind, size = PICTURES.get(p.suffix.lower()), p.stat().st_size
    if kind:
        if size > 3_000_000:
            raise ToolError("That picture is over 3 MB. Run a small job with results_from to shrink it.")
        return Image(data=p.read_bytes(), format=kind)
    if size > 20_000_000:
        raise ToolError("That file is over 20 MB. Run a small job with results_from to pull out the part you need.")
    raw = p.read_bytes()
    if b"\0" in raw[:8000]:
        raise ToolError(f"That isn't text or a picture, so it can't be shown here. It is on the home server at {p}.")
    text = raw.decode("utf-8", "replace")
    out = dict(name=name, text=text[start:start + 50_000], total_chars=len(text))
    if start + 50_000 < len(text):
        out["next_start"] = start + 50_000
    return out


@tool("Stop a job", write=True, destructive=True)
def job_stop(job_id: JobId) -> dict[str, Any]:
    """Stop a job started from a Claude chat, waiting or running. It can't touch other jobs. What it wrote so far may be lost."""
    return jobs.stop(job_id)


async def health(request: Request) -> JSONResponse:
    return JSONResponse({"status": "ok"})


def build_app():
    from .auth import BearerAuthMiddleware
    from .mcp_usage import instrument
    from .oauth import oauth_routes

    instrument(mcp, "compute")
    app = mcp.streamable_http_app()
    manager = mcp.session_manager
    if not hasattr(manager, "session_idle_timeout"):
        raise RuntimeError("This MCP SDK has no session_idle_timeout; sessions would never be dropped")
    manager.session_idle_timeout = config.SESSION_IDLE_TIMEOUT
    for route in [*oauth_routes, Route("/health", health, methods=["GET"])]:
        app.routes.insert(0, route)
    app.add_middleware(BearerAuthMiddleware)
    return app


def main() -> None:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(levelname)s] %(name)s: %(message)s", stream=sys.stderr)
    if len(config.MCP_TOKEN) < 32 or not config.OAUTH_CLIENT_SECRET:
        sys.exit("COMPUTE_MCP_TOKEN and COMPUTE_OAUTH_CLIENT_SECRET must be set")
    import uvicorn

    uvicorn.run(build_app(), host=config.BIND_HOST, port=config.PORT, proxy_headers=True, forwarded_allow_ips="127.0.0.1")


if __name__ == "__main__":
    main()
