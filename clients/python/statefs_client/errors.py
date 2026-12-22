"""The exceptions of the statefs client. Every one is a ``StatefsError``,
so ``except StatefsError`` still catches them all."""

from __future__ import annotations

from typing import Optional


class StatefsError(Exception):
    """Base error: unexpected HTTP answers land here with status + body."""


class AuthError(StatefsError):
    """Login refused, or a scoped call without a valid bearer (401/403)."""


class NotFoundError(StatefsError):
    """Namespace not pinned / unknown resource (404)."""


class CordonedError(StatefsError):
    """The namespace's writes are frozen (423)."""


class LeadershipUnsettled(StatefsError):
    """Leadership did not settle within the bounded retries."""


class OverBudgetError(StatefsError):
    """One of the member's two budget refusals is already spent —
    HTTP 503, code "over_memory_budget" (2026-09-18 incident: the
    block-load memory budget, already spent by other in-flight reads) or
    "over_write_budget" (RFC-0022 D-M8: the member-wide unsealed-bytes
    budget, already spent by other appends). Both are wrapped identically:
    transient, retry_after names how long the member itself suggested
    waiting (its own Retry-After header; None if it sent none). This
    client never retries it automatically — a plain 503 is otherwise
    "leadership in motion" on append (see Client.append), and
    re-resolving/retrying a budget refusal would be wasted work that also
    hides the refusal from the caller, who owns whatever policy comes
    next."""

    def __init__(self, message: str, retry_after: Optional[float]):
        super().__init__(message)
        self.retry_after = retry_after


class TooLargeError(StatefsError):
    """An append was refused as too large — HTTP 413, code
    "append_too_large" (over APPEND_MAX_BYTES), "append_too_many_rows"
    (over APPEND_MAX_ROWS), or "row_too_large" (RFC-0022 D-M9: one record
    over APPEND_MAX_ROW_BYTES — the message names that record's index), or
    a body an in-front proxy refused before it ever reached a member (no
    "code" field, but still HTTP 413)."""


class DurabilityNotConfirmed(StatefsError):
    """A sync append is leader-durable and replicating, but the replica
    quorum did not confirm within the leader's timeout. ``result`` holds
    the leader-side append result; blind retries would duplicate rows."""

    def __init__(self, message: str, result: Optional[dict]):
        super().__init__(message)
        self.result = result


class ConflictError(StatefsError):
    """The request conflicts with what exists (HTTP 409): for example a
    display name that is already taken."""


class PassphraseRequiredError(AuthError):
    """The enrollment token was made with a passphrase and none was
    presented. The token is NOT spent: ask, then redeem again."""


class EventsUnsupportedError(NotFoundError):
    """This member does not serve a live tail. Use ``scan`` instead."""


class NoProvidersRouteError(NotFoundError):
    """The directory is older than ``GET /auth/providers``."""


class NoAccountsError(StatefsError):
    """This directory does not serve the account routes."""


class DirectoryError(StatefsError):
    """A refusal from an account or person-invitation route. ``code`` is
    the directory's machine code (``no_seat``, ``slug_taken``, ...);
    ``signup`` is the sign-up policy a ``signup_closed`` refusal names."""

    def __init__(self, status: int, code: str, message: str, signup: str = ""):
        label = f"HTTP {status} {code}" if code else f"HTTP {status}"
        super().__init__(f"directory answered {label}: {message}")
        self.status = status
        self.code = code
        self.message = message
        self.signup = signup
