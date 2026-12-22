"""The guard that keeps this client level with the Go client.

Two tables in PARITY.md, two checks:

- "Client methods": every exported method of Go's ``Client`` has a row,
  and every row that claims a Python method names one ``Client`` has.
- "Package API": every other exported name of ``client/*.go`` — functions,
  types, variables, constants and the methods of other types — has a row,
  and every row that claims a Python name names one ``statefs_client``
  has. Go struct types that only carry an answer or a set of options are
  listed below instead: Python answers JSON as dicts and takes keyword
  arguments, so they have no Python type.

Skipped where the Go sources are absent (the release tests run from a copy
of ``tests/``)."""

import re
from pathlib import Path

import pytest

import statefs_client
from statefs_client import Client

HERE = Path(__file__).resolve()
PACKAGE = HERE.parents[1]  # clients/python
GO = PACKAGE.parents[1] / "client"
PARITY = PACKAGE / "PARITY.md"

CLIENT_METHOD = re.compile(r"^func \(c \*Client\) ([A-Z]\w*)\(", re.M)
PACKAGE_NAME = re.compile(r"^(?:func|type|var|const) ([A-Z]\w*)\b", re.M)
OTHER_METHOD = re.compile(r"^func \(\w+ \*?([A-Z]\w*)\) ([A-Z]\w*)\(", re.M)
ROW = re.compile(r"^\| `([A-Z][\w.]*)` \| (?:`([\w.]+)`|—) \| (existed|added|Go-only)(: [^|]+)? \|", re.M)
TEST = re.compile(r"`(test_\w+\.py)(?:::(test_\w+))?(?:\[[^\]]*\])?` \|$", re.M)

# Go types that hold a directory or member answer. Python answers the same
# JSON as a dict with the same keys.
ANSWER_SHAPES = {
    "Account", "Column", "Columns", "CreatedNamespace", "ExportResult", "Grant", "GroupInfo",
    "GroupInstancesView", "GroupMember", "IndexDetail", "IndexDetailRow", "IndexMemberState", "IndexState",
    "NamespaceDeletion", "NamespaceInfo", "NamespaceMeta", "NamespaceRestore", "Org", "PersonInvitation",
    "PositionedRecord", "Provider", "QueryAsOf", "QueryResult", "SearchHit", "Team", "TeamGrant", "Tenant",
    "TrashedNamespace", "Whoami",
}

# Go types that carry a call's options. Python takes them as keyword
# arguments of the call (or, for an index definition, a dict).
OPTION_SHAPES = {
    "CreateNamespaceOpts", "EventsOptions", "IndexDefinition", "Invitation", "QueryRequest", "Redemption",
    "ScanOptions",
}

# error.Error and Unwrap: Python exceptions have these by being exceptions.
ERROR_METHODS = {"Error", "Unwrap"}

pytestmark = pytest.mark.skipif(not (GO / "client.go").exists() or not PARITY.exists(),
                                reason="needs the repository: client/*.go and PARITY.md")


def go_sources():
    for source in sorted(GO.glob("*.go")):
        if not source.name.endswith("_test.go"):
            yield source.read_text(encoding="utf-8")


def go_client_methods():
    found = set()
    for text in go_sources():
        found.update(CLIENT_METHOD.findall(text))

    return found


def go_package_names():
    found = set()
    for text in go_sources():
        found.update(PACKAGE_NAME.findall(text))
        found.update(f"{recv}.{name}" for recv, name in OTHER_METHOD.findall(text)
                     if recv != "Client" and name not in ERROR_METHODS)

    return found - ANSWER_SHAPES - OPTION_SHAPES


def section(title):
    """The text of PARITY.md under ``## title``, up to the next ``## ``."""
    text = PARITY.read_text(encoding="utf-8")
    start = text.index(f"## {title}\n")
    end = text.find("\n## ", start + 1)
    return text[start:end if end >= 0 else len(text)]


def rows(title):
    return {m[0]: (m[1], m[2], m[3]) for m in ROW.findall(section(title))}


def python_has(dotted):
    """Whether ``statefs_client`` has the dotted name (a dataclass field
    with a default of None counts)."""
    value = statefs_client
    for part in dotted.split("."):
        if not hasattr(value, part):
            return False

        value = getattr(value, part)

    return True


def check_rows(table, exists):
    for go_name, (py_name, status, reason) in table.items():
        if status == "Go-only":
            assert reason, f"{go_name}: Go-only needs a reason"
            continue

        assert py_name and exists(py_name), f"{go_name}: {py_name} is missing"


def test_every_go_client_method_has_a_row():
    methods = go_client_methods()
    assert methods, "found no Go methods: the pattern is wrong"
    table = rows("Client methods")
    assert not methods - set(table), "add these to the Python client and PARITY.md"
    assert not set(table) - methods, "these rows name no Go method"


def test_every_client_method_row_is_true():
    check_rows(rows("Client methods"), lambda name: hasattr(Client, name))


def test_every_go_package_name_has_a_row():
    names = go_package_names()
    assert {"Printable", "ParseInvitation", "Target.ReadURLFor"} <= names, "the patterns are wrong"
    table = rows("Package API")
    assert not names - set(table), "add these to PARITY.md (or to a shape list here, with its reason)"
    assert not set(table) - names, "these rows name no exported Go name"


def test_every_package_row_is_true():
    check_rows(rows("Package API"), python_has)


def test_the_shape_lists_name_go_types():
    """A shape list entry that no longer names a Go type hides nothing and
    must go."""
    types = set()
    for text in go_sources():
        types.update(re.findall(r"^type ([A-Z]\w*) struct", text, re.M))

    assert not (ANSWER_SHAPES | OPTION_SHAPES) - types


def test_every_cited_test_exists():
    tests = PACKAGE / "tests"
    cited = TEST.findall(PARITY.read_text(encoding="utf-8"))
    assert cited, "found no cited tests: the pattern is wrong"
    for module, name in cited:
        assert (tests / module).exists(), f"{module} does not exist"
        assert not name or f"def {name}(" in (tests / module).read_text(encoding="utf-8"), f"{module}::{name}"
