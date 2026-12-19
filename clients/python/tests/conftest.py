"""Test isolation: no test here may see the developer's (or CI runner's)
real identity.

``Credentials.from_env`` (statefs_client/credentials.py) falls back to
``~/.statefs/identity`` and a handful of ``STATEFS_*`` env vars when nothing
is passed explicitly to ``Client(...)``. Every test that builds a bare
``Client()`` (or one without credentials) relies on that fallback resolving
to "nothing configured" — on a machine that HAS an enrolled identity, the
client instead tries a real credential exchange and fails differently
(confirmed by hand: 20-25 of 38 tests fail that way, depending on which
STATEFS_* env vars are also set), which is neither what the test is
checking nor reproducible in CI.

Patching ``HOME`` alone is NOT enough: ``DEFAULT_IDENTITY_PATH`` is a
MODULE-LEVEL constant (credentials.py, computed as
``os.path.join(os.path.expanduser("~"), ".statefs", "identity")`` once, at
import time — before any fixture runs). A test-time ``monkeypatch.setenv
("HOME", ...)`` changes ``os.environ`` but never touches that already-
computed constant, so the real path stays live for the whole test run. The
fixture below patches the constant itself, which ``Credentials.from_env``
looks up fresh (as a global) on every call, so this takes effect regardless
of import order."""

import os

import pytest

import statefs_client.credentials as credentials

STATEFS_ENV_VARS = (
    "STATEFS_API_KEY",
    "STATEFS_KEY_FILE",
    "STATEFS_PRIVATE_KEY",
    "STATEFS_TENANT",
    "STATEFS_DIRECTORY",
    "STATEFS_ID_TOKEN",
    "STATEFS_ID_TOKEN_COMMAND",
)


@pytest.fixture(autouse=True)
def no_real_identity(tmp_path, monkeypatch):
    """Point HOME (and the module's already-resolved default identity path)
    at an empty temp dir, and strip every credential env var the client
    honours, so ``~/.statefs/identity`` and the environment ladder rungs
    (statefs_client/credentials.py Credentials.from_env) never resolve to a
    real, enrolled identity — on this machine or any other."""
    monkeypatch.setenv("HOME", str(tmp_path))
    monkeypatch.setattr(
        credentials, "DEFAULT_IDENTITY_PATH",
        os.path.join(str(tmp_path), ".statefs", "identity"),
    )
    for var in STATEFS_ENV_VARS:
        monkeypatch.delenv(var, raising=False)
