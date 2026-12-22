"""Access inside and across tenants: namespace grants, teams and the
tenant rows themselves. Grants and teams need a tenant admin's
``manage``-capable credential to change; the tenant routes are the
operator's (a cluster token)."""

from __future__ import annotations

from typing import Any, Dict, Iterator, List, Optional
from urllib.parse import urlencode

from .errors import StatefsError
from .paths import kind_list, segment

# How many pages access_seat reads before it stops with an error. At the
# directory's largest page (500 items) this is 50,000 namespaces.
ACCESS_MAX_PAGES = 100


def _team_path(team: str) -> str:
    return "/api/v1/tenant/teams/" + segment(team)


class TenancyMixin:
    """``Client`` inherits it; it uses the client's ``_directory``."""

    # ── grants ─────────────────────────────────────────────────────────

    def grant_namespace(self, username: str, ns: str, access: str, kinds: Optional[List[str]] = None) -> None:
        """Give a member ``read``, ``write`` or ``none`` on a namespace
        (``POST /api/v1/tenant/grants``). ``none`` is a direct grant that
        gives no access.

        ``kinds`` None sends no kinds, so a write grant keeps the ones it
        has. A list replaces them and ``[]`` removes them (RFC-0035). Only a
        tenant admin or the operator may send kinds, with access write."""
        body: Dict[str, Any] = {"username": username, "namespace": ns, "access": access}
        if kinds is not None:
            body["kinds"] = kind_list(kinds)

        self._directory("POST", "/api/v1/tenant/grants", json=body)

    def revoke_namespace(self, username: str, ns: str) -> None:
        """Remove a member's grant (``DELETE /api/v1/tenant/grants``)."""
        self._directory("DELETE", "/api/v1/tenant/grants?" + urlencode({"username": username, "namespace": ns}))

    def list_grants(self) -> List[Dict[str, Any]]:
        """The grants you may see (``GET /api/v1/tenant/grants``): all for
        an admin, otherwise those on namespaces you own."""
        return self.list_grants_where()

    def list_grants_where(self, ns: str = "", username: str = "") -> List[Dict[str, Any]]:
        """``list_grants`` narrowed to one namespace and/or one member.
        The filter never widens the view."""
        path = "/api/v1/tenant/grants"
        if ns or username:
            path += "?" + urlencode({"namespace": ns, "username": username})

        return self._directory("GET", path).get("grants") or []

    # ── members and access views ───────────────────────────────────────

    def tenant_members(self, tenant: str = "") -> List[Dict[str, Any]]:
        """The seats of the acting tenant (``GET /api/v1/tenant/members``).

        An admin seat with ``manage``, the operator and an application get
        each seat's full row: ``username``, ``kind``, ``is_admin``,
        ``retired_at`` (set on a retired seat), ``created_at``, ``sponsor``
        and the other membership fields. Any other seat with ``read`` gets
        the member directory: live seats only, each with ``username``,
        ``kind``, ``is_admin`` and, where set, ``display_name``,
        ``given_name``, ``family_name``, ``email``, ``provider_username``
        and ``sponsor``.

        ``tenant`` names the tenant for an operator or application call
        (``?tenant=``); a seat always reads its own tenant."""
        path = "/api/v1/tenant/members"
        if tenant:
            path += "?" + urlencode({"tenant": tenant})

        return self._directory("GET", path).get("members") or []

    def access_seat(
        self,
        username: str = "",
        limit: int = 0,
        max_pages: int = ACCESS_MAX_PAGES,
        tenant: str = "",
    ) -> Iterator[Dict[str, Any]]:
        """Every namespace a seat reaches, page after page
        (``GET /api/v1/tenant/access/seat``). A generator: it asks for the
        next page only when the one before is used up.

        Each item has ``namespace``, ``display_name``, ``kind``, ``owner``
        (the owner's username), ``effective`` (``access``, and ``kinds``:
        None means no limit) and ``routes`` (each way the seat reaches it:
        ``owner``, ``admin``, ``operator_pin``, ``sponsor``, ``direct``,
        ``team``; ``replaced`` marks one that does not count).

        ``username`` "" is the acting seat. Another seat needs an admin
        seat with ``manage``; otherwise the directory answers 404
        (``NotFoundError``), as for a seat that does not exist. An operator
        must name ``username`` and ``tenant``. ``limit`` is the page size
        (0 = the directory's, at most 500).

        Raises ``StatefsError`` when pages remain after ``max_pages``, or
        when the directory answers the same cursor twice."""
        if max_pages < 1:
            raise StatefsError("access_seat: max_pages must be at least 1")

        cursor = ""
        for _ in range(max_pages):
            query = {"username": username, "cursor": cursor, "limit": str(limit) if limit > 0 else "",
                     "tenant": tenant}
            query = {k: v for k, v in query.items() if v}
            path = "/api/v1/tenant/access/seat" + ("?" + urlencode(query) if query else "")
            out = self._directory("GET", path)
            yield from out.get("items") or []

            nxt = out.get("next") or ""
            if not nxt:
                return

            if nxt == cursor:
                raise StatefsError(f"access_seat: the directory answered the cursor {cursor!r} again")

            cursor = nxt

        raise StatefsError(f"access_seat: more than {max_pages} pages; pass a larger max_pages")

    # ── teams ──────────────────────────────────────────────────────────

    def list_teams(self) -> List[Dict[str, Any]]:
        """The teams you may see (``GET /api/v1/tenant/teams``)."""
        return self._directory("GET", "/api/v1/tenant/teams").get("teams") or []

    def create_team(self, name: str) -> None:
        """Make a team (``POST /api/v1/tenant/teams``)."""
        self._directory("POST", "/api/v1/tenant/teams", json={"name": name})

    def rename_team(self, name: str, new_name: str) -> None:
        """Rename a team (``PATCH /api/v1/tenant/teams/{name}``)."""
        self._directory("PATCH", _team_path(name), json={"name": new_name})

    def delete_team(self, name: str) -> None:
        """Remove a team, its seats and its grants
        (``DELETE /api/v1/tenant/teams/{name}``)."""
        self._directory("DELETE", _team_path(name))

    def add_team_member(self, team: str, username: str) -> None:
        """Put a seat on a team
        (``PUT /api/v1/tenant/teams/{name}/members/{username}``)."""
        self._directory("PUT", f"{_team_path(team)}/members/{segment(username)}")

    def remove_team_member(self, team: str, username: str) -> None:
        """Take a seat off a team
        (``DELETE /api/v1/tenant/teams/{name}/members/{username}``)."""
        self._directory("DELETE", f"{_team_path(team)}/members/{segment(username)}")

    def set_team_grant(self, team: str, ns: str, access: str, kinds: Optional[List[str]] = None) -> None:
        """Set a team's access on a namespace
        (``PUT /api/v1/tenant/teams/{name}/grants``). ``kinds`` None sends
        no kinds: a new write grant has none, and a write grant that exists
        keeps its kinds. A list replaces them and ``[]`` removes them. A
        read grant has no kinds."""
        body: Dict[str, Any] = {"namespace": ns, "access": access}
        if kinds is not None:
            body["kinds"] = kind_list(kinds)

        self._directory("PUT", _team_path(team) + "/grants", json=body)

    def delete_team_grant(self, team: str, ns: str) -> None:
        """Remove a team's grant
        (``DELETE /api/v1/tenant/teams/{name}/grants``)."""
        self._directory("DELETE", _team_path(team) + "/grants?" + urlencode({"namespace": ns}))

    # ── tenants (operator) ─────────────────────────────────────────────

    def tenants(self) -> List[Dict[str, Any]]:
        """Every tenant (``GET /api/v1/cluster/tenants``)."""
        return self._directory("GET", "/api/v1/cluster/tenants").get("tenants") or []

    def create_tenant(self, slug: str, name: str, admin_user: str = "", admin_password: str = "") -> Dict[str, Any]:
        """Make a tenant (``POST /api/v1/cluster/tenants``) and, when
        ``admin_user`` is set, its first admin."""
        body: Dict[str, Any] = {"slug": slug, "display_name": name}
        if admin_user:
            body["admin"] = {"username": admin_user, "password": admin_password}

        return self._directory("POST", "/api/v1/cluster/tenants", json=body)

    def delete_tenant(self, slug: str) -> None:
        """Remove a tenant (``DELETE /api/v1/cluster/tenants/{slug}``)."""
        self._directory("DELETE", "/api/v1/cluster/tenants/" + segment(slug))
