"""No secret the client holds appears in a repr or str: a log line or a
traceback that shows a Credentials, an IdentityFile or a Client must not
print a key, a password or a token."""

from statefs_client import Client, Credentials, IdentityFile


def test_repr_never_shows_a_secret():
    secrets = ["sk_SECRETKEY", "pw-SECRET", "idt.SECRET.jwt", "echo cmd-SECRET", "SEEDSECRET", "cluster-SECRET",
               "pre-SECRET"]
    ident = IdentityFile(username="u", alg="ed25519", private_key="SEEDSECRET", public_key="PUB")
    creds = Credentials(id_token="idt.SECRET.jwt", id_token_command="echo cmd-SECRET", api_key="sk_SECRETKEY",
                        username="alice", password="pw-SECRET", key_file="/k", identity=ident, tenant="acme")
    c = Client("http://d", token="pre-SECRET", api_key="sk_SECRETKEY", cluster_token="cluster-SECRET")
    shown = [repr(creds), str(creds), repr(ident), repr(c), repr(c.credentials), repr(c._tickets)]
    for text in shown:
        for secret in secrets:
            assert secret not in text, (secret, text)

    assert repr(creds) == ("Credentials(id_token=<set>, id_token_command=<set>, api_key=<set>, username='alice', "
                           "password=<set>, key_file='/k', identity=<set>, tenant='acme', id_token_source=None)")
    assert repr(Credentials()) == ("Credentials(id_token=None, id_token_command=None, api_key=None, username=None, "
                                   "password=None, key_file=None, identity=None, tenant=None, id_token_source=None)")
    assert "PUB" in repr(ident) and "private_key" not in repr(ident)
    assert creds == Credentials(**{f: getattr(creds, f) for f in creds.__dataclass_fields__})  # eq unchanged
