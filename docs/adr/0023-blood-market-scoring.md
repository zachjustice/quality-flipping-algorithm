# Price the shared market in one Blood process per cycle

The scheduled scorer fits the same histories for several trade horizons.
The cost is in cleaning, pricing and sizing, well before a player asks for
Recommendations. Blood can reuse cleaned data, quantiles and flow across
tiers and build fill curves once for each distinct plan and deadline.

Run a release-matched `flip-score` executable once per cycle under
`flip-market`. Pipes keep the batch off disk and amortize process startup
across every item and tier. The child receives an empty environment and
market data only. Go keeps the Wiki fetch, Prefilter, checks, publication
and all personal allocation. The [generation boundary](0021-score-the-market-outside-flip-web.md)
and the HTTP contract stay unchanged.

## Consequences

- Go remains the reference used by `flip explain`, experiments, one-item
  Quotes and local runs without `FLIP_BLOOD_SCORER`. The release build
  compares generation bytes with Go. A change to the model or either
  compiler needs that comparison, especially at quantile ties.
- The worker streams raw binary64 data from stdin and writes decimal bit
  patterns for calculated floats. It keeps one item's histories at a time.
  Go checks row order, item and tier identity, prices, limits and ladder
  shape. It discards all results after a nonzero exit or invalid output
  and publishes a failed generation. A retry starts a fresh worker.
- Blood trades a separate allocation peak and an extra release artifact for
  a shorter scoring stage. The host's memory gate includes that child. Both
  executables switch together on deploy and rollback.
