#!/bin/bash
# ssh ProxyCommand for colab-run: connect only to a session that already exists in the account's local list; never let
# `colab ssh --proxy-mode -s NAME` auto-create a (standard-shape) runtime under our name. colab-run exports
# COLAB_SESSIONS (and XDG_DATA_HOME for the secondary sign-in); without them it reads ~/.config/colab-remote/account.
name=$1
here=$(cd "$(dirname "$(readlink -f "$0")")" && pwd)
key=${COLAB_SSH_KEY:-$HOME/.ssh/colab_pool}; key=${key/#\~/$HOME}
if [ -z "$COLAB_SESSIONS" ]; then
  if [ "$(cat ~/.config/colab-remote/account 2>/dev/null)" = secondary ]; then
    export COLAB_SESSIONS=$HOME/.local/state/colab-secondary/sessions.json XDG_DATA_HOME=$HOME/.local/state/colab-secondary/data
  else export COLAB_SESSIONS=$HOME/.config/colab-cli/sessions.json; fi
fi
python3 -c 'import json,sys; d=json.load(open(sys.argv[2])); sys.exit(0 if sys.argv[1] in d else 1)' "$name" "$COLAB_SESSIONS" 2>/dev/null \
  || { echo "colab-run proxy: no local session $name; refusing to auto-create (run colab-run up)" >&2; exit 1; }
exec env PYTHON_KEYRING_BACKEND=keyrings.alt.file.PlaintextKeyring "$HOME/.local/share/uv/tools/google-colab-cli/bin/python" -I "$here/proxy_ssh.py" --config "$COLAB_SESSIONS" ssh --proxy-mode -s "$name" -i "$key.pub"
