# Parity with the Go client

The Python client offers what the Go client (`client/*.go`) offers. Two
tables list it: one row per exported method of Go's `Client`, and one row
per other exported name of the package.
[`tests/test_parity.py`](tests/test_parity.py) fails when a Go name has no
row, or when a row names a Python name that does not exist. Go types that
only hold an answer or a call's options are listed in that test instead:
Python answers JSON as dicts and takes keyword arguments.

When you add to the Go client, add the Python counterpart and its row.

Status: **existed** (before this table), **added**, or **Go-only** (with
the reason). Test names are in [`tests/`](tests).

## Client methods

73 Go methods: 25 existed, 47 added, 1 Go-only.

| Go method | Python | Status | Test |
|---|---|---|---|
| `EnsureAccount` | `ensure_account` | added | `test_go_parity_calls.py::test_account_call[ensure_account]` |
| `ReadAccount` | `read_account` | added | `test_go_parity_calls.py::test_account_call[read_account]` |
| `CreateOrg` | `create_org` | added | `test_go_parity_calls.py::test_account_call[create_org]` |
| `RedeemInvitation` | `redeem_invitation` | added | `test_go_parity_calls.py::test_account_call[redeem_invitation]` |
| `InvitePerson` | `invite_person` | added | `test_go_parity_calls.py::test_invite_person` |
| `Route` | `route` | existed | `test_go_parity_features.py::test_target_from_the_route_answer` |
| `Scan` | `scan` | existed | `test_go_parity_features.py::test_scan_reads_from_a_replica` |
| `Resolve` | `resolve` | added | `test_go_parity_calls.py::test_directory_call[resolve]` |
| `Appender` | — | Go-only: Go streaming write type; Python has `append`, which follows leadership per call | — |
| `SetDurability` | `set_durability` | existed | `test_go_parity_calls.py::test_directory_call[set_durability]` |
| `Groups` | `groups` | added | `test_go_parity_calls.py::test_directory_call[groups]` |
| `GroupInstances` | `group_instances` | added | `test_go_parity_calls.py::test_directory_call[group_instances]` |
| `GroupNamespaces` | `group_namespaces` | added | `test_go_parity_calls.py::test_directory_call[group_namespaces]` |
| `Enroll` | `enroll` | added | `test_go_parity_calls.py::test_enroll` |
| `MintInvitation` | `mint_invitation` | added | `test_go_parity_calls.py::test_directory_call[mint_invitation]` |
| `Invitations` | `invitations` | added | `test_go_parity_calls.py::test_directory_call[invitations]` |
| `RevokeInvitation` | `revoke_invitation` | added | `test_go_parity_calls.py::test_directory_call[revoke_invitation]` |
| `Redeem` | `redeem` | existed | `test_enrollment.py::test_an_enrollment_carries_only_the_enrollment` |
| `CreateNamespace` | `create_namespace` | existed | `test_client.py::test_create_namespace` |
| `CreateNamespaceDurable` | `create_namespace` | existed | `test_client.py::test_create_namespace` |
| `NamespaceMetaOf` | `namespace` | existed | `test_enrollment.py::test_an_enrollment_connects_as_the_session_does` |
| `FindNamespaces` | `find` | existed | `test_client.py::test_login_sets_bearer_and_scoped_find` |
| `EnrichScope` | `enrich_scope` | added | `test_go_parity_calls.py::test_directory_call[enrich_scope]` |
| `DeleteNamespace` | `delete_namespace` | existed | `test_client.py::test_delete_drops_cached_leader` |
| `Cordon` | `cordon` | existed | `test_go_parity_calls.py::test_directory_call[cordon]` |
| `Whoami` | `whoami` | added | `test_go_parity_calls.py::test_whoami_presents_only_the_credential` |
| `RegisterPublicKey` | `register_public_key` | added | `test_go_parity_calls.py::test_directory_call[register_public_key]` |
| `Events` | `events` | added | `test_go_parity_calls.py::test_events_delivers_rows_and_the_resume_position` |
| `Indexes` | `indexes` | existed | `test_client.py::test_indexes_fetches_state` |
| `Lookup` | `lookup` | existed | `test_client.py::test_lookup_walks_all_pages` |
| `Range` | `range` | existed | `test_client.py::test_range_sends_number_kind_and_walks` |
| `Search` | `search` | existed | `test_client.py::test_search_sends_body_and_read_verb` |
| `Rows` | `rows` | existed | `test_client.py::test_rows_builds_comma_positions_and_preserves_big_ints` |
| `SetIndexes` | `set_indexes` | existed | `test_client.py::test_set_indexes_patches_the_directory` |
| `IndexDetail` | `index_detail` | added | `test_go_parity_calls.py::test_directory_call[index_detail]` |
| `AddIndex` | `add_index` | added | `test_go_parity_calls.py::test_directory_call[add_index]` |
| `DropIndex` | `drop_index` | added | `test_go_parity_calls.py::test_directory_call[drop_index]` |
| `RebuildIndex` | `rebuild_index` | added | `test_go_parity_calls.py::test_directory_call[rebuild_index]` |
| `NamespaceColumns` | `namespace_columns` | added | `test_go_parity_calls.py::test_directory_call[namespace_columns]` |
| `CreateNamespaceWith` | `create_namespace_with` | added | `test_go_parity_calls.py::test_directory_call[create_namespace_with]` |
| `FindNamespacesByName` | `find_by_name` | existed | `test_go_parity_calls.py::test_directory_call[find_by_name]` |
| `FindNamespacesByOwner` | `find_by_owner` | added | `test_go_parity_calls.py::test_directory_call[find_by_owner]` |
| `Head` | `head` | existed | `test_go_parity_features.py::test_a_replica_behind_at_least_is_not_read` |
| `ActingToken` | `token` | existed | `test_go_parity_calls.py::test_token_is_the_acting_token` |
| `GrantNamespace` | `grant_namespace` | added | `test_go_parity_calls.py::test_directory_call[grant_namespace]` |
| `GrantNamespaceWith` | `grant_namespace` | added | `test_go_parity_calls.py::test_directory_call[grant_namespace_with]` |
| `WriteKinds` | `write_kinds` | added | `test_allowed_kinds.py::test_write_kinds` |
| `AllowedKinds` | `allowed_kinds` | added | `test_go_parity_calls.py::test_directory_call[allowed_kinds]` |
| `SetAllowedKinds` | `set_allowed_kinds` | added | `test_go_parity_calls.py::test_directory_call[set_allowed_kinds]` |
| `ClearAllowedKinds` | `clear_allowed_kinds` | added | `test_go_parity_calls.py::test_directory_call[clear_allowed_kinds]` |
| `RevokeNamespace` | `revoke_namespace` | added | `test_go_parity_calls.py::test_directory_call[revoke_namespace]` |
| `ListGrants` | `list_grants` | added | `test_go_parity_calls.py::test_directory_call[list_grants]` |
| `ListGrantsWhere` | `list_grants_where` | added | `test_go_parity_calls.py::test_directory_call[list_grants_where]` |
| `ListTeams` | `list_teams` | added | `test_go_parity_calls.py::test_directory_call[list_teams]` |
| `CreateTeam` | `create_team` | added | `test_go_parity_calls.py::test_directory_call[create_team]` |
| `RenameTeam` | `rename_team` | added | `test_go_parity_calls.py::test_directory_call[rename_team]` |
| `DeleteTeam` | `delete_team` | added | `test_go_parity_calls.py::test_directory_call[delete_team]` |
| `AddTeamMember` | `add_team_member` | added | `test_go_parity_calls.py::test_directory_call[add_team_member]` |
| `RemoveTeamMember` | `remove_team_member` | added | `test_go_parity_calls.py::test_directory_call[remove_team_member]` |
| `SetTeamGrant` | `set_team_grant` | added | `test_go_parity_calls.py::test_directory_call[set_team_grant]` |
| `DeleteTeamGrant` | `delete_team_grant` | added | `test_go_parity_calls.py::test_directory_call[delete_team_grant]` |
| `Tenants` | `tenants` | added | `test_go_parity_calls.py::test_directory_call[tenants]` |
| `CreateTenant` | `create_tenant` | added | `test_go_parity_calls.py::test_directory_call[create_tenant]` |
| `DeleteTenant` | `delete_tenant` | added | `test_go_parity_calls.py::test_directory_call[delete_tenant]` |
| `Providers` | `providers` | added | `test_go_parity_calls.py::test_providers_sends_no_credential` |
| `QueryEndpoint` | `query_endpoint` | existed | `test_go_parity_calls.py::test_directory_call[query_endpoint]` |
| `Query` | `query` | existed | `test_client.py::test_server_side_query_resolves_then_hits_tenant_url` |
| `QueryRows` | `query_rows` | existed | `test_query_stream.py::test_query_rows_yields_each_row` |
| `Export` | `export` | existed | `test_query_stream.py::test_export_writes_the_file` |
| `DropToken` | `drop_token` | added | `test_go_parity_features.py::test_drop_token_signs_in_again` |
| `DeleteNamespaceResult` | `delete_namespace_result` | added | `test_go_parity_calls.py::test_delete_namespace_result` |
| `Trash` | `trash` | existed | `test_client.py::test_trash_lists_deleted_namespaces` |
| `RestoreNamespace` | `restore_namespace` | existed | `test_client.py::test_restore_namespace` |

## Package API

66 Go names: 11 existed, 35 added, 20 Go-only. Python names are
attributes of `statefs_client`.

| Go name | Python | Status | Test |
|---|---|---|---|
| `Client` | `Client` | existed | `test_client.py::test_create_namespace` |
| `New` | `Client` | existed | `test_client.py::test_create_namespace` |
| `NewIngressHTTPClient` | `Client` | existed | `test_query_stream.py::test_query_rows_yields_each_row` |
| `Credentials` | `Credentials` | existed | `test_go_parity_features.py::test_id_token_precedence` |
| `Credentials.Configured` | `Credentials.configured` | existed | `test_cluster_token_identity.py::test_cluster_token_skips_the_default_identity_file` |
| `CredentialsFromEnv` | `Credentials.from_env` | existed | `test_cluster_token_identity.py::test_cluster_token_still_takes_the_environment` |
| `IDTokenSource` | `Credentials.id_token_source` | added | `test_go_parity_features.py::test_id_token_source_is_asked_on_every_exchange` |
| `Target` | `Target` | added | `test_go_parity_features.py::test_target_from_the_route_answer` |
| `Replica` | `Replica` | added | `test_go_parity_features.py::test_target_from_the_route_answer` |
| `ReadMode` | `ReadMode` | added | `test_go_parity_features.py::test_primary_only_and_unknown_modes_read_the_leader` |
| `ReadPrimaryOnly` | `ReadMode.PRIMARY_ONLY` | added | `test_go_parity_features.py::test_primary_only_and_unknown_modes_read_the_leader` |
| `ReadReplicaFirst` | `ReadMode.REPLICA_FIRST` | added | `test_go_parity_features.py::test_replica_first_spreads_over_eligible_replicas` |
| `ReadAny` | `ReadMode.ANY` | added | `test_go_parity_features.py::test_any_includes_the_leader` |
| `Target.ReadURL` | `Target.read_url` | added | `test_go_parity_features.py::test_replica_first_falls_back_to_the_leader_then_the_group` |
| `Target.ReadURLFor` | `Target.read_url_for` | added | `test_go_parity_features.py::test_replica_first_spreads_over_eligible_replicas` |
| `Target.InClusterReadURL` | `Target.in_cluster_read_url` | added | `test_go_parity_features.py::test_in_cluster_urls_prefer_the_control_url` |
| `Target.InClusterReadURLFor` | `Target.in_cluster_read_url_for` | added | `test_go_parity_features.py::test_in_cluster_urls_prefer_the_control_url` |
| `Appender` | — | Go-only: a Go write session; Python's `append` follows leadership per call | — |
| `Appender.Append` | — | Go-only: Python's `append` | — |
| `AppenderOption` | — | Go-only: Python's `append` takes `sync=` | — |
| `WithSync` | — | Go-only: Python's `append(ns, rows, sync=True)` | — |
| `Cache` | — | Go-only: see "The route and ticket cache" below | — |
| `DiskCache` | — | Go-only: see "The route and ticket cache" below | — |
| `NewDiskCache` | — | Go-only: see "The route and ticket cache" below | — |
| `DiskCache.Get` | — | Go-only: see "The route and ticket cache" below | — |
| `DiskCache.Put` | — | Go-only: see "The route and ticket cache" below | — |
| `DiskCache.Drop` | — | Go-only: see "The route and ticket cache" below | — |
| `Pick` | `Pick` | added | `test_go_parity_features.py::test_pick_org` |
| `PickNone` | `Pick.NONE` | added | `test_go_parity_features.py::test_pick_org` |
| `PickOne` | `Pick.ONE` | added | `test_go_parity_features.py::test_pick_org` |
| `PickAsk` | `Pick.ASK` | added | `test_go_parity_features.py::test_pick_org` |
| `PickOrg` | `pick_org` | added | `test_go_parity_features.py::test_pick_org` |
| `Account.Orgs` | `account_orgs` | added | `test_go_parity_features.py::test_account_orgs` |
| `Slugs` | — | Go-only: in Python, `[o["slug"] for o in orgs]` | — |
| `ChooseTenants` | `choose_tenants` | added | `test_go_parity_features.py::test_choose_tenants_from_a_real_exchange` |
| `ParseInvitation` | `parse_invitation` | added | `test_go_parity_features.py::test_parse_invitation` |
| `PickProvider` | `pick_provider` | added | `test_go_parity_features.py::test_pick_provider` |
| `SameIssuer` | `same_issuer` | added | `test_go_parity_features.py::test_pick_provider` |
| `Provider.Scopes` | — | Go-only: in Python, `provider["scope"].split()` | — |
| `Printable` | `printable` | added | `test_go_parity_features.py::test_printable` |
| `DirectoryError` | `DirectoryError` | added | `test_go_parity_calls.py::test_account_call_refused` |
| `DirectoryCode` | — | Go-only: read `DirectoryError.code` | — |
| `DirectorySignup` | — | Go-only: read `DirectoryError.signup` | — |
| `ErrNoAccounts` | `NoAccountsError` | added | `test_go_parity_calls.py::test_a_directory_without_accounts` |
| `ErrNoProvidersRoute` | `NoProvidersRouteError` | added | `test_go_parity_calls.py::test_providers_refused` |
| `ErrNoProvider` | `NoProviderError` | added | `test_go_parity_features.py::test_pick_provider` |
| `ErrPassphraseRequired` | `PassphraseRequiredError` | added | `test_go_parity_calls.py::test_enroll_asks_for_a_passphrase` |
| `ErrEventsUnsupported` | `EventsUnsupportedError` | added | `test_go_parity_calls.py::test_events_refusals` |
| `ErrDurabilityNotConfirmed` | `DurabilityNotConfirmed` | existed | `test_client.py::test_sync_202_raises_with_result` |
| `ErrExportCut` | `ExportCutError` | added | `test_query_stream.py::test_export_cut_leaves_no_file` |
| `ErrPositionsUnsupported` | `PositionsUnsupportedError` | added | `test_query_stream.py::test_positions_on_an_old_service_raise` |
| `QueryError` | — | Go-only: Python raises the class of the status (`TooLargeError` for 413), with `status` and `body` | — |
| `IsConflict` | `ConflictError` | added | `test_go_parity_calls.py::test_conflict_and_cordon_are_told_apart` |
| `IsNotFound` | `NotFoundError` | existed | `test_go_parity_calls.py::test_directory_call_refused` |
| `IsUnauthenticated` | `UnauthenticatedError` | added | `test_go_parity_features.py::test_errors_by_status` |
| `IsRefused` | — | Go-only: in Python, `except (AuthError, CordonedError)` | — |
| `IsTooLarge` | `TooLargeError` | existed | `test_write_budget_and_row_cap.py::test_row_too_large_raises_too_large_error` |
| `IsOverBudget` | `OverBudgetError` | existed | `test_write_budget_and_row_cap.py::test_over_write_budget_maps_like_over_memory_budget` |
| `OverBudgetError` | `OverBudgetError` | existed | `test_write_budget_and_row_cap.py::test_over_memory_budget_still_maps` |
| `RetryAfter` | — | Go-only: read `OverBudgetError.retry_after` | — |
| `KindNotAllowedError` | `KindNotAllowedError` | added | `test_allowed_kinds.py::test_append_raises_the_kind_refusal` |
| `IsKindNotAllowed` | `KindNotAllowedError` | added | `test_allowed_kinds.py::test_another_refusal_is_not_a_kind_refusal` |
| `ErrKindListMissing` | — | Go-only: `set_allowed_kinds` raises `TypeError` for a list that is None | `test_allowed_kinds.py::test_set_allowed_kinds_needs_both_lists` |
| `IsNotServable` | `NotServableError` | added | `test_go_parity_features.py::test_errors_by_status` |
| `IndexStateReady` | — | Go-only: compare `indexes(ns)[name]["state"]` with `"ready"` | — |
| `IndexStateBuilding` | — | Go-only: compare `indexes(ns)[name]["state"]` with `"building"` | — |

## Python-only additions

Calls the Go client does not have. The parley Python package uses them.
[`tests/test_parity.py`](tests/test_parity.py) checks that each name
exists.

| Python | Route or use | Test |
|---|---|---|
| `Client.tenant_members` | `GET /api/v1/tenant/members` | `test_members_access_user_agent.py::test_tenant_members_answers_the_rows` |
| `Client.access_seat` | `GET /api/v1/tenant/access/seat`, every page | `test_members_access_user_agent.py::test_access_seat_walks_every_page` |
| `Client.user_agent` | `Client(user_agent=...)`: the `User-Agent` of every call | `test_members_access_user_agent.py::test_the_user_agent_rides_on_every_call` |
| `ClientTooOldError` | HTTP 426, `client_too_old` | `test_members_access_user_agent.py::test_client_too_old_raises_with_the_upgrade_steps` |

## Where the two differ

- Python takes keyword arguments and answers the directory's JSON as dicts.
- `head`, `scan`, `events`, `indexes`, `lookup`, `range`, `search` and
  `rows` find the member themselves. Go's `Head`, `Scan` and `Events` take
  a member URL. In Python, `head`, `scan`, `read_df` and `events` take
  `read_mode=` and `at_least=` (the arguments of Go's `ReadURLFor`), and
  `events` also takes `member_url=`. `target(ns)` answers the `Target`
  that Go's `Route` answers; `route(ns)` answers the directory's JSON.
- A replica read asks the directory for the route each time, because
  replica positions move every second. A leader read keeps the leader
  until a call says it moved, as before.
- Go's `Appender` places a new namespace when the client holds a cluster
  token. In Python, call `resolve` before the first `append`.
- `events` is an iterator. `stream.position` is the number Go's `Events`
  returns. As in Go, you open the next stream yourself.
- `Client(in_cluster=True)` (Go: `Client.InCluster`) uses each member's
  in-cluster control URL for every routed data call, appends included. In
  Go, `Scan`, `Head` and `Events` take the first address from the caller. A
  307 names the leader's external URL, so an in-cluster append asks the
  directory again instead in both clients, after the same backoff as a 503.
- `Client(id_token_source=...)` (Go: `Credentials.IDTokenSource`) is a
  callable with no arguments that answers a current token.
- Every error made from an HTTP answer carries `status` and `body`. Its
  message shows the server's words through `printable`, as Go's errors do.

## The route and ticket cache

Go-only. The Go CLI starts a new process for each command, so Go keeps
routes and tickets in a cache on disk (`Cache`, `NewDiskCache`) to spare
each command a round trip to the directory. A Python program is one
long-lived process, and the client already keeps both in memory for its
whole life. A ticket is also a MAC key: a disk copy is a credential on
disk, which a Python program has no need to hold.
