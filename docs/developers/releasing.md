# Releases

A tag releases; nothing else does. [`.github/workflows/release.yml`](../../.github/workflows/release.yml) reads the tag and builds only what it names. [CHANGELOG.md](../../CHANGELOG.md) says what each release contains.

| Tag | What it releases | Where it goes |
|---|---|---|
| `v0.7.1` | The root Go module, `github.com/quantumwake/statefs`, at that version. The CLIs (`statefs`, `statefs-admin`) for Linux and macOS (amd64, arm64) and Windows (amd64, arm64), with a `SHA256SUMS`. | The GitHub release for the tag. |
| `py-v0.5.0` | The Python client, `statefs-client`: sdist and wheel, tested before upload. The tag must equal the `version` in [`clients/python/pyproject.toml`](../../clients/python/pyproject.toml); a mismatch fails the run before anything is built. | PyPI, with the org secret `PYPI_API_KEY` (the `pypi` environment, `py-v*` tags only). |

## A merge releases itself

A merge to `main` releases the root module when [CHANGELOG.md](../../CHANGELOG.md) has entries under `## Unreleased`. Nobody runs a command. [`.github/workflows/auto-release.yml`](../../.github/workflows/auto-release.yml) does it.

| Top section of CHANGELOG.md | What the merge does |
|---|---|
| `## Unreleased` with entries | Releases the next patch: `v0.7.2` → `v0.7.3`. |
| `## Unreleased (minor)` with entries | Releases the next minor: `v0.7.2` → `v0.8.0`. `(major)` gives `v1.0.0`. |
| `## Unreleased` with no entries | Nothing. |
| A version, for example `## v0.7.2 (2026-12-18)` | Nothing: that section is released. |

The steps, after a merge:

1. The workflow waits until CI passed on the merge commit. CI ignores a merge that changes only Markdown; then a green commit before it is enough.
2. It pushes two things in one atomic push: a commit on `main` that renames `## Unreleased` to `## vX.Y.Z (date)` and adds a new, empty `## Unreleased` above it, and the tag `vX.Y.Z` on the merge commit. If `main` moved in the meantime, git refuses both. The run fails, and the newer merge's run makes the release.
   A branch made before the last stamp can merge cleanly and put its entry under the version that was just released. The workflow moves the lines that the merge only added under a released version into `## Unreleased` (in the same stamp commit), and releases them now. To correct an old section, change its lines: a merge that only adds lines there releases them again as new.
3. It creates the GitHub release. The CHANGELOG section is the release notes.
4. It starts Release (with `dry_run` off) and Images on the tag. A tag that a workflow pushes starts no other workflow, so it starts them itself.

A deployment that builds on statefs, such as statefs.io, follows the GitHub releases: it pins a release tag, never a commit on `main`.

```mermaid
flowchart LR
  PR["Pull request<br/>with a CHANGELOG entry"] -->|merge| Main["main"]
  Main --> CI["CI passes"]
  CI --> AR["Auto release<br/>stamp CHANGELOG + tag vX.Y.Z"]
  AR --> GR["GitHub release<br/>notes = CHANGELOG section"]
  AR --> REL["Release: module + CLIs"]
  AR --> IMG["Images: ghcr.io"]
  GR -.-> DEP["Deployments pin<br/>the release tag"]
```

The stamp commit and the coverage badge commit are `[skip ci]` commits. The workflow never tags one of them: GitHub starts no workflow for a tag on a `[skip ci]` commit.

To see what a merge would release, run the workflow by hand (Actions → Auto release → Run workflow). `dry_run` is on by default: it prints the plan and changes nothing. The CHANGELOG logic is [`deploy/ci/changelog-release.sh`](../../deploy/ci/changelog-release.sh); run it locally with `plan CHANGELOG.md <last tag> <notes file>`.

If a step after the tag fails, finish it by hand: `gh release create vX.Y.Z --notes-file <section>`, then `gh workflow run release.yml --ref vX.Y.Z -f dry_run=false` and `gh workflow run images.yml --ref vX.Y.Z`.

## By hand

`make version` still tags the next root version and pushes it. Use it only when the automatic release cannot: rename `## Unreleased` in a pull request first, or the next merge releases the same entries again. The Python client is always tagged by hand:

```bash
git tag -a py-v0.5.0 -m "statefs-client 0.5.0" <merge-commit>   # after the PR that set pyproject to 0.5.0 merged
git push origin py-v0.5.0
```

Tag a merge commit. GitHub starts no workflow for a tag on a `[skip ci]` commit, and the coverage badge commits are `[skip ci]`.

To rehearse, run the workflow by hand (Actions → Release → Run workflow). `dry_run` is on by default: it builds and tests everything and publishes nothing. Or run the same build steps locally: [`deploy/ci/build-clis.sh`](../../deploy/ci/build-clis.sh) and [`deploy/ci/build-python-client.sh`](../../deploy/ci/build-python-client.sh).

Only the root module is versioned. The other modules ([`cluster`](../../cluster), [`node`](../../node), [`query`](../../query), [`cli`](../../cli), [`coord`](../../coord), [`replication`](../../replication), [`stats`](../../stats)) are built from this tree through [`go.work`](../../go.work), and their `go.mod` files `replace` each other with relative paths, which Go ignores when a module is someone else's dependency. A `cluster/v…` tag alone would not make one importable; tagging them waits until something outside this repo needs to import one. Container images are built by [`.github/workflows/images.yml`](../../.github/workflows/images.yml), not by the release workflow. It pushes `ghcr.io/quantumwake/statefs-{directory,member,query,console,user-console}` for every push to `main` and every `v*` tag.
