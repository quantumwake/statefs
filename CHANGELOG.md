# Changelog

## v0.7.12 (2027-01-02)

The directory refuses a removed seat and an ended key at once. A node drain stops at most one member of a group. There is no new table or column.

### Fixed

- A namespace of another organization answers as a namespace that is not pinned. A name that is not a member of this organization answers with the same text as a name that does not exist.
- On the routes that look up a seat, an application that names an identity it did not create gets the same text as a name that does not exist. A tenant this application did not create answers as a tenant that does not exist.
- The namespace wall reads the seat before the name. A removed seat answers 403 `seat_retired` for a missing name and for a name in another organization. A live seat meets the tenant, then the scope.

## v0.7.12

### Added

- **Disruption budgets for the members and the directory.** The group chart makes a PodDisruptionBudget per group, and the directory chart makes one for the directory pods, both with `disruptionBudget.maxUnavailable: 1`. A node drain, a node upgrade or the cluster autoscaler then stops at most one member of a group, or one directory pod, at once. A rolling update of the charts does not use the budgets. `0` renders no budget, and no value is `1`.
  - **Kubernetes waits until the evicted pod is ready again. That does not prove that a replica is level with its primary:** a member answers `/health` with 200 before that. Drain one node, look at the group, then drain the next.
  - **An operator whose deploy account has a Role must add the right** to `poddisruptionbudgets` in the API group `policy`: `get`, `list`, `create`, `update`, `patch` and `delete`. Without it, the next `helm upgrade` fails.
  - With `maxUnavailable: 1`, a drain waits while a member of the group is down. Get that member ready first.
  - The query service (one replica by default) and the two consoles (one replica each) have no budget, and such a budget only makes a drain wait. The stream proxy has none: it is not for production use.
- `GET /api/v1/version` answers `statefs`. The value is the `STATEFS_VERSION` stamp, then the statefs module in the build information. A build with no stamp answers an empty `statefs`. Empty means the version is not known. `version` stays the composition, and clients still compare it with `min_clients`. The image build passes `STATEFS_VERSION` with the same value as `VERSION`. The member and the query service answer the same pair.

### Changed

- **The Terraform install turns on the live tail and the query cache.** Before, it set neither: the members left the live-tail route off, and the query service had no block cache, so a query with `positions` could not run. Two new variables, in both roots: `live_tail_streams` (default `256`, `0` turns it off) and `query_cache_size` (default `"8Gi"`, `""` turns it off). `query_cache_size` is the size limit of the cache volume. The service does not keep the cache under it, so a larger cache can make Kubernetes restart the query pod. `deploy/terraform/check.sh` asserts both.
- `statefs-clusters setup --advanced` asks for both settings, `live_tail_streams` and `query_cache_size`, and writes them into the files of the install.
- **On an existing install, the next `terraform apply` restarts each member and the query pod**, because their settings change.
- **The Terraform install needs Terraform 1.11.4 or later.** `versions.tf` permitted 1.11.0, and the plan tests of `deploy/terraform/check.sh` failed on 1.11.0 to 1.11.4. Two faults:
  - The check that `oidc` scopes include `openid` read `var.oidc.cli_scope` when `oidc` is null. Terraform 1.11 evaluates both sides of `||` (1.12 stops after a true left side), so that failed on 1.11. It reads the scopes with `try()` now.
  - On 1.11.0 to 1.11.3, a mock provider gives a value for a write-only attribute, so the plan tests fail. 1.11.4 is the first version that passes.
- Directory: each change on the tenant plane names who made it. The line
  names the caller, the credential and the tenant. An admin flag change
  and a key removal are included. No password, hash, key or token is
  written.

### Fixed

- **Work on one namespace no longer stops work on another one, in two places.** A member serves the blocks of a namespace while it merges the blocks of another one. The first append to an indexed namespace does not wait while another namespace declares its indexes.
- **Compaction tries a failed S3 delete again.** Before, the member wrote a warning, and the object stayed in the bucket. The object now goes to the list that namespace deletes use, which survives a restart. `pending_tier_deletes` in the member's status counts these objects too.
- **Go client: with `InCluster` set, an `Appender` uses the in-cluster address of the leader.** Before, appends went to the external address. This also applies after a change of leader and after a namespace moves to another group, and `Scan` and `Head` follow a move in the same way. The index calls already did this. A 307 that names no leader now also drops the cached route.
- A removed seat holds nothing. The members, the grants, the ticket, a purge and the allowed kinds answer 403 `seat_retired`. The route and the record answer 404. A token made before a demotion answers 401 `token_out_of_date`, and the client exchanges once. An application seat is read the same way. An act_as token is also read against the application's seat, its act_as right, and the key that minted it. A deleted or disabled key ends that token. `POST /auth/introspect` answers `active` false for a token the directory refuses. A seat of a tenant is one read. An act_as token is four reads when its issue row is present: the two seats, the issue and the key. A cluster seat is three: the seat, the issue and the key.
- A token ends when its key ends. The exchange caps the token at the key's expiry. A key with no expiry leaves the acting-token lifetime unchanged.
- The exchange answers 503 `session_not_recorded`, with `Retry-After: 1`, when the issue cannot be recorded, and it does not return a token. The client may try again.
- A redirect error names the scheme, the host and the path. An address that cannot be read names nothing.
- The route and the record read the seat before the name. A token from before a demotion answers 401 `token_out_of_date` for every name, including a missing name and a name in another organization. A removed seat answers 404 for both. A grant ticket keeps its path.

### Upgrade

- **A deploy account with a Role needs the right to `poddisruptionbudgets` first** (see "Added"). Without it, `helm upgrade` fails.
- Code that reads the status of a refusal: a removed seat now gets 403 `seat_retired`, and both clients return that error. A token from before a demotion gets 401 `token_out_of_date`, and both clients then exchange one time and try again.
- A ticket that a member accepts is not read again. After a removal, a ticket that was already issued works until it ends: 5 minutes at most with the default lifetime.
- The members and the directory can start in any order.
- To go back, deploy v0.7.11. The stored rows stay as they are. The v0.7.11 charts have no disruption budget, so a drain can again stop more than one member. A v0.7.11 member drops the S3 deletes of compaction that still wait, and those objects stay in the bucket.

## statefs-client 0.6.0 (Python, tag `py-v0.6.0`)

The first release of the Python client since 0.5.0. It has every client change up to v0.7.11. The entries below, from v0.7.2 to v0.7.11, describe each change.

### Added

- `events` follows a namespace and gives each batch of rows as it lands (v0.7.8).
- `positions=` on `query`, `query_rows` and `export`, and `drop_token()` (v0.7.11).
- Allowed kinds: `write_kinds`, `allowed_kinds`, `set_allowed_kinds`, `clear_allowed_kinds`, `grant_namespace(..., kinds=)` and `KindNotAllowedError` (v0.7.8).
- Grants, teams, tenants, accounts and organizations, invitations, enrollment, `whoami`, groups, index management and `resolve`: each method of the Go client (v0.7.8).
- Reads from a replica: `read_mode=` and `at_least=` on `head`, `scan`, `read_df` and `events` (v0.7.8).
- `statefs_client.__version__`.

### Fixed

- One 404 of `POST /auth/token` no longer makes the API key the bearer for the life of the process (v0.7.5).
- An enrollment sends no credential of the caller and follows no redirect (v0.7.7).
- `repr` of `Credentials` and `IdentityFile` shows no secret (v0.7.8).
- After a move to another group, the client follows the namespace (v0.7.2). One namespace that is gone no longer turns the tickets off for the others (v0.7.5).

### Changed

- The message of an error from an HTTP answer starts with `HTTP <status>:` for every status. Code that compares the text of a 404 or a 423 must use the exception class or `err.status`.
- A client with a cluster token no longer signs in with the default identity file (v0.7.3).

### Upgrade

- `pip install --upgrade statefs-client`. Python 3.11 or later, as before.
- `positions` needs the query service of v0.7.11. With an earlier one, the client raises `PositionsUnsupportedError`.

## v0.7.11 (2026-12-31)

A query can read only some rows of a namespace, named by position. A full seal queue no longer stops the seals of a member. There is no new table or column.

### Added

- **`positions` on a query and on an export:** 1 to 1000 ranges `[from, to]`, both ends included. The query service fetches only the blocks that a range touches. For example, `"positions": [[0, 999]]` reads the first 1000 rows. It needs the block cache (`QUERY_CACHE_DIR`), and it cannot go with `filter`.
- The answer to such a query has `view_rows`: how many rows the SQL read from, counted from the data. The NDJSON answer and the export have it in the header `Statefs-View-Rows`.
- Go client: `QueryRequest.Positions`, and `ViewRows` and `TypesFromSample` on `QueryResult` and `ExportResult`. Python client: `positions=` on `query`, `query_rows` and `export`. The dict that `export` returns also has `view_rows` and `types_from_sample`.
- `DropToken()` in Go and `drop_token()` in Python forget the kept sign-in token, so that the next call gets a new one. Use it before a long export.

### Fixed

- **A full seal queue stopped every seal of a member.** When more than 1024 seals waited, a member that cut a namespace back to the group's rows (after a failover) and the sealer could wait for each other. The member then kept its new rows in the write-ahead log only, until a restart. No row was lost. The queue now holds each namespace at most one time, and nothing waits for room in it.

### Upgrade

- Upgrade the query service before a client uses `positions`. An earlier service ignores the field and answers over all rows. The two clients then give an error (`ErrPositionsUnsupported`, `PositionsUnsupportedError`). Any other client must refuse an answer that has no `view_rows`.
- The members can start in any order.
- To go back, deploy v0.7.10. The stored rows stay as they are. A query with `positions` then gives an error in the two clients.

## v0.7.10 (2026-12-29)

A query over new rows gives the correct sum, and one busy writer cannot take the write memory of a member from the others. There is no new table or column.

### Fixed

- **Wrong sums over new rows.** The query service typed the unsealed tail from its first rows. A fraction that came after a long run of whole numbers was rounded, and a column that started on a later row was left out. The row count did not change, so the answer looked correct. The service now types the tail from every row. This includes the later fields of an object, and a later fraction inside an object or a list. A column of whole numbers stays a whole-number column.
- A number in a wide tail beside a text block or a boolean block stays in the answer.

### Added

- The unsealed rows of writes and the bytes of live tails each have a share for one identity and a share for one tenant. The number of live tails now has a cap for one tenant too. A service that writes for many people through one seat counts as one identity.
- A query answer says when the types of a tail come from a sample: `types_from_sample` in JSON, or the header `Statefs-Types-From-Sample` on an answer and on an export. This occurs only when the tail has more than 10,000 columns.
- `MEMBER_EVENTS_BATCH_BYTES` limits one batch of a live tail. A page still returns at least one row.
- `GET /status` of a member has `event_stream_refusals`: the live tails refused by each cap.
- statefs-group chart: `limits` has a value for each share and for the two live-tail caps.

| Limit | Setting | Default | Answer |
|---|---|---|---|
| Unsealed bytes of one identity | `WRITE_IDENTITY_SHARE_BYTES` | two full segments and one append | 503 `over_write_budget` |
| Unsealed bytes of one tenant | `WRITE_TENANT_SHARE_BYTES` | 1/2 of the write budget | 503 `over_write_budget` |
| Live-tail bytes of one identity | `BLOCK_LOAD_IDENTITY_SHARE_BYTES` | 1/8 of the block-load budget | 503 `over_memory_budget` |
| Live-tail bytes of one tenant | `BLOCK_LOAD_TENANT_SHARE_BYTES` | 1/4 of the block-load budget | 503 `over_memory_budget` |
| Live tails of one identity | `MEMBER_EVENTS_MAX_PER_IDENTITY` | 64 | 503 `events_cap_identity` |
| Live tails of one tenant | `MEMBER_EVENTS_MAX_PER_TENANT` | 3/4 of the cap of the member | 503 `events_cap_tenant` |
| One batch of a live tail | `MEMBER_EVENTS_BATCH_BYTES` | 1 MiB | a smaller page |

### Changed

- A write share refuses an append only when the write budget of the member is more than three quarters full. The tenant share applies only while another tenant also writes. The answer has `Retry-After`, and the refused rows are not stored: send the same append again.
- When a share is almost full, the member seals its quiet segments early to make room. A refused append does not seal again while a failed seal still holds that namespace.
- **The cap on the live tails of one identity has its own code.** The cap of 64 is not new. Its answer was `events_cap` and is now `events_cap_identity`. A client that looks for `events_cap` must also accept `events_cap_identity` and `events_cap_tenant`.
- An open live tail that cannot get memory sends `head` and tries again.

### Upgrade

- Upgrade the proxy before the members, or at the same time: an earlier proxy does not know the two new codes. The members can start in any order.
- To go back, deploy v0.7.9. The stored rows stay as they are.

## v0.7.9 (2026-12-23)

An administrator can sponsor an agent or a service, and an append keeps a large integer exact. There is no new table or column.

### Changed

- **An append keeps each integer that fits in 64 bits.** Before, the member
  read each JSON number as a float64, so an integer above 2^53 was rounded
  with no error: `9007199254740993` was stored as `9007199254740992`. The
  commands `statefs local append` and `statefs load` read numbers in the
  same way.
- **A number that storage cannot keep is refused with 400 `bad_number`.**
  Examples are `18446744073709551615` and `1e400`. Send such a value as a
  string. The first was rounded before; the second was refused as
  `bad_body`.
- Rows that an earlier version stored keep their rounded value.

  **Upgrade every member to v0.7.5 or later first.** An earlier member
  rounds the exact integers that it receives from a newer one.

### Added


- `POST /api/v1/tenant/members` takes `sponsor` set to `me` for an agent
  or a service. The sponsor is the caller. The answer names that sponsor.
  `sponsor_signin` is true when the caller signed in through an identity
  provider or with a sponsored credential. A password session leaves it
  false. A person cannot be sponsored. `is_admin` with `sponsor` is
  refused. A name that exists answers 409 `identity_exists`. A sponsor
  that itself has a sponsor is refused. The seat ends when the sponsor
  leaves, and so does every seat that sponsor stands behind.

  **Before you upgrade,** run `docs/cluster/sponsor-seat-check.sql`
  first. The check reads only. It lists each live seat whose sponsor is
  retired or itself has a sponsor, and each live seat that has a sponsor
  and is an administrator. The list has names. Keep it private.

  A sponsored administrator of today stays an administrator until a
  person changes it, and it can no longer make an invitation. `PATCH`
  `is_admin:true` on a sponsored seat now answers 400. A live seat below
  a seat that was retired earlier stays live, and a person must remove
  it.

  A sponsor's seat is read under a lock when an agent is seated.

- statefs-directory chart: `podAnnotations` puts annotations on the
  directory pod. It is empty by default.

- Home: the window "Add a member" has the choice **Sponsored by me** for
  an agent or a service. It is on by default and sends `sponsor: "me"`.
  After the seat is made, the window says the rule that the directory
  answers: the seat ends when you leave, and, when `sponsor_signin` is
  true, it stops while you do not sign in for 7 days (the default). A
  directory that does not know the field seats with no sponsor, and the
  window says so.

### Fixed

- Home: "Add" in the window "Add a member" is off while its request runs.
  Before, a double click sent two requests. The second was refused with
  409, and the next open of the window showed that old error. No second
  seat was made.

## v0.7.8 (2026-12-22)

Client release: the Python client offers what the Go client offers, and both clients support allowed kinds (RFC-0035). The server and the consoles do not change.

### Allowed kinds in the Go and Python clients

The clients now support the allowed kinds of RFC-0035.

| Task | Go | Python |
|---|---|---|
| What this account may write | `WriteKinds` | `write_kinds` |
| Read the rules of a namespace | `AllowedKinds`, `NamespaceMeta.AllowedKinds` | `allowed_kinds` |
| Set or remove the rules | `SetAllowedKinds`, `ClearAllowedKinds` | `set_allowed_kinds`, `clear_allowed_kinds` |
| Give kinds with a direct grant | `GrantNamespaceWith` | `grant_namespace(..., kinds=)` |
| A refused append | `*KindNotAllowedError`, `IsKindNotAllowed` | `KindNotAllowedError` |

- Both refusal errors give the position of the row and its kind.
- After a `kind_not_allowed` refusal, both clients drop the write ticket of
  the namespace. The append is not sent again; the next append and
  `WriteKinds`/`write_kinds` get a new ticket with the rules as they are
  now. Before a refusal, the answer can be as old as the ticket.
- Go: `SetAllowedKinds` refuses a nil list with `ErrKindListMissing` and
  sends nothing (the directory refuses a missing list too). Python's
  `set_allowed_kinds` raises `TypeError` for None.
- Go: `GrantNamespaceWith` sends `[]` for a pointer to a nil slice.
- Go (behaviour change): `SetTeamGrant` with a pointer to a nil slice
  sends `[]`, which removes the grant's kinds (it needs the permission to
  set kinds). Before, it sent `null`, which the directory reads as no
  field: the grant kept its kinds.
- Both clients: dropping a ticket removes the disk entry before the
  in-memory one, and `write_kinds` reads a ticket and its kinds in one
  step, so a concurrent drop can never be read as "no rules".
- Python (behaviour change): `grant_namespace`, `set_team_grant` and
  `set_allowed_kinds` refuse one string as `kinds`, with `TypeError`.
  Before, `set_team_grant(..., kinds="post.x")` sent the letters of the
  string as a list of one-letter kinds. A string was always a bug.

### Python client

- The Python client offers each method of the Go client: grants, teams,
  tenants, accounts and organizations, invitations, enrollment, `whoami`,
  groups, index management, `resolve` and the live tail (`events`).
  `clients/python/PARITY.md` lists them. A test fails when the Go client
  gets a method that the table does not have.
- Replica reads: `head`, `scan`, `read_df` and `events` take
  `read_mode=` and `at_least=`. `Target`, `Replica`, `ReadMode` and
  `client.target(ns)` give the choice of member, as Go's
  `Target.ReadURLFor` does.
- `Client(in_cluster=True)` uses the members' in-cluster URLs.
  `Client(id_token_source=fn)` takes the identity provider token from a
  function.
- Sign-in helpers: `pick_provider`, `same_issuer`, `account_orgs`,
  `pick_org`, `parse_invitation`, `choose_tenants` and `printable`.
- `PARITY.md` also lists the Go package's other names (helpers, types,
  errors). The test fails when the Go package gets a name the table does
  not have.
- A directory or query call that gets `401` now exchanges the credential
  again and retries once, as the Go client does.
- New exceptions, all of them `StatefsError`: `ConflictError` (HTTP 409),
  `UnauthenticatedError` (HTTP 401, an `AuthError`), `NotServableError`
  (HTTP 507), `ExportCutError`, `PassphraseRequiredError` (an
  `AuthError`), `EventsUnsupportedError` and `NoProvidersRouteError` (both
  `NotFoundError`), `NoProviderError`, `NoAccountsError` and
  `DirectoryError`. An error from an HTTP answer has `status` and `body`.
  Its message now starts with `HTTP <status>:` for every status (a 404
  and a 423 had the server's words only), and shows those words through
  `printable`.
- `delete_namespace` also drops the cached tickets of the namespace.
- `tenant_members()` lists the seats of the acting tenant
  (`GET /api/v1/tenant/members`). `access_seat()` yields every namespace a
  seat reaches, with its owner, page after page
  (`GET /api/v1/tenant/access/seat`), and stops with an error after
  `max_pages` pages. Neither is in the Go client.
- `Client(user_agent=...)` sends that `User-Agent` on every call. The
  default does not change. A `426 client_too_old` answer raises the new
  `ClientTooOldError`, which carries `min_version` and the `upgrade`
  commands.
- Python client: a refusal reads at most the 8 KiB of its body that the error keeps, also on a streamed answer.
- Fix: an in-cluster `append` that gets a 307 waits before it asks the
  directory for the leader again (0.3 s, 0.6 s, ...), as for a 503.
- Fix: `namespace`, `set_durability`, `cordon`, `restore_namespace`,
  `route` and `set_indexes` escape the namespace in the path, as the
  other methods do. A name that is empty, `.` or `..` is refused before
  any request.
- Fix: the over-budget and passphrase refusals, a refused providers list,
  `DirectoryError` and a live-tail error frame show the server's words
  through `printable`.
- Fix: `repr(Credentials(...))` shows each secret field only as `<set>`,
  and `repr(IdentityFile(...))` leaves out the private key.
- Fix: with urllib3 1.x, a `query_rows` or `export` answer cut short of
  its `Content-Length` was taken as complete. It is now an error under
  urllib3 1.x and 2.x.
- Fix: the ticket request URL-encodes the namespace.

The package version does not change, and nothing is published.

## v0.7.7 (2026-12-22)

### Security

- An enrollment sends no credential of the caller. This is the rule for
  `statefs enroll` and `statefs login <enrollment URL>`, for the Go client
  (`Client.Redeem`, `Client.Enroll`) and for the Python client
  (`Client.redeem`). An enrollment does not follow a redirect. Of a
  session that you give the Python client, an enrollment uses only the
  connection settings: adapters, proxies and TLS.
- A token exchange follows no redirect, also when a program gives the Go
  client an HTTP client that follows them. The error names the address.
- A key file that names a directory stays with it. `statefs enroll` with an
  enrollment of another directory is refused, and nothing is sent. Use
  `statefs login <enrollment URL> --username <name>`: it makes a separate
  key. With a bare token, make a second key file: `statefs keygen --out
  <file>`, then `statefs enroll --identity <file>`. `statefs login --identity <file> --directory <url>` is refused when
  the file names another directory.
- **`statefs enroll` and `statefs login <enrollment URL>` need `https://`.**
  `http://` is accepted for this machine, and on a private network with
  `--allow-http`. A script that enrolls over `http://` on a private network
  must add `--allow-http`.
- `statefs` shows the host of an enrollment URL in ASCII (`xn--…`), and
  names it when it asks for the passphrase. Control characters in the words
  of a directory are shown as escapes.

### Added

- **The directory refuses a parley that is older than its floor.** With
  `minClientVersions` (`MIN_CLIENT_VERSIONS`) set to `parley=<version>`, a
  request with `User-Agent: parley/<v>` below it answers `426
  client_too_old`. The body names the two versions and the commands that
  upgrade parley, also as plain text in `message`. The version route, the
  health routes, other clients, and a version that is not a semantic
  version are not refused. With no parley floor, nothing changes.
  Production sets none.

  **It stops parley 0.10.0 and later only.** An earlier parley names
  itself on almost no call, so a floor cannot stop it. It sees the floor
  only as a warning at the start of a session.

### Changed

Home, access of a member:

- **A row of a member's namespace has one button: Change access.** Before,
  a row had up to four buttons, and three of them ended the access in
  different ways (for one member, for a team, or for many namespaces). Now
  the row says the access and its reason, for example "can write · through
  the team “reviewers”". The window has two parts: only for this member and
  only here (same as the team, read, read and write, no access), and the
  team that gives the access (take the member out of the team, or stop
  sharing the namespace with the team). Each choice says who it changes, and
  "After you save" says the result before the save. The rules, the
  confirmations and the requests to the directory do not change.
- The administrator sees all choices. The owner of a namespace sees the
  choices that the owner can make, and the reason for the others. Any other
  member sees no button.
- Members, Namespaces, Grants and Teams: one filled button for each open
  row; the removal is last, in the danger colour. A list of more than 8 rows
  has a search field and a limited height.
- **Add a sign-in key** is one button, with "Make a key now" and "Make a
  one-time link for another machine".

Home and the operator console, enrollment:

- Where a console shows an enrollment link, it shows one line:
  `statefs login '<link>' --username <name>`. It works on a machine that has
  never used `statefs`, with each released `statefs`. Under it, the console
  says that the computer then uses that member for `statefs`, and that
  `statefs context use` goes back to another sign-in.

Home, sessions:

- **The count of live sessions counts members.** Before, it counted the
  tokens of the last 15 minutes, and one person can hold many. Now it counts
  the members that signed in during the last 15 minutes.

### Fixed

CLI and clients, enrollment:

- `statefs enroll <enrollment URL>` works on a machine that has never used
  `statefs`:
  - The directory comes from the URL. Before, the command stopped with "no
    directory named". A `--directory` with another address is refused, and
    nothing is sent.
  - The current context does not change.
  - The next command finds the directory that the key enrolled with, when
    the shell and the build name none. `DIRECTORY_URL`, `STATEFS_DOMAIN`
    and the default of the build come before it.

  With an older `statefs`, use `statefs login <enrollment URL> --username
  <name>`: one line that makes the key and enrolls it.
- `statefs login <enrollment URL>` refuses a `--directory` with another
  address, as `statefs enroll` does.
- With `STATEFS_HOME`, `statefs keygen` and `statefs enroll` use the key file
  in that folder, as the other commands do.

Engine, indexes:

- A seal that commits while a namespace's indexes open now reaches them.
  Before, a seal that committed after the open read the sealed rows, and
  before the open finished, was lost to the indexes. A vector index then
  had no sidecar for that block, and its mark stayed behind the sealed
  rows while it reported `ready`, until the next seal or a restart. Both
  opens had the gap: a declaration (`SetIndexes`) and the first use after
  a restart or an idle close.

  **Cost:** such a seal now waits for the open to finish: one index store
  open, a backfill of at most `IndexSyncBuildRows` rows, and the catch-up
  (about 0.9 s at a 17,000-row backlog in a test). With the default serial
  sealer (`SealWorkers` 1), other namespaces seal inline during that time.

- A namespace delete now waits for an index open that a read started on
  that namespace. Before, the delete could remove the index directory
  while the open used it. The open could then keep an index store for a
  namespace that no longer existed, or lose files under it.

- A declaration that drops or replaces indexes now also waits for an
  index open that a read started. Before, the same overlap as for a
  delete was possible.


## v0.7.6 (2026-12-21)

Two things need your attention before you update: where a password or a key signs
in (Security), and the order of the update for the members. Read "Upgrade and
rollback" below.

### Security

- **A password, an API key or a public key signs in only to the tenant
  where it was made.** The kind of the tenant and the maker of the
  credential do not matter. An identity provider sign-in opens each tenant
  where the account has a seat, and `act_as` does not change. The rule is
  in `docs/cluster/PERMISSIONS.md` §1b.

  **Before you upgrade,** follow `docs/cluster/UPGRADE-CREDENTIAL-HOME.md`.
  Its check, `docs/cluster/credential-home-check.sql`, reads only. It
  counts, and can name, each person or agent whose sign-in stops, each
  tenant whose last administrator needs a new way in, and the operator's
  staff with a seat in a tenant. These sign-ins stop:

  - a password in each tenant but the one where it was set. A password from
    before this release does not record its tenant. It continues when the
    identity has one seat, and signs in nowhere when there is a second
    seat, live or retired;
  - a key in each tenant but the one where it was minted, also between two
    tenants that the operator made, or that one application made;
  - a key from before its tenant was recorded, when the data does not say
    where it was made. It signs in nowhere.

  **What to do:** a person with seats in two tenants needs a credential
  from each. The operator makes one with `?tenant=<slug>`, or the person
  signs in through an identity provider. An application makes a key in each
  of its tenants, or uses `act_as`.

  Answers that change on `POST /auth/token`: a tenant that the credential
  does not sign in to gets `400 choose a tenant`, the same answer as a
  tenant with no seat (before: `401`). A credential that signs in nowhere
  gets `403` with the code `no_tenant`. `memberships` lists only the
  tenants that the credential signs in to, and a password or a key no longer
  needs `tenant`. `POST /api/v1/tenant/members/{name}/password` also answers
  `tenant`, where the new password signs in.

- **A password for an identity that exists is refused.**
  `POST /api/v1/tenant/members`, and `POST /api/v1/cluster/tenants` for its
  first administrator, never changed the password of an identity that
  exists, and they ignored the one in the request. Now they answer `409`
  with the code `existing_identity_password` and change nothing. Send the
  request with no password. Then the person signs in through an identity
  provider, or the operator gives them a credential for that tenant.

  The schema gets one column, `statefs_authenticator.password_stamp`. The
  change is additive, no row is changed at boot, and an older directory can
  run beside it. The rule holds when every directory pod runs this release.

### Added

Sign-in, consoles and charts:

- home: the **Namespaces** page shows the deleted namespaces, with the days
  that are left and **Restore**. The delete windows of home and of the
  operator console say for how long a namespace can be restored.
- home: an **Organization** page: the name, how people join, how long deleted
  namespaces are kept, who sets each value, and **Leave**.
- statefs-group chart: `podAnnotations`, annotations of the member pods.
  Empty by default, and the rendered StatefulSet is unchanged. With
  `cluster-autoscaler.kubernetes.io/safe-to-evict: "false"`, the cluster
  autoscaler does not remove a node that holds a member.
- statefs-directory chart: `strategy`. Empty by default, and the rendered
  Deployment is unchanged. `Recreate` stops every old directory pod before
  the first new one starts. `RollingUpdate` names today's behavior.

Members:

- `GET /status` on a member answers `write_budget`: `limit_bytes`,
  `held_bytes` (unsealed bytes now), `refused_total`, `pressure_seals` and
  `applies_waiting` (how many namespaces of a follower wait for room). A
  member also logs `write budget under pressure` when it finds 3/4 of the
  budget held or a write refused, at most once a minute.
- A member looks for rows that its blocks do not have, have two times, or
  have at another position. It does this for each namespace when it starts,
  and for one namespace after a bootstrap or a cut. It logs the
  namespace and the rows one time. `GET /status` answers `row_faults`: how many
  namespaces have each fault. A member that gets the lead with missing rows,
  or with rows at another position, logs one error for each of the two
  faults, with the names of the first namespaces. The other namespaces go on.
  See [the guide for missing rows](docs/guides/missing-rows.md).
- A follower that lacks rows below its head asks its leader for the blocks
  with these rows. It asks one time for each leader and term. If the request
  fails, it asks again the next time that it connects to its leader.
- `GET /status` answers `damaged_wal_files`: how many WAL files the member
  could not read. Above zero, an operator must act. See
  [the repair guide](docs/guides/damaged-wal-file.md).

### Changed

- A namespace with a WAL file that cannot be read, and that can hold rows,
  refuses new rows until an operator moves the file away. The append answers
  500 with the code `wal_damaged`, and the log names the file. The file stays
  on disk. Reads of the other rows and the other namespaces go on. Before,
  the member passed over the file, and new rows could get the positions of
  the rows in it. If the file is good and only its reading failed (a file
  permission, for example), a restart has each row again. On the primary no
  restart is necessary after the repair. A follower with rows behind the file
  needs one: it then gets the lost rows from its leader.
- When a damaged record stands before complete rows in a WAL file, the member
  logs an error and keeps a copy of the whole file (`<file>.kept-1`) before
  it cuts the file at the damage. Before, there was no message and no copy.
  The guide says how to read these rows and append them again.
- Compaction merges only blocks that follow each other, and only blocks with
  one row for each position. It logs each block that it passes over, one
  time.

### Fixed

Sign-in, access and consoles:

- `GET /api/v1/cluster/route/{id}` answers a seat only where that seat
  could mint a ticket with the same key, for read or for write:
  - A key with `read` needs access: owner, administrator, sponsor, a
    direct or team grant, or an operator-created pin.
  - A key with `write` and no `read` needs write access: owner,
    administrator, sponsor with `own`, a write grant, or an
    operator-created pin. In the trash it gets no route.
  - A session that the ticket route refuses for its sponsor or its
    credential gets no route.
  - A pin with no tenant routes for no seat.

  An application routes only the namespaces of the tenants it created.
  Every other caller gets the same 404 as for a name that does not exist.
  The answers of `GET /auth/ticket` do not change.

- A leave, a demotion, a removal, or the disable of an identity-provider
  seat no longer takes the last administrator who can sign in from a
  tenant. Each counts those administrators after the tenant lock and again
  before the commit. The expiry of an agent's seat is not counted. The answer is 409 `last_admin` when the first count
  was not zero and the second is zero. An agent or a service counts when
  it can still sign in after the change, including one with no sponsor.
  A seat with `sponsor_signin` whose sponsor is gone does not count. The
  count is of seats, not of credentials: a seat still counts when that
  person's password was made for another tenant. A demotion does not
  retire the seats that person sponsors. A tenant that already has no
  such administrator can still be cleaned up. The application that
  created the tenant does not get this 409: it cannot delete the tenant,
  and it can seat another administrator. The operator does get it, and
  can seat another administrator first or delete the tenant.

- home: a request, and an action of many steps, stays in the organization
  where it started, also when the person changes to another one. An action
  that stops says which of its steps ran.

Write budget:

- A member no longer stays in a state where it refuses every write with
  503 `over_write_budget` until a restart. Unsealed rows of quiet namespaces
  count against the write budget, and small ones were never sealed. Now the
  member seals small segments early, the largest first. When 3/4 of the
  budget is held, it takes quiet segments, if they alone can bring the use to
  1/2. When a write was refused, it takes each segment that was open then,
  until 1/2 is held and the refused write fits. A client can still get this
  503 while that runs. Below 3/4 nothing changes. This makes small Parquet
  blocks. By default, compaction merges the blocks of a namespace when it has
  five, or when one is older than an hour.
- A follower keeps its unsealed rows inside its write budget. Before, the
  rows that it copied had no limit. When its budget is full, the feed of a
  namespace waits while the member seals, and then goes on at the same row.
  No row is skipped, and the follower stays a member of its group. While it
  waits it is behind, and the primary keeps the WAL files that it still needs
  on disk. An append with durability `sync` can time out if it needs that
  follower. A namespace that goes on after a wait is a DEBUG line on both
  members, and one INFO line counts them, at most each 30 seconds.

Rows and positions:

- A follower keeps the rows that it has only in its WAL when it copies blocks
  from its leader. Before, a bootstrap could remove such rows, and the
  follower then answered other rows at their positions, with the right number
  of rows. Now a row leaves the WAL only when a block of the same member has
  its position. A bootstrap also adds no position two times.
- The start of a member removes a WAL file only when blocks have each of its
  rows. It seals the other rows.
- A row that was refused never takes the position of an acknowledged row. A
  WAL file takes no more rows after a failed write or sync. The member seals
  the acknowledged rows from memory, and accepts the next append of that
  namespace when that block is committed. Until then appends to the namespace
  answer 500, as the failed one did. The member logs one error for the file,
  with its path. A follower that still needs rows of that file gets the block.
- A request that ends during a seal makes no second block with the same rows.
  Before, a query could count these rows two times.
- A seal stops when a WAL file returns fewer rows than it took. Only
  `MemtableMode: "wal-floor"` seals from a file.

Files after a stop or a power loss:

- A namespace no longer refuses every append with `file exists` after a
  member stopped while it made a WAL file, or after a failed seal. A WAL file
  gets its name only when its header is complete and durable, and it never
  replaces a file that has the name. The start of a member removes
  incomplete files that an older version left. It removes such a file only
  when it finds no complete row in it.
- A WAL file that a member can read to its end but cannot open for writes
  does not stop its namespace, and its rows can be read. The rows seal from
  memory, and the next row goes into a new file. Before, the member passed
  over the file and did not have its rows.
- The start of a member writes the rows of each WAL file again before it goes
  on in that file. The operating system can call bytes written that a failed
  sync never put on the disk.
- A sealed block keeps its name after a power loss. Each new block file, and
  each block that a bootstrap installs, has a durable name before the
  manifest names it. This costs one directory sync for each block.

### Known limits

- After a damaged or cut WAL file, the primary can report fewer rows of that
  namespace than before. The directory uses this number for an automatic
  promotion. Before a promotion, find the member with the most rows of the
  namespace, and compare the other namespaces.
- A follower that connects compares only the number of rows with its primary.
  If it was not connected while the primary was repaired, it can keep other
  rows at the same positions, and no log line says so. Compare the rows, not
  only the heads.
- A member does not repair blocks of an older version that have rows two
  times or at another position. It reports them in `row_faults`. For the
  first, a read by position is right and a query counts the rows two times.
  For the second, a read can answer other rows.
- A follower that copies blocks from a leader with rows at another position
  gets that block too. It then answers the same other rows, also at positions
  where its own rows were right. Give the lead to a member without this fault
  before another member copies blocks.
- A follower gets missing rows only from blocks of its leader. If the leader
  has them only in its WAL, the gap stays until the leader seals them and the
  follower asks again.

v0.7.5 has the first two limits too. The two guides have the checks and the
steps.

### Upgrade and rollback

The format of the WAL files, the blocks and the manifest does not change.

**The directory first.** Follow `docs/cluster/UPGRADE-CREDENTIAL-HOME.md`: run
its check, then stop every old directory pod before the first new one starts
(statefs-directory chart: `strategy: Recreate`). The directory is away for a
short time. The query service and the consoles need no special order.

**Then the members,** as follows.

Before you update a member from v0.7.5:

1. Check that each follower is connected and has the same number of rows as
   the leader. Do not start the update while a follower is behind.
2. Look in the log of each member, from its last start on, for
   `wal recovery: skipping unreadable wal` and for
   `leaving wal`. v0.7.5 passed over a WAL file there. After the update, the
   member can refuse new rows for this namespace. Read sections 3 and 4 of
   [the repair guide](docs/guides/damaged-wal-file.md) before the update, and
   copy the file to a place outside the member.
3. Look for `below the leader's retained WAL — bootstrapping from blocks`. A
   member with this line copied blocks from its leader, and v0.7.5 does not
   check them. Do not make this member the leader before its update and the
   check of `row_faults`. Do not start this member again with v0.7.5: update
   it directly. A start of v0.7.5 removes a WAL file when the first row of the
   file is in front of the end of the blocks, and the file can have rows that
   no block of the member has. The start of this release keeps the file and
   seals these rows.

The update:

1. Update the followers first, one at a time.
2. After each one, read `row_faults` and `damaged_wal_files` in its
   `GET /status`. A follower with missing rows gets them from its leader; a
   leader of v0.7.5 can give them. Wait until `namespaces_missing_rows` and
   `damaged_wal_files` are `0`. If a number stays above `0`, use the guide.
   Write down `namespaces_displaced_rows` of each follower. It does not go
   down by itself.
3. Update the leader last. It tries to hand the lead to a follower before it
   stops, so do step 2 for each follower first. In a group with more than one
   follower, first make a follower with `0` in `namespaces_missing_rows` and
   `namespaces_displaced_rows` the leader with a switchover, if there is one.
   A rolling update does not wait for these numbers: update the followers by
   hand first, or hold the rollout before the leader.
4. Read `role`, `row_faults` and `damaged_wal_files` in `GET /status` of each
   member again.
5. If the leader has missing or displaced rows and a follower has `0` for
   both, make that follower the leader with a switchover, immediately. A
   member with missing rows then repairs itself when it follows. A member with
   displaced rows does not: keep it a follower.

The order for two members, when one of them has displaced rows
(`namespaces_displaced_rows` above `0`, and an error with `displaced_in` in
its log):

- **The follower has them.** Update the follower first, then the leader. The
  stop of the leader gives the lead to the follower, and a read there can
  answer other rows. When the other member runs again, has the same number of
  rows, and has `0` in step 4, give the lead back to it (step 5). Do not
  leave the group between these steps.
- **The leader has them.** The order is the same. v0.7.5 does not report this
  fault, so you see it in step 4. The stop of the leader gave the lead to the
  right member already. Leave it there.
- **Both have them.** The log lines name the namespaces. See "Displaced rows"
  in [the guide](docs/guides/missing-rows.md) before you choose the leader.

Rollback:

- A member can go back to v0.7.5 after a planned stop. Before that, this
  release must have started on it one time, and you must have read
  `row_faults` and `damaged_wal_files`. Both `namespaces_missing_rows` and
  `damaged_wal_files` must be `0`: v0.7.5 does not refuse new rows for a
  namespace with a damaged file, and its start can remove a WAL file with rows
  that no block has.
- v0.7.5 has no `row_faults`, and the faults in the list above come back.

## v0.7.5 (2026-12-20)

### Added

- home: the **Grants** page is a sortable table: Member, Namespace, Access
  and Source. Source says if a grant is direct, comes from a team, or
  replaces a team's grant. Filters (source, access, member, namespace,
  text) and the sort are in the address. After a change, the row keeps its
  place and shows the result under it. A `none` on a seat that keeps
  access by another route (administrator, owner, sponsor) says so.
- home: the grant window offers **No access** (a direct grant of
  `none`). A row of the Grants page, a namespace's **Shared with** list
  and a member's **Granted** list take access away in four ways: no
  access here, revoke the direct grant, remove a team's grant, remove
  the seat from a team. Each confirmation says what the seat has after
  the change. A key without `read` is offered no removal.
- home and ops: the members list puts each sponsored seat under its
  sponsor. People come first. A seat with administrator rights is always a
  top-level row. home filters by kind, role, sponsor and text, in the
  address; ops filters by kind and shows a sponsor column.
- Both consoles use terminal-ux-components 0.22. The operator console
  uses terminal-ux-dashboard-components 0.1.38.
- statefs-group chart: `networkPolicy.enabled` (default `false`) renders
  one NetworkPolicy per group. It limits who can reach each member port:
  the replica feed only from members of the group, the groups listed in
  `networkPolicy.feedFromGroups` (for moves between groups) and the query
  service; the HTTP port only from the ingress controller, the directory
  and the query service. More peers go in `extraHttpPeers` /
  `extraFeedPeers`.

### Fixed

- `POST /api/v1/tenant/grants` accepts a direct grant of `none`, with no
  kinds. A kinds list that is not empty is refused. `statefs grant
  --access none` sets it. An owner needs `own` and does not need `read`
  or `write`. Under a team grant, only an administrator with `manage`,
  or the operator, may set it.
- An administrator key with `manage` and no `read` may now use the team
  routes (403 → 200).
- A direct grant of `none` logs `grant kinds cleared`.
- home: a plugin's link that is removed, or a plugin that is disconnected,
  takes a grant back only on the channel whose ID the plugin gives. Before,
  home could look the channel up by its name, among 50 matches: a renamed
  channel, or two channels with one name, could cost the grant on the wrong
  channel, or leave the plugin's access with no message. Now home says
  which channels the plugin can still reach, and names a channel in the
  trash.
  Home reads the plugin's links again before it takes access back, so a
  link made in another tab keeps its grant.
- home: the overview asks the directory for channels. Before, it filtered
  five shared namespaces in the browser, so an older channel was missing.
- The Go and the Python client: one namespace that is gone no longer turns
  the tickets off for the others. The clients read each 404 of
  `GET /auth/ticket` as "this deployment gives no tickets", and then sent
  every request of that process without one. Now only the answer "ticket
  minting not enabled" does that.
- The Go and the Python client with an API key: one 404 of
  `POST /auth/token` no longer makes the key itself the bearer for the life
  of the process. That call fails, and the next one asks again. A directory
  with no such route still gets the key, and is asked at each call.
- A value in a column that holds another kind of value is stored
  unchanged. Before, the seal typed a column from its first value: a
  string or a bool after a number was stored as `0` (`[{"p":10},{"p":"x"}]`
  read back `10, 0` once sealed), a fraction after an integer was
  truncated, and compaction of a `"007"` block with a `7` block stored
  `0, 7`. This was silent data loss through HTTP. Values already stored as
  `0` cannot be recovered. The rule now, the same at the seal, at
  compaction, in the query service (blocks and WAL tail) and in
  `statefs export`:
  - Any string makes the column a string column (VARCHAR). Each value
    that is not a string is stored as its exact JSON text: `7`, `2.5`,
    `true`, `{"a":1}`, `[1,2]`. String SQL (`=`, `IN`, `LIKE`, `upper`)
    keeps working, and the number `7` reads back as the text `"7"`. This
    is what the writer already did for a number after a string. A column
    of objects or arrays only is a string column of their JSON text, as
    before.
  - So a numbers column that takes ONE string becomes a string column,
    for good: from the seal (or the merge) that holds the string, the
    member reads each number back as its text, and in SQL `sum()`, `avg()`
    and numeric comparisons fail, while `ORDER BY`, `max()` and `min()`
    answer in text order with no error. Cast the column for numeric SQL:
    `TRY_CAST(v AS DOUBLE)`. (Before, the string was stored as `0` and the
    column stayed numeric.)
  - "A number beside an object is JSON" holds inside one block. Across
    blocks, a block that holds the object as text (objects only) makes the
    merged column a string column. No value is lost, and JSON paths
    answer either way.
  - An index keeps the kind each value had when the index was built: a
    hash index on a string column that took the number `7` finds it by
    `7` until the index is rebuilt from blocks, and by `"7"` after.
  - In the WAL tail a number of a string column is DuckDB's text of it
    (`1e-07`, `0` for `-0`, `1e+20`) until it seals, where it is
    encoding/json's (`1e-7`, `-0`, `100000000000000000000`). A string
    column whose tail holds an object or an array and no string answers
    with an error until the row seals, as before. A column of objects or
    arrays whose tail rows hold it only as nulls reads as VARCHAR in SQL
    (`typeof`), where it read as JSON before; its values and JSON paths
    answer the same.
  - Numbers stay numbers. A column of integers and whole floats inside the
    int64 range is int64 (BIGINT); an old float64 id keeps its numeric
    value, and its printed digits can change (`1234567890123456800` prints
    as `1234567890123456768`, the same number). A column with any
    fraction, or a whole float outside int64, is float64 (DOUBLE): an
    integer in it that a float64 cannot hold exactly rounds. That is the
    one value change left; it is logged at the seal, at compaction, in the
    query service and in `statefs export`, and counted at the seal and at
    compaction.
  - A mix with no string (a number beside a bool, an object or a vector)
    is a JSON column (parquet's JSON type). The member reads every value
    back as it was written. In SQL the column is DuckDB's JSON type:
    `sum()`, numeric comparisons and numeric order do not work on it
    directly. Cast it: `TRY_CAST(col AS BIGINT)`, `TRY_CAST(col AS
    DOUBLE)`, `col->>'$'` for the text, `json_type(col)` for the kind. The
    query service answers a JSON value with every digit (a JSON value
    inside a LIST or a STRUCT result is still decoded as a float64).
  - Signals: a seal or a merge that makes such a column logs a warning,
    once per column and process (a namespace deleted and made again
    logs again).
    `MixedColumns` in the engine's Go metrics (`Engine.Metrics()`; not
    yet in the stats feed) counts the seals; `mixed_columns` in the
    compaction stats counts the merges.
- An embedder's int8, int16 and unsigned values are stored exactly; they
  were stored as `0`. A uint64 above the int64 range is refused. An
  embedder's `json.Number` is stored as its int64 or float64 (before, as
  a string); a number outside both ranges is refused.
- The query service reads a column whose blocks and WAL tail differ in
  type by the same rule, so it answers what the member's read answers;
  the text of a number in a string column is the seal's text (`7`, not
  `7.0`). A string, number or bools column whose tail rows hold only nulls
  keeps its type. A column named `position`, `file_row_number` or
  `__statefs_position` works in a filtered query. The plan reads block
  footers; it opens a block's column only when the column mixes kinds.
- The member's schema route answers `json` for a JSON column. For a
  namespace with no sealed block it answers the type a seal would give
  each column, from every sampled row; before, the type of the first
  value.
- Embedders only: a float32 in a string column is the text of its float64
  (`0.10000000149011612`); a nested number in a JSON column reads back as
  a `json.Number`; in SQL a vector in a JSON column is the string
  `"vector:<base64>"`.
- `statefs export --format parquet` types each column from every page; it
  reads the range twice to do so.

### Upgrade and rollback

No schema change. This release is step 1 of 2 of exact integers.

- Upgrade the query service first, before any member. A v0.7.4 query
  service fails every query that reads a column with a VARCHAR block
  beside a JSON block.
- Then upgrade the members: the replicas, and the leader last. A member
  that gets SIGTERM while it leads tries to hand the lead to a replica
  before it stops, so a rolling update of a group of two members does
  this by itself. In a larger group, move the lead to a member that is
  not yet upgraded before you restart the leader.
- A v0.7.4 member must not hold a block that this release sealed or
  merged. It reads a JSON column as text (`10.0`, `true`), and its
  compaction then changes the stored values for good:
  - A JSON column merged with a block that holds the column as a number
    or a bool: every value of the JSON block becomes `0` (or `false`).
  - A JSON column merged with JSON or string blocks only: every value
    stays as its JSON text, and the column is a string column from then
    on.
  - A string column that this release sealed with numbers in it (`10`
    beside `"x"`), merged with a block that holds the column as a
    number: every value of that block becomes `0`, the numbers too.
    v0.7.4 by itself kept those numbers.

  A member takes such a block when it bootstraps from an upgraded
  leader, or when a namespace moves to it.
- Do not move a namespace between groups until every group runs this
  release.
- The append route still decodes as before. Deploy this release to every
  member before step 2.

Rollback:

- The directory and the consoles can go back to v0.7.4.
- Do not roll a member or the query service back to v0.7.4 once a member
  has sealed or merged a column that mixes kinds: a JSON column, or a
  string column that holds values that are not strings. The warning in
  the log says so. `MixedColumns` counts the seals and `mixed_columns`
  the merges, but both start at 0 when the process starts, and a block
  that came by bootstrap is not counted. If you are not sure, take it
  that the member holds such a column.
- A v0.7.4 query service fails on a column with a VARCHAR block beside a
  JSON block for as long as those blocks exist. A rollback of the
  members does not remove them.
- If a member must go back anyway: turn compaction off on every member
  in the same change (`COMPACTION_INTERVAL=0`; chart value
  `compaction.interval: "0"`), and do not call `POST /admin/compact`.
  Then no stored value changes. The v0.7.4 member answers a JSON column
  as text and seals new rows by its old rule, and the S3 offload stops
  with compaction. An upgrade to this release reads every block
  correctly again. A merge that v0.7.4 has made cannot be undone.

## v0.7.4 (2026-12-19)

### Added

- home: a **Teams** page. An administrator makes a team, adds seats and
  sets team grants; each team shows its seats and namespaces, with Show
  namespaces and Show in graph. The grant window shows each grant's source
  (direct or a team) and what a direct grant replaces.
- home: access paths for a seat and for a namespace (who can reach what,
  and through which grant).
- Every list in both consoles opens its item in place: a click on a row
  shows its details right under it, a second click closes it, and
  several rows can be open. Changes still open a dialog; long detail or a
  workflow stays one click deeper (a member's access paths, a
  namespace's indexes, a plugin's full screen). The side inspector is
  gone for list items. A link to an item (home `/o/<org>/<section>/<id>`,
  ops `#/<section>/<item>`) opens and shows its row. A team rename keeps
  the team's page and its open row.
  - home: Teams, Members, Credentials (with the sessions each minted),
    Sessions, Invitations, Enrollment, Grants, Namespaces, Plugins, and
    the overview. The overview's next step is one large focal block; the
    other steps are rows under it.
  - ops: the Groups, Tenants members and Namespaces tables keep their
    columns, and a row opens under itself; a group's row has what the
    group window had, and the topology opens it. Applications are rows.
    The cluster view stays a window.
- Both consoles use terminal-ux-components 0.21. The operator console
  uses terminal-ux-dashboard-components 0.1.37.
- home: the Identity graph switches views like the operator topology
  (Layered, Tree, Radial, Concentric, Force, Circle, Grid), with Trace,
  Fit, Find my seat and folding team frames.
- Team routes on the tenant plane. `GET /api/v1/tenant/teams` lists
  the teams a seat may see. An administrator with `manage`, or the
  operator, makes a team, renames it, deletes it, and adds or removes
  a seat. The same callers set a team grant. The owner of the namespace
  may set that grant when the credential holds `own`, with no kinds,
  up to the owner's other caps. An administrator with `manage` does
  not need `own`. A team
  name is trimmed, stored in NFC, and cannot be empty or `direct`
  in any case. A control character or a format character is refused.
- When a team grants a namespace, only an administrator with `manage`,
  or the operator, may change the direct grant. The refusal names the
  team.
- `statefs teams` lists teams. `statefs teams create`, `rename`,
  `delete`, `members` and `grants` change them. `statefs grants` shows
  `source` and whether a direct row replaces a team grant.
- Unpin, the pending-delete unpin, and the grant sweep delete the team
  grants with the namespace. A repin to another group keeps the direct
  grants and the team grants of that life on the pin's new incarnation.
- The access views (RFC-0039 §6.3): `GET /api/v1/tenant/access/seat?username=`
  lists each namespace a seat reaches, and
  `GET /api/v1/tenant/access/namespace?namespace=` lists each seat that
  reaches a namespace. Each item has the effective access, the ticket's
  kinds and every route (owner, administrator, sponsor, a pin open to the
  organization, a direct grant, a team grant), with `replaced: true` on a
  team grant that a direct grant replaces. An administrator with `manage`
  reads both; a seat reads its own; an owner reads the namespace view of
  what it owns. Paged, at most 500 a page. `username=` keeps one seat of
  the namespace view. A `username`, `namespace` or `cursor` that is not a
  name gets 400 for every caller, before the right to read is checked.
- `GET /api/v1/tenant/grants` returns `source` on each row. `source` is
  `direct` or the team name. A direct row has `replaces_team` when that
  direct row hides a live team grant.
- A move to another organization drops the team grants on that
  namespace. The reversal of that move restores a grant whose team
  still exists. The move result names `team_grants`,
  `team_grants_removed`, and `dropped_teams`.
- The directory refuses a grant whose access is not `read`, `write`,
  or `none`. The check is `statefs_grant_access_values`. It is added
  `NOT VALID`, so a stored row with another value does not stop the
  directory from starting.
- A direct grant may hold access `none`. It takes the seat out of a
  namespace that a team grants it; the direct grant wins whole.
- `GET /api/v1/tenant/graph` omits a direct `none` and a team grant
  that `none` hides, including when the namespace is in the trash.
  The grant list still returns those rows.
- A repin to another group moves the direct grants of that life with
  the team grants. A direct `read` or `none` on the old incarnation
  does not let the team grant apply.
- When a team grants a namespace, a trashed pin of the same life still
  blocks a change to the direct grant. A grant from another life does not.
- A team-grant write that omits kinds keeps the stored kinds. An
  explicit kinds list replaces them. A change to `read` clears them.
- A seat's own team list omits a team grant that the seat's direct
  grant of that life hides, including access `none`.
- The owner of a namespace sets or removes a team grant through
  `TeamManagePolicy`. A seat the policy refuses gets that refusal.
  A missing seat or a missing namespace does not change it.
- `PATCH` of a team answers the stored name, trimmed and in NFC.
- ops: the namespace limits window shows each account once, with its
  effective grant and its source (direct or the teams). A team grant
  that a direct grant replaces is named and struck.

### Fixed

- Stream proxy: when every viewer of a namespace uses one identity (one
  user in many tabs, or an application), the upstream now moves to a newer
  ticket of that identity before the old one expires. Before, it ended,
  and every viewer reconnected about every 4.5 minutes. A ticket the
  member refuses still ends the viewers.
- Stream proxy: a browser origin must be allowed for the ticket's own
  tenant, as at a member. Before, any listed origin could present a ticket
  of any tenant. Set shared origins in `PROXY_CORS_ORIGINS` and each
  application's origins in the new `PROXY_CORS_ORIGINS_BY_TENANT`
  (`tenant=origin|origin;tenant=origin`). A wrong origin gets 403.
- Stream proxy: on SIGTERM each open stream gets an `expired` event, so
  its client reconnects from its last id. The proxy stops accepting,
  waits up to `PROXY_SHUTDOWN_GRACE` (default 10s; 0 means the default),
  and exits 0. Before, it waited 10s, cut the streams with no event, and
  exited 1.
- Stream proxy: a member that ends each tail at once no longer makes the
  proxy reopen it in a tight loop. A tail that ends within a second of
  opening makes the next reopen wait, from 0.1s doubling up to 5s.
- Stream proxy: a member that takes the connection and never answers is
  let go after `PROXY_UPSTREAM_HEADER_TIMEOUT` (default 30s). Before,
  the viewer waited until it gave up itself.
- Stream proxy: `PROXY_UPSTREAM_MAX=0` now turns the route off (404), as
  the chart says, so a client goes to a member. Before, the route was
  served and every viewer got 503.
- `GET /api/v1/cluster/namespaces/{ns}` answers 200 to a sponsor with
  `read`. It answered 404 before.
- A direct grant stores the pin's incarnation. A grant from an earlier
  life of that name gives nothing. A failed sweep after purge does not
  hand the old grantees the new pin.

### Upgrade and rollback

- Upgrade: the schema run backfills `statefs_grant.incarnation` from each
  grant's pin and then sets it `NOT NULL`. During the rolling update a
  v0.7.3 pod cannot write a grant (it does not set `incarnation`); reads
  are not affected. The window ends when the last old pod stops.
- Rollback to v0.7.3 needs two steps in the directory database before
  the v0.7.3 pods start, because v0.7.3 cannot write a grant on this
  schema and reads a direct `none` as `read`:

  ```sql
  DELETE FROM statefs_grant WHERE access = 'none';
  ALTER TABLE statefs_grant ALTER COLUMN incarnation DROP NOT NULL;
  ```

  Deleting a `none` row leaves the seat with no direct grant. v0.7.3 has
  no teams, so the seat then has no access there, as before. A later
  upgrade fills the empty `incarnation` values again.
- The access check `statefs_grant_access_values` is added `NOT VALID`.
  Validate it after the read-only count
  `SELECT access, count(*) FROM statefs_grant GROUP BY access`.

## v0.7.3 (2026-12-19)

### Changed

- Directory: the change log names who made each change. "grant set",
  "grant kinds set", "member added" and "namespace created" carry the
  caller (seat, or operator), the credential kind and id, the token id and
  the tenant. A grant removal and a password set are logged too. No
  password, hash or token is ever written.
- home: the overview shows the guide's next step and the newest
  namespaces only; the counts stay in the side menu. The allowed kinds of
  a channel are one table again, top to bottom, with one header row.

### Fixed

- Directory: an enrolled key keeps the capabilities it was enrolled with.
  Before, each release that changed the schema gave `own` to every
  enrolled key without it. Now only rows made before 2026-09-08 (when
  `own` was added) get it.
- Directory: a narrowed credential cannot set a password. A password signs
  in with the seat's full power, so a key with caps `read,own` could set
  its seat's password and then sign in with every capability. Setting a
  password now needs read, write and own, and manage too on an admin seat.
- A create of a namespace name that already exists now gives the
  namespace's record only to a caller that may read that record. Before,
  any member of the same tenant got the scope, display name and placement
  back, also with no grant on the namespace. Now that member gets 403,
  the same answer as a caller from another tenant. The owner, an admin, a
  grantee, the owner's `own` sponsor and the operator still get 200. A key
  with `write` but not `read` gets 200 with only the name and
  `existing: true`, not the record.
- A member with no access to a deleted namespace no longer learns from a
  create that the name is in the trash, or its purge date. It gets 403.
- The namespace record, its columns and its index detail now need the
  `read` capability, as a read ticket does. A key made with only
  `manage` or only `write` gets 403 there. Before, such a key could read
  the record of a namespace whose data it could not read. The operator
  is not changed.
- The trash list no longer shows a deleted namespace to the owner's
  `read` sponsor. The deleted namespace's record was already hidden from
  that sponsor; now the list and the record agree.
- Python client: a client that holds a cluster token no longer signs in
  with the default identity file, `~/.statefs/identity`. An operator script
  on a person's computer signed a sign-in with that person's key before.
  The environment variables still apply.


## v0.7.2 (2026-12-18)

### Move a namespace to another node group (RFC-0036)

- An operator can move a namespace from one node group to another, in the
  operator console: Namespaces, the row action "move to another group".
  The check shows the size, the space that the move needs and the free
  space in the target group. Then the move runs: check, copy, compare,
  switch. It can be cancelled, and each move is kept in the history.
- Writes to the namespace stop during the move. Reads work until the
  switch. The old copy stays in the old group and uses its disk; removing
  it is a later step.
- A ticket names the node group that owns the namespace, and a member
  refuses a ticket for another group. So a late write to the old group is
  refused, not lost.
- The member has three new routes for a transfer: prepare, import and
  release. The directory's transfer worker calls them.
- After a move, the Go and Python clients follow the namespace to its new
  group. The stream proxy tells a viewer that its ticket names the old
  group.

### Plugins in home

- home, the user console, has a **Plugins** section. A plugin is a
  separate service that connects another tool to an organization. The
  operator lists it in home's configuration, and the plugin describes its
  own screen. home loads no code from a plugin.
- A plugin that cannot be read shows as **Unavailable**, with the reason
  and **Retry**.
- A person in a chat tool can connect their chat user to their statefs
  account. On each linked channel, an admin chooses who may talk to
  agents, approve, and instruct, in one grid: people in rows,
  permissions in columns.
- For each linked channel, an admin chooses which types of posts go out
  to the chat tool.

### Consoles

- Giving access has three clear steps: a namespace, one or more accounts,
  then the access. Namespaces can be found by name, tag or id. The grant
  window shows the channel limits, and the asks beside the one decision.
- Operator console: a node group opens its namespaces as a paged,
  filtered list, not the whole list.
- Operator console: an index that a member is building shows as in
  progress, with the member's last build error, not as a fault.
- home: the blocks of the overview line up, one height for each row.

### Permissions

- A sponsor that also holds a write grant on a namespace can write to it.
  Before, the directory ignored that grant.

### Longer usernames

- A username can have up to 192 characters. Before, the limit was 63.
  The directory refused long names, for example the member of the Slack
  gateway in an organization with a long slug
  (`<slug>.slack-gateway-<slug>`, up to 141 characters).
- 192 holds an organization slug (63), a dot and the 128 characters that
  home lets a plugin choose for its member.
- A tenant slug stays at 63 characters. The names that the directory makes
  for a new seat or an account keep their 63-character form.

### Allowed kinds (RFC-0035)

- An administrator can limit which kinds of rows a namespace accepts:
  `PUT /api/v1/cluster/namespaces/{ns}/allowed-kinds` with the lists
  `everyone` and `by_grant`. `DELETE` on the same path removes the rules.
- A grant can give `by_grant` kinds to one account: `POST
  /api/v1/tenant/grants` takes an optional field `kinds`. Only a tenant
  administrator or the operator can set it. The owner of a namespace
  cannot.
- The member refuses an append with a kind that is not allowed: 403
  `kind_not_allowed`. It then stores no row of that append.
- The answer of `GET /auth/ticket` has `kinds` when the namespace has
  rules. The namespace record, the search and the list of grants show the
  rules and the kinds.
- Home: an administrator sets the limits of a channel when they create it
  or later, in the section "Allowed kinds" of its properties. The grant
  dialog gives more types of posts to one account. Other members read the
  limits.
- Operator console: a mark shows each namespace that has limits. The
  operator can read, set and remove them.
- A namespace with no rules works as before.
- Upgrade the members before you set rules. An earlier member does not
  check them.

### Fixed

- Engine: a forced seal right after a rotation dropped the empty active
  segment but kept its WAL file, so the next append failed with "file
  exists".
- Query: JSON strings in the tail of a namespace are read as strings, not
  guessed as UUID, DATE or TIMESTAMP. A query of such a namespace failed
  before.

- The read-only cluster token (`CLUSTER_READ_TOKEN`) no longer opens the
  routes that change a namespace. This concerns only a deployment that sets
  a read token that is not the same as the register token. The chart uses
  the register token for both when `readToken` is not set.

- Local install: the S3 stand-in (`devS3`) no longer stays "not ready"
  for ever. With SeaweedFS 3.97, a `weed shell` that connects after the
  filer but before the volume server waits for ever, and the loop that
  makes the bucket waited with it. Each shell call now has a time limit,
  and the loop tries again. `deploy/ci/devs3-start-order.sh` starts the
  parts in that order. **This change replaces the stand-in's pod, which
  empties it:** run `make down`, then `make install`, and export first
  what you want to keep.

## v0.7.1 — first public release (2026-12-07)

This is the first public release of statefs. The version starts at 0.7.1
because earlier, unpublished builds used lower numbers on the same Go
module path. Versions are 0.x, so APIs can change between minor versions.

### The engine

- Append records to a namespace. Each namespace has its own write-ahead
  log.
- Choose durability per call or per namespace. With `sync`, the primary
  fsyncs and a replica confirms before the call returns. The default
  fsyncs at most every 100 ms, and replicas copy the log after.
- Records seal into immutable Parquet blocks and compact in the
  background. The blocks can tier to any S3-compatible store (opt-in).
- Query a namespace with SQL through DuckDB. The query includes rows that
  are not sealed yet.
- Search with point, range and vector indexes. The log feeds them.
- Follow new rows live over server-sent events (off in the Helm chart
  until you turn it on).
- Embed the engine as a Go library (`pkg/engine`), or run it as a cluster.

### Index management on existing namespaces

- Add an index to a namespace that already holds rows. Every member
  builds it over those rows. A large backlog builds in the background, in
  throttled steps, and appends go on during the build. The index reports
  `building` with its progress, and refuses reads until it is ready.
- Rebuild an index: `POST /api/v1/cluster/namespaces/{ns}/indexes/{name}/rebuild`.
  Every member deletes what it built and builds it again from the first
  row.
- Add or drop one index: `POST .../indexes`, `DELETE .../indexes/{name}`.
  The owner or a tenant admin may do this, like `PATCH .../indexes`.
- The tenant can read the index detail (`GET .../indexes`) and the
  namespace's columns (`GET .../columns`).
- CLI: `statefs index list|add|drop|rebuild -n <ns>`, with `--wait` to
  follow a build.
- Home portal: the namespace inspector has an Indexes section.
- A build that a restart stops goes on when the member starts again.
- Member settings: `INDEX_SYNC_BUILD_ROWS`, `INDEX_BUILD_CONCURRENCY`,
  `INDEX_BUILD_ROWS_PER_SECOND` (chart: `limits.indexSyncBuildRows`,
  `limits.indexBuildConcurrency`, `limits.indexBuildRowsPerSecond`).

### The cluster

- The directory (`cluster/`) holds tenants, namespaces, groups and
  routes. It stores its state in Postgres.
- A group is one primary and its replicas (`node/`). The primary ships
  its log to the replicas over gRPC (`replication/`).
- The directory promotes a new primary when one fails. Term fencing stops
  a stale primary from writing.
- The query service (`query/`) runs SQL over a namespace.
- The stream proxy (`proxy/`) fans one live tail out to many viewers.
- Identity: tenants, memberships and capabilities. Sign in with API keys,
  passwords, keypairs or your own OIDC provider. Tokens are short-lived.
  Members verify signed per-request tickets offline.
- Two consoles: the operator console (`ui/`) and the tenant console
  (`user-ui/`).

### The command-line tools

- `statefs` is for developers and tenant users. `statefs local` runs the
  engine on a local data directory with no server.
- `statefs-admin` is for operators of an installation.
- `statefs login` signs in six ways, including a native sign-in at your
  identity provider (authorization code with PKCE, or the device flow).
- Release builds are for Linux and macOS (amd64, arm64) and Windows
  (amd64, arm64), with a `SHA256SUMS` file.

### Trash and restore

- `statefs delete -n <ns>` deletes a namespace from a tenant seat. The
  namespace moves to the trash. The command asks you to type the
  namespace again; `--yes` skips the question. Before, only
  `statefs-admin` could delete a namespace.
- `statefs trash` and `statefs restore -n <ns>` list the trash and take a
  namespace out of it. `statefs-admin namespaces trash` and
  `namespaces restore` do the same in any tenant.
- `delete` now prints the purge date and the restore command. On a
  directory with no trash store, it says that the data is gone.
- Go client: `DeleteNamespaceResult`, `Trash` and `RestoreNamespace`.
  `DeleteNamespace` keeps its signature. A delete now drops the cached
  route and tickets of the namespace.
- Python client: `trash()` and `restore_namespace()`.

### Clients

- The Go client (`client/`).
- The Python client, `statefs-client` (`clients/python/`). It has its own
  version and its own `py-v*` release tags.

### Container images

- CI builds the five images for `linux/amd64` and pushes them to
  `ghcr.io/quantumwake/statefs-{directory,member,query,console,user-console}`.
  Tags: the 7-character commit, `main`, and each `v*` tag.
- The `statefs-clusters` setup uses `ghcr.io/quantumwake` as its default
  registry.

### Deploy

- A Helm umbrella chart (`deploy/charts/statefs`) installs the directory,
  the groups and the consoles.
- Terraform for DigitalOcean and AWS (`deploy/terraform`) creates the
  cluster, the database, the bucket and the DNS, then installs the chart.
- A local demo on kind: `make install` brings up the whole stack and
  checks it. It includes a development S3 store and a development
  identity provider. See [INSTALL.md](INSTALL.md).

### Licence

- The engine, cluster, node, query service, consoles and CLIs are
  AGPL-3.0-only.
- The Go client, the packages it imports, and the Python client are
  Apache-2.0.
- [LICENSING.md](LICENSING.md) has the full split.
