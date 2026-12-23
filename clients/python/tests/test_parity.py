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

import inspect
import re
from pathlib import Path

import pytest

import statefs_client
from statefs_client import Client

HERE = Path(__file__).resolve()
PACKAGE = HERE.parents[1]  # clients/python
GO = PACKAGE.parents[1] / "client"
PARITY = PACKAGE / "PARITY.md"

# A method: any receiver name (or none), a value or a pointer receiver, and
# type parameters on the receiver type (``(s *Set[T])``).
METHOD = re.compile(r"^func\s*\(\s*(?:\w+\s+)?\*?\s*(\w+)\s*(?:\[[^\]]*\])?\s*\)\s*([A-Z]\w*)\s*[\[(]", re.M)
# A top-level func (not a method), type, var or const; a var or const may
# name several (``var A, B = ...``).
PACKAGE_NAME = re.compile(r"^(?:func|type)\s+([A-Z]\w*)\b|^(?:var|const)\s+(\w+(?:\s*,\s*\w+)*)", re.M)
# A grouped declaration: ``const (``, ``var (`` or ``type (`` (a comment may
# follow the paren) up to its ``)``.
GROUP = re.compile(r"^(?:const|var|type)\s*\(\s*(?://[^\n]*)?$(.*?)^\)", re.M | re.S)
# One spec of a group: gofmt indents it by one tab; a deeper line continues
# a value. A spec may name several (``A, B = 1, 2``).
GROUP_SPEC = re.compile(r"^\t(\w+(?:\s*,\s*\w+)*)", re.M)
EXPORTED = re.compile(r"^[A-Z]")
ROW = re.compile(r"^\| `([A-Z][\w.]*)` \| (?:`([\w.]+)`|—) \| (existed|added|Go-only)(: [^|]+)? \|", re.M)
TEST = re.compile(r"`(test_\w+\.py)(?:::(test_\w+))?(?:\[[^\]]*\])?` \|$", re.M)

# Go types that hold a directory or member answer. Python answers the same
# JSON as a dict with the same keys.
ANSWER_SHAPES = {
    "Account", "AllowedKinds", "Column", "Columns", "CreatedNamespace", "ExportResult", "Grant", "GroupInfo",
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
        found.update(name for recv, name in METHOD.findall(text) if recv == "Client")

    return found


def exported_names(listed):
    """The exported names of ``A, b, C``."""
    return {n for n in re.split(r"\s*,\s*", listed) if EXPORTED.match(n)}


def go_package_names():
    found = set()
    for text in go_sources():
        for single, several in PACKAGE_NAME.findall(text):
            found.update(exported_names(single or several))

        for group in GROUP.findall(text):
            for spec in GROUP_SPEC.findall(group):
                found.update(exported_names(spec))

        found.update(f"{recv}.{name}" for recv, name in METHOD.findall(text)
                     if recv != "Client" and EXPORTED.match(recv) and name not in ERROR_METHODS)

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
    assert {"Printable", "ParseInvitation", "Target.ReadURLFor", "ReadAny", "PickAsk"} <= names, \
        "the patterns are wrong"
    table = rows("Package API")
    assert not names - set(table), "add these to PARITY.md (or to a shape list here, with its reason)"
    assert not set(table) - names, "these rows name no exported Go name"


def test_every_package_row_is_true():
    check_rows(rows("Package API"), python_has)


def test_every_python_only_row_is_true():
    found = re.findall(r"^\| `([\w.]+)` \|", section("Python-only additions"), re.M)
    assert found, "found no rows: the pattern is wrong"
    for name in found:
        owner, _, attr = name.rpartition(".")
        if owner == "Client":
            # a method, or an argument of Client(...)
            assert hasattr(Client, attr) or attr in inspect.signature(Client).parameters, name
            continue

        assert python_has(name), name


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


@pytest.mark.parametrize("title", ["Client methods", "Package API"])
def test_the_counts_are_true(title):
    """The line under each heading counts the rows of its table."""
    counts = re.search(r"(\d+) Go (?:methods|names): (\d+) existed, (\d+) added, (\d+) Go-only", section(title))
    assert counts, f"{title}: no count line"
    statuses = [status for _, status, _ in rows(title).values()]
    want = [len(statuses)] + [statuses.count(s) for s in ("existed", "added", "Go-only")]
    assert [int(n) for n in counts.groups()] == want


def test_a_group_with_a_comment_after_its_paren_is_read():
    src = "package client\n\nconst ( // modes\n\tModeA = 1\n\tModeB = 2\n)\n"
    groups = [m.group(1) for m in GROUP.finditer(src)]
    assert len(groups) == 1
    assert [m.group(1) for m in GROUP_SPEC.finditer(groups[0])] == ["ModeA", "ModeB"]
