# Dashboard

`python3 server.py` serves the page on `127.0.0.1:8845`. Python standard library only. It reads and never starts, stops or wakes anything.
Settings come from `~/.config/compute-pool/config.env`; what your own machines are called and have comes from `home.json` beside it.

| File | What it does |
|---|---|
| `server.py` | Gathers everything into `/api/state`. `?view=now` is the short version the MCP connector reads |
| `page.html` | The page. Read on every request, so a change is live at once |
| `home_read.py` | One look at the PC or MacBook over ssh: load, memory, battery, games. Asks Tailscale first, if you have it, so sleeping machines stay asleep |
| `account_read.py` | One Colab account's units, with the `colab` tool's saved sign-in. Writes nothing |
| `pc_read.mjs` | Optional third account, read through a Chrome on the PC that is signed in to it (`PC_CDP`, default `http://127.0.0.1:9222`) |
| `jobnames.py` | Turns commands into plain words. Add your projects to `AREAS`. Never shows a path, a secret or a private folder |
| `quiet.py` | With `COMPUTE_QUIET=1`, replaces names with bland ones, for a screen others can see. Made for its author's kind of projects: edit the lists |
| `src/workshop.js` | The 3D tab. `build.sh` bundles it into `assets/` (`npm i three esbuild @fontsource-variable/archivo` once) |

`python3 test.py serve busy 8861` shows the page with made-up jobs. Others: `idle`, `home`, `priority`, `gate`, `failing`, `nothing`.

- Job names: `compute run --label "Training the small model"` is the best one. If your agent app sets `COMPUTE_CHAT_ID` on what it starts, and
  keeps `{"id": "title"}` in `~/.local/state/computed/chats.json`, the page shows the chat's title.
- Units used are drops in the balance log that `colab-run reap` writes. The split by project is an estimate from job times.
- A failed reading keeps the last number and its time. It never shows a zero or a guess.
- `~/.local/state/heavy` and `~/.local/state/cpu-offload` are logs of other launchers. Nothing breaks when they are missing.
