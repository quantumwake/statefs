"""trash_check.py: the namespace trash (soft delete with a retention window)
end to end on a kind demo, from outside the cluster.

   1  the demo admin creates a namespace, appends rows, seats a member and
      grants it read (the member scans: positive control)
   2  DELETE answers 200 {namespace, deleted_at, purge_after} with the
      30-day default window
   3  writes are refused: the member that holds the data answers 423 to a
      write ticket minted before the delete (the cordon reached it), and
      the directory refuses a new write ticket with 423
   4  the namespace has left the listings (name search) and is in the
      trash listing (?deleted=true) with its days left
   5  the owner still reads it (scan returns every row)
   6  the grantee reads nothing: record and ticket are 404
   7  restore answers 200; the owner appends again; the grantee scans again;
      the name search finds it again
   8  delete again; purge now refuses a wrong confirm (400); with the
      right confirm it purges on every member (complete); afterwards the
      record, the route and the trash listing all say it is gone

Prints one PASS or FAIL line per step, then the verdict. Exit 0 only when
every step passed. Run it through `make e2e-trash-kind`, which uses the
Python client from the demo's own virtualenv (deploy/kind/check.sh makes
it):

    <venv>/bin/python -I trash_check.py <state dir> <port>

It takes the shared kind lock (/tmp/statefs-e2e.lock) for its whole run,
unless STATEFS_E2E_LOCK_HELD=1 says the caller already holds it.
"""
import fcntl
import json
import os
import secrets as rand
import socket
import sys
import time
import urllib.error
import urllib.request

_getaddrinfo = socket.getaddrinfo


def _resolve_demo_names(host, *args, **kwargs):
    if isinstance(host, str) and host.endswith(".statefs.localhost"):
        host = "127.0.0.1"
    return _getaddrinfo(host, *args, **kwargs)


socket.getaddrinfo = _resolve_demo_names

from statefs_client import Client, CordonedError  # noqa: E402  (after the resolver above)


def call(method, url, bearer=None, json_body=None):
    """Answers (status, parsed JSON or {})."""
    headers, data = {}, None
    if json_body is not None:
        data, headers["Content-Type"] = json.dumps(json_body).encode(), "application/json"
    if bearer:
        headers["Authorization"] = "Bearer " + bearer
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=60) as resp:
            status, raw = resp.status, resp.read()
    except urllib.error.HTTPError as e:
        status, raw = e.code, e.read()
    try:
        return status, (json.loads(raw) if raw else {})
    except ValueError:
        return status, {"_raw": raw.decode(errors="replace")}


class Drill:
    def __init__(self, state, port):
        secrets = dict(line.strip().split("=", 1) for line in open(f"{state}/secrets.env") if "=" in line)
        self.url = "http://directory.statefs.localhost" + ("" if port == "80" else f":{port}")
        self.admin_password = secrets["ADMIN_PASSWORD"]
        self.run = rand.token_hex(3)
        self.failed = 0

    def step(self, n, name, ok, detail=""):
        print(f"{'PASS' if ok else 'FAIL'}  {n}  {name}" + (f"  ({detail})" if detail else ""), flush=True)
        if not ok:
            self.failed += 1
        return ok

    def api(self, method, path, client, body=None):
        return call(method, self.url + path, bearer=client.token, json_body=body)

    def main(self):
        admin = Client(self.url, username="admin", password=self.admin_password)
        name = f"trash-{self.run}"
        ns = admin.create_namespace(display_name=name)
        rows = [{"k": i} for i in range(3)]
        admin.append(ns, rows)
        member_name = f"trash-{self.run}"
        member_password = rand.token_hex(12)
        status, _ = self.api("POST", "/api/v1/tenant/members", admin, {"username": member_name, "password": member_password})
        status2, _ = self.api("POST", "/api/v1/tenant/grants", admin, {"username": member_name, "namespace": ns, "access": "read"})
        grantee = Client(self.url, username=member_name, password=member_password)
        seen = len(list(grantee.scan(ns)))
        if not self.step(1, "create, append, seat and grant; the grantee scans", status == 200 and status2 == 200 and seen == 3,
                         f"ns={ns} seat={status} grant={status2} grantee rows={seen}"):
            return

        status, out = self.api("DELETE", f"/api/v1/cluster/namespaces/{ns}", admin)
        window_days = None
        if status == 200 and out.get("purge_after") and out.get("deleted_at"):
            window_days = out.get("days_left")
        if not self.step(2, "DELETE moves it to the trash", status == 200 and window_days == 30,
                         f"HTTP {status} deleted_at={out.get('deleted_at')} purge_after={out.get('purge_after')} days_left={window_days}"):
            return

        # The admin's write ticket was minted (and cached) before the
        # delete, so this append reaches the member, which must refuse it.
        member_refused, member_detail = False, ""
        for _ in range(10):
            try:
                admin.append(ns, [{"k": 99}])
                member_detail = "member accepted the append"
            except CordonedError as e:
                member_refused, member_detail = True, str(e)[:80]
                break
            time.sleep(1)
        fresh, _ = call("GET", self.url + f"/auth/ticket?ns={ns}&verbs=write", bearer=admin.token)
        self.step(3, "writes refused: the member (423) and a new write ticket (423)", member_refused and fresh == 423,
                  f"member: {member_detail}; new write ticket HTTP {fresh}")

        listed = [m for m in admin.find_by_name(name) if m.get("namespace") == ns]
        status, trash = self.api("GET", "/api/v1/cluster/namespaces?deleted=true", admin)
        in_trash = [t for t in trash.get("namespaces", []) if t.get("namespace") == ns]
        self.step(4, "hidden from the name search; listed in the trash", not listed and len(in_trash) == 1,
                  f"name search hits={len(listed)} trash HTTP {status} days_left={in_trash[0].get('days_left') if in_trash else None}")

        owner_rows = len(list(admin.scan(ns)))
        self.step(5, "the owner still reads it", owner_rows == 3, f"rows={owner_rows}")

        rec, _ = self.api("GET", f"/api/v1/cluster/namespaces/{ns}", grantee)
        tk, _ = call("GET", self.url + f"/auth/ticket?ns={ns}&verbs=read", bearer=grantee.token)
        self.step(6, "the grantee reads nothing", rec == 404 and tk == 404, f"record HTTP {rec}, ticket HTTP {tk}")

        status, out = self.api("POST", f"/api/v1/cluster/namespaces/{ns}/restore", admin)
        appended = False
        for _ in range(10):
            try:
                admin.append(ns, [{"k": 3}])
                appended = True
                break
            except CordonedError:
                time.sleep(1)
        grantee_rows = len(list(Client(self.url, username=member_name, password=member_password).scan(ns)))
        found = [m for m in admin.find_by_name(name) if m.get("namespace") == ns]
        self.step(7, "restore: writable, shared and listed again", status == 200 and appended and grantee_rows == 4 and len(found) == 1,
                  f"restore HTTP {status} appended={appended} grantee rows={grantee_rows} name hits={len(found)}")

        self.api("DELETE", f"/api/v1/cluster/namespaces/{ns}", admin)
        wrong, _ = self.api("POST", f"/api/v1/cluster/namespaces/{ns}/purge", admin, {"confirm": "not-" + name})
        status, out = self.api("POST", f"/api/v1/cluster/namespaces/{ns}/purge", admin, {"confirm": name})
        members = out.get("members") or {}
        record, _ = self.api("GET", f"/api/v1/cluster/namespaces/{ns}", admin)
        route, _ = self.api("GET", f"/api/v1/cluster/route/{ns}", admin)
        _, trash = self.api("GET", "/api/v1/cluster/namespaces?deleted=true", admin)
        still = [t for t in trash.get("namespaces", []) if t.get("namespace") == ns]
        self.step(8, "purge now: confirm required; gone from every member and the directory",
                  wrong == 400 and status == 200 and out.get("complete") is True and members and all(v == "deleted" for v in members.values())
                  and record == 404 and route == 404 and not still,
                  f"wrong confirm HTTP {wrong}; purge HTTP {status} complete={out.get('complete')} members={members}; "
                  f"record HTTP {record} route HTTP {route} in trash={len(still)}")


def main() -> int:
    state, port = sys.argv[1], sys.argv[2]
    drill = Drill(state, port)
    if os.environ.get("STATEFS_E2E_LOCK_HELD") == "1":
        drill.main()
    else:
        with open("/tmp/statefs-e2e.lock", "a+") as lock:
            deadline = time.time() + 600
            while True:
                try:
                    fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    break
                except BlockingIOError:
                    if time.time() > deadline:
                        print("FAIL: could not take /tmp/statefs-e2e.lock within 10 minutes")
                        return 1
                    time.sleep(2)
            drill.main()

    print("PASS: namespace trash" if drill.failed == 0 else f"FAIL: {drill.failed} step(s) failed")
    return 0 if drill.failed == 0 else 1


if __name__ == "__main__":
    sys.exit(main())
