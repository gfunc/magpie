# AstrLink Guard int8 second-layer eval: Magpie model runner (AIINFRA-174, issue #133)

Scratch runner inside the Magpie module tree so it can import the real
`internal/pii/guard`. It is not production code and changes no dependency.

- `runner/main.go` sha256-verifies the three pinned files, calls `guard.Load`
  and `Model.Find` on each corpus snippet (on the text surface the rules scan,
  and on the whole request body), and writes `model_spans.jsonl` and
  `model_manifest.json` (revision, hashes, backend, host). `-stage2-offline`
  is the model-unavailable simulation. `-fragments` scans each half of a split
  secret alone.
- `runner/latency.go` builds four exactly-100 KiB inputs (secret at start,
  middle, end; clean) from the corpus sentence pool and times `Find` on each,
  30 interleaved repeats after 3 warmups, counting a sample only when the
  work happened (a secret class must return a span on the secret, clean must
  return none).
- `run.sh` downloads + verifies the weights, builds, runs all passes.

`model/` is gitignored (37 MB); `run.sh` re-fetches it.
