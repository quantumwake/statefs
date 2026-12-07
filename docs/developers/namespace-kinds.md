# Namespace kinds

Every namespace is the same thing to statefs: an ordered, append-only log of rows. What one is *for* is written in its scope, free-form labels the directory stores and searches by containment. The home console writes three shapes; tools and SDKs that follow them show up correctly in each other's lists.

| Kind | Scope | Notes |
|---|---|---|
| Conversation channel | `{"kind": "conversation", "mode": "shared", "name": "<name>", "description"?, "tags"?}` | parley's shared conversation, exactly as parley writes it. The display name is the channel name, so `parley list` and `parley join <name>` find it. |
| Activity log | `{"kind": "log", "records": "agent" \| "app" \| "traces", "source"?, "tags"?}` | an agent's steps, reasoning and tool calls, or an app's logs and traces. parley's per-session agent logs (`{"kind": "conversation", "mode": "agent", …}`) count as activity logs too. |
| Data | `{"kind": "data", "description"?, "tags"?}` | anything else. A namespace with no `kind` is data. |

Keys marked `?` are written only when they have a value; `tags` is a list of strings. A data namespace converted into a channel keeps its labels and gains the channel's, plus `converted_from`, `converted_at` (RFC 3339) and `converted_rows` (its row count then). The console's builders and their tests are in [`user-ui/src/lib/kinds.js`](../../user-ui/src/lib/kinds.js).
