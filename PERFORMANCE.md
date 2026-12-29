# Panel and collector benchmarks

## What was measured

The same benchmark source ran against commit `f496ac2` and the optimized
handlers on Windows amd64 with Go 1.27.4 and an Intel Core i5-13600KF.
Each run created its own temporary SQLite databases. The original primary
database was 2,089.1 MiB. The updated primary database was 2,265.2 MiB.
Both scanner databases were 110.2 MiB.

The fixture has 400,000 events with synthetic JSON, 400,000 observed ref
changes across 10,000 repositories, 8,000 discovered repositories, 32 explicit
targets, 800,000 indexed commits, 1.6 million identity records and 800,000
scanner commit markers. The time series uses one entry every 48 seconds.
The overview's first six targets are configured repositories. The separate
archive-only case skips them.

The table reports the final run's mean milliseconds over five iterations per
case, including the first after the preceding case. The overview runs its
three requests sequentially. The other rows measure individual HTTP handlers
through Go's HTTP test recorder with routing, guards, SQL and JSON encoding.
The worker and statistics response caches were cleared before each iteration.
SQLite and OS page caches were left enabled.

| Workload | Original ms | Updated ms | Speedup |
| --- | ---: | ---: | ---: |
| Overview, three requests | 926.045 | 0.443 | 2091× |
| Totals and heartbeat | 75.282 | 0.196 | 383× |
| Targets, first six | 854.158 | 0.161 | 5317× |
| Archive-only targets | 853.045 | 0.185 | 4616× |
| Events, including payloads | 0.302 | 0.160 | 1.9× |
| Event summaries¹ | 0.117 | 0.087 | 1.3× |
| Push events | 390.779 | 0.317 | 1232× |
| Filter options | 47.002 | 0.326 | 144× |
| Recent ref changes | 2447.018 | 0.183 | 13405× |
| Newest ref history | 3343.476 | 0.118 | 28426× |
| Oldest ref history | 3410.985 | 0.115 | 29780× |
| Rewrites | 54.276 | 0.148 | 368× |
| Commit users | 1041.966 | 14.191 | 73.4× |
| Workers | 5023.599 | 4.309 | 1166× |
| Statistics, 24 hours | 13689.854 | 43.002 | 318× |
| Statistics, 30 days | 15050.745 | 1335.863 | 11.3× |
| Scan status and empty findings² | 111.194 | 0.435 | 255× |

An earlier five-iteration run on the same workload averaged 0.573 ms for
Overview and 1,036 ms for the 30-day report. Sub-millisecond timings in
particular vary between runs. Ratios use the unrounded measurements.

¹ The original handler ignored `summary=1` and returned full JSON. The new
browser requests summaries and loads a full event by scope and event ID on
demand. Existing callers and exports still get full payloads by default.

² This case measures scanner progress on a large set of markers with no
findings. It does not measure grouping large numbers of findings.

A separate test opened a SQLite backup of the original fixture with database
and history roots separated. Building indexes took 12.1 seconds and the main
file grew by 160.5 MiB. All 400,000 event records, 400,000 timeline entries
and 800,000 indexed commits were accounted for. A subsequent reopen including
the historical tip check took 15 ms. Fresh inserts and bulk index creation can
produce different page layouts and sizes.

The local Git benchmark measured cold identity indexing of a 256-commit bare
repository into a fresh database. Over three runs it averaged 9.54 seconds
before and 0.299 seconds after (32×). Mirror generation, schema setup and
result checks are excluded.

## Why these requests get faster

- Each ref's best timestamp and source are indexed when the evidence arrives.
  Time pages walk an ordered index and fetch the corresponding ref records.
  Only equal-time ties need sorting. Repository filters can seek by owner and
  name instead. The tests inspect SQLite query plans to catch full re-sorts.
- The collector updates exact counts and distinct filter, repository and
  identity keys in the same transaction as the underlying records. Summary
  reads no longer revisit every archived event or commit.
- Separate WAL connections isolate streaming exports, searches and reporting
  from the main navigation queries. Identical concurrent reports share work.
- Git metadata reads and SQLite writes use bounded batches. Missing or
  oversized objects still leave the job retryable.

These are server measurements on synthetic data. They exclude browser
rendering, transport, Docker bind-mount overhead and competing collector
writes. Indexes cost storage and additional work per insert. Substring
searches, very deep offsets, large timestamp ties, high-volume identities,
exports and long reporting windows still scale with the data examined.
Performance varies by archive and machine. These figures cannot establish
a universal speedup or an optimum.

## Reproduce

Run from the repository root with several GiB free in the temporary directory.
The benchmarks use temporary data, local Git and the existing module lock.
They require no GitHub token. For the original measurements, copy only the
two benchmark test files into a clean copy of `f496ac2` and run the same commands.

```sh
go test -mod=readonly -run '^$' -bench BenchmarkLargePanel -benchtime 5x -benchmem -timeout 30m -v ./internal/panel
go test -mod=readonly -run '^$' -bench BenchmarkCommitBackfill -benchtime 3x ./internal/commitindex
```

For noisy timing comparisons, increase the iteration counts. Keep the Go
toolchain, platform, input distributions and storage devices fixed.
