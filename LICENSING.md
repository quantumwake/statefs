# Licensing

statefs is open source under two licenses, split by what you link into
your own program.

| What | License | Where |
|---|---|---|
| The engine, cluster, node, query service, consoles and CLIs: everything not listed below | [AGPL-3.0-only](LICENSE) | the repository root |
| The Go client, the packages it imports, and the sign-in and session packages beside it | [Apache-2.0](client/LICENSE) | [`client/`](client), [`pkg/assertion`](pkg/assertion), [`pkg/identityfile`](pkg/identityfile), [`pkg/oidcauth`](pkg/oidcauth), [`pkg/procsession`](pkg/procsession), [`pkg/ticket`](pkg/ticket), [`pkg/types`](pkg/types) |
| The Python client | [Apache-2.0](clients/python/LICENSE) | [`clients/python/`](clients/python) |

In plain words: an application that talks to statefs through a client
library can use any license it likes. Changes to statefs itself, including
a modified statefs offered to others over a network, are shared under the
AGPL.

Each Apache-2.0 directory carries its own `LICENSE` file; a directory
without one is covered by the root [`LICENSE`](LICENSE). [`client/license_test.go`](client/license_test.go)
fails if any Apache-2.0 package starts importing a package outside the
Apache-2.0 set, if an Apache-2.0 directory has no `LICENSE` file, or if
this file does not name it. So the client layer cannot quietly become
AGPL.

Other licensing terms (for example, embedding the engine in a closed
product) are available from the copyright holder, Kasra Rasaee. The
[NOTICE](NOTICE) file carries the copyright line.
