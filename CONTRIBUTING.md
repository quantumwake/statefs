# Contributing to statefs

Thank you for helping. This page says how to build and test statefs, what
a pull request needs, and the licensing terms your contribution comes under.

**Before you start:** every contribution needs a signed Contributor License
Agreement (CLA). See [Contributor License Agreement](#contributor-license-agreement)
below.

## Build and test

You need Go (the version in [`go.mod`](go.mod)), and for some tests Docker
(a Postgres container), Python 3.11+ and Node.js. The
[Makefile](Makefile) has every target. `make coverage-unit` prints the
badge's number; [`deploy/ci/coverage.sh`](deploy/ci/coverage.sh) explains it.
To cut a release, read [docs/developers/releasing.md](docs/developers/releasing.md).

```bash
make build-all       # build every Go module
make vet-all         # go vet every Go module
make test-all        # test every Go module
make test-python     # the Python client (clients/python)
```

Each directory with a `go.mod` is its own module (`.`, [`coord`](coord),
[`replication`](replication), [`stats`](stats), [`cluster`](cluster), [`node`](node), [`cli`](cli), [`query`](query)); [`go.work`](go.work) ties
them together. CI builds, vets and tests them with the race detector:

```bash
cd cluster && go test -race ./...
```

The directory's store tests run against a real Postgres and **skip**
without one. To run them, start a throwaway container and point the tests
at it:

```bash
docker run -d --name statefs-test-pg -e POSTGRES_PASSWORD=postgres \
  -e POSTGRES_DB=statefs_cluster -p 127.0.0.1:55432:5432 postgres:16-alpine
export TEST_PG_DSN='postgres://postgres:postgres@127.0.0.1:55432/statefs_cluster?sslmode=disable'
export TEST_DATABASE_URL="$TEST_PG_DSN"
cd cluster && go test -race ./...
docker rm -f statefs-test-pg     # when you are done
```

The consoles have their own tests: `npm ci && npm test` in [`user-ui/`](user-ui). To
see the whole stack running, `make install` brings it up on a local kind
cluster ([INSTALL.md](INSTALL.md)).

## Pull requests

- **One topic per pull request.** For anything large, or anything that
  changes an API or sign-in, open an issue first so we can agree on the
  shape before you build it.
- **Describe it in plain words first:** what changes for someone using
  statefs, with a small worked example. Then the detail, and what you ran
  to test it.
- **Tests come with the change.** A bug fix carries a test that failed
  before it; a new behaviour carries tests for it and for what it refuses.
- **Run the checks yourself.** CI runs on merges to `main` and is started
  by hand for pull requests, so a maintainer may run it for you. Please
  run `gofmt`, `go vet` and the tests of every module you touched, and say
  in the pull request what you ran.
- **Add a CHANGELOG entry** under `## Unreleased` in
  [CHANGELOG.md](CHANGELOG.md) when the change is one a user notices. The
  merge then releases it: see
  [docs/developers/releasing.md](docs/developers/releasing.md).
- **Code style:** return early with guard clauses rather than nesting
  `if`s; give every package a doc comment; write comments that say *why*,
  for a reader with no context.
- **Keep it public-safe:** no secrets, tokens or real hostnames of a
  deployment in code, tests or examples. Use `example.com` and
  `example.test`.

Security problems are not pull requests: see [SECURITY.md](SECURITY.md).
An SR-NN ID in a comment names a security review that is not public: see
[Security review IDs](SECURITY.md#security-review-ids).

## Licensing

statefs is open source under two licenses
(see [LICENSING.md](LICENSING.md) for the exact split):

- the core (the engine, member, directory, query service, proxy, CLIs and
  consoles) is **AGPL-3.0-only**;
- the client libraries (the Go [`client/`](client) package and the packages it
  imports, and the Python client) are **Apache-2.0**, so applications that
  use statefs through a client can carry any license.

Your contribution is published under the license of the part of the
repository it changes.

## Contributor License Agreement

Contributions to statefs **require a signed Contributor License Agreement**
before they can be merged.

Why: the copyright holder, Kasra Rasaee, licenses statefs under the open-source licenses
above **and also grants other terms** (for example, a commercial license
for someone who cannot use the AGPL). To offer your contribution under
those terms as well, the copyright holder needs your permission to do so.
The CLA gives that permission. You keep the copyright in your work, and
your contribution stays available under the open-source license.

The agreement is in [CLA.md](CLA.md). It is currently a **draft** under
review; how to sign it will be described here once it is final. You are
welcome to open issues and pull requests in the meantime, but they cannot
be merged until the agreement is in force and signed.
