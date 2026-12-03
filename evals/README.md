# Evals — recall + reasoning-grounded chat

Minimal LongMemEval-style harness: ingest fact records into a scratch
workspace, then score queries by recall of an expected answer substring.

## Files

- `run.go` — the harness. Usage:
  `go run evals/run.go -base http://localhost:8091 -file evals/data/sample.jsonl`
  Set `VECTORIZER_API_KEY` if the server requires auth.
- `data/sample.jsonl` — smoke set (8 fact records + 5 recall queries).
  Fast; run on every PR.
- `data/longmemeval_slice.jsonl` — multi-session slice (8 facts spread
  across 4 sessions + 6 queries). The last query needs two-hop
  reasoning (headcount x shortlist x policy); with the LLM brain enabled
  the harness tries the agentic `/chat` endpoint first
  (reasoning-grounded) and falls back to plain search scoring.

## Record format (one JSON object per line)

Ingest: `{"workspace_id": ..., "session_id": ..., "role": "user"|"assistant", "content": ...}`
Query: `{"workspace_id": ..., "query": ..., "expected": "<substring>"}`

A query with no `role` is tried via chat first when a brain is enabled;
the harness reports `reasoning-grounded N` alongside plain recall.

## Release gate

Releases are gated on the smoke set: `evals/gate.sh` runs the sample
file and fails below `EVAL_MIN_RECALL` (default `0.8`). Run the
longmemeval slice before minor/major releases; investigate any
reasoning-grounded miss before tagging.

## CI eval gate (`docker-compose.ci.yml` + `gate.sh` + probes)

Every PR runs the full gate against an ephemeral loopback-only stack:

- `docker-compose.ci.yml` — chromadb + `stub_embed.py` + vectorizer.
  Ports interpolate (`PORT`/`GRPC_PORT`, defaults `8091`/`8100`) so
  crowded hosts can shift the stack; nothing is exposed off-host.
- `stub_embed.py` — deterministic token-hash stub behind an
  OpenAI-compatible `/embeddings` endpoint. The gate measures PIPELINE
  correctness (ingest → embed → retrieve → hybrid fuse), not embedding
  quality; semantic quality stays a pre-release concern.
- `gate.sh` — waits for `/health` (`embedding: ok`), then runs BOTH
  eval sets (`sample.jsonl` + `longmemeval_slice.jsonl`) at
  `EVAL_MIN_RECALL` (default `0.8`), then `probe_gate.py`.
- `probe_gate.py` — 10 structural feature probes: health, ingest,
  hybrid search, fleet-wide search, section splice, splice verify,
  full-content replace, `SEARCH_EXCLUDE_WORKSPACES` filtering,
  delete, grep.
- The stack runs with `VECTORIZER_ALLOW_OPEN=true` — safe because the
  runner is ephemeral and every port binds `127.0.0.1`.

Harness notes: `run.go` queries the hybrid path (the product default)
with presence-not-ranking `n_results=50`, paces requests for shared
runners, and guards every HTTP round-trip (nil responses, non-200s,
bad JSON all score a miss, never a panic). `postJSON` backs off and
retries on HTTP 429 (the server's per-IP token bucket is tight); a
rate-limit is a retry, never a miss.

Two base-drift adaptations (both documented in-code):
- `RAG_MIN_SCORE=0` in the CI stack: the relevance floor is calibrated
  for real embedding distributions, while the stub's token-hash scores
  are not on that scale. The gate asserts pipeline presence; floor
  behavior is covered by product tests with real embeddings.
- Probe workspaces use underscores (`eval_probe_<epoch>`): collection
  names canonicalize dashes away while chunk metadata keeps the raw id,
  so dashed names are invisible to the `/search/all` fan-out (product
  bug, filed as follow-up).

Long-term benchmark notes live in the team blog, not in this repo
(previous doc pointer to a `blog/` directory referred to external notes).
