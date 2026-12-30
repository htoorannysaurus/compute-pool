# Read-only session check (run with the colab CLI's python). Prints JSON {name: "live"|"gone"} for our local
# sessions, comparing local endpoints with the server's assignments WITHOUT pruning anything (`colab sessions`
# prunes, which can drop a just-created runtime and make the ssh proxy auto-create a wrong-shape one).
import json, os, sys
from colab_cli.common import State
st = State()
if os.environ.get('COLAB_SESSIONS'): st.config_path = os.environ['COLAB_SESSIONS']
local = st.store.list()
eps = {a.endpoint for a in st.client.list_assignments()}
print(json.dumps({n: ("live" if s.endpoint in eps else "gone") for n, s in local.items()}))
