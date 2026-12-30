#!/usr/bin/env python3
"""With COMPUTE_QUIET=1, names on the page must be bland (quiet.py). Run: python3 test_quiet.py"""
import json, quiet

def job(**k): j = dict(k); quiet.job(j); return j
a = job(title="Acme merger model: train the loader, pass 3", detail="Training", area="", project="ml-project", name="ssh", info=dict(id=7, runs="node acme.mjs", chat="ml-project acme data"))
assert (a["title"], a["detail"], a["project"], a["info"]) == ("ML project training: model, loader, pass 3", "Job 7", "ML project", dict(id=7, runs="node script", chat="ML project: data")), a
assert job(title="Finance job", place="finance", name="Finance job") == dict(title="Home admin job", detail="", area="", place="", name="job")
b = job(title="Strange new thing nobody listed", project="secret-folder", name="odd_script.py", info=dict(runs="python3 odd_script.py"))
assert not any(w in json.dumps(b).lower() for w in ("strange", "nobody", "secret", "odd")), b
t = dict(title="My app checks", detail="Login page", area="", project="my-app", name="tests"); assert job(**t) == t
d = quiet.day_projects([dict(name="ml-project", jobs=3, units=2.0, parts=[dict(name="acme", jobs=1, units=.5), dict(name="xyz", jobs=1, units=.5), dict(name="loader", jobs=1, units=1.0)]), dict(name="ml-abc", jobs=1, units=1.0, parts=[])])
assert [(p["name"], p["jobs"], p["units"], [(q["name"], q["jobs"]) for q in p["parts"]]) for p in d] == [("ML project", 4, 3.0, [("Other", 2), ("Loader", 1)])], d
s = quiet.state(dict(gate=dict(runs=[dict(command="python3 build_acme.py", place="ml-project", chat="ml-project")], groups=[dict(door=False, agent="claude", command=f"node {x}.mjs", place="ml-a", times=1, chats=1, cores=1, mb=2, took=3) for x in "ab"])))
assert s["gate"] == dict(runs=[dict(command="python3 script", place="ML project", chat="ML project")], groups=[dict(door=False, agent="claude", command="node script", place="ML project", times=2, chats=2, cores=1, mb=2, took=3)]), s
print("ok")
