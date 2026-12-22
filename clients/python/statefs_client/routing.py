"""Where a read goes: the leader, or a replica (Go: ``Target``,
``Replica``, ``ReadMode``, ``Target.ReadURLFor``).

``Client.route`` answers the directory's JSON. ``Target.from_route``
turns it into the group's members, and ``read_url_for`` picks the member a
read uses under a ``ReadMode``. ``Client.scan``, ``head`` and ``events``
take ``read_mode=`` and ``at_least=`` and do this for you.

A replica trails the leader. Any mode other than ``PRIMARY_ONLY`` accepts
a read that may be behind a write the caller has already made."""

from __future__ import annotations

import random
from dataclasses import dataclass, field
from enum import Enum
from typing import Any, Callable, Dict, Tuple


class ReadMode(str, Enum):
    """Which members of a group a read may use. A plain string works too:
    ``"primary-only"``, ``"replica-first"`` or ``"any"``. Any other value
    reads the leader."""

    PRIMARY_ONLY = "primary-only"
    """The leader. The default, and the only mode that reads your own
    writes without asking the member to enforce a position."""

    REPLICA_FIRST = "replica-first"
    """A replica; the leader only when no replica is eligible."""

    ANY = "any"
    """Any eligible member, the leader included: spreads a read fleet over
    the whole group."""


@dataclass(frozen=True)
class Replica:
    """One replica of a target's group, as the directory last heard from it.

    ``position`` is the namespace's replicated position the replica had
    reported when the route was answered. It is a HINT, not a promise: 0
    means an empty namespace or a replica that has reported nothing yet.
    ``suspect`` means the directory doubts its liveness."""

    base_url: str = ""
    control_url: str = ""
    position: int = 0
    suspect: bool = False

    def external_url(self) -> str:
        return self.base_url

    def in_cluster_url(self) -> str:
        return self.control_url or self.base_url


@dataclass(frozen=True)
class Target:
    """A namespace's routing answer: the owning group and its members."""

    namespace: str = ""
    node_id: str = ""
    base_url: str = ""  # the group's registered URL (the fallback)
    primary: str = ""  # the leader's external URL ("" when leaderless)
    primary_control: str = ""  # the leader's in-cluster control URL
    replicas: Tuple[Replica, ...] = field(default_factory=tuple)  # freshest first

    @classmethod
    def from_route(cls, namespace: str, answer: Dict[str, Any]) -> "Target":
        """The target in ``GET /api/v1/cluster/route/{ns}``'s answer."""
        primary = answer.get("primary") or {}
        replicas = tuple(
            Replica(base_url=r.get("base_url") or "", control_url=r.get("control_url") or "",
                    position=int(r.get("position") or 0), suspect=r.get("status") == "SUSPECT")
            for r in answer.get("replicas") or [])
        return cls(namespace=answer.get("namespace") or namespace, node_id=answer.get("node_id") or "",
                   base_url=answer.get("base_url") or "", primary=primary.get("base_url") or "",
                   primary_control=primary.get("control_url") or "", replicas=replicas)

    def read_url(self) -> str:
        """The leader when known, the group URL otherwise."""
        return self.primary or self.base_url

    def in_cluster_read_url(self) -> str:
        """``read_url`` for a caller inside the cluster: the leader's
        in-cluster control URL when it has one."""
        return self.primary_control or self.read_url()

    def read_url_for(self, mode: str, at_least: int = 0) -> str:
        """The member URL a read uses under ``mode``, chosen AT RANDOM among
        the eligible members (random needs no state, so many short-lived
        processes still spread evenly).

        ``at_least`` is a position the read must not be behind: a replica
        that reported less is not eligible. The position is a hint, so this
        narrows the choice and does not make the read safe by itself.

        Never "": with no eligible replica it is the leader, and with no
        leader the group URL. These are EXTERNAL URLs; a caller inside the
        cluster uses ``in_cluster_read_url_for``."""
        return self._pick(mode, at_least, Replica.external_url, self.read_url)

    def in_cluster_read_url_for(self, mode: str, at_least: int = 0) -> str:
        """``read_url_for`` over each member's in-cluster control URL."""
        return self._pick(mode, at_least, Replica.in_cluster_url, self.in_cluster_read_url)

    def _pick(self, mode: str, at_least: int, url_of: Callable[[Replica], str], leader: Callable[[], str]) -> str:
        if mode not in (ReadMode.REPLICA_FIRST, ReadMode.ANY):
            return leader()

        eligible = [url_of(r) for r in self.replicas if not r.suspect and r.position >= at_least and url_of(r)]
        # The leader is eligible under ANY, and the fallback under
        # REPLICA_FIRST only when no replica qualifies.
        if (mode == ReadMode.ANY or not eligible) and leader():
            eligible.append(leader())

        if not eligible:
            return leader()

        return random.choice(eligible)
