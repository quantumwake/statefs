# Releases

A tag releases; nothing else does. [`.github/workflows/release.yml`](../../.github/workflows/release.yml) reads the tag and builds only what it names. [CHANGELOG.md](../../CHANGELOG.md) says what each release contains.

| Tag | What it releases | Where it goes |
|---|---|---|
| `v0.7.1` | The root Go module, `github.com/quantumwake/statefs`, at that version. The CLIs (`statefs`, `statefs-admin`) for Linux and macOS (amd64, arm64) and Windows (amd64, arm64), with a `SHA256SUMS`. | The GitHub release for the tag. |
| `py-v0.6.0` | The Python client, `statefs-client`: sdist and wheel, tested before upload. The tag must equal the `version` in [`clients/python/pyproject.toml`](../../clients/python/pyproject.toml); a mismatch fails the run before anything is built. | PyPI, with the org secret `PYPI_API_KEY` (the `pypi` environment, `py-v*` tags only). |

To cut one:

```bash
make version                                # the next root tag (the first public one is v0.7.1); pushes it and creates the release
git tag -a py-v0.6.0 -m "statefs-client 0.6.0" <merge-commit>   # after the PR that set the version to 0.6.0 merged
git push origin py-v0.6.0
```

**Python client, with each root tag:** a root tag does not publish it. If `clients/python/statefs_client` or its `pyproject.toml` changed since the last `py-v*` tag, release it too. Raise `version` in `pyproject.toml` and `__version__` in `statefs_client/__init__.py`, describe the changes in [CHANGELOG.md](../../CHANGELOG.md), merge, and push the `py-v*` tag. CI on `main` fails when the package changes after the release of its version ([`deploy/ci/check-python-client-version.sh`](../../deploy/ci/check-python-client-version.sh)).

Tag a merge commit. GitHub starts no workflow for a tag on a `[skip ci]` commit, and the coverage badge commits are `[skip ci]`.

To rehearse, run the workflow by hand (Actions → Release → Run workflow). `dry_run` is on by default: it builds and tests everything and publishes nothing. Or run the same build steps locally: [`deploy/ci/build-clis.sh`](../../deploy/ci/build-clis.sh) and [`deploy/ci/build-python-client.sh`](../../deploy/ci/build-python-client.sh).

Only the root module is versioned. The other modules ([`cluster`](../../cluster), [`node`](../../node), [`query`](../../query), [`cli`](../../cli), [`coord`](../../coord), [`replication`](../../replication), [`stats`](../../stats)) are built from this tree through [`go.work`](../../go.work), and their `go.mod` files `replace` each other with relative paths, which Go ignores when a module is someone else's dependency. A `cluster/v…` tag alone would not make one importable; tagging them waits until something outside this repo needs to import one. Container images are built by [`.github/workflows/images.yml`](../../.github/workflows/images.yml), not by the release workflow. It pushes `ghcr.io/quantumwake/statefs-{directory,member,query,console,user-console}` for every push to `main` and every `v*` tag.
