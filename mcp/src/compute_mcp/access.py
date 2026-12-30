"""Who may approve a sign-in, and where a sign-in may return to.

/oauth/authorize approves by itself, so it must know that you are the one asking.
Cloudflare Access signs you in and adds a signed token to the request. That token
is checked here rather than trusted: other processes on this
machine reach the server without passing Cloudflare, and could send any header.
"""

import logging

import jwt

from . import config

logger = logging.getLogger(__name__)

ACCESS_HEADER = "cf-access-jwt-assertion"

# The only places a sign-in code may be sent. Anything else could collect a code
# by sending your signed-in browser here.
_CLAUDE_CALLBACKS = {
    "https://claude.ai/api/mcp/auth_callback",
    "https://claude.com/api/mcp/auth_callback",
}


class AccessDenied(Exception):
    """The request does not prove that an allowed account signed in."""


_jwk_client: jwt.PyJWKClient | None = None


def _signing_key(token: str):
    """Cloudflare's public key for this token. Keys are cached and refetched when they rotate."""
    global _jwk_client
    if _jwk_client is None:
        _jwk_client = jwt.PyJWKClient(
            f"https://{config.ACCESS_TEAM_DOMAIN}/cdn-cgi/access/certs",
            headers={"User-Agent": "mcp-access-check"},
            lifespan=3600,
            timeout=5,
        )
    return _jwk_client.get_signing_key_from_jwt(token).key


def verify_access(token: str | None) -> str:
    """Return the signed-in account's email, or raise AccessDenied. Any doubt is a refusal."""
    if not (config.ACCESS_TEAM_DOMAIN and config.ACCESS_AUD and config.ACCESS_ALLOWED_EMAILS):
        raise AccessDenied("Access settings are missing")
    if not token:
        raise AccessDenied("no Access token")
    try:
        claims = jwt.decode(
            token,
            _signing_key(token),
            algorithms=["RS256"],
            audience=config.ACCESS_AUD,
            issuer=f"https://{config.ACCESS_TEAM_DOMAIN}",
            options={"require": ["exp", "iat", "aud", "iss"]},
        )
    except Exception as exc:
        raise AccessDenied(type(exc).__name__) from exc
    email = str(claims.get("email") or "").strip().lower()
    if email not in config.ACCESS_ALLOWED_EMAILS:
        raise AccessDenied("account not allowed")
    return email


def redirect_allowed(uri: str) -> bool:
    """Whether a sign-in may return to this address."""
    return uri in _CLAUDE_CALLBACKS
