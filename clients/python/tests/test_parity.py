"""The guard that keeps this client level with the Go client: every
exported method of Go's ``Client`` has a row in PARITY.md, and every row
that claims a Python method names one that exists. Skipped where the Go
sources are absent (the release tests run from a copy of ``tests/``)."""

import re
from pathlib import Path

import pytest

from statefs_client import Client

HERE = Path(__file__).resolve()
PACKAGE = HERE.parents[1]  # clients/python
GO = PACKAGE.parents[1] / "client"
PARITY = PACKAGE / "PARITY.md"
METHOD = re.compile(r"^func \(c \*Client\) ([A-Z]\w*)\(", re.M)
ROW = re.compile(r"^\| `([A-Z]\w*)` \| (?:`(\w+)`|—) \| (existed|added|Go-only)(: [^|]+)? \|", re.M)

pytestmark = pytest.mark.skipif(not (GO / "client.go").exists() or not PARITY.exists(),
                                reason="needs the repository: client/*.go and PARITY.md")


def go_methods():
    found = set()
    for source in GO.glob("*.go"):
        if not source.name.endswith("_test.go"):
            found.update(METHOD.findall(source.read_text(encoding="utf-8")))

    return found


def rows():
    return {m[0]: (m[1], m[2], m[3]) for m in ROW.findall(PARITY.read_text(encoding="utf-8"))}


def test_every_go_method_has_a_row():
    methods = go_methods()
    assert methods, "found no Go methods: the pattern is wrong"
    assert not methods - set(rows()), "add these to the Python client and PARITY.md"
    assert not set(rows()) - methods, "these rows name no Go method"


def test_every_row_is_true():
    for go_name, (python_name, status, reason) in rows().items():
        if status == "Go-only":
            assert reason, f"{go_name}: Go-only needs a reason"
            continue

        assert python_name and hasattr(Client, python_name), f"{go_name}: Client.{python_name} is missing"
