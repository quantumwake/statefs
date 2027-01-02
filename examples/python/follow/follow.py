"""follow.py: a follower that keeps its place across restarts.

A follower keeps a cursor: the position of the next row it has not seen.
It opens a live tail at the cursor, handles each batch of rows as it
lands, and saves the cursor to a file after each batch. A member with no
live tail is polled: read the head, then the rows up to it. Stop it at any
time; the next run starts at the saved cursor, so no row is skipped. A stop
between handling a batch and saving the cursor makes the next run handle
that batch again.

    python follow.py create                   # prints a new namespace id
    python follow.py write  <ns> --rows 20    # appends 20 rows, one at a time
    python follow.py follow <ns>              # follows until you press Ctrl-C
    python follow.py follow <ns> --stop-at 10 # or stops at position 10
    python follow.py follow <ns> --poll       # polls, with no live tail

Each command takes --directory, --ingress and --domain, as quickstart.py
does. The credential comes from the environment (STATEFS_API_KEY,
STATEFS_KEY_FILE, STATEFS_ID_TOKEN_COMMAND, ...).
"""
import argparse
import json
import os
import time

import requests

from statefs_client import AuthError, Client, EventsUnsupportedError, NotServableError, StatefsError

MAX_FAILURES = 8    # failures in a row, with no new row between them
MAX_WAIT = 30.0     # seconds between two attempts


def load_cursor(path: str) -> int:
    try:
        with open(path) as f:
            return int(json.load(f)["cursor"])
    except FileNotFoundError:
        return 0


def save_cursor(path: str, cursor: int) -> None:
    # Write a new file, then rename it over the old one: a crash never
    # leaves half a file.
    tmp = path + ".tmp"
    with open(tmp, "w") as f:
        json.dump({"cursor": cursor}, f)
    os.replace(tmp, path)


def handle(position: int, row: dict) -> None:
    """Your work goes here. This example prints the row."""
    print(f"row {position}: {row}", flush=True)


def temporary(err: Exception) -> bool:
    """A cut stream, a busy member or a lost connection: try again later."""
    if isinstance(err, (AuthError, NotServableError)):
        return False

    status = getattr(err, "status", None)
    return status is None or status == 429 or status >= 500


def tail_once(c: Client, ns: str, cursor: int, cursor_file: str, stop_at) -> int:
    """Read one live tail until it ends, and return the new cursor. The
    member ends each tail after some minutes; the caller opens the next."""
    with c.events(ns, start=cursor) as stream:
        for offset, rows in stream:
            if stop_at is not None:
                rows = rows[:stop_at - offset]
            for i, row in enumerate(rows):
                handle(offset + i, row)
            cursor = offset + len(rows)
            save_cursor(cursor_file, cursor)
            if stop_at is not None and cursor >= stop_at:
                return cursor
        # A truncated namespace puts the position back: save that too.
        save_cursor(cursor_file, stream.position)
        return stream.position


def poll_once(c: Client, ns: str, cursor: int, cursor_file: str, stop_at) -> int:
    """Read the rows between the cursor and the head, and return the new cursor."""
    head = c.head(ns)
    if stop_at is not None:
        head = min(head, stop_at)
    if head <= cursor:
        return cursor
    for i, row in enumerate(c.scan(ns, start=cursor, end=head)):
        handle(cursor + i, row)
    save_cursor(cursor_file, head)
    return head


def follow(c: Client, ns: str, cursor_file: str, stop_at, interval: float, poll: bool) -> int:
    cursor = load_cursor(cursor_file)
    print(f"following {ns} from position {cursor}", flush=True)
    step = poll_once if poll else tail_once
    failures = 0
    while stop_at is None or cursor < stop_at:
        before = cursor
        try:
            cursor = step(c, ns, cursor, cursor_file, stop_at)
            failures = 0
        except EventsUnsupportedError:
            print("this member has no live tail; polling", flush=True)
            step = poll_once
            continue
        except (StatefsError, requests.RequestException) as err:
            if not temporary(err):
                raise
            # The rows handled before the error are in the saved cursor.
            cursor = load_cursor(cursor_file)
            failures = 1 if cursor != before else failures + 1
            if failures >= MAX_FAILURES:
                raise
            print(f"trying again: {err}", flush=True)
        if stop_at is None or cursor < stop_at:
            time.sleep(min(interval * 2 ** failures, max(interval, MAX_WAIT)))
    print(f"stopped at position {cursor}; saved to {cursor_file}")
    return cursor


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    p.add_argument("--directory", default=os.environ.get("STATEFS_DIRECTORY"), help="the directory URL")
    p.add_argument("--ingress", default=None, help="host:port that serves every *.<domain> host (kind demo: 127.0.0.1:80)")
    p.add_argument("--domain", default="statefs.localhost", help="the host name suffix the ingress serves")
    sub = p.add_subparsers(dest="cmd", required=True)
    sub.add_parser("create", help="create a namespace and print its id")
    w = sub.add_parser("write", help="append rows, one at a time")
    w.add_argument("ns")
    w.add_argument("--rows", type=int, default=20)
    w.add_argument("--every", type=float, default=0.2, help="seconds between rows")
    f = sub.add_parser("follow", help="follow new rows with a saved cursor")
    f.add_argument("ns")
    f.add_argument("--cursor-file", default=None, help="default: ./follow-<ns>.json")
    f.add_argument("--stop-at", type=int, default=None, help="stop when the cursor reaches this position")
    f.add_argument("--interval", type=float, default=0.5, help="seconds between head checks, and between live tails")
    f.add_argument("--poll", action="store_true", help="poll the head; do not use the live tail")
    args = p.parse_args()
    if not args.directory:
        p.error("give --directory or STATEFS_DIRECTORY")

    c = Client(args.directory, ingress=args.ingress, domain=args.domain)

    if args.cmd == "create":
        print(c.create_namespace(scope={"example": "python-follow"}))
        return 0

    if args.cmd == "write":
        start = c.head(args.ns)
        for i in range(start, start + args.rows):
            c.append(args.ns, [{"seq": i, "msg": f"event {i}", "ts": time.time()}])
            time.sleep(args.every)
        print(f"appended {args.rows} rows; the head is {c.head(args.ns)}")
        return 0

    cursor_file = args.cursor_file or f"follow-{args.ns}.json"
    try:
        follow(c, args.ns, cursor_file, args.stop_at, args.interval, args.poll)
    except KeyboardInterrupt:
        print(f"\ninterrupted; the cursor in {cursor_file} is where the next run starts")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
