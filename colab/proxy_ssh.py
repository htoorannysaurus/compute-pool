# `colab ssh --proxy-mode` without its auto-create: when the named session is missing, the CLI makes a new standard CPU runtime
# under that name. An ssh retry just after a stop can do that, and leaves an unlisted runtime running.
# If a CLI update renames the function, this refuses to connect rather than run without the guard.
import sys
from colab_cli.commands import ssh
if not callable(getattr(ssh, "_auto_create_session", None)): sys.exit("colab-run proxy: the colab CLI changed; check proxy_ssh.py before connecting")
def refuse(*a, name=None, **k): print(f"colab-run proxy: no session {name}; not creating one", file=sys.stderr); sys.exit(1)
ssh._auto_create_session = refuse
from colab_cli.cli import main
sys.argv[0] = "colab"
sys.exit(main())
