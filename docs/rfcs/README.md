# statefs RFCs

The RFCs are dated design records. Code comments cite them by number (for
example, RFC-0018 §10). Each RFC says what was decided, and why.

Read them with these facts in mind:

- Most of them were written before the first public release, v0.7.0. Version
  numbers such as v0.5.31 name earlier, unpublished builds.
- They refer to pull requests, commits and discussion threads in a private
  history. This copy removes the pull request and thread numbers. Some
  commit IDs stay as plain text. They are not links, and this repository
  does not contain them.
- Some links to documents that are not public are plain text now.
- SR-NN IDs name security reviews that are not public. See
  [Security review IDs](../../SECURITY.md#security-review-ids).
- SC-NN IDs name checks in a security review framework that is not
  public.
- STAB-*-N, PERF-N, OPS-N, DB-N and SEC-*-N IDs name findings of an
  internal code review. Where code or a design record cites one, that
  finding is fixed.

| Folder | What it holds |
|---|---|
| [`cluster/`](cluster) | The directory, the groups, replication, identity, indexes and the read paths. |
| [`engine/`](engine) | The storage engine: the write-ahead log, throughput, request caps and the extent store. |

RFC numbers are not continuous. Some numbers are used once in `cluster/`
and once in `engine/`.

Some internal design records are not published (for example RFC-0023,
RFC-0030 and RFC-0031). Code comments and docs can still cite them by ID.
A reference to such a record is plain text, not a link.
