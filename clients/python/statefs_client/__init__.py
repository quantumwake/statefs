"""statefs cluster client: login, scoped namespaces, streaming append/scan.

Quick start (Colab / Jupyter):

    from statefs_client import Client
    c = Client("http://directory.statefs.localhost", ingress="127.0.0.1:80")
    c.login("alice", "s3cret")
    ns = c.create_namespace(scope={"firm": "acme"})
    c.append(ns, [{"event": "login", "user": "u-1"}])
    rows = list(c.scan(ns))
"""

from .client import Client
from .credentials import Credentials, IdentityFile
from .errors import (
    AuthError,
    ClientTooOldError,
    ConflictError,
    CordonedError,
    DirectoryError,
    DurabilityNotConfirmed,
    EventsUnsupportedError,
    ExportCutError,
    LeadershipUnsettled,
    NoAccountsError,
    NoProviderError,
    NoProvidersRouteError,
    KindNotAllowedError,
    NotFoundError,
    NotServableError,
    OverBudgetError,
    PassphraseRequiredError,
    PositionsUnsupportedError,
    StatefsError,
    TooLargeError,
    UnauthenticatedError,
    printable,
)
from .events import EventStream
from .routing import ReadMode, Replica, Target
from .signin import Pick, account_orgs, choose_tenants, parse_invitation, pick_org, pick_provider, same_issuer

# The same value as `version` in pyproject.toml (tests/test_version.py).
__version__ = "0.6.0"

__all__ = [
    "Client",
    "Credentials",
    "EventStream",
    "IdentityFile",
    "Pick",
    "ReadMode",
    "Replica",
    "Target",
    "account_orgs",
    "choose_tenants",
    "parse_invitation",
    "pick_org",
    "pick_provider",
    "printable",
    "same_issuer",
    "AuthError",
    "ClientTooOldError",
    "ConflictError",
    "CordonedError",
    "DirectoryError",
    "DurabilityNotConfirmed",
    "EventsUnsupportedError",
    "ExportCutError",
    "LeadershipUnsettled",
    "NoAccountsError",
    "NoProviderError",
    "NoProvidersRouteError",
    "KindNotAllowedError",
    "NotFoundError",
    "NotServableError",
    "OverBudgetError",
    "PassphraseRequiredError",
    "PositionsUnsupportedError",
    "StatefsError",
    "TooLargeError",
    "UnauthenticatedError",
]
