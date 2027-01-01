"""``statefs_client.__version__`` is the version of the release."""

import tomllib
from importlib.metadata import version
from pathlib import Path

import statefs_client

PYPROJECT = Path(__file__).resolve().parent.parent / "pyproject.toml"


def released_version() -> str:
    """The version in pyproject.toml. The release build runs these tests
    outside the source tree: there, the version of the installed wheel."""
    if not PYPROJECT.exists():
        return version("statefs-client")

    with open(PYPROJECT, "rb") as f:
        return tomllib.load(f)["project"]["version"]


def test_the_package_and_pyproject_name_one_version():
    assert statefs_client.__version__ == released_version()
