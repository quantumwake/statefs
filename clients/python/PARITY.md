# Parity with the Go client

Each exported method of the Go client (`client/*.go`) has one row here.
[`tests/test_parity.py`](tests/test_parity.py) fails when a Go method has
no row, or when a row names a Python attribute that `Client` does not have.
When you add a Go method, add the Python method and its row.

Status: **existed** (before this table), **added**, or **Go-only**.
Test names are in [`tests/`](tests).

67 Go methods: 25 existed, 41 added, 1 Go-only.

| Go method | Python | Status | Test |
|---|---|---|---|
| `EnsureAccount` | `ensure_account` | added | `test_go_parity_calls.py::test_account_call[ensure_account]` |
| `ReadAccount` | `read_account` | added | `test_go_parity_calls.py::test_account_call[read_account]` |
| `CreateOrg` | `create_org` | added | `test_go_parity_calls.py::test_account_call[create_org]` |
| `RedeemInvitation` | `redeem_invitation` | added | `test_go_parity_calls.py::test_account_call[redeem_invitation]` |
| `InvitePerson` | `invite_person` | added | `test_go_parity_calls.py::test_invite_person` |
| `Route` | `route` | existed | `test_go_parity_calls.py::test_directory_call[route]` |
| `Scan` | `scan` | existed | `test_client.py::test_scan_streams_exact_ints` |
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
| `Head` | `head` | existed | `test_client.py::test_head_asks_for_zero_rows` |
| `ActingToken` | `token` | existed | `test_go_parity_calls.py::test_token_is_the_acting_token` |
| `GrantNamespace` | `grant_namespace` | added | `test_go_parity_calls.py::test_directory_call[grant_namespace]` |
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
| `DeleteNamespaceResult` | `delete_namespace_result` | added | `test_go_parity_calls.py::test_delete_namespace_result` |
| `Trash` | `trash` | existed | `test_client.py::test_trash_lists_deleted_namespaces` |
| `RestoreNamespace` | `restore_namespace` | existed | `test_client.py::test_restore_namespace` |

## Where the two differ

- Python takes keyword arguments and answers the directory's JSON as dicts.
- `head`, `scan`, `indexes`, `lookup`, `range`, `search` and `rows` find the
  member themselves. Go's `Head` and `Scan` take a member URL.
- Go's `Appender` places a new namespace when the client holds a cluster
  token. In Python, call `resolve` before the first `append`.
- `events` is an iterator. `stream.position` is the number Go's `Events`
  returns. As in Go, you open the next stream yourself.

## Go features outside the method list

The guard does not check these. Python does not have them yet.

- Replica reads (`ReadMode`, `Target.ReadURLFor`). Python reads the leader.
- The cache of routes and tickets on disk (`Cache`, `NewDiskCache`).
- In-cluster member URLs (`InCluster`) and in-process `IDTokenSource`.
- Sign-in helpers: `ParseInvitation`, `ChooseTenants`, `PickOrg`,
  `PickProvider`, `Account.Orgs`, `Printable`.
