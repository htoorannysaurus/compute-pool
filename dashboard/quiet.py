"""Optional (COMPUTE_QUIET=1): makes every job name on the page bland, for when other people can see your screen. It is the last step
before the data leaves the server, so everything that reads /api/state gets it.

A job shows its project under a bland name and what kind of work it is. From projects that aren't ORDINARY, only words
in SAFE get through; a word nobody thought of is left out, not shown. Edit RULES, ORDINARY and SAFE to fit your projects.
"""
import re

OTHER = "Other project"
RULES = [(re.compile(rx, re.I), name) for rx, name in (      # first match wins, so the private ones come first
    (r"^(?:private|personal|finance|health) job$", "Home admin"),
    (r"ml-project|^ml-", "ML project"), (r"my-app|^my app", "My app"), (r"^compute|colab-run", "Compute pool"))]
ORDINARY = {"My app", "Compute pool"}      # nothing to hide: these keep their full names
FIXED = {"Early jobs, no name kept", "Quick tests"}

KINDS = [(re.compile(rx, re.I), say) for rx, say in ((r"speed|bench|perf", "speed test"), (r"record|\brec_", "sound recording"), (r"pictures?|render|shots?\b", "pictures"), (r"videos?\b", "videos"), (r"review", "review"),
         (r"\bfix", "fix"), (r"\bbuild", "build"), (r"import", "import"), (r"\bsync", "sync"), (r"bug|debug|probe", "bug hunt"), (r"train", "training"), (r"audio|transcrib", "audio"), (r"check|verify|test|smoke", "checks"))]
SAFE = {w: w for w in """data dataset loader model models layers export import index search upload download cache queue login settings menu page pages
    screens report charts table images audio music text speed size memory full quick pass round wave part batch fix step review sync docs setup""".split()}
SAFE |= {"perf": "speed", "eval": "review", "evaluation": "review", "datasets": "dataset", "imports": "import", "img": "images", "photos": "images", "ui": "screens"}
COUNTED = {"pass", "round", "wave", "part", "batch", "fix", "step"}
PROGRAMS = re.compile(r"^(?:python3?|node|bash|bun|chrome|chrome-headless-shell|ssh|find|du|rsync|ffmpeg|git|go|cargo|make|tar|pnpm\S*|npm|npx|hermesc|blender|colab-run|cpu-offload|heavy)$")


def group_of(*texts):
    """The bland project name for what these texts say. The private kinds win over all others."""
    texts = [str(t) for t in texts if t]
    return next((name for rx, name in RULES if any(rx.search(t) for t in texts)), OTHER)


def topic(*texts):
    """At most three safe words, each once, a number kept after words like "round"."""
    out = []
    for t in texts:
        ws = re.findall(r"[a-z]+|\d+", str(t or "").lower())
        for i, w in enumerate(ws):
            say = SAFE.get(w)
            if not say or say in ("review", "fix", "import", "sync", "speed") and not (w in COUNTED and ws[i + 1:i + 2] and ws[i + 1].isdigit()): continue
            if w in COUNTED:
                if not (ws[i + 1:i + 2] and len(ws[i + 1]) < 3 and ws[i + 1].isdigit()): continue
                say = f"{say} {ws[i + 1]}"
            if say not in out and not any(say.split()[0] == o.split()[0] for o in out): out.append(say)
    return ", ".join(out[:3])


def kind(*texts):
    return next((say for t in texts for rx, say in KINDS if t and rx.search(str(t))), "")


def said(g, does, about):
    """Like "ML project training: loader, pass 3"."""
    return f"{g} {does or ''}".strip() + (f": {about}" if about else "") if does or about else f"{g} job"


def job(j):
    """One running, waiting or finished job, changed in place."""
    info = j.get("info") or {}; raw = j.pop("raw", None) or ()
    title, detail = j.get("title") or "", j.get("detail") or ""
    g = group_of(title, detail, j.get("area"), j.get("project"), j.get("place"), *raw, info.get("chat"), info.get("runs"))
    if g in ORDINARY: return
    does, about, n = kind(detail, title, info.get("runs"), j.get("name"), *raw), topic(title) or topic(detail), info.get("id") or j.get("job_id")
    j["title"] = said(g, does, about)
    j["detail"] = f"Job {n}" if n else ""
    j["area"] = ""
    for k in ("project", "place"):
        if j.get(k): j[k] = "" if k == "place" else g
    if j.get("name"): j["name"] = does or "job"
    if info.get("runs"): info["runs"] = program(info["runs"])
    if info.get("chat"): info["chat"] = chat(info["chat"], g)


def chat(name, g):
    return name if not name or g in ORDINARY else said(g, kind(name), topic(name)).removesuffix(" job")


def program(command):
    first = str(command or "").split(" ")[0]
    return (first + (" script" if " " in str(command) else "")) if PROGRAMS.match(first) else "a script"


def gate_row(r):
    g = group_of(r.get("place"), r.get("chat"), r.get("command"))
    if r.get("chat"): r["chat"] = chat(r["chat"], g)
    r["place"] = g
    if g in ORDINARY: return
    if not str(r.get("command")).startswith(("ssh ", "colab-run ", "cpu-offload ", "heavy ")) or len(r["command"].split()) > 2: r["command"] = program(r.get("command"))


def merged(rows, key, add, most=()):
    """Rows that have the same name now become one."""
    out = {}
    for r in rows:
        k = key(r)
        if k not in out: out[k] = r; continue
        for f in add: out[k][f] = (out[k].get(f) or 0) + (r.get(f) or 0)
        for f in most: out[k][f] = max(out[k].get(f) or 0, r.get(f) or 0)
    return list(out.values())


def day_projects(projects):
    out = []
    for p in projects:
        if p["name"] in FIXED: out.append(dict(p, parts=[])); continue
        g = group_of(p["name"])
        parts = p.get("parts") or []
        out.append(dict(p, name=g, parts=[dict(q, name=cap(topic(q["name"]) or kind(q["name"]) or "other")) for q in parts] if g not in ORDINARY else [dict(q) for q in parts]))
    by = {}
    for p in out:
        if p["name"] in by: old = by[p["name"]]; old["jobs"] += p["jobs"]; old["units"] += p["units"]; old["parts"] += p["parts"]
        else: by[p["name"]] = p
    big = lambda rows: sorted(rows, key=lambda r: -r["units"])
    return big(dict(p, parts=big(merged(p["parts"], lambda q: q["name"], ("jobs", "units")))) for p in by.values())


def cap(s): return s[:1].upper() + s[1:]


def state(s):
    """The whole answer of /api/state, changed in place."""
    lists = [s.get("running"), s.get("waiting"), s.get("recent"), s.get("done")]
    for a in s.get("accounts") or []:
        for m in a.get("machines") or []: lists += [m.get("running"), m.get("queue")]
    home = s.get("home") or {}
    for m in home.get("machines") or []: lists += [m.get("running"), m.get("waiting")]
    lists.append(home.get("recent"))
    seen = set()            # one job can be in two lists
    for l in lists:
        for j in l or []:
            if id(j) not in seen: seen.add(id(j)); job(j)
    for d in s.get("days") or []:
        if d.get("projects"): d["projects"] = day_projects(d["projects"])
    gate = s.get("gate") or {}
    for r in (gate.get("groups") or []) + (gate.get("runs") or []): gate_row(r)
    if gate.get("groups"): gate["groups"] = merged(gate["groups"], lambda r: (r["door"], r["agent"], r["command"], r["place"]), ("times", "chats"), ("cores", "mb", "took"))
    limits = (s.get("computed") or {}).get("limits")
    if limits: s["computed"]["limits"] = [dict(l, key=group_of(l["key"].split(":")[0], l["key"])) for l in limits]
    return s
