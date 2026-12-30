# Compute connector (optional)

An MCP server that lets your Claude chats (web, phone, voice) run Python or bash scripts through `compute`. Same line, machines and
privacy rules as every other job. It never picks a machine and never buys units.

- **Tools:** `compute_status`, `job_run`, `job_check`, `job_files`, `job_stop`.
- **Listens on** `127.0.0.1:8426`. Claude has to reach it over https, for example a Cloudflare Tunnel at `https://compute-mcp.example.com/mcp`.
- **Sign-in:** put Cloudflare Access in front of `/oauth/authorize` only. The server checks Access's signed token against `ACCESS_ALLOWED_EMAILS`,
  returns only to Claude's own address, and gives a 30-day token. It refuses everybody until all three `ACCESS_` settings are filled in.

This runs code sent from a chat on your machines. Read `runner.py` and the limits below before you open it to the internet.

## Set it up

```bash
cd ~/compute-pool/mcp && uv sync
cp ../deploy/mcp.example.env ~/.config/compute-pool/mcp.env && chmod 600 ~/.config/compute-pool/mcp.env      # then fill it in
cp ../deploy/compute-mcp.service ~/.config/systemd/user/
systemctl --user daemon-reload && systemctl --user enable --now compute-mcp
```

Then add `https://compute-mcp.example.com/mcp` as a custom connector in Claude.

## How a job runs

1. `job_run` makes `~/compute-jobs/<id>/` and starts `supervise.py` in its own systemd unit, so restarting the connector leaves jobs alone.
2. The supervisor runs `compute run ... -- python3 in/runner.py` and watches the limits.
3. `runner.py` starts the script in `out/`. On Linux it runs inside `bwrap`, on a Mac inside `sandbox-exec`: it sees only its own folder and has
   no network. A machine that can't do this returns 97 and the job goes elsewhere.
4. On Colab the script has the internet and no lock: it could see files other jobs uploaded to that machine.

## Limits (`config.py`)

| What | Limit |
|---|---|
| Units per job | 5 unless asked, 20 at most, counted as the whole price of the machine while the script runs |
| Units per day, all connector jobs | 20 |
| Time | 30 minutes unless asked, 10 hours at most; given up after 6 hours without a machine |
| Jobs at once | 6 |
| Private jobs | home server only, no internet or GPU; the title is not kept |
| Kept | job folders 14 days; one line per job for good in `~/compute-jobs/jobs.jsonl` |

The count leaves out the minutes a machine takes to start and the 5 to 10 it stays on after.

Sign one app out: put its client id in `REVOKED_OAUTH_CLIENT_IDS` and restart. Sign all out: change `COMPUTE_MCP_TOKEN`.
Tool calls are logged without their content in `~/.local/share/mcp-usage/usage.db`.
