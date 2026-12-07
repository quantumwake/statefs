# demos

Runnable, end-to-end demonstrations of the statefs module family. Each demo is
a CONSUMER of the library modules (engine, coord, replication, stats — and
later node + cluster): it composes them the way an application would, which is
why demos live outside the individual modules — they demonstrate the system,
not one package.

- [`replication-demo`](replication-demo) — live WAL-ship visualization:
  primary + N replicas over real gRPC, per-component stats endpoints, game
  mode, backpressure valve, CSV export. Run via the root Makefile:
  `make demo-play`, `make demo-max`, `make demo-replication` (see `make help`).
- [`index-bench`](index-bench) — what indexes cost and what they answer:
  random rows appended plain, then indexed, then as a primary feeding a
  replica, with every query checked against what the generator knows to be
  true. Repeatable by seed; any discrepancy fails the run. `make bench-index`
  (2M rows → `bench-results/index_<stamp>.{csv,log}`), `make smoke-index`
  (200k rows, non-zero exit on any discrepancy).
