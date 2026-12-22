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
    NotFoundError,
    NotServableError,
    OverBudgetError,
    PassphraseRequiredError,
    StatefsError,
    TooLargeError,
    UnauthenticatedError,
    printable,
)
from .events import EventStream

__all__ = [
    "Client",
    "Credentials",
    "EventStream",
    "IdentityFile",
    "printable",
    "AuthError",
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
    "NotFoundError",
    "NotServableError",
    "OverBudgetError",
    "PassphraseRequiredError",
    "StatefsError",
    "TooLargeError",
    "UnauthenticatedError",
]
