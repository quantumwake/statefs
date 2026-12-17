# RFC-0037 — Query statistics for each namespace, and advice about indexes

- **Decision:** Draft 2026-12-16. Nothing is built.
- **Series:** cluster
- **Related:** [RFC-0009](RFC-0009-query-engine-v2.md) (the query service), [RFC-0018](RFC-0018-index-read-surface-and-query-path.md) (indexes and the query filter), [RFC-0020](RFC-0020-member-resource-telemetry-and-console-stats.md) (statistics of the members)
- **Verified against `main` at `33f607b`.**

## Summary

**Problem.** Nobody can see which queries a namespace gets, how long they take, or whether an index would help. The query service writes a log line for each query. The members count reads for the whole process, not for each namespace. Conversation namespaces have no indexes, and there are no numbers that say if this is a problem.

**Proposal.**

1. Collect a small daily summary for each namespace: how many queries, how long, how many rows in, how many rows out, and which columns they filter on. No values and no SQL text.
2. Show it on the page of the namespace, and in the operator console.
3. From these numbers, advise an index where it would help. A person adds it. Nothing adds an index automatically.
4. **Conversation namespaces get no index by default.** §3 has the measurements. Come back to this with the numbers from step 1.

## 1. The idea in one picture (C0)

```mermaid
flowchart LR
  Q["People and programs<br/>query a namespace"] --> S["We count:<br/>how often, how long,<br/>rows read, rows returned"]
  S --> P["The page of the namespace<br/>shows it"]
  S --> A["Advice:<br/>an index on this column<br/>would help"]
  A --> H["A person adds the index"]
  H --> Q
```

## 2. Example

The namespace `orders` has 3 million rows. A report asks for the rows of one customer, 400 times a day.

| Columns in the filter | Queries | Typical time | Slow queries (95%) | Rows in | Rows out |
|---|---|---|---|---|---|
| `customer_id` (equal) | 400 | 900 ms | 2.1 s | 3,000,000 | 35 |
| none | 6 | 1.2 s | 1.9 s | 3,000,000 | 12 |

The page says: "Most queries look for one `customer_id` and use 35 of 3,000,000 rows. An index on `customer_id` would help." The owner clicks **Add the index**. The next day, the same table shows the new times.

The numbers in this example are invented.

## 3. Do conversation namespaces need indexes?

A conversation row has single-value fields that an index can use: `participant` (the handle), `_by` (the account, stamped by the member), `kind`, `thread`, `session_id`. `tags` is a list, and an index does not read lists.

**With SQL: not now.** A test read all posts of one participant (one of 200) from a Parquet file, with no index. About 1 KB for each row, DuckDB 1.3 through `go-duckdb` 2.3.3, file on a local disk and already in memory, Apple M3 Max, middle value of 7 runs:

| Rows | File | Time without an index |
|---|---|---|
| 1,000 | 1 MB | 0.5 ms |
| 100,000 | 92 MB | 24 ms |
| 1,000,000 | 922 MB | 66 ms |

The real conversation that is measured below has about 1,030 posts, so it is in the first row. The first query on a pod is slower, because the query service first copies the files of the namespace from the member. With a `filter`, it copies only the blocks that have a match. So an index helps the first query of a large namespace most.

**Outside SQL: an index would help, but no program uses one.** A program that reads a conversation over HTTP reads it by position. A read of about 1,030 posts (1 MB) with the `parley` program over the internet took 2.1 s, and the last 10 posts took 0.85 s. A search for one participant must read all of them today. With an index on `participant`, the member answers the positions, and the program reads only those rows. `parley` has no such search command.

**What an index costs** (measured in RFC-0018 §12.2):

| | Without an index | With one or more |
|---|---|---|
| Memory of the open namespace | 6 KB | 275 KB |
| Open files | 1 | 9 |

An index also closes after 10 idle minutes. The next append then takes about 45 ms, and not 5 ms, because the index opens again.

The first index of a namespace has this cost. More indexes add little. An organization can have thousands of conversations, most of them idle, and each one would pay it.

**Decision.** No index by default. A person who needs one adds it on the page of the namespace, as today. Two events change this decision:

- the statistics show conversation queries that are slow, or
- a program gets a search by participant. Then that program declares the index when the conversation is large, not when it is created.

## 4. What exists (found in the code)

- The query service logs `query start`, `query view` (number of blocks) and `query answered` (rows, time) for each query (`query/pkg/query/querylog.go`). The start line has the first 120 characters of the SQL, with its values.
- It parses each statement with DuckDB's own parser before it runs it (`statement.go`, `json_serialize_sql`). The parse names the columns of each condition.
- An answer has `scanned`, but this is the size of the namespace, not the number of rows that were read.
- The members count requests and rows of reads for the whole process (`node/readmeter.go`), and the directory keeps a short history in memory.
- Indexes are used in SQL only when the request names one in `filter`. The query service does not choose one.
- Statistics are never written into the cluster that the directory manages (`cluster/pkg/telemetry`). This RFC keeps this rule.

## 5. Design

### 5.1 Who talks to whom (C1, C2)

```mermaid
flowchart LR
  U([owner, administrator]) --> H["home: page of the namespace"]
  O([operator]) --> C["operator console"]
  H --> D["directory"]
  C --> D
  D --> DB[("directory database<br/>one row for each day")]
  QS["query service<br/>counts in memory"] -- "each minute, the directory asks" --> D
  M["members<br/>count in memory"] -- "with the heartbeat" --> D
```

The query service signs nothing. It holds one credential, the limited service token of the installation (`CLUSTER_TOKEN`), and needs no new one. The directory asks it for the counts, on a port that is not public, and presents the same token: the answer has the names of namespaces and columns of all organizations, so a caller must prove who it is.

### 5.2 The parts (C3)

| Part | Change |
|---|---|
| Query service | makes a *shape* from the parsed statement, and adds each finished query to a counter in memory |
| Query service, internal port | `GET /internal/query-stats`: the counts since this process started, and an ID of the process. An answer changes nothing, so a lost answer or a second caller loses no counts |
| Members | count reads for each namespace: by position, by index, live. The heartbeat carries the 100 busiest |
| Directory | asks each query process, not the address in front of them. One directory does this at a time, under a lease. It adds the difference to the last answer of that process for each day, deletes after 90 days |
| Directory, `GET /api/v1/cluster/namespaces/{ns}/query-stats` | answers the table and the advice |
| Home | section "Queries" on the page of a namespace |
| Operator console | the slowest and the busiest namespaces, numbers only |

### 5.3 What is stored (C4)

```mermaid
classDiagram
  class QueryStats {
    namespace
    day
    source : sql, position, index, live
    shape : 16 characters
    filters : participant =, seq >
    count, failed, refused
    rows_in, rows_out, bytes_out
    blocks_read, first_copies
    time_total, time_histogram
    used_index
  }
```

- **Shape.** A hash of the parsed statement with each value removed. `participant = 'a'` and `participant = 'b'` have the same shape.
- **Filters.** The columns in the conditions, each with its comparison. A column that the namespace does not have is not stored.
- **`rows_in`.** The sum of the rows in the files that the query opened. DuckDB has its own counter, but it is wrong for this purpose: for a file of 200,000 rows it said 400,000, and for 1,000,000 rows it said 9,000,000.
- **`first_copies`.** Blocks that the pod had to copy first. They explain a slow first query.
- **Limit.** At most 20 shapes for each namespace and day. The rest goes into one row, `other`.
- **Memory of a query process.** The counts of a namespace that had no query for one day go away, after at least two collections have read them. The answer names the day on which each count began, so the directory sees that a count began again and does not subtract.

### 5.4 The advice

Advice for a column shows when all of this is true in the last 7 days:

| Condition | Start value |
|---|---|
| Queries with `column = value` | 20 or more |
| Rows of the namespace | 100,000 or more |
| Rows out of rows in | 5% or less |
| Slow queries (95%) | 500 ms or more |
| The column has single values, and no index yet | yes |

The advice also says what it costs, and that a query uses the index only when the request names it. Advice to remove an index shows when no query used it for 30 days.

These values are guesses. Change them after one month of statistics.

## 6. Rules

- **No content.** No value, no SQL text and no row content is stored. A test sends queries with a known secret value in each position, and looks for it in the database and in the answers.
- **Who sees it.** The owner of the namespace and the administrators of the organization. An operator sees counts and times without column names.
- **Never in the way.** A failed or slow collection never delays or fails a query. A lost minute is lost.
- **Deleted with the namespace.**

## 7. Limitations

- The counts are not exact. A pod that stops loses up to one minute.
- A query that kills the pod is not counted. The log still has its start line.
- The first version gives no advice about sorting, joins, or vector indexes.
- An index helps SQL only when the request has a `filter`. A query service that chooses the index by itself is a later step, and the filter columns of this RFC are its first part.

## 8. Options that were not chosen

| Option | Why not |
|---|---|
| Indexes on each conversation from the start | costs memory, open files and a slow first post after each idle time, for a gain that the measurements do not show |
| Keep each query as a row | needs cleaning, and has private content |
| Write the statistics into a statefs namespace | the directory would depend on the cluster that it manages |
| Only use the logs | an owner cannot see them, and they have values |
| Add indexes automatically | the owner pays the cost and did not decide it |

## 9. Build order

1. Query service: shape, filters, counter, internal port.
2. Directory: collect, store, answer. Home: section "Queries".
3. Members: counts for each namespace.
4. Advice in home. Operator console.
5. After one month: look at the conversation namespaces again (§3), and at the start values (§5.4).

## 10. Tests

- Shapes: the same statement with other values, other spaces and other letter case of keywords gives one shape. Another column gives another shape.
- The secret value test (§6), also for errors and for `other`.
- The limit of 20 shapes, and a pod restart between two collections: no count is added two times.
- A member of the organization without rights gets 403. Another organization gets 404.
- The time for one query with and without the counter: less than 1 ms difference.

## 11. Open questions

1. How does the directory find each query process, when there is more than one? Recommendation: a headless service in Kubernetes. With one process, as today, its address is enough.
2. The start line in the log has the first 120 characters of the SQL. When the shape exists, the log can have the shape instead. Recommendation: yes.
3. Do owners need more than 90 days? Recommendation: no.
