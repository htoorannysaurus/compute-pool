"""Reads one Colab account: balance, units per hour and the machines that are on. Read only.

Run with the colab CLI's own python and that account's XDG_DATA_HOME (server.py does both). It reads the CLI's saved
sign-in, refreshes it in memory only and never writes it back, so it can't disturb colab-run or sign anyone out.
It asks two questions (ccu-info, assignments) and can't start, stop or keep a machine awake.
Prints {"balance","rate","active","machines":[{"endpoint","kind","accelerator","high_ram"}]}; exits 1 on any failure."""
import json, sys

try:
    from google.auth.transport.requests import AuthorizedSession, Request
    from google.oauth2.credentials import Credentials
    from keyrings.alt.file import PlaintextKeyring
    from colab_cli.client import Client, Prod

    saved = PlaintextKeyring().get_password("google-colab-cli", "oauth_token")
    if not saved: raise RuntimeError("no saved sign-in")
    creds = Credentials.from_authorized_user_info(json.loads(saved))
    if not creds.valid: creds.refresh(Request())
    client = Client(Prod(), AuthorizedSession(creds))
    u = client.get_consumption_user_info()
    out = dict(balance=u.paid_compute_units_balance, rate=u.consumption_rate_hourly, active=u.assignments_count, machines=None)
    if u.assignments_count == 0:
        out["machines"] = []
    else:
        try:
            out["machines"] = [dict(endpoint=a.endpoint, kind=a.variant.name, accelerator=a.accelerator.value,
                                    high_ram=bool(a.machine_shape.value)) for a in client.list_assignments()]
        except Exception:
            pass   # the balance is still good; the page says how many are on
    print(json.dumps(out))
except Exception as e:
    print(type(e).__name__, file=sys.stderr)   # the name only: messages can carry addresses or tokens
    sys.exit(1)
