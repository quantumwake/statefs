"""Access inside and across tenants: namespace grants, teams and the
tenant rows themselves. Grants and teams need a tenant admin's
``manage``-capable credential to change; the tenant routes are the
operator's (a cluster token)."""

from __future__ import annotations

from typing import Any, Dict, List, Optional
from urllib.parse import quote, urlencode


def _team_path(team: str) -> str:
    return "/api/v1/tenant/teams/" + quote(team, safe="")


class TenancyMixin:
    """``Client`` inherits it; it uses the client's ``_directory``."""

    # ── grants ─────────────────────────────────────────────────────────

    def grant_namespace(self, username: str, ns: str, access: str) -> None:
        """Give a member ``read``, ``write`` or ``none`` on a namespace
        (``POST /api/v1/tenant/grants``). ``none`` is a direct grant that
        gives no access."""
        self._directory("POST", "/api/v1/tenant/grants",
                        json={"username": username, "namespace": ns, "access": access})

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
        self._directory("PUT", f"{_team_path(team)}/members/{quote(username, safe='')}")

    def remove_team_member(self, team: str, username: str) -> None:
        """Take a seat off a team
        (``DELETE /api/v1/tenant/teams/{name}/members/{username}``)."""
        self._directory("DELETE", f"{_team_path(team)}/members/{quote(username, safe='')}")

    def set_team_grant(self, team: str, ns: str, access: str, kinds: Optional[List[str]] = None) -> None:
        """Set a team's access on a namespace
        (``PUT /api/v1/tenant/teams/{name}/grants``). ``kinds`` None sends
        no kinds; a list, also an empty one, is sent."""
        body: Dict[str, Any] = {"namespace": ns, "access": access}
        if kinds is not None:
            body["kinds"] = list(kinds)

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
        self._directory("DELETE", "/api/v1/cluster/tenants/" + quote(slug, safe=""))
