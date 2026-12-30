"""Says in plain words what a job is doing. The one place job names are made.

A name comes from, in order: the label the job was given (`compute run --label`), its chat's title, the real command
inside any ssh, bash -c or wrapper, and last its project. Whole commands and paths are never returned: only words from
the lists here, a script's file name, and a slug the job was given. Jobs from private folders get a neutral name.
"""
import json, os, re, shlex
from pathlib import Path
import pool_config as conf

HOME = str(Path.home())

# ---------- private folders ----------
PRIVATE_WORD = re.compile(r"(?:^|[/_\-])(%s)(?=$|[/_\-.])" % "|".join(map(re.escape, conf.PRIVATE)), re.I)
IN_HOME = re.compile(r"(?:~|\$HOME|%s)(/[^\s'\"`;|&)]*)" % re.escape(HOME))


def private_area(project, cwd, words):
    """The neutral word for a private folder this job comes from or reads, else "". When unsure it is private.
    PrivateName in scheduler/internal/compute/names.go is the same rule."""
    cwd = str(cwd or ""); text = " ".join(map(str, words or []))
    places = [str(project or ""), *(m[1] for m in IN_HOME.finditer(cwd + " " + text))]
    if cwd.rstrip("/") == HOME: places += ["/" + w for w in re.split(r"[\s'\";|&=]+", text) if "/" in w and w[0] not in "/~$"]
    return next((m[1].capitalize() for p in places if (m := PRIVATE_WORD.search(p))), "")


# ---------- secrets ----------
SECRET = [(re.compile(r"(bearer|basic)\s+[^\s'\"]+", re.I), r"\1 ***"),
          (re.compile(r"((?:[\w-]*(?:token|secret|passw(?:or)?d|passwd|api[_-]?key|apikey|credential|cookie|auth)[\w-]*)(?:\s*[=:]\s*|\s+))(\"[^\"]*\"|'[^']*'|[^\s'\"]+)", re.I), r"\1***"),
          (re.compile(r"(//)[^/\s:@]+:[^/\s@]+@"), r"\1***@"), (re.compile(r"((?:^|\s)(?:-u|--user|sshpass\s+-p)\s*)\S+"), r"\1***"),
          (re.compile(r"\b(?:sk|pk|rk|ghp|gho|ghs|github_pat|xox[a-z]|glpat|hf|AKIA|AIza|ya29|eyJ)[-_.\w]{12,}"), "***"),
          (re.compile(r"(?<![\w/.-])(?=[A-Za-z0-9+=]*\d)(?=[A-Za-z0-9+=]*[A-Za-z])[A-Za-z0-9+=]{28,}(?![\w/.-])"), "***")]


def without_secrets(text):
    for rx, to in SECRET: text = rx.sub(to, text)
    return text


# ---------- the real command inside its wrappers ----------
SHELLS = {"bash", "sh", "zsh", "dash"}
RUNNERS = {"env", "timeout", "nice", "ionice", "nohup", "exec", "time", "command", "xvfb-run", "sudo", "caffeinate", "stdbuf", "taskset", "chrt", "setsid", "arch"}
SSH_VALUES = set("-o -R -L -D -p -i -F -J -l -b -c -E -m -S -W -w -Q -O -e -I -B".split())
COMPUTE_VALUES = {"--cpus", "--vram", "--gpu-mem", "--prio", "--priority", "--needs", "--project", "--kind", "--label", "--privacy", "--on", "--in", "--out", "--timeout", "--cwd", "--profile", "--items"}
ASIDE = {"cd", "export", "set", "source", ".", "mkdir", "echo", "printf", "ulimit", "trap", "(", ")", "{", "}", "[", "[[", "test", "true", "false", "rm", "cp", "mv", "ln", "touch", "chmod", "sed", "grep", "awk", "tail", "head", "wc", "tee",
         "sort", "cut", "tr", "unset", "wait", "exit", "return", "if", "then", "else", "fi", "for", "do", "done", "while", "kill", "date", "read", "local", "eval", "pushd", "popd"}
base = lambda w: str(w).rstrip("/").rsplit("/", 1)[-1]


def pieces(text):
    """The separate commands in one line of shell."""
    try:
        lex = shlex.shlex(text.replace("\\\n", " ").replace("\n", " ; "), posix=True, punctuation_chars=True); lex.whitespace_split = True; lex.commenters = ""
        words = list(lex)
    except ValueError:                         # cut short, or quotes this can't read
        return [p.replace("'", "").replace('"', "").split() for p in re.split(r"&&|\|\||[;|\n]", text)]
    out = [[]]
    for w in words:
        if w and set(w) <= set("();<>|&"): out.append([]) if not set(w) & set("<>") else out[-1].append(">")
        else: out[-1].append(w)
    return out


def steps(words, deep=0):
    """Every program a command really runs, as word lists, with ssh, shells, env and our own launchers taken off."""
    words = [str(w) for w in words]
    if deep > 6: return []
    if len(words) == 1 and re.search(r"\s", words[0]): return [s for p in pieces(words[0]) for s in steps(p, deep + 1)]
    while words:
        n = base(words[0])
        if re.match(r"\w+=", words[0]) or words[0] in ("do", "then", "else", "!", "time"): words.pop(0); continue
        if n in RUNNERS:
            words.pop(0)
            while words and (words[0].startswith("-") or re.match(r"\d+[smh]?$", words[0])): words.pop(0)
            continue
        break
    if not words: return []
    n = base(words[0])
    if n in ASIDE: return []
    if n in SHELLS:
        inline = next((words[i + 1] for i, w in enumerate(words[:-1]) if re.match(r"-\w*c$", w)), None)
        if len(words) > 1 and base(words[1]) in ("compute", "heavy", "cpu-offload", "colab-run"): return steps(words[1:], deep + 1)
        if inline is not None: return [s for p in pieces(inline) for s in steps(p, deep + 1)]
    if n == "ssh":
        i = 1
        while i < len(words) and words[i].startswith("-"): i += 2 if words[i] in SSH_VALUES else 1
        rest = words[i + 1:]
        return [s for p in pieces(" ".join(rest)) for s in steps(p, deep + 1)] if rest else []
    if n in ("compute", "heavy", "cpu-offload", "colab-run"):
        i = 1
        if i < len(words) and re.match(r"[a-z]+$", words[i]): i += 1
        while i < len(words) and words[i].startswith("-"):
            if words[i] == "--": i += 1; break
            i += 2 if words[i] in COMPUTE_VALUES else 1
        return steps(words[i:], deep + 1)
    return [words]


# ---------- words ----------
SCRIPT = re.compile(r"\.(py|sh|js|cjs|mjs|ts|mts|tsx|rb|go|pl|blend)$")
VERBS = {}
for doing, names in (("Checking", "verify verifies check checks checking test tests validate smoke confirm baseline audit regression regressions"),
                     ("Taking pictures of", "render renders shoot shot shots capture screenshot screenshots"),
                     ("Speed test:", "bench benchmark perf profile"), ("Building", "build builds bundle bake make generate gen pack"),
                     ("Importing", "import"), ("Converting", "convert encode transcode compress"), ("Making videos of", "video videos"),
                     ("Looking into", "diag diagnose debug probe inspect repro"), ("Transcribing", "transcribe whisper"),
                     ("Reviewing", "eval review scan compare measure score analyze"), ("Fixing", "fix repair patch"), ("Downloading", "download fetch pull"),
                     ("Syncing", "sync"), ("Training", "train"), ("Installing", "install setup")):
    for w in names.split(): VERBS[w] = doing
KEEP = {"baseline", "review", "fix", "video", "videos"}      # say something even when another verb was picked
NOISE = set("run runs runner main index mac macos live tmp temp js new old mjs sh py extra only local full script job cli lib do my the go id".split())
SAY = {"gpu": "GPU", "cpu": "CPU", "ui": "screens", "ab": "A/B", "i18n": "translations", "db": "database", "api": "API", "pdf": "PDF", "ios": "iPhone", "ci": "checks", "html": "HTML", "css": "CSS", "csv": "CSV", "json": "JSON"}      # words that read better another way
DULL = re.compile(r"(?:tmp|temp|tools?|scripts?|src|out|work|dev|tests?|bin|lib|run|r\d+|v\d+|projects|scratch|worktrees|apps?|packages|web|site)$", re.I)


def words_of(name):
    name = SCRIPT.sub("", base(name)); name = re.sub(r"([a-z])([A-Z])", r"\1 \2", name).lower()
    out = []
    for w in re.split(r"[^a-z0-9]+", name):
        if m := re.fullmatch(r"(r|round|w|wave|p|part|fix|step|test|batch|v)(\d{1,2})", w):
            out += [f"v{m[2]}"] if m[1] == "v" else [{"r": "round", "w": "wave", "p": "part"}.get(m[1], m[1]), m[2]]
        elif m := re.fullmatch(r"(\d{1,2})([a-z]{3,})", w): out += [m[1], m[2]]
        elif m := re.fullmatch(r"([a-z]{3,})\d{1,2}", w): out.append(m[1])
        elif w: out.append(w)
    return [w for w in out if not re.fullmatch(r"\d{3,}|[0-9a-f]{7,}", w)]


def cap(s): return s[:1].upper() + s[1:]


def from_name(name, usual=None):
    """Plain words for a file name or a slug, like "verify_fix2.mjs" or "train-small-model". None when nothing in it says anything."""
    ws = words_of(name)
    if len(ws) > 14: return None
    verb = next((w for w in ws if w in VERBS), None); doing = VERBS.get(verb) or usual
    rest = [SAY.get(w, w) for w in ws if not (w == verb and verb != "baseline" or w in NOISE or w in VERBS and w not in KEEP)]
    small = ("and", "of", "the", "to", "with")
    while rest and rest[-1] in small: rest.pop()
    while rest and rest[0] in small: rest.pop(0)
    text = " ".join(rest)
    if not text or re.fullmatch(r"[\d ]+", text): return None
    return f"{doing} {text}" if doing else cap(text)


LOOKS = {"ls", "cat", "hostname", "uptime", "nvidia-smi", "pwd", "uname", "which", "df", "du", "ps", "free", "id", "whoami", "stat", "find", "lscpu", "sw_vers", "top", "env", "lsof", "sysctl"}
MANAGERS = {"pnpm", "npm", "npx", "yarn", "bun", "bunx", "vp", "vpx", "nx", "turbo"}
INTERPRETERS = {"node", "python", "python3", "tsx", "deno", "ruby", "perl", "bash", "sh", "zsh", "uv", "bun"}
TOOLS = [(r"check:changed|^check$|^check\b", "Code checks"), (r"i18n[:-]check", "Translation check"), (r"i18n", "Updating translations"), (r"knip", "Unused code check"), (r"type-?check|^tsc|^tsgo", "Type check"),
         (r"lint|biome", "Style check"), (r"^fmt|prettier|format", "Tidying code"), (r"playwright|browser", "Browser tests"), (r"vitest|jest|^test", "Tests"), (r"expo.*(export|prebuild|build)", "Building the phone app"),
         (r"build|bundle", "Building"), (r"^(install|i|ci|add)$", "Installing packages")]


def tests(words):
    """Tests, with the part of the app they cover when it is plain from the folder."""
    for w in reversed(words):
        if "/" in w and not w.startswith("-") and "node_modules" not in w and ".." not in w:
            ws = [SAY.get(x, x) for x in words_of(re.sub(r"\.(test|spec|browser)\b", "", w)) if x not in NOISE and x not in VERBS]
            if ws and len(ws) < 5: return "Tests: " + " ".join(ws)
    return "Tests"


def say_step(words, area):
    """(how sure, words) for one program. 3: a tool we know. 2: read from a file name. 1: only a rough idea. 0: nothing."""
    n, args = base(words[0]), words[1:]; line = " ".join(words)
    if n in ("vitest", "knip", "tsc", "tsgo", "oxlint", "eslint", "biome", "playwright", "jest", "expo", "prettier"): return 3, tests(args) if n in ("vitest", "jest") else next(say for rx, say in TOOLS if re.search(rx, line))
    if n in MANAGERS and args and not (n == "bun" and SCRIPT.search(args[0])):
        rest = list(args)
        while rest and (rest[0] in ("run", "exec", "x", "dlx") or rest[0].startswith("-")): rest = rest[2:] if rest[0] in ("--filter", "-F", "-C", "--dir", "--cwd", "--prefix") else rest[1:]
        if rest:
            got = " ".join(map(base, rest[:2])) if base(rest[0]) in ("vp", "expo", "gt") else base(rest[0])
            got = re.sub(r"^vp ", "", got)
            for rx, say in TOOLS:
                if re.search(rx, got): return 3, tests(rest) if say == "Tests" else f"Building {area}" if say == "Building" and area else "A build" if say == "Building" else say
            if SCRIPT.search(rest[0]): return say_step(["node", *rest], area)
            if re.fullmatch(r"[a-z][\w:-]{1,30}", rest[0]) and (t := from_name(rest[0].replace(":", "-"))): return 2, t
        return 0, None
    if n == "go" and args: return (3, {"test": "Tests", "build": f"Building {area}" if area else "A build", }.get(args[0])) if args[0] in ("test", "build") else (1, "Code checks") if args[0] in ("vet", "fmt") else (0, None)
    if n in ("cargo", "swift", "gradle", "gradlew", "make", "docker") and args:
        a = " ".join(args)
        return 3, "Tests" if re.search(r"\btest", a) else "Code checks" if re.search(r"check|clippy", a) else f"Building {area}" if area else "A build"
    if n in ("xcodebuild", "xcrun"):
        if n == "xcrun" and "simctl" not in line: return 0, None
        return 3, "Simulator tests" if "simctl" in line or re.search(r"\btest", line) else f"Building {area} for Apple devices" if area else "Building an Apple app"
    if n in ("pytest", "py.test"): return 3, tests(args)
    if n == "ffmpeg": return 3, "Taking stills from a video" if re.search(r"\.(png|jpe?g|webp)$", line) else "Converting audio" if re.search(r"\.(mp3|m4a|m4b|wav|flac|opus|ogg|aac)$", line) else "Converting video"
    if re.match(r"whisper|mlx_whisper|parakeet", n): return 3, "Transcribing audio"
    if n in ("rsync", "scp", "rclone"): return 1, "Copying files"
    if n in ("tar", "zip", "unzip", "7z", "zstd", "gzip"): return 1, "Packing files"
    if n in ("curl", "wget", "yt-dlp", "aria2c"): return 1, "Downloading"
    if n == "git": return 1, "Git work"
    if n in LOOKS: return 1, "A quick look around"
    if n == "sleep": return 1, "A short wait"
    if n in INTERPRETERS or re.match(r"python[\d.]+$", n) or SCRIPT.search(n) or n in ("blender", "Blender"):
        if "-m" in args[:3]:
            mod = args[args.index("-m") + 1:][:1]
            if mod and mod[0] in ("pytest", "unittest"): return 3, tests(args[args.index("-m") + 2:])
            args = [m.replace(".", "_") + ".py" for m in mod]
        elif re.fullmatch(r"-[cep]|--eval|-", (args or [""])[0]): return 1, None
        file = words[0] if SCRIPT.search(n) else next((a for a in args if SCRIPT.search(a)), None)
        if not file: return (3, "Blender work") if n.lower() == "blender" else (1, None)
        file = file.replace("\\", "/")
        if "$" in base(file) or "/$" in file: return 1, None
        if SCRIPT.sub("", base(file)) in ("main", "index", "run", "test", "cli", "app", "stage", "job", "go") and "/" in file and not DULL.match(base(os.path.dirname(file)) or "x"): file = os.path.dirname(file)
        text = from_name(file)
        return (2, text) if text else (1, None)
    if re.fullmatch(r"[a-z][a-z0-9-]{2,24}", n) and (t := from_name(n)): return 1, t
    return 0, None


def say_command(words, area=""):
    """What a command does, or None. The first program we know well, else the best guess."""
    best = (0, None)
    for s in steps(words)[:40]:
        got = say_step(s, area)
        if got[1] and got[0] >= 2: return got[1]
        if got[1] and got[0] > best[0]: best = got
    return best[1]


# ---------- a job ----------
AREAS = {"my-app": "My app", "ml-project": "ML project",      # examples: a project's folder name -> what to call it
         "mac": "", "tools": "", "misc": "", "tmp": "", "scratch": "", "run": "", "work": "", Path(HOME).name: ""}      # these say nothing
FOUND = {"app-checks": "App checks", "knip": "Unused code check", "i18n-check": "Translation check", "xcode-build": "Building an Apple app", "ios-test": "Simulator tests", "browser-test": "Browser tests", "blender": "Blender work", "whisper": "Transcribing audio",
         "ffmpeg": "Converting video or audio", "typecheck": "Type check", "lint": "Style check", "tests": "Tests", "check": "Code checks", "docker": "Building a container", "build": "A build",
         # what other launchers call theirs
         "whole-project check": "Code checks", "app checks": "App checks", "server tests": "Tests", "browser tests": "Browser tests", "simulator tests": "Simulator tests", "i18n check": "Translation check", "unused-code check": "Unused code check"}
OURS = {"Transcription": "Transcribing audio", "Video/audio job": "Converting video or audio"}      # these already say it well
BARE = {"ssh", "node", "bash", "sh", "zsh", "env", "python", "python3", "job", "a job", "other job", "heavy", "timeout", "bun", "npx", "uv", "Job", "Another job", "Background job", "Batch job", "cat", "ls", "hostname", "sleep", "find", "curl", "git", "echo"}


def area_of(project):
    p = str(project or "")
    if p in AREAS: return AREAS[p]
    return cap(re.sub(r"[-_]+", " ", p).strip()) if re.fullmatch(r"[\w .-]{2,40}", p) else ""


def name_job(project, caller, record=None, words=None, cwd="", chat=""):
    """title: what to call it. detail: what this one does, when the title is its chat or a label. area: the project, unless already said."""
    r = record or {}; words = r.get("cmd") or words or []; cwd = r.get("cwd") or cwd; caller = str(caller or "")
    kept = r.get("private") or private_area(project, cwd, words)
    if kept: return dict(title=f"{kept} job", detail="", area="", private=True)
    area = area_of(project)
    given = r.get("kind") or (caller if caller and caller not in FOUND and caller not in BARE and not SCRIPT.search(caller) and re.fullmatch(r"[a-z0-9]+(?:[-_][a-z0-9]+)+", caller) else "")
    does = OURS.get(caller) or given and from_name(given) or say_command(words, area) or FOUND.get(caller) or (from_name(caller) if SCRIPT.search(caller) or re.fullmatch(r"[\w-]+(?:[ /-][\w-]+){1,4}", caller) and caller not in BARE else None)
    if does == "A build" and area: does = f"Building {area}"
    known = bool(does); does = does or (f"{area} job" if area else "Unnamed job")
    label = re.sub(r"\s+", " ", without_secrets(str(r.get("label") or ""))).strip()[:80]
    title = cap(label) if label else chat or does
    detail = (chat if label else does if chat else "") or ""
    if chat and not label and not known: detail = "" if area and area.lower() in chat.lower() else does if area else ""
    if title == detail: detail = ""
    said = f"{title} {detail}".lower()
    if area and area.lower() in said: area = ""
    return dict(title=title, detail=detail, area=area, private=False, vague=not (known or label or chat))


# ---------- what `compute` wrote down when each job was submitted ----------
class Records:
    """~/.local/state/computed/names.jsonl, read as it grows. One line a job; a later line for the same job wins."""
    def __init__(self, path): self.path, self.at, self.file, self.by = Path(path), 0, None, {}

    def read(self):
        try:
            with open(self.path, "rb") as f:
                st = os.fstat(f.fileno())
                if self.file != st.st_ino or st.st_size < self.at: self.at, self.file, self.by = 0, st.st_ino, {}
                if st.st_size > self.at:
                    f.seek(self.at); new = f.read(); new = new[:new.rfind(b"\n") + 1]; self.at += len(new)
                    for line in new.splitlines():
                        try: r = json.loads(line); self.by[int(r["id"])] = r
                        except (ValueError, KeyError, TypeError): pass
        except OSError: pass
        return self.by
