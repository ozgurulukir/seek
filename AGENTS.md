# AGENTS.md — seek

Guidance for AI coding agents working in `github.com/ozgurulukir/seek` (Go 1.27.5 via `go.mod`, `GOTOOLCHAIN=auto`).

## Build, test, and verify

`mattn/go-sqlite3` requires **cgo** (`CGO_ENABLED=1`) and FTS5 requires **both** `-tags "fts5 sqlite_fts5"` on every build/test/vet command (`store.Open` fails at migrate time without them).

```bash
# Linux / macOS:
CGO_ENABLED=1 go build -tags "fts5 sqlite_fts5" -o /dev/null .   # or: make build
CGO_ENABLED=1 go test  -tags "fts5 sqlite_fts5" ./...           # or: make test
CGO_ENABLED=1 go vet   -tags "fts5 sqlite_fts5" ./...
gofmt -l cmd internal main.go third_party                        # must print nothing

# Hygiene checks (also run in CI):
bash scripts/check-stale-commands.sh
make skill-services-check
```

```powershell
# Windows (PowerShell) — use Zig 0.16+ instead of Scoop GCC 15.x
# (GCC 15.x hits `undefined reference to '__intrinsic_setjmpex'` against go-fitz MuPDF archives):
$env:CC="zig cc"; $env:CXX="zig c++"; $env:CGO_ENABLED="1"
go build -tags "fts5 sqlite_fts5" -o seek.exe .
go test -tags "fts5 sqlite_fts5" ./...
```

- **Vulnerability scan (CI):** `GOTOOLCHAIN=go1.27.5` with `govulncheck ./...` (keep `GOTOOLCHAIN` matched to `go.mod`).
- **Golden `--help` snapshots:** regenerate `testdata/help/*.txt` with `go test -tags "fts5 sqlite_fts5" -update .` whenever `main.go` or command flags change; update `docs/cli-inventory.md` in the same change.
- **Store tests & benchmarks:** `internal/store` tests open a real temp SQLite DB via `newTestStore(t)` + `t.TempDir()`. Benchmarks run with `go test -tags "fts5 sqlite_fts5" -bench . ./internal/store/`.

## Architecture and layering

```
root (main.go) ──> cmd ──> internal/{agenthooks,app,bench,buildinfo,chunk,config,embed,extractor,httpx,indexer,jsonl,pipeline,search,semantic,source,store}
```

- **Layering guard (`layering_test.go`):** `cmd/` orchestrates; `internal/` must never import `cmd/` or `root`; `internal/store` must never import `internal/embed` (provider-kind detection lives in `internal/config`); `third_party/renameio` stays a leaf; no import cycles anywhere (including in-package `TestImports`).
- **Source-file invariant:** no `seek` command (`add`, `sync`, `sync --path`, `embed`, `collection rename|reindex|--semantic-only`, `status`, `rm`) ever modifies, deletes, or renames source files — every command reads sources and writes only the local index.

### Package responsibilities and invariants

- **`internal/store`** — owns **all SQL** (`fastfield.go`, `vector_index.go`, `compression.go`, `placeholders.go`, `fielddef.go`), using `_journal_mode=WAL&_foreign_keys=on`.
  - Parameterize all `IN (...)` / `NOT IN (...)` queries with `sqlPlaceholders(len(batch))` (zero-alloc precomputed slice) in batches of `batchSize = 500` (`DeleteOrphansContext`, `PublishChunkEmbeddingsBatchContext`, `SyncVectorIndexIncrementalContext`, `FastFieldStore.BatchGetContext`, restore purges, HNSW result fetches) to stay under SQLite's variable limit.
  - FTS5 uses `store.FTSTokenize` (`unicode61 remove_diacritics 2`) and `store.FTSTitleWeight` (`10.0`). `migrate()` detects `FTSTokenize` drift via `sqlite_master` and atomically rebuilds `documents_fts` (lossy via `rebuildFTSFromDocuments`) — change `FTSTokenize` only intentionally, and keep `SearchFTS` column weights aligned if `documents_fts` columns change.
  - Vector search defaults to HNSW (`coder/hnsw`, persisted at `vector_index.hnsw.persist_path`) or explicit `vector_index.backend = linear` (unknown backends fail config). `hnswIndex.Delete` refuses per-ID deletion with `ErrVectorDeleteUnsupported` (`coder/hnsw` corrupts graphs on `Delete`); deletions go through `syncVectorIndexFullContext`, which builds a candidate graph off-side and publishes atomically, or `Clear()` (memory-only; `Flush` rewrites on `Store.Close`). Keep `Clear()` on any new `VectorIndex` backend, and keep `cosineSimilarity` guards against empty/mismatched/zero vectors (`vek32` panics on degenerate input).
  - Chunk content supports Zstd/LZ4 compression (`compression.algorithm`); reads decode transparently via `decodeChunkText` (falling back to plaintext `content` if present).
- **`internal/app`** — composition root: `Runtime` owns Store, vector index, Engine, Indexer, and Pipeline (callers `Close()` in reverse order); `SearchRequest` planner + `SearchRepository` keep `internal/search` persistence-neutral so CLI and MCP share one path; `NewCollectionService` owns collection lifecycle.
- **`internal/indexer`** — format-aware sync (`markdown`/`code`/`claude`/`codex`/`images`/`pdf`/`parser`/`documents`), orphan cleanup, `WARN:` logging + `SyncReport.Errors` counting (do not swallow errors silently). Semantic enrichment runs via `DocumentEnricher` (`enrich.go`, gated by `semanticEligible`) during sync and `BackfillSemantic` (`backfill.go`, `reindex --semantic-only`) across all text collections.
- **`internal/source`** — native parsers + `pdf.go` (`go-fitz` static MuPDF + `source.TextExtractor` for OCR, kept decoupled from `internal/embed`). `source/parserdef/` runs YAML-driven SQLite/JSONL parsers (including ZCode sliding-window rollouts and Hermes per-profile `state.db`). Details: [docs/parsers.md](docs/parsers.md).
- **`internal/embed` & `internal/config`** — route all provider URLs through config (`base_url`, `vl_base_url` with `DefaultVLEndpoint` / `DefaultVLBaseURL` fallback), never hardcode endpoints. `dimensions` is fixed at index time (`--allow-vector-space-change` required to switch space). `expandEnv` expands `$VAR`/`${VAR}` anywhere in a string via `os.ExpandEnv`. Under `privacy.offline_only: true`, OCR/semantic/xberg accept only numeric loopback (`127.0.0.0/8`, `::1`) and bypass env proxies. Defaults live in `internal/config/defaults.go`.
- **`internal/search`** — BM25 + vector + RRF + cross-encoder reranking, AST query parser (`query.go`), aggregations, autocomplete, snowball stemming (`tokenizer.go`), and the shared CLI/MCP wire contract (`wire.go`).
- **`internal/agenthooks`** — `hookTargets` is the single registry for Claude Code (`~/.claude/settings.json`) and Codex (`~/.codex/hooks.json`). Hook command regexes/strings are pinned by golden tests — keep output format stable and resolve `seek` via `exec.LookPath` (fallback `"seek"`, never `os.Executable()`). ZCode hooks are configured manually in `~/.zcode/cli/config.json`. Cross-platform `cmd/service.go` schedules a single `seek sync` (in-process embedding).
- **`internal/bench` & `third_party/search-benchmark-game/`** — benchmark harness bridge (`seek bench index|serve|report`, opens isolated DB under `~/.cache/seek/bench/`). `third_party/search-benchmark-game/` is a pinned MIT fork; full runs are manual (never wire into CI).
- **`internal/extractor`, `internal/semantic`, `internal/chunk`, `internal/jsonl`, `internal/pipeline`, `internal/buildinfo`, `third_party/renameio`** — builtin vs `xberg` extraction, optional semantic client, 1-based line-span chunking, JSONL helpers, sync+embed orchestration, build metadata, and cross-platform atomic writes.

## External / optional services (monorepo rules)

Optional services (`tools/semantic/`, `tools/xberg_server/`, `tools/flashrank_server/`, `tools/embed_server/`) live in this repo and are never a hard dependency (`seek` degrades gracefully with warnings while down):

- **Contract-first & local-first:** communicate via stable JSON envelopes (`internal/extractor`, `internal/semantic`), default to loopback (`127.0.0.0/8`, `[::1]`), and switch backends via config (`backend` + `base_url`).
- **No embedded LLM runtimes or copyleft vendoring:** ship docs, bootstrap scripts, and permissive deps only (MIT/Apache-2.0/BSD).
- **Skill mirror sync:** `tools/` is canonical; `skills/seek/scripts/services/` is generated. Edit `tools/`, register any new files in `scripts/sync-skill-services.py`, and run `make skill-services` (`TestSkillServiceBundleIsSynchronized` and `skill-services.yml` fail on drift; both trees are pinned `eol=lf` in `.gitattributes`).

## Releasing and changelog discipline

- Add user-facing changes under `## [Unreleased]` in `CHANGELOG.md`.
- Cut releases from `main` (macOS/Linux POSIX sh): `make release VERSION=X.Y.Z` (preview with `RELEASE_ARGS=--dry-run`). `scripts/release.sh` runs the CI gate, updates `plugin.json`, `.claude-plugin/plugin.json`, and `.codex-plugin/plugin.json`, promotes `[Unreleased]` in `CHANGELOG.md`, tags `v<version>`, and pushes.
- `TestReleaseVersionConsistency` fails if any plugin manifest drifts from the latest released `CHANGELOG.md` heading or if `CHANGELOG.md` lacks a single leading `[Unreleased]` section.

## Deeper references (load on demand)

- CLI surface & classification: [docs/cli-inventory.md](docs/cli-inventory.md) and `testdata/help/top-level.txt`
- Architecture decisions: [docs/adr/0001-cli-drop-decisions.md](docs/adr/0001-cli-drop-decisions.md)
- Feature specs: [docs/semantic.md](docs/semantic.md), [docs/extractors.md](docs/extractors.md), [docs/mcp.md](docs/mcp.md), [docs/service.md](docs/service.md)
