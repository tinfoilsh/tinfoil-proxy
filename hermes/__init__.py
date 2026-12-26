"""Hermes Agent provider for Tinfoil subscriptions through the local Tinfoil Proxy."""

import httpx
from hermes_cli.auth_oauth_pkce_plugin import (
    OAuthPKCEConfig,
    pkce_auth_handler,
    pkce_refresh_credential,
)
from providers import register_provider
from providers.base import ProviderProfile

PROXY_URL = "http://127.0.0.1:3301/v1"
CATALOG_TIMEOUT = 8.0
DISPLAY_NAME = "Tinfoil Proxy"
PROVIDER = "tinfoil-proxy"
CHAT_TYPE = "chat"
BILLING_CHOICE = {"billing": "choose"}
OAUTH = OAuthPKCEConfig(
    client_id="oauthc_tinfoil_hermes",
    authorize_url="https://dash.tinfoil.sh/oauth/authorize",
    token_url="https://api.tinfoil.sh/oauth/token",
    allowed_hosts=("api.tinfoil.sh",),
    redirect_path="/oauth/callback",
    scopes=("inference:api", "offline_access"),
    extra_authorize_params=BILLING_CHOICE,
    extra_token_params=BILLING_CHOICE,
    label=DISPLAY_NAME,
)
_pkce = pkce_auth_handler(OAUTH)


def proxy_auth(action, args):
    if action == "add":
        from agent.credential_pool import load_pool
        from hermes_cli.auth_constants import AuthError

        if load_pool(PROVIDER).entries():
            raise AuthError(
                f"Run `hermes auth logout {PROVIDER}` before switching billing methods.",
                provider=PROVIDER,
                code="already_connected",
            )
    return _pkce(action, args)


class TinfoilProxy(ProviderProfile):
    def get_hostname(self) -> str:
        # A loopback hostname alone cannot identify a provider.
        return ""

    def missing_credentials_hint(self) -> str:
        return f"Run `hermes auth add {PROVIDER}` to sign in with {DISPLAY_NAME}."

    def create_client(self, **kwargs):
        if str(kwargs.get("base_url", "")).rstrip("/") != PROXY_URL:
            raise ValueError(f"{DISPLAY_NAME} requires the local Tinfoil Proxy at {PROXY_URL}.")
        return None

    def fetch_models(self, *, api_key=None, base_url=None, timeout=CATALOG_TIMEOUT) -> list[str] | None:
        # The router's public catalog also lists non-chat services.
        try:
            response = httpx.get(f"{PROXY_URL}/models", timeout=timeout, trust_env=False)
            response.raise_for_status()
            models = response.json()["data"]
        except (httpx.HTTPError, ValueError, KeyError, TypeError):
            return None
        if not isinstance(models, list):
            return None
        return [
            model["id"]
            for model in models
            if isinstance(model, dict)
            and model.get("type") == CHAT_TYPE
            and model.get("tool_calling") is True
            and isinstance(model.get("id"), str)
            and model["id"]
        ] or None


register_provider(
    TinfoilProxy(
        name=PROVIDER,
        display_name=DISPLAY_NAME,
        description="Use API credits or your subscription through the local Tinfoil Proxy.",
        base_url=PROXY_URL,
        strict_client=True,
        auth_type="oauth_external",
        auth_handler=proxy_auth,
        refresh_credential=pkce_refresh_credential(OAUTH),
        # An empty OAuth pool must stop resolution rather than fall through to OpenRouter.
        registry_auth_type="api_key",
        env_vars=("TINFOIL_PROXY_ACCESS_TOKEN",),
        fallback_models=("gpt-oss-120b",),
        # The access token lives 15 minutes and Hermes checks a pool row's
        # expiry only when it selects the credential (session/turn start):
        # refresh once 10 minutes or less remain, so a turn never starts on a
        # token that dies a few seconds into it.
        proactive_refresh_margin_seconds=600,
    )
)
