"""Every request needs a token this server signed, except the sign-in steps and /health."""

from starlette.middleware.base import BaseHTTPMiddleware
from starlette.requests import Request
from starlette.responses import JSONResponse

from .tokens import validate_access_token

_OPEN = {
    "/health",
    "/.well-known/oauth-authorization-server",
    "/oauth/authorize",
    "/oauth/token",
    "/oauth/register",
}


class BearerAuthMiddleware(BaseHTTPMiddleware):
    async def dispatch(self, request: Request, call_next):
        if request.url.path in _OPEN:
            return await call_next(request)
        kind, _, token = request.headers.get("Authorization", "").partition(" ")
        if kind.lower() != "bearer" or not validate_access_token(token):
            return JSONResponse({"error": "Invalid or missing token"}, status_code=401)
        return await call_next(request)
