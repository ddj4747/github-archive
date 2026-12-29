# Panel and collector benchmarks

## What was measured

The same benchmark cases ran against commit `f496ac2` and the optimized
handlers on Windows amd64 with Go 1.27.4 and an Intel Core i5-13600KF.
Each run created its own temporary SQLite databases. The original primary
database was 2,089.1 MiB. The updated primary database was 2,207.8 MiB.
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
| Overview, three requests | 926.045 | 0.402 | 2306× |
| Totals and heartbeat | 75.282 | 0.181 | 417× |
| Targets, first six | 854.158 | 0.154 | 5530× |
| Archive-only targets | 853.045 | 0.161 | 5290× |
| Events, including payloads | 0.302 | 0.133 | 2.3× |
| Event summaries¹ | 0.117 | 0.063 | 1.9× |
| Push events | 390.779 | 0.163 | 2392× |
| Filter options | 47.002 | 0.377 | 125× |
| Recent ref changes | 2447.018 | 0.164 | 14904× |
| Newest ref history | 3343.476 | 0.214 | 15602× |
| Oldest ref history | 3410.985 | 0.151 | 22568× |
| Rewrites | 54.276 | 0.145 | 374× |
| Commit users | 1041.966 | 8.742 | 119× |
| Workers | 5023.599 | 3.444 | 1459× |
| Statistics, 24 hours | 13689.854 | 11.127 | 1230× |
| Statistics, 30 days | 15050.745 | 235.246 | 64.0× |
| Scan status and empty findings² | 111.194 | 0.460 | 242× |

The intermediate version at `c31c60c` took 1,031 ms for the 30-day report
on a separate run. The new covering event index, timestamp-to-author lookup
and three independent report readers cut that further. The 10,000-row
offset case averaged 0.697 ms on the final version. It was added after the
original run. Sub-millisecond timings in particular vary between runs.
Ratios use the unrounded measurements.

¹ The original handler ignored `summary=1` and returned full JSON. The new
browser requests summaries and loads a full event by scope and event ID on
demand. Existing callers and exports still get full payloads by default.

² This case measures scanner progress on a large set of markers with no
findings. It does not measure grouping large numbers of findings.

In a separate upgrade test, the original code created a 2,089.1 MiB archive.
First open with the new indexes took 25.2 seconds and grew the main file
by 160.5 MiB. SQLite can reuse pages released by superseded indexes. Fresh
inserts and upgrades can therefore produce different file sizes. A normal
reopen of the freshly seeded benchmark archive took 23 ms.

Both upgraded databases passed `PRAGMA quick_check`. The counters reported
400,000 events, 400,000 refs and 800,000 commits. There were 400,000 timeline
entries and 800,000 author links. Using the last observation as a fixed
report time, the 24-hour, 7-day and 30-day reports were byte-for-byte identical
before and after the upgrade, with UTC offsets of +330, −420 and 0 minutes
respectively.

The local Git benchmark measured cold identity indexing of a 256-commit bare
repository into a fresh database. Over three runs it averaged 9.54 seconds
before and 0.333 seconds after (29×). Mirror generation, schema setup and
result checks are excluded.

## How much work does a page require?

`TestNavigationPageWork` measures SQLite page-cache hits plus misses on
the actual navigation connection around each HTTP request. This counts
logical page fetches, including repeat visits. It does not measure disk I/O.
The test grows the same tables, uses distinct timestamps, requests 20 rows
with a one-row lookahead and checks that more data exists.

| Rows per table | Event summaries | Newest refs | Oldest refs | Recent refs | Rewrites |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 128 | 3 | 26 | 5 | 26 | 26 |
| 4,096 | 4 | 49 | 7 | 49 | 49 |
| 32,768 | 4 | 49 | 7 | 49 | 49 |

An unfiltered newest event page uses one ordered covering index. The test
checks the query plan for that property. For a fresh query with K requested
rows and N events, a B-tree descent followed by at most K + 1 entries
takes O(log N + K) index work for bounded-size entries. Returning K records
requires at least Ω(K) output work and sending B bytes requires Ω(B) bytes
of transfer. This bounds the dependence on page size. It does not prove a
minimum elapsed time or rule out better caching, layouts or compression.

Ref pages also look up rows by id and resolve ties in full identity order.
On 32,768 rows, skipping 10,000 newest refs took 20,096 page fetches before
the second pass and 54 after it. Deep pages now skip keys in the narrow
index before fetching full rows. They still advance through the offset.
When a page boundary splits a timestamp group, the original sort resolves
that group. With 1,000 newest refs sharing a timestamp, the first page used
2,011 fetches. The tests compare deep pages with the export ordering for
both directions, ties, date ranges, undated rows, filters and end-of-list
offsets. Results depend on page layout and the SQLite version.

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
  Three read transactions share one time cutoff but may see slightly different
  snapshots if a collector write commits between their first reads.
- Git metadata reads and SQLite writes use bounded batches. Missing or
  oversized objects still leave the job retryable.

These are server measurements on synthetic data. They exclude browser
rendering, transport, Docker bind-mount overhead and competing collector
writes. Indexes cost storage and additional work per insert. Substring
searches, very deep offsets, large timestamp ties, high-volume identities,
exports and long reporting windows still scale with the data examined.
Performance varies by archive and machine. These figures cannot establish
a universal speedup or an optimum.

## Search and statistics indexes

The tables above predate wildcard search and selectable periods. Those features
use two indexes held in the panel's memory. These are handler times on a
2.2 GB archive built by the same fixture, on the same machine.

| Request | Before | With the index |
| --- | ---: | ---: |
| Commit users, search `user42` | 1,168 ms | 11-13 ms |
| Commit users, search `*@example.test` | 1,119 ms | 55 ms |
| Statistics, 24 hours | 17 ms | 17 ms |
| Statistics, 30 days | 265-302 ms | 38 ms |
| Statistics, 1 year and the year before | not available | 126 ms |
| Statistics, 1 year, one owner | not available | 15 ms |
| Activity calendar | not available | 45 ms |

The old search took `*` literally, so that row compares the time, not the result.

Each index is read once after a panel start, when a page first needs it. Search
took about 1.6 s. Statistics took 24 ms for the default view, 0.6 s for the last
62 days and 3.4 s for all history. Slower storage, including Docker bind mounts,
takes longer. With both loaded, the panel process used about 360 MB of memory
for 800,000 commits, 400,000 events and 400,000 ref changes. It used 19 MB before.
Neither index changes the database.

## Reproduce

Run from the repository root with several GiB free in the temporary directory.
The benchmarks use temporary data, local Git and the existing module lock.
They require no GitHub token. For the original measurements, copy only the
two benchmark test files into a clean copy of `f496ac2` and run the benchmark commands.

```sh
go test -mod=readonly -run 'TestNavigationPageWork|TestNewestEventPageUsesOnlyOrderedIndex|TestTimelinePlans' -v ./internal/panel
go test -mod=readonly -run '^$' -bench BenchmarkLargePanel -benchtime 5x -benchmem -timeout 30m -v ./internal/panel
go test -mod=readonly -run '^$' -bench BenchmarkCommitBackfill -benchtime 3x ./internal/commitindex
```

For noisy timing comparisons, increase the iteration counts. Keep the Go
toolchain, platform, input distributions and storage devices fixed.
