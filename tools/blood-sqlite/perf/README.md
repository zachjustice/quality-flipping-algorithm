# Driver benchmark

Compares `internal/bloodsqlite` with modernc.org/sqlite through the same
`database/sql` code. The budget is in `docs/research/blood-sqlite/SPEC.md`, the
reasons for the rules in DECISIONS.md under G2.

```sh
bash -euo pipefail tools/blood-sqlite/checks/G2-perf.sh
```

This needs a native macOS arm64 or Linux amd64 machine that is otherwise idle,
the prerequisites of `checks/G1.sh`, and about ten minutes. It builds both
clients from the checkout, runs them and exits 0 only if every limit is met.
These are unresolved, which also fails:

- The load stays above a third of the cores for five minutes, or is more than
  one above that at the end.
- The reference is noisy in any limited metric. That is a reference spread above
  1.5, the third quartile of its own rounds over the first.

Do not change a limit then. Find a quieter machine. Raw timings, peak memory of
every process, the host and the versions stay in
`.scratch/blood-sqlite/G2/perf-*`.

`G2-perf.sh loops` times the loops of `internal/store` instead, see
[below](#loops-of-internalstore). It is the last step of `checks/A3.sh`.
`checks/V4.sh` compares the [releases](#releases).

- `client` runs one workload in a fresh process. `compare` runs the pairs, the
  engine that goes first alternates, and decides.
- Every run of the driver benchmark starts from a copy of the same generated file of 9,781,248 bytes with
  300,000 prices and 5,000 orders. Both use WAL, synchronous=FULL, 2,000 KiB of
  page cache and at most four connections. `compare` rejects a pair whose
  settings, SQLite version or row counts differ.
- After each run both engines read the file back and compare it with the
  expected values. That is not timed.

| Workload | A request | Warmup | Timed |
| --- | --- | ---: | ---: |
| lookup | one order by key, prepared | 6,000 | 60,000 |
| scan | 2,000 prices in key order, seven typed columns | 150 | 1,500 |
| insert | 200 prepared inserts in one transaction | 300 | 3,000 |
| journal | read, update and audit row in one immediate transaction | 1,000 | 60,000 |

## Results

**The last three runs pass, but on this host a pass depends on the disk.**
2026-12-30, Apple M4 with 10 cores, macOS (Darwin 25.6.0), Go 1.26.12, modernc.org/sqlite v1.57.0. The final
rules completed 17 runs of 15 paired rounds each: eight passes, eight unresolved
and one failure. Runs 1 to 8 had 1 to 3 GB of free disk space. Then the
maintainer freed space, and runs 9 to 17 had 33 to 80 GB:

| Run | Load at start and end | Noisy metrics of 16 | Closest to its limit | Verdict |
| --- | --- | --- | --- | --- |
| 1, in G2.sh | 3.2, 3.8 | 0 | lookup p95 0.938 | pass |
| 2 | 3.2, 3.0 | 2: journal p99 and requests/s | journal requests/s 1.109 | unresolved |
| 3 | 3.1, 4.1 | 1: journal requests/s | journal requests/s 0.966 | unresolved |
| 4 | 3.2, 4.7 | 4: lookup p95 and p99, insert p99, journal p99 | journal p99 0.969 | unresolved, also not idle |
| 5, in G2.sh | 3.2, 1.9 | 1: journal requests/s | lookup p95 0.952 | unresolved |
| 6 | 1.9, 1.9 | 1: journal requests/s | journal requests/s 0.963 | unresolved |
| 7 | 1.8, 1.6 | 1: journal requests/s | journal requests/s 0.733 | **fail** |
| 8 | 1.5, 2.6 | 1: journal requests/s | journal requests/s 1.078 | unresolved |
| 9 | 2.4, 2.8 | 0 | journal requests/s 0.983 | pass |
| 10 | 3.3, 3.4 | 0 | journal requests/s 0.978 | pass |
| 11, in G2.sh | 3.3, 2.2 | 1: journal requests/s | lookup p95 0.949 | unresolved |
| 12 | 2.2, 2.1 | 0 | lookup p95 0.941 | pass |
| 13 | 2.2, 2.2 | 0 | lookup p95 0.949 | pass |
| 14, in G2.sh | 3.2, 1.9 | 1: journal requests/s | lookup p95 0.949 | unresolved |
| 15, in G2.sh | 2.3, 2.1 | 0 | journal requests/s 0.972 | pass |
| 16, in G2.sh | 3.2, 2.6 | 0 | lookup p95 0.957 | pass |
| 17, in G2.sh | 3.3, 2.3 | 0 | lookup p95 0.949 | pass |

One more run, between 10 and 11, was stopped by hand in its last rounds without
a verdict, because an unrelated job had raised the load to 37. Files were being
deleted during run 10. Of the five runs inside G2.sh since the cleanup, three
passed.

Runs 16 and 17 were made in a row under a rule set before them: both had to pass,
and no third run could replace one. The same rule had failed once before, with
runs 14 and 15. In 16 and 17 the disk hardly stalled. Journal requests/s was
1.160 and 1.173 of the reference, whose spread was 1.03 and 1.02. Stalls took
0.40 s and 0.12 s a run for the reference, 0.47 s and 0.14 s for Blood.

Up to END eleven more runs measured something: ten passes and one unresolved. The
unresolved one was in the final check of all gates on 2026-12-31. The next G2.sh, with
the same driver and rules, passed:

| Run | Power, free disk space | Noisy metrics of 16 | Reference spread of journal requests/s | Longest journal request | Verdict |
| --- | --- | --- | ---: | ---: | --- |
| 12:00, in G2.sh | battery, not recorded | 2: journal p99 and requests/s | 1.98 | 940 ms | unresolved |
| 12:13, in G2.sh | battery, 13 GB | 0 | 1.02 | 8 ms | pass |

In the first, rounds 0 to 2 were as fast as in a passing run. From then on both engines
took up to 2.4 times as long for `journal`, and at most 1.11 times for the rest. That is the
storage again. Its cause is not known: the second run had the same power and a disk 98% full.
`host.txt` now records the free space.

Run 15 in full, the pass with the least room. The first two numbers are medians
over the rounds, the ratio is the median of the paired ratios:

| Workload | Metric | Reference | Blood | Ratio | Lowest | Highest | Limit | Reference spread |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| lookup | p50 µs | 4.0 | 3.4 | 0.837 | 0.773 | 0.856 | - | 1.02 |
| lookup | p95 µs | 5.0 | 4.6 | 0.933 | 0.908 | 0.974 | 1.10 | 1.03 |
| lookup | p99 µs | 8.3 | 7.7 | 0.915 | 0.695 | 1.306 | 1.10 | 1.23 |
| lookup | requests/s | 238351 | 279460 | 1.163 | 1.153 | 1.190 | 0.95 | 1.01 |
| lookup | peak RSS | 21.5 MB | 20.0 MB | 0.929 | 0.884 | 0.968 | 1.10 | 1.02 |
| scan | p50 µs | 943.4 | 677.5 | 0.720 | 0.709 | 0.737 | - | 1.02 |
| scan | p95 µs | 1083 | 767.5 | 0.708 | 0.695 | 0.723 | 1.10 | 1.02 |
| scan | p99 µs | 1114 | 805.2 | 0.717 | 0.708 | 0.742 | 1.10 | 1.02 |
| scan | requests/s | 1042 | 1457 | 1.397 | 1.365 | 1.420 | 0.95 | 1.02 |
| scan | peak RSS | 22.7 MB | 21.3 MB | 0.939 | 0.907 | 0.961 | 1.10 | 1.02 |
| insert | p50 µs | 330.2 | 189.2 | 0.574 | 0.568 | 0.612 | - | 1.01 |
| insert | p95 µs | 379.9 | 209.2 | 0.552 | 0.538 | 0.593 | 1.10 | 1.01 |
| insert | p99 µs | 455.3 | 280.7 | 0.612 | 0.597 | 0.669 | 1.10 | 1.01 |
| insert | requests/s | 2900 | 4971 | 1.720 | 1.486 | 1.763 | 0.95 | 1.01 |
| insert | peak RSS | 22.7 MB | 21.2 MB | 0.930 | 0.900 | 0.972 | 1.10 | 1.02 |
| journal | p50 µs | 47.7 | 41.3 | 0.867 | 0.860 | 0.895 | - | 1.01 |
| journal | p95 µs | 63.4 | 50.5 | 0.801 | 0.793 | 0.812 | 1.10 | 1.01 |
| journal | p99 µs | 75.8 | 63.2 | 0.828 | 0.726 | 0.889 | 1.10 | 1.03 |
| journal | requests/s | 13022 | 12308 | 0.972 | 0.704 | 1.652 | 0.95 | 1.24 |
| journal | peak RSS | 25.9 MB | 22.7 MB | 0.884 | 0.853 | 0.915 | 1.10 | 1.01 |

Five earlier runs used a looser noise rule. Under the present one all are
unresolved, with 1, 3, 12, 7 and 8 noisy metrics in order. The first two had 9
rounds, and the first three only 10,000 journal requests. Run 7 is the only one
of the 22 with a median ratio outside its limit. As a control, a driver that
never released its requests failed with a journal peak RSS of 1.116.

### Why the journal is unstable here

The host's storage stalls. Before the cleanup it did so for seconds to minutes at
a time. A write or fsync then takes 30 to 300 ms after every 1,000 to 3,000 transactions, then it stops again.
Both engines are hit. A C program that only calls pwrite and fsync in the same
pattern, without SQLite, spent 48 to 89% of its time in such stalls in 20 of 20
runs. The disk was 99% full, with 1 to 3 GB free. That is a likely cause but not
a proven one. What did not help:

- Freeing 2 GB.
- 240,000 journal requests instead of 60,000. The reference's p99 still had a
  spread of 1.52.
- A pause of 8 or 20 seconds before each run. The spread of requests/s was 1.77
  and 1.91, against 1.86 without.
- A quieter machine. The load was below 2 at the start and end of runs 6 and 7,
  yet journal requests/s had a spread of 2.17 and 2.68. It was the only noisy
  metric in runs 5 to 8.

Is the driver part of it? After run 8 two checks looked for that:

- Both engines make the same storage calls for a journal run: 61,447 fsyncs and
  447,040 writes of 920,448,128 bytes to the WAL, 223 checkpoints with 22,585
  page writes. The driver adds no I/O.
- 45 blocks of reference, the same reference binary again and Blood, in rotated
  order. In sets of 15 the median requests/s of the reference over itself was
  0.943, 1.043 and 1.112. So identical programs can fail the limit of 0.95 here.
  Blood over the first reference was 0.938, 1.064 and 0.980, over the second
  1.166, 0.999 and 0.940.

With more free space the stalls are fewer, one per 7,000 to 10,000 transactions
in a bad phase, but each still takes about 300 ms. Between them Blood needs 2.6 s
for a journal run and the reference 3.1 s.

**Blood does stall more.** In runs 9 to 15 it spent 0.33 s a run more in stalls
(105 pairs, p < 0.001), and more in each of the seven. To find out why, 60 blocks
ran the reference, Blood, and Blood with 7 µs of waiting before every fsync,
which gives it the reference's pace. The order was rotated:

| | p50 µs | Seconds without stalls | Seconds in stalls | Stalls a run |
| --- | ---: | ---: | ---: | ---: |
| reference | 48.1 | 3.07 | 1.71 | 5.3 |
| Blood | 41.6 | 2.64 | 2.32 | 7.0 |
| Blood, slowed | 48.1 | 3.03 | 1.91 | 5.7 |

- Pace explains 0.41 s of the 0.61 s (95% interval 0.26 to 0.55). The same
  library making the same calls stalls less when it is slower.
- 0.20 s is left unexplained (0.04 to 0.37, p = 0.02).
- A C program making similar writes at both paces did not reproduce it. It had
  only 0.12 s of stalls a run at either.

**So the limit is at risk while the disk stalls.** Blood's median requests/s in
the 60 blocks was 0.961 of the reference (0.933 to 1.026), and 1.004, 0.976,
0.951 and 0.934 in sets of 15. The reference's spread was at most 1.15, so the
last set would be a failure and not an unresolved run. Drawing 15 of the 60
blocks at random gives a median below 0.95 in 40% of the draws. When the disk
does not stall, the ratio is about 1.15.

Linux amd64 has not been measured.

## Loops of internal/store

`checks/G2-perf.sh loops`, for A3. The clients call `store.InsertWindow`,
`HourlyMetrics` and `ScanBucketVolumes` on a market.db of 144,000 rows. The
limits and the rules for noise and idleness are those above, with five pairs.
Every request changes the values it writes, because the engines treat a rewrite
of equal values differently (DECISIONS.md, A3).

| Workload | A request | Warmup | Timed |
| --- | --- | ---: | ---: |
| window | one five-minute window, 4,500 prepared inserts in one transaction | 96 | 1,000 |
| rollup | change one row, aggregate its hour from 12,001 rows, insert and read back 1,001 | 60 | 1,000 |
| stream | 10,000 rows in key order | 100 | 1,000 |

2026-12-30, same host and versions as above, final code, on mains power. The load
was 2.4 at the start and 3.2 at the end:

| Workload | Metric | Reference | Blood | Ratio | Lowest | Highest | Limit | Reference spread |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| window | p50 µs | 20325 | 5013 | 0.244 | 0.171 | 0.254 | - | 1.05 |
| window | p95 µs | 21941 | 5509 | 0.245 | 0.184 | 0.270 | 1.10 | 1.04 |
| window | p99 µs | 23036 | 7466 | 0.320 | 0.218 | 0.328 | 1.10 | 1.03 |
| window | requests/s | 48.9 | 196.4 | 4.030 | 3.893 | 5.749 | 0.95 | 1.05 |
| window | peak RSS | 28.4 MB | 24.6 MB | 0.879 | 0.837 | 0.888 | 1.10 | 1.02 |
| rollup | p50 µs | 8690 | 6173 | 0.710 | 0.692 | 0.718 | - | 1.02 |
| rollup | p95 µs | 9493 | 6792 | 0.715 | 0.672 | 0.779 | 1.10 | 1.08 |
| rollup | p99 µs | 10061 | 7507 | 0.746 | 0.680 | 0.838 | 1.10 | 1.07 |
| rollup | requests/s | 113.6 | 160.1 | 1.409 | 1.375 | 1.454 | 0.95 | 1.03 |
| rollup | peak RSS | 26.1 MB | 23.3 MB | 0.872 | 0.869 | 0.917 | 1.10 | 1.02 |
| stream | p50 µs | 2702 | 1673 | 0.618 | 0.594 | 0.627 | - | 1.04 |
| stream | p95 µs | 2964 | 1831 | 0.618 | 0.555 | 0.644 | 1.10 | 1.15 |
| stream | p99 µs | 3300 | 1954 | 0.603 | 0.481 | 0.680 | 1.10 | 1.21 |
| stream | requests/s | 363.2 | 586.5 | 1.624 | 1.591 | 1.713 | 0.95 | 1.06 |
| stream | peak RSS | 21.9 MB | 22.0 MB | 1.001 | 0.972 | 1.021 | 1.10 | 1.01 |

A3.sh ran four times in full:

| Run | Load at start and end | Noisy metrics of 12 | Closest to its limit | Verdict |
| --- | --- | --- | --- | --- |
| 1, on a nearly empty battery | 2.3, 2.4 | 0 | stream peak RSS 0.993 | pass |
| 2 | 5.9 | - | - | unresolved, not idle, nothing measured |
| 3 | 2.5, 5.1 | 5: window p95 and p99, rollup p95, p99 and requests/s | stream peak RSS 0.988 | unresolved, also not idle |
| 4, above | 2.4, 3.2 | 0 | stream peak RSS 1.001 | pass |

In runs 1, 3 and 4 no single pair was outside a limit. On the battery both
engines took about twice as long. The driver benchmark ran once in that state
with the shared harness and passed, with 0 of 16 metrics noisy and lookup peak
RSS closest at 0.947.

## Releases

`checks/V4.sh`, for V4. It builds the candidate and the Go fallback with
`bundle.sh`, runs nine pairs and takes about 40 minutes. The limits and the rules
for noise and idleness are those above. `V4.sh --kept` only evaluates the results
in `release/` again, after the tests of the evaluator and the client.

**The candidate passes on macOS arm64. Native Linux amd64 speed is unmeasured until
V4 also passes on an idle native Linux amd64 host. That is required before
production use.**

| Workload | A request | Warmup | Timed |
| --- | --- | ---: | ---: |
| open | open a journal and a market of 21,432 rows, read an item from each, close both | 50 | 1,000 |
| lookup | the last buy price of an item, prepared | 2,000 | 60,000 |
| decision | record a Decision in one journal transaction | 1,000 | 30,000 |
| mixed reads | a whole History of 1,500 offers, by four readers | 400 | 6,000 |
| mixed writes | a Decision, by one writer during those reads | 400 | 10,000 |
| window | one five-minute window, 4,500 prepared inserts in one transaction | 96 | 1,000 |
| rollup | change one row, aggregate its hour, store it and read it back | 168 | 1,000 |
| quote | the week of one item, 2,016 rows, from 3.6 million | 100 | 2,000 |
| quote-grown | the same from 36 million rows of ten times the items | 100 | 2,000 |
| scan | 17,860 rows in key order | 100 | 1,000 |
| cli | one `flip data-summary` of the release, a process of its own | 20 | 1,000 |
| web | an HTTPS request to `flip web` of the release, by four clients | 1,200 | 12,000 |

The first ten call `internal/store` and `internal/journal`. The clients of `web`
ask for their Characters, a last buy price and the History in turn, and record 120
Decisions meanwhile. "open" means new connections with empty SQLite caches, not a
cold disk: the system still has the files in memory.

`client -mode fixture` generates the databases, always with the same rows: markets
of 0.6 MB, 100 MB and 1.0 GB, and a journal of four Accounts. Each run gets fresh copies of those it writes. Every result is compared with its
expected value, both engines must return the same, and both read back what each
run stored.

### Results

2026-12-31, Apple M4 with 10 cores, macOS (Darwin 25.6.0), Go 1.26.12,
modernc.org/sqlite v1.57.0, SQLite 3.53.3 in both, on mains power. The load was 2.4
at the start and 2.3 at the end. The ratios are medians of the nine paired ratios:

| Workload | p95 µs, reference → Blood | p95 | p99 | Requests/s | Peak RSS, reference → Blood | Peak RSS |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| open | 2016 → 1907 | 0.935 | 0.938 | 1.093 | 26.2 MB → 23.8 MB | 0.908 |
| lookup | 4.7 → 2.6 | 0.549 | 0.541 | 1.818 | 28.1 MB → 22.1 MB | 0.792 |
| decision | 76.5 → 60.1 | 0.790 | 0.786 | 1.280 | 30.1 MB → 24.5 MB | 0.816 |
| mixed reads | 6590 → 3613 | 0.568 | 0.573 | 1.719 | 48.1 MB → 39.0 MB | 0.809 |
| mixed writes | 256.6 → 193.2 | 0.734 | 0.909 | 1.141 | 48.1 MB → 39.0 MB | 0.809 |
| window | 21796 → 5328 | 0.245 | 0.319 | 4.051 | 34.4 MB → 26.7 MB | 0.773 |
| rollup | 15705 → 10902 | 0.693 | 0.715 | 1.448 | 34.2 MB → 25.4 MB | 0.743 |
| quote | 7548 → 4352 | 0.577 | 0.583 | 1.755 | 29.7 MB → 24.6 MB | 0.837 |
| quote-grown | 9543 → 5935 | 0.622 | 0.626 | 1.630 | 29.9 MB → 24.8 MB | 0.828 |
| scan | 4991 → 3031 | 0.607 | 0.611 | 1.663 | 28.7 MB → 24.0 MB | 0.839 |
| cli | 38014 → 24011 | 0.631 | 0.634 | 1.587 | 61.2 MB → 51.8 MB | 0.847 |
| web | 6402 → 4777 | 0.754 | 0.748 | 1.312 | 95.7 MB → 82.9 MB | 0.871 |

No metric of 48 was noisy. All medians,
ranges and p50 are in [table.md](release/macos-arm64/table.md). `runs.jsonl` there has
the percentiles, throughput, peak memory, WAL size and result checksum of each of
the 198 processes, `facts.json` the traces. The single latencies stay in
`.scratch/blood-sqlite/V4/perf-*`.

V4 ran three times in full. The rule from run 2 on was that the last one is kept,
whatever its verdict:

| Run | Load at start and end | Noisy metrics of 48 | Single pairs outside a limit | Closest to its limit | Verdict |
| --- | --- | --- | --- | --- | --- |
| 1 | 2.6, 1.9 | 0 | 0 | open requests/s 1.097 | pass |
| 2 | 2.5, 2.6 | 0 | 0 | open requests/s 1.100 | pass |
| 3, kept | 2.4, 2.3 | 0 | 3, all in `mixed` | open requests/s 1.093 | pass |

After run 1 the part of `client` for V4 got a build tag. After run 2 it began to
read Account data only through `internal/journal`. After run 3 it
learned to stop at the first failure in `mixed`, where it could hang, and to take its
`flip web` down with it when `web` fails. What is timed did not change. Nine more
pairs of `mixed` with that client, which do not count for the verdict, had median
ratios of 0.752 (writes p95), 0.828 (writes p99) and 1.236 (writes/s), and for reads
0.558, 0.673 and 1.693.

**Writes during reads have slow phases, with either engine.** In run 3 Blood's
`mixed writes` p99 was 9.6 times the reference's in one pair, with 148 of 10,000
writes above 2 ms. 40 more pairs of that workload alone, which do not count for
the verdict, had a p99 above 2 ms in 18 runs of the reference and 17 of Blood, with
3,658 and 3,665 writes above 2 ms. The ratio of single pairs went from 0.04 to
18.7, and the median was 0.833. So one pair says little about this p99, and a
gate run in such a phase can be unresolved or fail with unchanged code.

**Peak memory includes the program.** Linking `internal/journal` and the HTTP
packages adds about 6 MB to the reference's client and 2 MB to Blood's. Both flips
link them too, so they belong to this comparison. They do not belong to the two
above, which therefore build without the tag `release`, and `G2-perf.sh` checks
that. Without those pages the ratio of `lookup` would be about 0.93 instead of 0.79.

### Where the time goes

A second client, whose driver is wrapped by `traced/`, ran each workload once per
engine. µs a request, not limited:

| Workload | Engine | Prepares | Rows | Visited | Connect | SQL | Per row | Rest |
| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| open | reference | 17 | 19 | - | 956.3 | 820.2 | 3.9 | 724.7 |
| open | blood | 17 | 19 | - | 1130.3 | 427.3 | 3.0 | 65.7 |
| lookup | reference | 0 | 1 | 1 | 0.0 | 4.0 | 0.0 | 0.7 |
| lookup | blood | 0 | 1 | 1 | 0.0 | 2.1 | 0.0 | 0.7 |
| decision | reference | 0 | 1 | 2 | 0.0 | 56.7 | 0.0 | 3.1 |
| decision | blood | 0 | 1 | 2 | 0.0 | 43.2 | 0.0 | 3.0 |
| window | reference | 1 | 0 | - | 0.0 | 20071.7 | 0.0 | 1421.2 |
| window | blood | 1 | 0 | - | 0.0 | 4564.5 | 0.0 | 1123.5 |
| rollup | reference | 10 | 23221 | 23222 | 0.0 | 10340.2 | 5284.1 | 2506.8 |
| rollup | blood | 10 | 23221 | 23222 | 0.0 | 5586.2 | 5023.6 | 2408.4 |
| quote | reference | 1 | 2016 | 8066 | 0.0 | 6884.3 | 414.9 | 106.3 |
| quote | blood | 1 | 2016 | 8066 | 0.0 | 3785.4 | 398.4 | 98.8 |
| quote-grown | reference | 1 | 2016 | 8066 | 0.0 | 8835.7 | 412.0 | 107.4 |
| quote-grown | blood | 1 | 2016 | 8066 | 0.0 | 5341.0 | 399.3 | 100.6 |
| scan | reference | 1 | 17860 | 17860 | 0.0 | 3897.8 | 1726.0 | 746.4 |
| scan | blood | 1 | 17860 | 17860 | 0.0 | 1886.4 | 1628.0 | 833.7 |

- "Rest" is `database/sql`'s checkout and the application. "Per row" is Scan
  and the work on a row, "SQL" the time inside the driver. The wrapper itself adds to all.
- Opening a connection takes Blood longer, 1.13 ms against 0.96 ms for both
  databases. The whole of `open` is still faster.
- Both engines ran the same statements with the same query plans, and prepared as
  many. No query spilled to disk or built an automatic index.
- A Quote visits 8,066 rows for its 2,016, among 1,786 items and among 17,860. So
  it seeks by timestamp and item. It takes 35% longer in the larger file with
  Blood and 26% with the reference, with the same visits.
- `scan` visits only the rows it returns and does not sort. A pass over 36 million
  rows peaked at 24.2 MB with Blood, one over 3.6 million at 22.9 MB.
- Hourly metrics of 100 single items equal those of a read of the whole market, in
  every field and with both engines.
- The WAL reached about the same size with both: 4.2 MB in `decision`, `window` and
  `rollup`. In `web` its median was 5.0 MB with the reference and 4.2 MB with Blood. In `mixed writes` it grew to 232 MB with
  either, because four readers always overlapped and no checkpoint could start the
  file again. That is SQLite's behaviour and not the driver's.
- On all traced connections WAL and synchronous=FULL were on, with 2,000 KiB of
  page cache. `fullfsync` was off, so on macOS neither engine waited for the drive's own cache. `cli` and
  `web` cannot be traced. They open their databases with the same code.
