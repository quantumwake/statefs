"""A client that holds a cluster token (an operator client) never signs in
with the default identity file of this home folder. Without the rule, an
operator script on a person's machine also signed a sign-in with that
person's key. The environment rung still applies."""
import os

from statefs_client import Client, credentials


def _plant_identity():
    path = credentials.DEFAULT_IDENTITY_PATH
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w") as f:
        f.write("{}")
    return path


def test_cluster_token_skips_the_default_identity_file():
    _plant_identity()
    c = Client("http://directory.statefs.localhost", cluster_token="ct-1")
    assert not c.credentials.configured()
    assert c.credentials.key_file is None


def test_without_cluster_token_the_default_file_is_still_used():
    path = _plant_identity()
    c = Client("http://directory.statefs.localhost")
    assert c.credentials.key_file == path


def test_cluster_token_still_takes_the_environment(monkeypatch):
    _plant_identity()
    monkeypatch.setenv("STATEFS_API_KEY", "sk_from_env")
    c = Client("http://directory.statefs.localhost", cluster_token="ct-1")
    assert c.credentials.api_key == "sk_from_env"
    assert c.credentials.key_file is None
