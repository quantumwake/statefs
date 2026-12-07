"""``python -m statefs_client keygen --username <name> [--out PATH]``

Generate a client identity file: the private key is born here and never
leaves this machine; register the printed public key on your identity.
"""

from __future__ import annotations

import argparse
import os
import sys

from .credentials import DEFAULT_IDENTITY_PATH, IdentityFile


def main(argv=None) -> int:
    ap = argparse.ArgumentParser(prog="statefs_client")
    sub = ap.add_subparsers(dest="cmd", required=True)
    kg = sub.add_parser("keygen", help="generate a client identity file")
    kg.add_argument("--username", required=True, help="identity the key proves")
    kg.add_argument("--out", default=DEFAULT_IDENTITY_PATH, help="identity file path")
    kg.add_argument("--force", action="store_true", help="overwrite an existing file")
    args = ap.parse_args(argv)

    if os.path.exists(args.out) and not args.force:
        print(f"{args.out} exists — pass --force to overwrite (revokes nothing server-side)", file=sys.stderr)
        return 1

    f = IdentityFile.generate(args.username)
    f.write(args.out)
    print(f"identity file: {args.out} (0600)\nusername:      {f.username}\nalg:           {f.alg}\npublic key:    {f.public_key}\n")
    print("register the public key on your identity (console -> keys, or an admin / enrollment token).")
    return 0


if __name__ == "__main__":
    sys.exit(main())
