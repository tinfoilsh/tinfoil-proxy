"""Run with the Hermes Agent Python environment: python test/hermes_subscription.py."""

import base64
import hashlib
import io
import os
import shutil
import tempfile
import unittest
from concurrent.futures import ThreadPoolExecutor
from contextlib import redirect_stdout
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import patch
from urllib.parse import parse_qs, urlsplit

import httpx

PROVIDER = "tinfoil-proxy"
MODEL = "gpt-oss-120b"
PROXY = "http://127.0.0.1:3301/v1"


class HermesSubscriptionTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        home = cls.enterClassContext(tempfile.TemporaryDirectory())
        cls.enterClassContext(patch.dict(os.environ, {
            "HOME": home,
            "HERMES_HOME": home,
            "TINFOIL_API_KEY": "paid-key",
            "OPENROUTER_API_KEY": "other-provider-key",
        }, clear=True))
        shutil.copytree(Path(__file__).resolve().parents[1] / "hermes", Path(home) / "plugins" / PROVIDER)
        from providers import get_provider_profile

        cls.profile = get_provider_profile(PROVIDER)

    def test_browser_login_renewal_and_logout(self):
        from hermes_cli.auth_constants import AuthError
        from hermes_cli.runtime_provider import resolve_runtime_provider

        def resolve():
            return resolve_runtime_provider(requested=PROVIDER, target_model=MODEL)

        with self.assertRaises(AuthError):
            resolve()

        grants = []
        args = SimpleNamespace(provider=PROVIDER, timeout=10)
        with ThreadPoolExecutor() as executor:
            def approve(url):
                nonlocal params, callback
                parsed = urlsplit(url)
                self.assertEqual((parsed.scheme, parsed.netloc, parsed.path),
                                 ("https", "dash.tinfoil.sh", "/oauth/authorize"))
                params = parse_qs(parsed.query)
                self.assertEqual(params["client_id"], ["oauthc_tinfoil_hermes"])
                self.assertEqual(params["scope"], ["inference:api offline_access"])
                self.assertEqual(params["code_challenge_method"], ["S256"])
                redirect = params["redirect_uri"][0]
                self.assertRegex(redirect, r"^http://127\.0\.0\.1:\d+/oauth/callback$")
                callback = executor.submit(httpx.get, redirect, trust_env=False,
                                           params={"state": params["state"][0], "code": "test-code"})

            def tokens(url, *, data, **kwargs):
                self.assertEqual(url, "https://api.tinfoil.sh/oauth/token")
                self.assertEqual(data["client_id"], params["client_id"][0])
                grants.append(data["grant_type"])
                if len(grants) == 1:
                    self.assertEqual(data["code"], "test-code")
                    self.assertEqual(data["redirect_uri"], params["redirect_uri"][0])
                    digest = hashlib.sha256(data["code_verifier"].encode()).digest()
                    self.assertEqual(base64.urlsafe_b64encode(digest).decode().rstrip("="),
                                     params["code_challenge"][0])
                else:
                    self.assertEqual(data["refresh_token"], "refresh-1")
                return httpx.Response(200, json={
                    "access_token": f"access-{len(grants)}",
                    "refresh_token": f"refresh-{len(grants)}",
                    "expires_in": 1 if len(grants) == 1 else 3600,
                    "token_type": "Bearer",
                })

            params, callback = {}, None
            with (
                patch("hermes_cli.auth_device_flow._can_open_graphical_browser", return_value=True),
                patch("webbrowser.open", approve),
                patch("httpx.post", tokens),
                redirect_stdout(io.StringIO()),
            ):
                self.profile.auth_handler("add", args)
                self.assertEqual(callback.result().status_code, 200)
                runtime = resolve()
                self.assertEqual(grants, ["authorization_code", "refresh_token"])
                self.assertEqual(runtime["api_key"], "access-2")
                self.assertEqual(runtime["base_url"], PROXY)
                self.assertEqual(runtime["provider"], PROVIDER)
                self.profile.auth_handler("logout", args)
                with self.assertRaises(AuthError):
                    resolve()

    def test_override_cannot_send_a_grant_to_another_endpoint(self):
        from agent.agent_runtime_helpers import _provider_supplied_client

        with self.assertRaisesRegex(ValueError, "Tinfoil Proxy"):
            _provider_supplied_client(SimpleNamespace(provider=PROVIDER), {
                "base_url": "https://other.example.invalid/v1", "api_key": "access",
            })

    def test_picker_excludes_non_agent_models_and_needs_no_token(self):
        def catalog(url, **kwargs):
            self.assertEqual(url, f"{PROXY}/models")
            self.assertNotIn("headers", kwargs)
            return httpx.Response(200, request=httpx.Request("GET", url), json={"data": [
                {"id": MODEL, "type": "chat", "tool_calling": True},
                {"id": "safety", "type": "safety", "tool_calling": True},
                {"id": "text-only", "type": "chat", "tool_calling": False},
            ]})

        with patch("httpx.get", catalog):
            self.assertEqual(self.profile.fetch_models(api_key="access"), [MODEL])


if __name__ == "__main__":
    unittest.main()
