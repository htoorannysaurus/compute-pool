# colab-run

Runs a command on a Google Colab runtime as if it were here. Files go to the same absolute paths there, and what lands in `--out`
comes back. Several jobs share one runtime; idle runtimes stop themselves. It uses Google's own `colab` command line tool over ssh.

Colab's terms don't allow everything: no torrents, mining, password cracking, hosting files or serving other people.
Check them for your plan. This never buys units.

## Set it up

```bash
uv tool install google-colab-cli --with keyrings-alt
export PYTHON_KEYRING_BACKEND=keyrings.alt.file.PlaintextKeyring     # colab-run uses this one: it works without a desktop
colab usage                                                          # signs in to Google the first time, then shows your units
ssh-keygen -t ed25519 -f ~/.ssh/colab_pool -N ''
ln -s ~/compute-pool/colab/colab-run ~/.local/bin/colab-run
cp ~/compute-pool/deploy/colab-reap.{service,timer} ~/.config/systemd/user/
systemctl --user daemon-reload && systemctl --user enable --now colab-reap.timer
colab-run up && colab-run status
```

The sign-in is a plain file in your home folder, so keep that folder private.

`reap` matters: it is what stops a forgotten runtime, and it writes the balance log the dashboard reads.

If you cloned somewhere else than `~/compute-pool`, set `COLAB_REMOTE_DIR` in `config.env`.

**A second account** (optional) stands in with a T4 while the first has no GPU free. Sign it in to a folder of its own, then set
`COLAB_ACCOUNTS=primary,secondary`:

```bash
XDG_DATA_HOME=~/.local/state/colab-secondary/data colab --config ~/.local/state/colab-secondary/sessions.json usage
```

## Use it

```bash
colab-run --in data/ --out out/ -- 'python3 train.py --epochs 3'       # CPU runtime
colab-run --gpu --gpu-mem 12 --in data/ --out out/ -- 'python3 train.py'
colab-run repo -- 'pnpm test'       # this git repo, with uncommitted edits, Node and packages installed for you
colab-run status | line | history | ssh | down --all
```

`colab-run --help` has the rest. With the scheduler running, use `compute` instead: it calls this and picks the machine.

## What it costs

| Runtime | Units an hour | Jobs at once | Stops after |
|---|---|---|---|
| CPU, 8 threads, 50 GB (two of them) | 0.26 | 6 | 4 h, second one 1 h |
| L4, 24 GB | 2.73 | 5 | 4 h |
| T4, 16 GB | 2.17 | 4 | 10 min |
| A100, 40 GB | 9.6 | 6 | 5 min |
| G4, 96 GB | about 11 | 16 | 5 min |
| H100, 80 GB | about 18 | 13 | 5 min |

Measured in 2026; yours may differ. GPUs are tried in the order of `GPU_CHAIN` near the top of `colab-run`: biggest first. **Put `"l4"` first if
you would rather spend less.** `BOXES` there holds the rates, places and idle times. `KINDS` in `dashboard/server.py` repeats them: change both.

## Sharing rules

- One line for all GPU jobs. `high` goes before `normal`, then `background`; within each, first come.
- While another project waits, one project holds at most half of a runtime. Folders are grouped by `COMPUTE_PROJECT_GROUPS`.
- A job starts when the card has the memory it asked for. Small jobs can't keep a big one waiting for ever.
- `background` never starts a GPU. It joins one that is on.
- `colab-run kick on` lets a `high` job push a `background` one off. Off unless you turn it on.
- When no GPU is free, Colab answers 503. The job waits and asks again every 150 seconds.

## Good to know

- A runtime can vanish at any time and lives 24 hours at most. Save as you go. A job whose runtime disappears runs once more on a new one.
- Colab allows one ssh connection per runtime, so everything shares one (`ssh_config`). A dead client can hold that place: `colab-run` clears it.
- `colab ssh --proxy-mode` makes a new runtime when the name is unknown. `proxy.sh` and `proxy_ssh.py` stop that.
- Never uploaded with `--git` or `repo`: `.env*`, keys, credentials, private folders. The list is `SECRET_PATTERNS` and `PRIVATE_DIRS`.
  What you name with `--in` is uploaded as it is.
- First start: it installs Blender, Chrome and Playwright on the runtime (`BOOTSTRAP`). Take out what you don't need.
- State: `~/.cache/colab-remote`. Logs: `~/.local/state/colab-run`.
- `--profile NAME` adds a set of inputs from `~/.config/colab-remote/profiles.json`: `{"my-dataset": ["~/data/set1"]}`.
