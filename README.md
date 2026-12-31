# Compute pool

One command for every heavy job. You say what the job needs; a small scheduler picks the machine, keeps the line and
brings the results back. It was built for a house where several coding agents work at once and one small server kept
running out of memory.

```bash
compute pool pnpm test                       # tests, linters: this server or a Colab CPU, whichever has room
compute big pnpm build                       # whole-project checks and builds: Colab CPU first
compute run --vram 12G --in data/ --out out/ -- python3 train.py     # one Colab GPU, shared by several jobs
compute mac ssh laptop 'cd app && xcodebuild test'                   # Mac only
compute room                                 # how many more jobs fit now, per machine
```

## The parts

```
 you / your agents          Claude chats
        |                        |
     compute  <-------------  mcp/ (optional)
        |  Unix socket
     computed  ---- SQLite: jobs, learned limits, speeds
        |
   +----+-----------+----------------+
 server            PC / MacBook     Colab CPU x2, one Colab GPU
 systemd scope     ssh + a helper   colab/colab-run
        \                |               /
         +------- dashboard/ -----------+     compute-gate: notes heavy work that skipped `compute`
```

| Folder | What it is |
|---|---|
| `scheduler/` | Go. `computed` (the daemon), `compute` (the command), `compute-gate` (the watcher) |
| `colab/` | `colab-run`: starts, shares and stops Google Colab runtimes over ssh. Works alone too. [Notes](colab/README.md) |
| `dashboard/` | A web page of what runs and waits, load, memory, units left. Python standard library only. [Notes](dashboard/README.md) |
| `mcp/` | Optional MCP connector, so Claude chats can start jobs. [Notes](mcp/README.md) |
| `offload/` | `cpu-offload`: runs jobs on a PC or MacBook over ssh, with a copy of their files kept there |
| `deploy/` | systemd user units and example settings |

## Set it up

You need Linux with systemd on the machine that runs the scheduler (`compute-gate` and the memory limits use it), Go and a
C compiler to build, Python 3.12 or newer, `rsync` and `ssh`.

```bash
git clone <this repo> ~/compute-pool && cd ~/compute-pool
mkdir -p ~/.config/compute-pool ~/.config/systemd/user
cp deploy/config.example.env ~/.config/compute-pool/config.env      # then edit it
cp deploy/nodes.example.json ~/.config/compute-pool/nodes.json      # then edit it, see below
scheduler/build.sh                                                  # tests, builds, installs to ~/.local/bin
cp deploy/computed.service ~/.config/systemd/user/
systemctl --user daemon-reload && systemctl --user enable --now computed
compute status
```

**Describe your machines** in `nodes.json`. The ids are fixed, because the placement rules use them: `server`, `pc`, `mac`,
`pool-cpu-1`, `pool-cpu2-1` (Colab CPUs) and `pool-l4-1` (the one Colab GPU, whichever kind is up). Delete the ones you don't have:
a list with only `server` is a fine start. Set `cpus_total`, `ram_gb_total` and `max_slots` to what each machine can give.
How much the server keeps for itself (8 of 12 cores shared, no jobs under 2.5 GB free, 8 GB a job) is in `scheduler/internal/compute/`:
`share.go`, `health.go` and `exec.go`.

**Add Colab:** follow [colab/README.md](colab/README.md). It needs a plan with compute units.

**Add the dashboard:**

```bash
cp deploy/home.example.json ~/.config/compute-pool/home.json        # names and specs shown on the page
cp deploy/compute-dashboard.service ~/.config/systemd/user/
systemctl --user daemon-reload && systemctl --user enable --now compute-dashboard      # http://127.0.0.1:8845
```

It has no sign-in and listens on localhost only. To see it from elsewhere, put it behind something that has one, like
Cloudflare Access or an authenticating reverse proxy at `compute.example.com`.

### Adding a PC or MacBook

1. Give it a name in `~/.ssh/config` with key sign-in, and set `COMPUTE_PC_LINUX_HOST`, `COMPUTE_PC_WINDOWS_HOST` or `COMPUTE_MAC_HOST`.
   `dashboard/home_read.py` then reads its load, memory and battery. A machine that is asleep, busy, on battery or running one of
   `COMPUTE_GAME_PROCESSES` gets no jobs.
2. `compute mac <command>` works now: the command reaches the Mac itself (`ssh laptop ...`), the scheduler only gives it its turn.
3. To let ordinary jobs go there, link the helper that copies the files: `ln -s ~/compute-pool/offload/cpu-offload ~/.local/bin/`
   (or set `COMPUTE_OFFLOAD_BIN`). It needs `rsync` and `python3` on both ends. Each machine keeps a copy of what it was sent
   (`~/offload-cache` and `~/offload-root`, cleared over 30 GB), so a file it already has is not sent again. Each job's peak memory
   is measured there and shows in `compute` like a server job's.
   - **Windows PC:** jobs run in WSL Ubuntu. Run `cpu-offload setup-pc` once: it installs a small guard that stops WSL while one of
     `COMPUTE_GAME_PROCESSES` runs. On Linux each job watches for those itself.
   - Optional: `COMPUTE_PC_THREADS` and `COMPUTE_MAC_THREADS` (default 8), `COMPUTE_PC_HOME` and `COMPUTE_MAC_HOME` (asked once if unset).

## How it decides

- **What fits:** each machine has cores, slots and, for the GPU, memory. A job is placed when all three have room.
- **Whose turn:** the project holding the fewest cores goes next, then priority, then first come. `--prio background` waits for everybody else.
- **Where first:** checks and builds go to a warm Colab CPU or the server. A plain `python3 script.py` whose files are all in `--in` may use the MacBook or PC.
- **GPU:** jobs share one card. Say how much memory you need with `--vram`. A job that uses more is remembered, and gets more next time.
- **If a machine fails:** Colab out of capacity or a PC that went to sleep means another try elsewhere, where the job allows it.
- **If you close the terminal:** a job's place is its open socket, so it is free again at once.

A repo can carry a `.compute.json`:

```json
{ "project": "my-app", "privacy": "local-only", "default_vram_gb": 8 }
```

### What never leaves your machines

Colab is Google's computer. These rules are in the code and no flag turns them off:

- folders called `private`, `personal`, `finance`, `health`, `secrets`, `.ssh`, `.config` and the like, plus your `COMPUTE_PRIVATE_DIRS`
- commands that name `.env` files, keys or credentials
- your whole home folder as an input

A folder that isn't a git repo stays local unless you add `--privacy cloud-ok`. From a repo only git's files are uploaded, without anything
that looks like a secret. These are guard rails, not a guarantee: they read names, not contents.

## The gate

`compute-gate` finds heavy commands that agents started without `compute`: over one core for 20 seconds, or over 1.5 GB. It starts by only
writing them down, names but never whole commands. `compute-gate report` shows them. `compute-gate mode enforce` moves them into a small
shared allowance instead. It knows Claude Code, Codex and Antigravity by their program names (`agentKind` in `internal/gate/gate.go`).

```bash
cp deploy/compute-gate.service deploy/compute-ungated.slice ~/.config/systemd/user/
systemctl --user daemon-reload && systemctl --user enable --now compute-gate
```

## Tests

```bash
cd scheduler && go test ./...
cd colab && python3 test_line.py && python3 test_repo_fixes.py       # no Colab needed
cd dashboard && python3 test.py && python3 test_quiet.py             # made-up data
cd mcp && uv run pytest -q                                           # needs systemd and bwrap
```

## Included from others

three.js (MIT) is bundled in `dashboard/assets/workshop.js`. The fonts Archivo and Newsreader are under the SIL Open Font License
(`dashboard/assets/*-LICENSE.txt`).
