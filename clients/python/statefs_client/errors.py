"""The exceptions of the statefs client. Every one is a ``StatefsError``,
so ``except StatefsError`` still catches them all."""

from __future__ import annotations

from typing import Optional


class StatefsError(Exception):
    """Base error: unexpected HTTP answers land here with status + body.

    An error made from an HTTP answer carries ``status`` (the HTTP status)
    and ``body`` (the server's words, at most 8 KiB). Both are None and ""
    for an error raised before any answer."""

    status: Optional[int] = None
    body: str = ""


class AuthError(StatefsError):
    """Login refused, or a scoped call without a valid bearer (401/403)."""


class UnauthenticatedError(AuthError):
    """HTTP 401: the credential itself was refused (rejected, or a token
    that expired). Exchanging the credential again may cure it. A 403 is a
    refusal of access and stays a plain ``AuthError``. Go: ``IsUnauthenticated``."""


class KindNotAllowedError(AuthError):
    """HTTP 403, code ``kind_not_allowed``: a row of an append has a kind
    that the ticket does not allow (RFC-0035). Nothing of the append was
    stored. ``row`` is the position of the refused row, from 0. ``kind`` is
    its kind as the member sent it, "" when the row has none. Go:
    ``KindNotAllowedError``."""

    def __init__(self, message: str, row: int, kind: str):
        super().__init__(message)
        self.row = row
        self.kind = kind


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


class NotServableError(StatefsError):
    """HTTP 507, code "block_exceeds_budget": the block this read needs is
    larger than the member's whole block-load budget. Unlike
    ``OverBudgetError``, a retry on the same member never succeeds: read a
    smaller page or raise the budget. Go: ``IsNotServable``."""


class ExportCutError(StatefsError):
    """An export whose answer ended before the Parquet file was complete.
    No file is left at the path. Go: ``ErrExportCut``."""


class PositionsUnsupportedError(StatefsError):
    """A query with ``positions`` whose answer does not say how many rows
    its view had. An earlier service ignores the field and answers over
    EVERY row, with nothing else to show it, so the client raises this and
    never returns those rows. Go: ``ErrPositionsUnsupported``."""

    def __init__(self) -> None:
        super().__init__("the query service is too old for positions: its answer has no view_rows, "
                         "so it can cover every row; upgrade the query service")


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


class NoProviderError(StatefsError):
    """The directory lists no sign-in provider. Go: ``ErrNoProvider``."""


class NoAccountsError(StatefsError):
    """This directory does not serve the account routes."""


class ClientTooOldError(StatefsError):
    """HTTP 426, code ``client_too_old``: the directory accepts no client
    of this name below ``min_version``. The client names itself with
    ``Client(user_agent="<name>/<version>")``; today the directory sets a
    floor for ``parley`` only.

    ``client``, ``version`` and ``min_version`` are the directory's words.
    ``upgrade`` is the list of commands that bring the client up to date,
    and ``message`` is the directory's text, which names them too. The
    error's own text shows them through ``printable``."""

    def __init__(self, client: str, version: str, min_version: str, message: str, upgrade: list):
        text = message or f"{client} {version} is older than {min_version}, the oldest this directory accepts"
        if upgrade and not message:
            text += "; upgrade with: " + " or ".join(upgrade)

        super().__init__(f"HTTP 426: {printable(text)}")
        self.status = 426
        self.client = client
        self.version = version
        self.min_version = min_version
        self.message = message
        self.upgrade = list(upgrade)


class DirectoryError(StatefsError):
    """A refusal from an account or person-invitation route. ``code`` is
    the directory's machine code (``no_seat``, ``slug_taken``, ...);
    ``signup`` is the sign-up policy a ``signup_closed`` refusal names."""

    def __init__(self, status: int, code: str, message: str, signup: str = ""):
        # The text shows the server's words through printable; ``code`` and
        # ``message`` keep them as they came, for a caller to compare.
        label = f"HTTP {status} {printable(code)}" if code else f"HTTP {status}"
        super().__init__(f"directory answered {label}: {printable(message)}")
        self.status = status
        self.code = code
        self.message = message
        self.signup = signup


# The escapes Go's strconv.QuoteRune writes for these characters.
_SHORT_ESCAPES = {"\a": "\\a", "\b": "\\b", "\f": "\\f", "\n": "\\n", "\r": "\\r", "\t": "\\t", "\v": "\\v"}


def printable(text: str) -> str:
    """Text of another machine, safe to show in a terminal. A server's
    words can hold control characters, which move the cursor or change the
    title, and marks that turn the direction of the text. Each such
    character becomes its escape (``\\n``, ``\\x1b``, ``\\u202e``) on the
    same line. Go: ``Printable``."""
    if text.isprintable():
        return text

    return "".join(ch if ch.isprintable() else _escape(ch) for ch in text)


def _escape(ch: str) -> str:
    """One character as Go's strconv.QuoteRune writes it, without quotes."""
    if ch in _SHORT_ESCAPES:
        return _SHORT_ESCAPES[ch]

    code = ord(ch)
    if code < 0x80:
        return f"\\x{code:02x}"

    if code < 0x10000:
        return f"\\u{code:04x}"

    return f"\\U{code:08x}"
