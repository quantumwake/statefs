"""quickstart.py: the Python client in one file.

Connects to a statefs directory, creates a namespace, appends a batch,
reads it back with scan, then runs SQL through the query service.

The credential comes from the environment, first match wins:
STATEFS_ID_TOKEN, STATEFS_ID_TOKEN_COMMAND, STATEFS_API_KEY,
STATEFS_KEY_FILE, STATEFS_PRIVATE_KEY, then ~/.statefs/identity.

    export STATEFS_API_KEY=sk_...
    python quickstart.py --directory http://directory.statefs.localhost --ingress 127.0.0.1:80
"""
import argparse
import os
import time

from statefs_client import Client, StatefsError


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("--directory", default=os.environ.get("STATEFS_DIRECTORY"), help="the directory URL")
    p.add_argument("--ingress", default=None, help="host:port that serves every *.<domain> host (kind demo: 127.0.0.1:80)")
    p.add_argument("--domain", default="statefs.localhost", help="the host name suffix the ingress serves")
    args = p.parse_args()
    if not args.directory:
        p.error("give --directory or STATEFS_DIRECTORY")

    c = Client(args.directory, ingress=args.ingress, domain=args.domain)

    # No name: the directory mints the id (a UUID). The scope is free-form
    # labels; c.find({"example": "python-quickstart"}) finds it later.
    ns = c.create_namespace(scope={"example": "python-quickstart"})
    print("created namespace", ns)

    batch = [
        {"sym": "AAPL", "px": 191.2, "qty": 100},
        {"sym": "MSFT", "px": 415.0, "qty": 50},
        {"sym": "AAPL", "px": 192.8, "qty": 25},
    ]
    res = c.append(ns, batch)
    print(f"appended rows {res['row_start']}..{res['row_end']}")

    # scan streams rows in order, page by page, up to the head at the start.
    for i, row in enumerate(c.scan(ns)):
        print(f"row {i}: {row}")
    print("head:", c.head(ns))

    # SQL runs on the query service. The table is always called rows, and a
    # query reads one namespace. The query service can answer a moment
    # behind an append, so ask again for a few seconds.
    sql = "SELECT sym, count(*) AS n, sum(qty) AS qty, avg(px) AS avg_px FROM rows GROUP BY sym ORDER BY sym"
    for attempt in range(10):
        try:
            out = c.query(ns, sql)
        except StatefsError as e:  # e.g. "column not found" before the rows arrive
            out = {"rows": [], "error": e}
        if len(out["rows"]) == 2 and sum(r[1] for r in out["rows"]) == len(batch):
            break
        time.sleep(1)
    else:
        print("SQL did not catch up in 10 s:", out.get("error") or out["rows"])
        return 1

    print("columns:", out["columns"])
    for r in out["rows"]:
        print("  ", r)
    if attempt:
        print(f"(SQL caught up after {attempt} s)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
