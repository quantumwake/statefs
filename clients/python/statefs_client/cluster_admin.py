"""Directory calls about namespaces, groups and indexes: placement, the
namespace records, the group roster, and index management one index at a
time."""

from __future__ import annotations

from typing import Any, Dict, List, Optional
from urllib.parse import quote, urlencode


def _ns_path(ns: str) -> str:
    return "/api/v1/cluster/namespaces/" + quote(ns, safe="")


class ClusterAdminMixin:
    """``Client`` inherits it; it uses the client's ``_request``,
    ``_directory``, ``_json`` and ``_forget_owner``."""

    # ── placement and namespace records ────────────────────────────────

    def resolve(self, ns: str) -> Dict[str, Any]:
        """The PLACING resolution (``POST /api/v1/cluster/resolve/{ns}``,
        operator plane): an unpinned namespace is pinned to a group. Call
        it before the first append of a new namespace with a cluster token.
        Raises ``CordonedError`` when writes are frozen. ``route`` never
        places."""
        return self._json(self._request("POST", self.directory, "/api/v1/cluster/resolve/" + quote(ns, safe="")))

    def create_namespace_with(
        self,
        namespace: str = "",
        display_name: str = "",
        scope: Optional[Dict[str, Any]] = None,
        durability: str = "",
    ) -> Dict[str, Any]:
        """``create_namespace`` that answers the whole record: ``namespace``,
        ``display_name``, ``scope``, ``node_id``
        (``POST /api/v1/cluster/namespaces``). A taken display name raises
        ``ConflictError``."""
        return self._directory("POST", "/api/v1/cluster/namespaces", json={
            "namespace": namespace, "display_name": display_name,
            "scope": scope or {}, "durability": durability,
        })

    def find_by_owner(self, owner_membership_id: str, q: str = "", limit: int = 100,
                      offset: int = 0) -> List[Dict[str, Any]]:
        """The namespaces one seat created, optionally narrowed by display
        name (``GET /api/v1/cluster/namespaces?owner=``)."""
        query = urlencode({"limit": limit, "offset": offset, "q": q, "owner": owner_membership_id})
        return self._directory("GET", "/api/v1/cluster/namespaces?" + query).get("namespaces") or []

    def enrich_scope(self, ns: str, scope: Dict[str, Any]) -> Dict[str, Any]:
        """Merge keys into a namespace's scope; keys you do not name stay
        (``PATCH /api/v1/cluster/namespaces/{ns}``). Answers the record."""
        return self._directory("PATCH", _ns_path(ns), json={"scope": scope})

    def delete_namespace_result(self, ns: str) -> Dict[str, Any]:
        """``delete_namespace`` with the directory's full answer
        (``DELETE /api/v1/cluster/namespaces/{ns}``): ``namespace``,
        ``trashed``, ``purge_after``, ``days_left``, ``members``, and so on.

        The cached leader and tickets are dropped, also when the call
        fails: a stale handle must not reach the old leader."""
        try:
            out = self._directory("DELETE", _ns_path(ns))
        finally:
            self._forget_owner(ns)

        out["namespace"] = out.get("namespace") or out.get("deleted") or ""
        purge = out.get("purge_after") or ""
        out["trashed"] = bool(purge) and not purge.startswith("0001-")
        return out

    # ── groups ─────────────────────────────────────────────────────────

    def groups(self) -> List[Dict[str, Any]]:
        """The registered replication groups: ``node_id``, ``status``
        (``GET /api/v1/cluster/nodes``)."""
        return self._directory("GET", "/api/v1/cluster/nodes") or []

    def group_instances(self, group_id: str) -> Dict[str, Any]:
        """A group's ``term`` and member roster
        (``GET /api/v1/cluster/groups/{id}/instances``)."""
        return self._directory("GET", f"/api/v1/cluster/groups/{quote(group_id, safe='')}/instances")

    def group_namespaces(self, group_id: str) -> List[Dict[str, Any]]:
        """A group's namespaces with their reported sizes
        (``GET /api/v1/cluster/groups/{id}/namespaces``)."""
        path = f"/api/v1/cluster/groups/{quote(group_id, safe='')}/namespaces"
        return self._directory("GET", path).get("namespaces") or []

    # ── index management (one index at a time) ─────────────────────────

    def index_detail(self, ns: str) -> Dict[str, Any]:
        """Every declared index with each member's state and progress
        (``GET /api/v1/cluster/namespaces/{ns}/indexes``)."""
        return self._directory("GET", _ns_path(ns) + "/indexes")

    def add_index(self, ns: str, definition: Dict[str, Any]) -> None:
        """Declare one more index
        (``POST /api/v1/cluster/namespaces/{ns}/indexes``)."""
        self._directory("POST", _ns_path(ns) + "/indexes", json=definition)

    def drop_index(self, ns: str, name: str) -> None:
        """Remove one index from the declaration
        (``DELETE /api/v1/cluster/namespaces/{ns}/indexes/{name}``)."""
        self._directory("DELETE", f"{_ns_path(ns)}/indexes/{quote(name, safe='')}")

    def rebuild_index(self, ns: str, name: str) -> None:
        """Every member drops one index and builds it again
        (``POST /api/v1/cluster/namespaces/{ns}/indexes/{name}/rebuild``)."""
        self._directory("POST", f"{_ns_path(ns)}/indexes/{quote(name, safe='')}/rebuild")

    def namespace_columns(self, ns: str) -> Dict[str, Any]:
        """The columns as a live member reads them: ``source`` and
        ``columns`` (``GET /api/v1/cluster/namespaces/{ns}/columns``)."""
        return self._directory("GET", _ns_path(ns) + "/columns")
