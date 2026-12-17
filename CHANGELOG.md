# Changelog

All notable changes to `seek` are documented here. This follows
[Keep a Changelog](https://keepachangelog.com/) conventions.

## [Unreleased]

## [0.6.14] - 2026-12-17

- **fix(indexer): count a committed document and skip the WARN when a
  cancellation lands in semantic-state recording**: at the three sync-path
  `recordSemanticSyncState` call sites the document upsert had already
  committed, but a cancellation during the auxiliary state write emitted a
  WARN for the expected cancellation and dropped the document from
  `SyncReport.Indexed`. The committed document now counts as indexed and
  the pass aborts with the context error without warning.
- **fix(source): warn in `Load()` when a plain file shadows the parser
  override dir**: `Load` decided "no override" from `fs.ErrNotExist` plus a
  single `Stat` of the override file, so on Windows a plain file at
  `~/.config/seek/parsers` (or an ancestor) made both the read and the stat
  fail with the same `ERROR_PATH_NOT_FOUND` mapping and the fallback to the
  embedded schema stayed silent, diverging from Unix `Load` and from
  `List`. The ancestor walk `List` already used is now shared, so the
  shadowed override is warned on every platform.
- **fix(indexer): preserve Indexed/Skipped counts when a handler aborts on
  cancellation**: every format handler accumulated its indexed, skipped,
  and failed counts in locals and flushed them to the SyncReport only
  after the loop, so a cancellation mid-loop discarded the counts for
  files already processed while the central accounting still added the
  collection-level failure. Each handler (markdown, code, documents,
  images, PDF, conversations, parser definitions) now flushes its exact
  final report fields from a deferred call registered right after the
  locals and their scan-issue seeding, replacing the end-of-loop flush;
  the trailing log lines are unchanged. The deferred flush also covers
  the parser cleanup-error and conversation prune-error returns, which
  previously lost their counts the same way. A cancellation landing
  during the hash skip-check itself has no deterministic test seam (the
  check reads the concrete store), so the new coverage pins cancellation
  at the writer, extractor, and parser seams after a first success.
- **fix(store): embedding-space backup streams to a spool file instead of
  heap**: `collection reindex --allow-vector-space-change` snapshotted the
  entire index — every document with its FTS text, every chunk with plain
  and compressed content plus the embedding blob — into memory and held it
  for the whole reindex, so a large corpus peaked at roughly the database
  size in RSS. The snapshot now streams to a private temporary file next to
  the database (removed on success via discard, consumed by a restore,
  swept on the next open after a crash — owner-only from creation and
  skipped while its owning process is alive), bounding backup memory to
  one scan page; restore replays the snapshot inside the same single
  transaction as before. On Windows the crash-leftover sweep now also
  reclaims spools whose owning pid is dead (via an `OpenProcess` +
  `GetExitCodeProcess` liveness probe that fails safe toward alive on
  any error) instead of retaining every pid-tagged spool until manual
  cleanup.
- **fix(httpx): keep provider redirects same-origin**: provider payloads
  (document text, images, uploaded files) are private, but the embedding,
  VL, rerank, OCR, semantic, and xberg clients followed redirects
  divergently — 307/308 responses could re-send a payload to a different
  host, and numeric-loopback endpoints could ride HTTP_PROXY. All provider
  clients now share `internal/httpx`: isolated endpoints (offline mode,
  numeric loopback) refuse every redirect and ignore environment proxies;
  remote endpoints follow redirects only within the original canonical
  origin (scheme, case-insensitive host, effective port), so an
  http→https upgrade via redirect must be configured with the final URL
  directly, and cross-origin refusals name only scheme and host.

- **fix(indexer): an unreadable conversation transcript no longer deletes its
  indexed document**: the conversation sync ran orphan cleanup even after a
  scan reported files it could not read (a permission error or transient
  lock excludes a transcript from the scan's seen set), so the cleanup
  treated the still-existing file as deleted and silently removed its
  document, FTS row, and embeddings until a later sync happened to read the
  file again. Every other format handler already skipped cleanup on an
  incomplete scan; the decision now lives in one shared gate
  (`cleanupOrphansAfterScan`) that the markdown, documents, images, PDF,
  and conversation handlers all go through — the conversation path
  inherits the protection (the code and parser handlers keep their distinct
  gates: code scans report skipped paths rather than scan issues, and parser
  cleanup keys on incomplete session drains rather than scan issues), and a
  complete scan still cleans up as before.
- **fix(source): unreadable parser overrides warn instead of silently
  falling back**: an override file (or the whole override directory) that
  exists but cannot be read now prints a `WARN:` line and falls back to the
  embedded schema, instead of silently masquerading as it; a missing
  override stays silent as before. When the override directory itself is
  shadowed by a plain file, `List` warns once for that root cause instead
  of once per embedded schema; genuinely unreadable override files in a
  real directory still warn per file. The same single WARN now also covers
  a plain file at any ancestor of the override directory and a directory
  without execute permission, which previously warned once per schema
  (or, on Windows, not at all).
- **fix(pipeline): stream the async batch pass in bounded segments**: the
  batch embed pass fetched the entire pending set into memory (decoded
  content included) and uploaded it as one provider job, so a fresh index
  over a large corpus pushed RSS into the multi-GB range — and past
  ~100k chunks the single job's result could exceed the client's 256 MiB
  download cap outright. The pass now streams keyset pages like the
  realtime path and flushes a segment (≤2000 chunks, ≤8 MiB of text) per
  provider job, bounding heap to one segment. Failure semantics mirror
  realtime: a deferred pass publishes its saved prefix even when a later
  segment fails, and unsaved chunks stay pending for retry. Text/image
  split, pending accounting, and log lines are unchanged. Follow-ups:
  the `Using Batch API` banner now prints once per pass instead of once
  per segment, and the keyset page size derives from the configured
  `Chunk.MaxSize` so one in-flight page stays within roughly one
  segment's byte budget (unchanged at the default chunk size).
- **fix(pipeline): bound async batch segments by embedding dimension**: the
  segment count bound was dimension-blind, so at >~8000 dims a 2000-chunk
  segment's result payload could exceed the embed client's 256 MiB download
  cap and every segment would fail identically, leaving such a config
  unable to progress. The bound now derives from the configured embedding
  dimensions against the shared `embed.MaxBatchResponseBytes` cap with 2x
  headroom (unchanged at ≤4096 dims; 8192 dims yields 1024 chunks, 16384
  yields 512). The cap constant is exported from `internal/embed` so the
  pipeline bound and the download limit share one source of truth.
- **fix(indexer): propagate cancellation swallowed on a handler's last
  file**: per-file failures (skip check, extract, upsert) are recorded and
  the loop continues, with cancellation only detected at the top of the
  next iteration — so a cancel landing during the last file's operation
  was recorded as a spurious `persistence` failure and the handler
  returned success. Every handler loop (markdown, images, PDF, documents,
  code, conversations, parser definitions) now re-checks the context
  after a per-file error and returns the context error directly; the
  failed file's hash is never updated, so the next sync retries it. The
  markdown orphan-cleanup error also regains its distinct
  `cleanup markdown documents` wording.
- **fix(store): stamp vector-index generation at publish time**: the HNSW
  manifest generation was recomputed from SQLite at `Close`/`Flush` time, so
  any DB↔graph drift that began and ended before the flush (failed deferred
  publish, partial eager add, failed restore sync) was certified current and
  the stale graph survived recovery. The generation is now provenance: the
  full sync captures it during its scan and publishes it atomically with the
  graph, every unreconciled mutation (persist, purge, bare add/clear,
  embedded insert, restore) invalidates it to unproven, incremental sync
  re-establishes it only when it provably reconciled graph and DB, flush
  stamps whatever provenance the graph carries, and recovery rebuilds from
  unproven. Manifest version bumps 2→3, so pre-fix manifests rebuild once on
  upgrade. The empty-DB generation (`sha256("")`) is proven-empty and does
  not rebuild on every open.
- **fix(indexer): unify skip-check failures to continue-and-count**: a
  failed hash-skip load aborted the whole sync pass (discarding the
  report and skipping embedding) in the markdown, image, and PDF handlers,
  while documents/code/conversations recorded the file and continued;
  documents also failed silently without a WARN line. Every handler now
  records a per-file `persistence` failure and continues, and the policy
  is documented on `skipUnchanged`. The documents loop also gained the
  per-file context-cancellation check the other handlers already had.
- **fix(source): sanitize image prefixes before truncating**: Claude and
  Codex image-cache prefixes truncated the session/conversation id by
  bytes before sanitizing, so a multi-byte rune could be split and the
  surviving prefix depended on byte position rather than rune count. Both
  parsers now share an `imagePrefix` helper that sanitizes first (pure
  ASCII output) and then truncates; UUID/ASCII ids are byte-identical.
- **test: cover main.go in the WARN-prefix guard**: `TestWarnPrefixConvention`
  scanned only `cmd` and `internal`, so a `warning:` spelling in root-level
  `main.go` would have escaped the convention. The guard now includes
  `main.go` and documents the deliberate substring strictness and the
  `third_party/` exclusion.
- **fix(indexer): stop re-fetching the document during conversation sync**:
  the conversation path loaded the existing document for the hash-based
  skip check and then re-ran the same point SELECT before the delta parse.
  `skipUnchanged` now returns the loaded document to every handler, so
  each format pays one fetch per changed file; a missing row still means
  a new file and a load failure still aborts the file with its
  persistence error.
- **refactor(indexer): thread per-operation state through a syncRun**: the
  eight format handlers used to read context, logger, and writer from the
  shared Indexer instance, which the dispatcher re-armed on every sync
  (WithLogger from the caller, WithContext at the sync entry, and a
  WithIndexWriter + WithContext re-injection inside the dispatch bind).
  The per-operation values now travel on a syncRun carried by HandlerDeps,
  built once at the sync entry, so a handler only ever sees its own
  pass's state.
- **refactor(indexer): move report accounting onto the sync run**: warning
  counting, report accumulation, and the last-report accessor lived on
  the Indexer behind a mutex shared with the semantic caches, and callers
  armed the instance logger per operation on top of an explicit log
  parameter. The sync run now owns the whole per-operation surface —
  context, logger, writer, and report — `WithContext`/`WithIndexWriter`/
  `LastReport` are gone, the mutex narrows to the memoized semantic
  provider caches it actually guards, and the sync entry takes the
  caller's logger directly, so the pipeline and the collection service no
  longer re-arm the shared instance. Warn-once semantic resolution
  cadence and WARN accounting are unchanged.
- **refactor(pipeline,app): keep one embedding entrypoint**: running an
  embed pass meant choosing between five exported entry points. The two
  package-level wrappers had no production callers and built their
  pipeline without the constructor's provider normalization, and
  Runtime.EmbedPending gated the vector-index refresh on a flag whose
  only source was a function whose single success return is a literal
  true. The wrappers, the runtime helper, the flag, and the always-true
  bool return are gone; `seek embed` calls the pipeline method directly
  like every other caller.
- **refactor(pipeline,app): count reindex verification through the
  pipeline**: the embedding-rebuild verification re-derived which pending
  chunks the pass should have embedded, one package away from the skip
  rules themselves — a new skip rule would have failed verification on a
  healthy rebuild and triggered the expensive embedding-space restore on
  success. The pipeline now exposes the count under its own mode and
  multimodal rules, and the verification consumes it.
- **fix(extractor,semantic,cmd): bound remote decodes and pin the WARN log
  prefix**: two remote responses were still decoded without a size limit —
  the semantic client's successful `/tag` response and the xberg client's
  `/formats` listing — while the embed clients cap bodies at 64/256 MiB, so
  a misconfigured or hostile endpoint could exhaust memory on the decode
  path. Both are now decoded through a reader bounded at the exact cap (16
  MiB for tag envelopes, 1 MiB for the format listing), far above any
  legitimate answer, with tests pinning the boundary in both clients. A
  repo-level guard test also pins the `WARN:` log-prefix convention, which
  was normalized once but had nothing keeping the `WARNING:`/`warning:`
  spellings from creeping back.
- **fix(cmd): harden unit paths and cover service stop/status on every
  platform**: systemd expands specifiers like `%h` and `%s` in `ExecStart`
  and `append:` paths, so the unit and log path validators now reject
  percent alongside the existing quote and control-character checks. The
  stop and status commands now follow the start command's convention of one
  platform-explicit function per GOOS, which lets the fake-control-tool
  test harness drive the darwin and windows branches — bootout exit-3
  tolerance, schtasks query-as-probe, and the installed-but-not-running
  status report — from any host.
- **fix(tools): give the helper servers xberg's request discipline**: the
  flashrank, embed, and semantic servers buffered every request body in
  full and accepted unbounded document/input lists — xberg_server caps
  uploads at 100 MiB, but the three JSON endpoints had no equivalent. Each
  server now installs a stdlib ASGI body-cap middleware (default 100 MiB,
  per-server env override, advisory Content-Length reject plus an enforced
  byte count so a lying header cannot bypass it) and stops echoing raw
  exception text into 500 responses and the shared tag envelope — details
  go to the server log, responses carry the exception class only. The
  payload caps sit far above what the Go clients send, because a cap the
  client can legitimately exceed fails the request outright rather than
  degrading: flashrank accepts 4,096 documents of 256 KiB and a 64 KiB
  query (the rerank pool is three times the search limit, and the CLI limit
  is unbounded), embed 256 texts of 64 KiB, semantic 512 chunks; the caps
  that scale with the caller's search limit or chunk configuration are
  env-overridable. The semantic service now declares the pydantic 2
  requirement its list-length constraints rely on. The middleware ships
  with stdlib-only tests, and the skill-service mirror is regenerated.
- **fix(source): keep conversation images inside the image cache**: the
  image-cache filename prefix for Claude and Codex transcripts came from
  the session/conversation id with only a length truncation. A codex id is
  transcript content, so an id shaped like a relative path could steer the
  saved image — and the directories its save creates — outside
  `~/.cache/seek/images`. Both parsers now sanitize the truncated prefix to
  filename-safe characters; UUID-style ids produce byte-identical
  filenames, and containment is pinned by tests on both parsers.

- **fix(pipeline): publish saved vectors when a deferred pass is interrupted**:
  a `seek embed --force` run interrupted by Ctrl-C persisted the batches it
  had already re-embedded to SQLite but never published them to the graph —
  and a later incremental sync never repairs IDs already in the graph, so the
  old vectors kept serving until the next forced rebuild. The pass now
  publishes what it saved under a detached context, mirroring the store's
  cancel-proof restore path. The publish is detached whenever a forced pass
  has saved anything, not only once the context is already cancelled: the
  interrupt may just as well land during the pass-final rebuild, which
  honors cancellation and would otherwise be discarded half-built. The
  publish runs to completion — neither a second Ctrl-C nor a plain kill
  skips it — and the candidate graph it swaps in is built off-side, so a
  hard kill mid-rebuild still leaves the old graph untouched. The batch
  branch gets the same treatment, and the keyset streaming loop gains a test
  for the exact-page-multiple termination.

- **refactor(pipeline): name the embedding publish decision in one sink**:
  the force-vs-eager vector-index update choice was a bare bool computed at
  two sites and threaded through eight pipeline signatures alongside the
  store handle. The pass now constructs one `embeddingSink` at the mode
  split — deferred passes persist batches and publish one complete graph at
  pass end, eager passes publish every batch through the store's
  replace-aware operation — and the store exposes the two halves as named
  operations (`PersistChunkEmbeddingsBatchContext` /
  `PublishChunkEmbeddingsBatchContext`) instead of a multiplexing bool.
  Behavior is unchanged; new tests pin eager adds, mixed replace+add
  batches, and the pass-final rebuild on a real vector index.

- **fix(pipeline): publish the vector index after force batch passes**: a
  `seek embed --force --batch` run persisted the re-embedded vectors to
  SQLite while deferring the graph update, then returned without the publish
  step the realtime path runs — vector search silently kept serving the
  pre-force vectors, and no later incremental sync repaired the graph because
  the changed IDs were already present in it. The batch branch now finishes
  with the same index sync as realtime (full rebuild under force, incremental
  top-up otherwise), pinned by an end-to-end test over a real vector index.
  A forced realtime pass that fails after saving some batches now publishes
  those batches too, for the same reason: nothing later repairs them.
- **fix(indexer): report conversation images that fail to materialize**:
  images in Claude/Codex transcripts that could not be decoded or saved were
  dropped silently, so a corrupted transcript indexed as if nothing were
  missing. Those drops now surface as one aggregated `WARN:` per transcript
  (with the offending line) plus a structured report entry; the transcript
  itself still indexes and is not counted as failed. Both parsers also
  report an image they can only reference — a Codex `input_image` that is not
  a data URI, a Claude image whose source is not inline base64 — and the
  summary lists at most five reasons behind the exact dropped count.
- **fix(cmd): validate the service log path like the binary path**: the
  systemd and launchd unit templates interpolate the log file verbatim, so
  installing with a `HOME` containing control characters, quotes, or XML
  specials now fails at install time with a clear error instead of writing a
  broken unit. The launchd plist now also escapes the binary path, so one
  containing `& < >` yields a valid document.

- **refactor(store): one shared pending-chunk fetch path**: the store-wide,
  type-scoped, and collection-scoped pending-chunk fetches now share a single
  SELECT list, scanner, and WHERE builder, so the column order and text
  decoding cannot drift between the full fetch and the keyset pages. The
  post-reset reindex verification counts the pending set instead of decoding
  every pending chunk with full content — the same classification, without
  materializing the whole corpus. The test-only single-chunk embedding
  wrapper is gone, the zero vector-space kind is named
  (`VectorSpaceUnknown`) so a failed gate evaluation can no longer be misread
  as the claimable no-profile state, and the streaming embed pass relies on
  its up-front VL capability gate instead of unreachable per-page re-checks.

- **chore(build): build on Go 1.27.5**: picks up the four standard-library
  fixes the vulnerability scan gates on (GO-2026-7038 encoding/json memory
  consumption, GO-2026-7049/7051/7052 net/http), keeping `GOTOOLCHAIN` in
  the test and release workflows matched to `go.mod`. The release script's
  gate now reads its toolchain pin from `go.mod` instead of hardcoding one
  (the stale pin refused to run against the bumped module), the README badge
  and `CONTRIBUTING.md` follow, and a guard test fails on any future pin
  that drifts from the `go` directive.

## [0.6.13] - 2026-12-05

- **refactor(store): resolve the vector-space gate through one shared decision**: the
  stored-vs-config embedding-profile comparison and its empty-index exemption were
  re-derived at five call sites (profile claim, vector-search fail-fast, reindex
  reset/clear guard, HNSW manifest cross-validation); they now all branch on a single
  `EvaluateVectorSpace` decision. Behavior is unchanged — including every refusal
  message — and the remediation command is pinned by one shared constant used by
  `seek status` and `seek doctor` too.
- **chore: audit hygiene follow-ups (2026-12-05)**: unify the `WARN:` warning
  prefix (`seek advanced parsers` warned as lowercase `warning:`; the pipeline
  image-skip line already emitted `WARN:`), preserve both error chains when
  embedding-space restore or compatible-index creation fails (the secondary
  error was chained with `%v`, invisible to `errors.Is`/`As`), extract one
  per-file failure helper in the conversation sync loop
  (behavior-preserving dedup of eight identical warn+record blocks), make two
  environment-dependent tests deterministic (the `SEEK_TEST_API_KEY`
  ambient-key skip is pinned via `t.Setenv`; the SQLite parserdef fixture now
  uses fixed sub-second timestamps and fails loudly instead of skipping), and
  document `$EDITOR`/`$VISUAL` for `seek config --edit` (README) plus the
  root-only `.gitignore` limitation (docs/extractors.md).
- **perf(pipeline): stream pending chunks in keyset pages during realtime/VL
  embedding**: the realtime and VL passes materialized every pending chunk
  with full content in one slice before embedding (~1 GB+ of chunk text at 1M
  pending chunks). They now fetch keyset-paginated pages of 500
  (`GetChunksWithoutEmbeddingPageContext`) mirrored by an exact
  `CountChunksWithoutEmbeddingContext`, so a large backlog streams through
  the embed batches instead of loading into memory. Batch mode keeps the
  full fetch (the async provider batch uploads the whole input set by
  design) and now rejects multimodal models before fetching, even when
  nothing is pending. Progress lines are now pass-cumulative and stay exact
  across pages.
- **refactor(search): remove the unused FST autocomplete implementation**: the
  vellum-based `internal/search/autocomplete.go` module (and its tests) had no
  production callers — autocomplete in both the CLI and MCP runs through
  `store.AutocompleteTerms` over the FTS vocab table. Removing it drops the
  `blevesearch/vellum` dependency entirely. No user-visible behavior changes.
- **fix(mcp): cap the context expansion radius at 50 chunks**: `seek_search`'s
  `context` argument (and `seek search --context`) now clamps to 50
  surrounding chunks, bounding one response's expansion to
  limit × 101 chunk fetches. It was the last unbounded input on the MCP
  surface — `limit` and the autocomplete max were already capped.

## [0.6.12] - 2026-11-24

- **fix(store): batch HNSW result fetches and bound linear-scan memory**:
  vector search with a large `-l` plus filters could build one `IN (...)`
  holding more IDs than SQLite's parameter limit; the fetch now batches IDs
  in groups of 500 while preserving HNSW result order. The linear backend now
  keeps only the top-K candidates in a bounded min-heap instead of
  materializing and sorting every embedding row.
- **fix(store): preserve document titles on empty-title appends and report all restore errors**:
  appending chunks with an empty title no longer clears `documents.title`
  while leaving the FTS title intact, keeping both tables in sync. Embedding
  rollback now attempts every restore and joins all failures instead of
  reporting only the first one.
- **fix(parserdef): surface window-format drift instead of silently skipping turns**:
  a JSONL sliding-window line missing its offset (or whose messages path is not an
  array) now records a session error in the sync report and withholds the mtime
  cursor, so the file is re-scanned once the producer's format is fixed instead of
  being checkpointed as complete with its drifted turns permanently unindexed.
  Drift is a per-session error, so it no longer suppresses orphan cleanup for the
  collection — only a scan that failed to enumerate a whole file or database does.
- **fix(indexer): skip conversations by content hash, not mtime alone**: Claude and
  Codex scan entries now carry a content hash; an in-place edit that preserves the
  timestamp is re-indexed, unchanged files are still skipped, and appended chunks
  are re-enriched over the whole conversation so their semantic fast fields and
  fingerprint stay current.
- **fix(indexer): distinguish a failed semantic-backfill health check from an empty backlog**:
  `BackfillReport` now flags the degraded no-op, and `seek collection reindex
  --semantic-only` prints an explicit "service unavailable" line so scripts and
  users can tell it apart from a successful 0/0/0 pass. The flag is now also set
  when no provider resolves because the service was down, not just when a
  resolved provider's health check fails. No documents are written on either
  no-op path.
- **fix(search): match shorter non-prefix stems and reject unanswerable OR queries**:
  `AnalyzeForQuery` expanded any stem shorter than the token into a `stem*`
  wildcard, but the unstemmed unicode61 index stores the surface form — so
  English `dying`/`lying`/`tying` (stems `die`/`lie`/`tie`) matched nothing.
  Wildcard expansion now requires a genuine prefix; irregular stems fall back
  to the surface token (Turkish `kitabı` now self-matches, while prefix stems
  like `kitaplar`→`kitap*` still expand). Separately, `go OR NOT rust` used to
  silently drop the NOT branch; FTS5 cannot express a negative-only OR branch,
  so translation now fails with `ErrPureNegation`, surfaced in lex and hybrid
  search instead of quietly returning just `go`. The same guard now covers a
  bare `NOT rust` (and `NOT a AND NOT b`), which previously produced an opaque
  FTS5 syntax error that hybrid search masked with vector-only results.
- **fix(search): reject unknown `--chunk-type` values**: values other than
  `text`/`image` (case-insensitive) silently became the text filter, hiding
  typos like `--chunk-type video`. Unknown values now error with the supported
  list; an empty value still means no chunk-type filter.
- **fix(embed): bound batch HTTP responses and VL image payloads**: the async
  batch upload/create/poll/download success paths now cap response bodies at
  256 MiB with an explicit error instead of buffering unbounded data, and the
  result download parses JSONL with a buffered scanner rather than splitting a
  full-body string. Image data URIs reject files over 100 MiB and in-flight
  encoding is slot-bounded across workers (#223). The retained batch size is
  capped at the four in-flight encoding slots (below the five-image default),
  trading ~25% more embed calls for a fixed data-URI memory ceiling.
- **fix(xberg): cap document upload size**: the optional xberg extract server
  rejects uploads over 100 MiB (configurable via `XBERG_MAX_UPLOAD_BYTES`) with
  HTTP 413, counting bytes as they are streamed into a spooled temp file rather
  than trusting `Content-Length`, and passes the file object directly to the
  parsers (#224).
- **fix(hooks): uninstall only the requested target's hook**: when two seek
  targets shared one matcher entry, uninstall used the broad seek matcher and
  removed the first seek command regardless of target. Uninstall now prefers
  the target-specific matcher and keeps the broad matcher only for legacy
  commands. The fallback now skips another target's command, so uninstalling a
  target that is not installed no longer deletes a different target's hook or
  claims success.
- **fix(hooks): collision-resistant settings backups with bounded retention**:
  backup names used a second-resolution timestamp, so two processes could
  clobber each other's snapshot. Names now include nanoseconds and the PID,
  and only the five newest backups per settings file are kept.
- **fix(service): validate binary paths on every platform**: control characters
  in the resolved seek binary were only rejected for Windows Task Scheduler;
  systemd and launchd definitions embedded them verbatim. One validator now
  runs in `seekBinary()` before any service definition is generated.
- **fix(cli/mcp): apply `--context` expansion on the `seek search --json` path**:
  JSON output previously skipped `expandContext` while MCP `seek_search`
  applied it, so the two surfaces disagreed on chunk content and line spans for
  the same query. Both now expand after `EnrichContent`; a parity test drives
  the real JSON path with `-C 1` and asserts identical, genuinely widened spans.
- **fix(mcp): cap `seek_autocomplete`'s `max` at 100**: large values were
  forwarded uncapped, letting a client force the whole FTS vocabulary to be
  materialized. The cap now mirrors the `seek_search` result cap; the CLI's
  `seek search --autocomplete` uses the same shared clamp.
- **fix(cli): sort aggregation keys before human rendering**: Go map iteration
  produced nondeterministic section order in `seek search --aggs`; specs are
  now sorted, with a regression test pinning stable output.
- **fix(sync): emit nothing on a missing-collection failure**: in JSON mode
  `seek sync <missing> --json` wrote a success-shaped `[]` to stdout before
  returning the not-found error; the check now runs before any emission.
- **ci(release): harden the release gate and manual-dispatch safety**:
  `make test` now sets `CGO_ENABLED=1` so the cgo SQLite/FTS5 tests pass under
  a cgo-disabled ambient environment. The release gate (both
  `.github/workflows/release.yml` and `scripts/release.sh`) now runs the same
  checks as `test.yml` — the pinned `govulncheck` vulnerability scan and the
  stale-command check — and uses the canonical `gofmt` scope including
  `third_party`. Release permissions are least-privilege (`contents: read`
  globally, `contents: write` only on `publish`). Manual `workflow_dispatch`
  now takes an explicit `version`, defaults to a draft/pre-release, feeds that
  version into both the binary and the release tag, and cannot publish a
  mis-tagged dev build. Dispatched versions are validated as semver before any
  artifact is built.

## [0.6.11] - 2026-11-23

- **fix(release): pin linux-amd64 release build to ubuntu-24.04 runner**:
  the `v0.6.10` release binary was built on the floating `ubuntu-latest`
  runner, which has drifted to Ubuntu 26.04 (glibc 2.43); the resulting
  binary requires `GLIBC_2.43` and failed to start on hosts with older glibc
  (e.g. Debian 13 / glibc 2.41), causing the installer smoke test to roll back
  the install. The release workflow now pins the linux-amd64 build to the
  stable `ubuntu-24.04` runner (glibc 2.39), keeping released binaries
  installable across a wider Linux population.

## [0.6.10] - 2026-11-23

- **fix(indexer): route every per-file failure into `SyncReport.Errors`**:
  the parser sync's index-write failures, the PDF handler's extraction
  failures, and five conversation-sync failure paths (document lookup, line
  count, parse, base-seq lookup, index write) only warned and bumped the
  `failed` counter — the failing path never reached the machine-readable
  `SyncReport.Errors` (PR #209 covered the other handlers; these were missed).
  Tests pin the parser, PDF, and conversation paths.
- **fix(store): one chunk-text decode policy behind `decodeChunkText`**:
  the seven chunk-read paths (chunk listings, surrounding context, FTS
  rebuild, vector scan, `GetChunkContent`) each hand-rolled their own zstd
  fallback with divergent error semantics. They now share one seam: a corrupt
  zstd blob falls back to the raw `content` column when it survived (the
  write path always stores plaintext alongside the blob), and fails loudly
  only when both are unusable. The five paths that previously propagated the
  decompress error now also recover via the raw column — a rare-path behavior
  change that turns query failures into correct results.
- **test(pipeline): cover the Sync orchestration seam**:
  `Pipeline.Sync` (nil-guard, indexer handoff, CollectionID defaulting, the
  `SkipEmbed` short-circuit, and error/report propagation from the embed
  handoff) had no direct tests; new tests pin the orchestration seam with the
  existing real-Store + mock-provider harness (audit T4).
- **fix(store): batch the restore-time document purge; pin the embedding-space restore invariants**:
  `RestoreEmbeddingSpace` deleted documents absent from the backup with a single
  `NOT IN (...)` holding one host parameter per document, which exceeds SQLite's
  parameter limit on large corpora; the purge is now a streamed ID scan deleted
  in 500-ID batches like every other multi-ID store operation. New restore-path
  tests pin the profile-row revert, the rollback-on-chunk-FK-failure invariant,
  the empty-backup full clear, and the compatible-index fallback — the
  invariants the planned spool-to-temp-file backup redesign (audit P1) must
  preserve (audit T5).
- **fix(store): refuse the unsafe coder/hnsw per-id `Delete`; purge deleted chunk vectors eagerly where the backend allows it**:
  probing coder/hnsw v0.6.1 showed `Graph.Delete` leaves the graph corrupted —
  `Search` still returns the deleted node afterwards and later searches panic
  with a nil dereference nondeterministically (map iteration order; reproducible
  even on 10+ node graphs). `hnswIndex.Delete` now refuses with
  `ErrVectorDeleteUnsupported` instead of silently corrupting the graph, and the
  `Len()>dbCount` full-rebuild heuristic remains the HNSW purge path. The linear
  backend supports safe per-id deletes: document/orphan/collection deletions and
  per-document replace writes now purge matching vector entries inside the
  delete transaction, so a deleted chunk can no longer displace live search
  results until the next sync. Contract tests pin both behaviors (audit T6).
- **fix(indexer): surface skip-check persistence failures instead of silently re-indexing**:
  `skipUnchanged` treated a document-load error the same as "file is new",
  so a transient DB failure silently degraded every file to a full re-index
  (including re-embedding). Missing rows (genuinely new documents) still
  re-index; other load errors now abort the file as a recorded persistence
  failure, matching the documented skip policy.
- **refactor(indexer): one `resolveDesired` helper owns the semantic fingerprint derivation**:
  `RecordBackfillCurrent`, `RecordBackfillError`, and `desiredFingerprint`
  each duplicated the basis-resolve error wrapping and the identity/content
  hash assembly; the invariants now exist exactly once.
- **test(config): pin the hosted/local/ollama provider classification**:
  `DetectProviderKind` (which feeds the persisted embedding profile and
  async-batch eligibility) and `isLocalEndpoint` (the loopback/localhost
  security stance) are now covered by table tests, including lookalike-host
  and hosts-file-spoofing cases.

- **fix(add): refuse `--backend xberg` under offline_only before creating the
  collection** — `seek add --backend xberg` used to print a WARN, degrade to
  the builtin extractor, and still persist a collection row whose backend is
  xberg; every later `seek sync` of that collection then failed permanently.
  The refusal is now a deterministic pre-flight (`BackendRefusal`) that aborts
  the add before any row is created, while a transiently down xberg service
  still lets the collection be created and the failure surface from sync.
- **refactor(indexer): one extractor precedence chain** — the `--backend`
  override is now an `ExtractorResolver` (`NewOverrideResolver`, lazy + cached)
  instead of a separate `Indexer.WithExtractor` mutable field, so the flag →
  collection → config precedence lives in one resolver seam rather than three
  implementations; `WithExtractor` is removed.
- **fix(uninstall): warn when the systemd timer disable or daemon-reload fails**:
  `seek uninstall` silently ignored `systemctl --user disable --now` and
  `daemon-reload` failures on Linux, leaving an active timer behind without a
  warning. Both now report `WARN:` like the darwin and windows branches.
- **security(deps): bump github.com/klauspost/compress to v1.20.5 (GO-2026-6865)
  and add govulncheck to CI**: govulncheck found a reachable panic on two-block
  zstd frames (via `store.Compress`) in v1.19.2; the dependency is bumped past
  the fix and the CI quality gate now runs `govulncheck ./...` so future
  reachable vulnerabilities fail the build.
- **refactor(indexer): one semantic state recorder owns fingerprint persistence**:
  the sync and backfill paths each hand-assembled the same 7-argument
  `UpdateSemanticState` write (five call sites) with two differently-implemented
  basis caches; the new `semanticStateRecorder` owns the write-side decision
  table (Current/Stale/Error transitions), the nil-vs-empty merge contract, and
  the lazy, memoized enrichment-identity resolution once. Persisted
  fingerprints, statuses, and warning cadence are byte-identical; new
  decision-table tests pin the recorder's branches.
- **refactor(app): one shared nil-dependency guard for both services**: the
  two "mirroring" `requireDeps` copies (Add/Collection services) collapse
  into a shared `depView`/`notConfigured` helper; error messages are
  byte-identical (pinned by guards_test).
- **refactor(embed): route the batch-download warning through a WarnLogger seam**:
  the partial-failure summary emitted during async batch downloads was the
  only remaining stdlib-`log` site in library code (timestamped and
  un-silenceable); it now flows through the caller's logger (pipeline passes
  its own quiet-aware logger), and a nil logger discards it.
- **fix(indexer): every file handler records persistence failures in the sync report**:
  markdown, code, image, and PDF syncs only warned and bumped the failed
  counter when a document write failed, so the machine-readable
  `SyncReport.Errors` lost the failing path (only the documents handler kept
  it); all five file handlers now record `{path, kind: persistence, error}`.
  The PDF summary line also says "unchanged" like the other handlers.
- **refactor(embed): make context-native cancellation the required embed capability**:
  the six embed capability interfaces (`QueryEmbedder`, `VLQueryEmbedder`,
  `DocumentEmbedder`, `BatchEmbedder`, `VLTextBatcher`, `VLImageBatcher`) now
  take a `context.Context` as part of their method set and the six `Context*`
  variant aliases plus the non-Context fallback methods are deleted. The
  pipeline's four and search's two type-assertion fallback branches collapse
  to direct cancellable calls; behavior is unchanged for real providers.
- **security(embed): cap the HTTP success-path response body at 64 MiB**:
  `postJSON` now bounds 200 responses with an explicit limit error instead of
  buffering arbitrarily large provider responses into memory (the error path
  was already capped at 2 KiB). Bounded realtime/VL batch shapes leave >3x
  headroom; the async batch-result download is deliberately uncapped since
  legitimate batch results are unbounded.
- **refactor(store): one batched pending-embedding loader for vector syncs**:
  full and incremental vector-index sync shared a duplicated
  scan→decode→insert loop; the new `drainPendingEmbeddings`/
  `addPendingEmbeddings` helpers own the "cursor closed before CPU work"
  invariant once, and keyset pagination now advances even through
  all-empty-blob batches.
- **fix(indexer): unchanged image and PDF documents now refresh their stored
  mtime on skip** — the image and PDF handlers performed the content-hash skip
  check without the mtime bump that markdown, code, and documents handlers
  apply; all five file handlers now share one `skipUnchanged` policy.

## [0.6.9] - 2026-11-17

- **fix(defaults): make config the single source of truth for engine defaults**:
  chunk size/overlap are seeded from config and reported in bytes (not
  characters); RRF k, compression level, HNSW `ef_search`, aggregation bucket
  limit, VL batch sizes, and the `auth login` dimensions prompt now reference
  the config-owned values instead of duplicated literals. The engine-local
  `search.DefaultLimit` fallback now matches the documented default of 10 —
  direct `Engine` callers that omit a limit previously received 20.

## [0.6.8] - 2026-11-14

- **refactor(pipeline): remove the last non-Context shims** (fixes #189
  fully): `embedVLText`, `embedVLImages`, and `embedRealtime` had only test
  callers; the three test call sites now call the `*Context` variants with
  `context.Background()` and the wrappers are deleted.
- **refactor(store): remove test-only non-Context shims** (fixes part of
  #189): the 11 remaining delegating wrappers (`SyncVectorIndex`,
  `SearchVector`, `UpdateChunkEmbedding`, `GetChunksWithoutEmbedding`,
  `GetChunksWithoutEmbeddingForCollectionType`, `GetDocument`,
  `ListDocumentPaths`, `DeleteDocument`, `UpdateDocumentContentHash`,
  `UpsertFTS`, `SearchFTS`) are deleted — a full caller audit confirmed zero
  production callers (the search engine reaches the store through the
  `internal/app` `SearchRepository` adapter, which calls the `*Context`
  variants). All ~280 test call sites now call the `*Context` methods with
  `context.Background()` directly.
- **refactor(pipeline): one shared embeddings→persist path**
  (`internal/pipeline/pipeline.go`): the four near-identical "iterate
  embeddings → build `ChunkEmbeddingUpdate` → `UpdateChunkEmbeddingsBatchContext`
  → count/log" loops (`updateTextEmbeddings`, the VL image callback, the
  `embedBatchContext` tail, the `embedRealtimeContext` tail) now call one
  `persistEmbeddingBatch` helper that maps batch positions to chunk indices
  and owns the cancellation check — fixing the missing `ctx.Err()` guard in
  the `embedBatchContext` persist loop, which could write to the store even
  after the context was canceled.
- **refactor(app): unified nil-dependency guards**
  (`internal/app/collection.go`, `internal/app/add.go`): both collection
  services now use a canonical `requireDeps` guard — every exported method
  checks exactly the dependencies it uses and one uniform "not configured"
  error names what is missing, replacing the per-method "store is nil" vs
  "not configured" drift. `ReindexAll` previously had no nil-dependency guard
  at all; it now refuses on a missing store/pipeline like `Reindex`.
- **refactor(cmd): one collection-listing path**
  (`cmd/status.go`, `cmd/mcp.go`): `seek status` and the MCP `seek_status`
  tool no longer run their own N+1 `ListCollections` + per-collection
  `CountDocuments`/`CountChunks` loops; both route through
  `CollectionService.List` (a single `CollectionDetails` store query), the
  same path `seek collection list` already uses.

- **refactor(config): break the internal/store → internal/embed import**
  (#190): `ProviderKind` and `DetectProviderKind` (pure endpoint
  classification) moved from `internal/embed/factory.go` to
  `internal/config/providerkind.go` — a leaf package both embed and store
  already import — with `embed` re-exporting them so the capability surface
  is unchanged. `internal/store` no longer imports `internal/embed`; the
  layering test now pins the rule ("store must not import embed").
- **docs(chunk): size budgets are bytes, not chars**
  (`internal/chunk/chunk.go`): `DefaultMaxChunkSize`/`DefaultOverlap` were
  commented as "chars" while every measurement is byte-based (`len` /
  `strings.Builder.Len`). The units documentation is now corrected — multibyte
  content produces chunks with fewer *characters* than the byte budget, never
  over-budget ones (the "~3x overflow" mechanism in issue #192 does not
  exist; the direction is inverted).
- **search: NEAR parser rejects unclosed and malformed proximity**
  (`internal/search/query.go`): `NEAR(a b` without a closing parenthesis is now
  a parse error instead of silently becoming a NEAR search, and a non-numeric
  or overflowing final proximity value is rejected at parse time
  (`strconv.Atoi`) rather than silently wrapping. Removed the hand-rolled
  overflow-prone `atoi`.
- **remove dead code**: unused `withLockEnv` (which also mutated the caller's
  backing array via `env[:0]`), unused `updateEmbedding` in `internal/pipeline`,
  and the never-referenced `ErrParse` sentinel in `internal/search`.
- **refactor(app): one shared reindex protocol**
  (`internal/app/collection.go`): `Reindex` and `ReindexAll` no longer carry
  parallel copies of the destructive embedding-space protocol (backup →
  profile clear → forced sync → rebuild-completeness verification → restore on
  failure). A single `reindexCollections` runs it over a collection list; the
  two entry points differ only in the list and the store-global-profile guard
  (`checkOthers`). Behavior-preserving; existing `internal/app` tests constrain
  the refactor.

- **bench: Lucene negation support + local-only report**
  (`internal/bench`, `third_party/search-benchmark-game`): `GameQueryToFTS5` now
  translates Lucene negation clauses (`+python -snake`) to FTS5 `NOT` (positive
  group parenthesized; FTS5 binds NOT tighter than OR), taking the full run from
  943/962 answered to 962/962. `make fetch-engines` downloads external engines
  from the pinned upstream commit for same-machine measurement (verified
  protocol-correct: tantivy-0.22; unsuitable documented: bleve-0.8.0-scorch
  returns 0 for phrases, bluge-0.2.2 implements only TOP_10). `seek bench
  report` now renders **only the engines measured in the local run** — one
  machine, one harness run, directly comparable columns; the published AWS
  numbers are never mixed into the tables (cross-hardware comparison was
  meaningless), and the hit-count agreement reference is the local
  `--reference` engine (default tantivy-0.22): **100.0% on all five commands**.
  Committed `docs/benchmarks.md` carries the same-hardware tantivy-0.22 vs
  seek tables.

- **search-benchmark-game bridge** (`seek bench`, `internal/bench`,
  `third_party/search-benchmark-game`): seek now participates in the harness behind
  tantivy-search.github.io/bench — `seek bench index` bulk-loads the game's
  Wikipedia corpus JSONL, `seek bench serve` answers its COUNT/TOP_K/TOP_K_COUNT
  line protocol via real FTS5 BM25 search, and `seek bench report` merges seek's
  `results.json` with the published numbers into `docs/benchmarks.md` (per-query
  minima tables, per-tag breakdowns, hit-count agreement) and a merged
  site-viewer-compatible `docs/bench/results.json`. New store seams:
  `CountFTSMatching` and batched `UpsertAndReplaceIndexBatchContext` (500-doc
  transactions). The vendored MIT harness fork carries documented patches
  (env-overridable warmup/iterations, engine/path validation, UNSUPPORTED key fix);
  run the pipeline manually per `third_party/search-benchmark-game/README.md`.

## [0.6.7] - 2026-11-01

- docs: refresh seek skill — canonical `--type`/`--agent` add selectors, `seek hooks doctor`,
  and command coverage for `seek mcp`/`fields`/`doctor`/`uninstall`; correct default
  `max_tokens`, chunk size/overlap, and filter/query-syntax/service reference details.

- **Shared embedding HTTP envelope** (`internal/embed`): the OpenAI-compatible request/response
  envelope (marshal → POST → Bearer → capped error body → unmarshal → provider-error check) and
  embedding reordering now live in one place behind the text, VL, OCR, and rerank clients. Loopback
  endpoints get proxy/redirect isolation for every client (previously OCR-only), while OCR keeps its
  unconditional never-follow-redirects policy on remote endpoints too; OCR errors use the
  shared `ocr API <status>` format, and an empty API key no longer sends a degenerate `Bearer `
  header.

### Security

- **Windows service task creation** (`cmd`): quote and escape the resolved binary path using
  `CommandLineToArgvW` rules, and reject paths containing control characters before calling
  `schtasks`.

### Performance

- **Code block splitting** (`internal/chunk`): iterate blocks via `strings.Index` with conditional
  CRLF normalization instead of `strings.Split` + `strings.ReplaceAll`, halving allocations
  (2 → 1 alloc/op).

- **Fast-field text decoding** (`internal/store`): fast-path quote-delimited backslash-free
  values in `decodeFastFieldText`, returning the interior bytes directly instead of paying
  `json.Unmarshal` allocations per row.

- **FastField batch retrieval chunking** (`internal/store`): batch `FastFieldStore.BatchGetContext`
  queries in chunks of 500 using `sqlPlaceholders` to prevent SQLite parameter limits and avoid
  N+1 query overhead on large document sets.

- **Store IN-clause construction** (`internal/store`): replace per-query placeholder slices and
  joins with a shared precomputed helper across vector, chunk, FTS, fast-field, semantic,
  document, and profile queries.
- **Full vector index rebuild** (`internal/store`): read embeddings in bounded batches and close
  the SQLite cursor before decoding and graph insertion, keeping memory flat on large indexes.
- **Markdown header splitting** (`internal/chunk`): slice sections directly from the source
  instead of building a line slice and per-section builders.

### Tests

- Cover `FilterSet.Items` copy semantics, semantic config effective getters, orphan cleanup
  partial/full purges, full vector-sync batch boundaries, `splitByHeaders` section slicing, and
  chunked fast-field batch retrieval across multi-batch boundaries.

## [0.6.6] - 2026-10-24

### Fixed

- Filter code boilerplate from semantic keyphrases while preserving meaningful identifiers and Turkish text;
  merge native and semantic tags case-insensitively while retaining the first spelling.

## [0.6.5] - 2026-10-23

### Fixed

- **Codex and Claude plugin manifests validation and consistency** (`.codex-plugin`, `.claude-plugin`, `plugin.json`):
  add native `.codex-plugin/plugin.json` manifest, add official schema declarations to Claude Code manifests,
  configure relative marketplace source for local/cloned setups, and extend release automation and
  `TestReleaseVersionConsistency` to prevent drift across all plugin manifests.
- **Bounded terms aggregations** (`internal/search`, `internal/store`, `internal/app`, `cmd`): terms aggregations
  are now bounded by default to 10 buckets (configurable via `aggregations.default_bucket_limit`) with an optional
  syntax override (e.g. `tags:terms:50`), keeping text, JSON, and MCP results consistent.

## [0.6.4] - 2026-10-21

### Performance

- **Token analysis slice pre-allocation and ASCII fast-path** (`internal/search`): `AnalyzeToken`
  pre-allocates slice capacity and adds an ASCII fast-path for non-stemmed single-token queries.
- **Batched DDL during Store initialization** (`internal/store`): `initCoreSchema` executes
  core table and index DDL statements as batched DDL rather than one statement per query.
- **Batched missing chunk embedding queries** (`internal/store`): incremental vector index sync
  batches chunk ID lookups in chunks of 500 when querying missing embeddings.

### Fixed

- **Claude plugin version drift** (`.claude-plugin`): synchronize `.claude-plugin/plugin.json`
  with the release version, update `scripts/release.sh` to bump both plugin manifests, and
  extend `TestReleaseVersionConsistency` to guard both manifests against version drift.

### Refactored

- **Remove deprecated RRFk constant** (`internal/search`): removed unused deprecated `RRFk` constant.
- **Extract parser row format string constant** (`cmd`): extracted `parserRowFmt` format string constant.

### Tests

- **Test coverage expansion** (`internal/indexer`, `internal/source`, `internal/extractor`):
  added unit test suites for indexer constructors, Codex file parsing with image context,
  conversation text formatting, and builtin/xberg extractor constructors and health checks.

## [0.6.3] - 2026-10-18

### Performance

- **Query tokenization and analyzer allocations** (`internal/search`): `TokenizeQuery`
  pre-sizes its result slice, `analyzeText` avoids a redundant append when the
  analyzer leaves the token unchanged, and `rrfFusion` pre-allocates its
  contribution slice. Query results are unchanged.
- **Line number assignment pre-trimming** (`internal/chunk`): `AssignLineNumbers`
  trims each line once up front and reuses the trimmed value for both span
  calculation and chunk content, instead of trimming repeatedly. Output spans
  are unchanged.

### Documentation

- **Docs audit and restructure** (`docs/`): documentation reorganized and
  improved across the wiki.

## [0.6.2] - 2026-10-15

### Performance

- **Line number assignment line scanning** (`internal/chunk`): `AssignLineNumbers`
  scans newlines with pre-allocated `lineSpan` byte offsets and `strings.IndexByte`
  instead of `strings.Split`, avoiding slice-of-strings allocations during line-span
  calculation on multi-chunk documents (~19% faster on `BenchmarkAssignLineNumbers`).
  Output spans are unchanged.

- **Parserdef variant text assembly** (`internal/source/parserdef`): the custom
  string-concatenation helper (`joinStrings`) in `extractVariantText` was
  replaced with `strings.Join`, which sizes its output buffer once and avoids
  the repeated realloc-and-copy growth of `+=` in a loop. Output is unchanged —
  parts are still newline-joined verbatim.
- **Chunk embedding batch updates** (`internal/store`): previous chunk
  embeddings for a batch update are read with grouped `IN (...)` lookups capped
  at 500 ids per query instead of one query per chunk, keeping SQLite's
  variable limit well clear on large re-embedding runs. Embeddings land
  unchanged — only the read path is batched.
- **Code chunker line scanning** (`internal/chunk`): `splitCodeTopLevel` scans
  newlines with `strings.IndexByte` instead of `strings.Split`, dropping the
  per-file `[]string` header slice (~10% fewer bytes allocated on
  `BenchmarkChunkCode`). Chunk output is unchanged — trailing newlines are
  already trimmed before any length decision.
- **Code chunker top-level split** (`internal/chunk`): `splitCodeTopLevel` now
  slices `content[blockStart:lineStart]` in place instead of accumulating
  per-line `strings.Builder` writes, and `ChunkCode` pre-sizes its result with
  `make([]Chunk, 0, len(rawBlocks))`; the shared `tailOverlap` helper replaces
  the double-reverse line shuffling (and drops the parallel `currentLines`
  slice) when carrying overlap tails between chunks. Chunk output is unchanged,
  guarded by the existing chunker tests and benchmarks.
- **Agent hook target matching** (`internal/agenthooks`): the target-hook regex
  cache is keyed by a comparable `(agent, context, background)` struct instead
  of a formatted pattern string, so cache hits allocate nothing
  (`BenchmarkIsTargetSeekHookCommand`: 513 B/op → 0 B/op). Follow-up to the
  0.6.1 memoization.
- **Fast-field membership token splitting** (`internal/store`):
  `splitMembershipTokens` scans comma-joined values with `strings.IndexByte`
  instead of `strings.Split`, skipping the intermediate `[]string` allocation
  for every decoded multi-value field (with a benchmark). Tokens land unchanged.

### Tests

- A root-package guard (`TestReleaseVersionConsistency`) pins the version
  surfaces together: `plugin.json` must equal the newest released CHANGELOG
  heading, and the CHANGELOG must open with exactly one `[Unreleased]` section.

## [0.6.1] - 2026-10-09

### Fixed

- **Keyword search dropped English words whose Porter stem is not a prefix** (issue #98): in the default (`parsed`) query mode the analyzer expanded every differing stem into a `stem*` FTS5 prefix. The index is unstemmed (`unicode61`), so a same-length rewrite such as `body`→`bodi` became the unmatchable `bodi*`, silently returning no results for `body`, `city`, `study`, and their inflections. `AnalyzeForQuery` now only expands when the stem is a genuine prefix of the surface token (or shorter, preserving Turkish root reconstruction like `kitabı`→`kitap`); otherwise it falls back to the surface token.
- **`seek sync --json` embedding outcome**: the embedding stage is classified before the per-file-failure check, so a run that embedded (or deliberately skipped) chunks is no longer reported as `embeddings: "not_run"`.
- **`seek_capabilities` agrees with the sync report**: a configured provider whose endpoint the `privacy.offline_only` policy refuses to reach is treated as unavailable.
- **`seek sync <collection> --path`**: restored the `%w` error chain, stopped printing the "validated inside collection" summary when the path guard rejected the run, and kept the empty-index hint off filtered invocations.
- **MCP `seek_search`**: tolerates empty-string list arguments (`collections`, `fields`, …) emitted by some clients instead of failing, and honors `sort_by`/`sort_order` — `_score` maps to relevance order and rejects a non-descending `sort_order`.
- **Semantic service startup** (issue #95): `NUMBA_DISABLE_JIT=1` is exported (via `setdefault`, so a user-set value wins) before importing `sentence_transformers`, avoiding a 10+ minute numba JIT warm-up; the tagger uses PCA, not UMAP, at runtime, so no hot path regresses. `tools/` and the bundled skill mirror are updated together.

### Performance

- **Agent hook target matching** (`internal/agenthooks`) memoizes the compiled target-hook regexes instead of rebuilding them per invocation, with a benchmark guarding the cache.

### Tests

- New coverage: the issue #98 analyzer unit tests and parsed-mode end-to-end regression test, MCP argument-parsing tests, sync-outcome tests, and a schema-driven parser availability test.

## [0.6.0] - 2026-10-05

### Added

- **Dormant config keys are now honored:** `search.default_limit` (default result limit for `seek search` and the MCP `seek_search` tool), `filters.enabled` + `filters.default_collection` (default collection filter when a request names no collection), `aggregations.enabled` (gates `--aggs` / MCP `aggs`), and `rerank.top_n` (caps the candidate pool sent to the cross-encoder). Previously every one of these was parsed from config.yaml but never consumed.
- **`filters.default_collection` validates:** an unknown collection name errors with `seek collection list` guidance instead of silently returning zero results for every search.
- **Extraction warnings:** per-page OCR failures, embedded-text extraction failures, and textless scanned pages without OCR enabled surface as counted `WARN` lines in the sync summary instead of silently indexing empty pages.

### Changed

- **`vector_index.hnsw.dimension` removed:** the HNSW index dimension always followed `embedding.dimensions`; the silent no-op key (and its default constant) is gone.
- **`rerank.top_n` is uncapped when unset:** the loader no longer forces a default of 10; `0` means rerank the full candidate pool, and `seek auth status` prints `top_n: auto`.

### Fixed

- **Built-in xberg endpoint default:** `DefaultXbergBaseURL` pointed at port 8000 (flashrank_server); it now matches the xberg server's actual bind port 8001, so `extractor.backend: xberg` with default config no longer sends extract requests to the wrong local service.

### Documentation

- Fact-check pass across README, AGENTS.md, `docs/`, and the bundled skill: Go version and LOC counts, the background service description, `seek status`/`seek rm` described as standalone commands, the missing `hermes` parser schema row, codex's `archived_sessions` path, `lz4` in the compression list, and a stale `-l` reference in `docs/local-setup.md`. `plugin.json` now tracks the release version.

## [0.5.12] - 2026-09-30

### Fixed

- **launchd service install (macOS):** `seek service start` no longer hands a possibly truncated plist to `launchctl bootstrap` — a failed flush on file close now surfaces as an error instead of silently installing a broken service definition. The unused `launchctl print` output variable in `seek service status` is also gone.
- **Windows checkouts of the skill service scripts:** the mirrored `tools/` ↔ `skills/seek/scripts/services/` trees are pinned `eol=lf` in `.gitattributes`, so `core.autocrlf=true` checkouts can no longer rewrite `setup.sh` to CRLF and break it.

### Refactored

- **`syncConversation` decomposition (`internal/indexer`):** the ~200-line shared Claude/Codex sync path is split into named helpers — `conversationTitle`, `buildConversationChunks`, `pruneEmptyConversationBatch`, `conversationBaseSeq`, and `writeConversationDocument` — with identical WARN text, counters, and error returns. Contracts are pinned by unit tests against a real temp SQLite store.

### Tests

- **Package layering guard (`layering_test.go`):** builds the real import graph via `go list -json` and fails on import cycles, layer-direction violations (internal must not import cmd/root, cmd must not import root), and `third_party/renameio` reaching back into the main module — the architecture documented in AGENTS.md is now enforced on every test run.
- **Skill-bundle SSOT guard (`TestSkillServiceBundleIsSynchronized`):** parses its file list from `scripts/sync-skill-services.py` (single curated list), byte-compares every canonical/bundled pair, and walks both trees so mirror hand-edits, unlisted files, and undeclared `tools/` directories fail with remediation hints. The sync script's `--check` compares CRLF-normalized bytes so its verdict agrees with the Go test on Windows checkouts.

## [0.5.11] - 2026-09-27

### Changed

- **Batched orphan-cleanup deletes:** `DeleteOrphansContext` no longer issues four DELETE statements per stale document. Deletes are grouped into `IN`-clause batches of 500, and a full-collection purge (`nil` livePaths, the reindex path) uses set-based subquery deletes against the collection ID directly. Behavior is pinned by a new unit test (partial purge keeps live documents and their FTS/fast-field projections; full purge empties the collection; repeat purges are no-ops) and covered by benchmarks.
- **Batched chunk-embedding persistence:** embedding passes now persist each API batch of chunk embeddings in a single SQLite transaction instead of one transaction per chunk. The live vector index is updated incrementally for new chunk IDs and rebuilt atomically (off to the side, then published) when existing IDs are replaced — the restore-previous-embedding-on-rebuild-failure safety net from the per-chunk path is preserved, including reporting restore failures.

### Refactored

- **`seek auth login`:** the interactive prompts (provider selection, custom provider details, API key entry, multimodal opt-in) are extracted into standalone functions so `AuthLoginCmd.Run` reads as a short sequence. Behavior unchanged, including the 1024-dimension default for custom providers.

### Tests

- New coverage pinning: `TaskPrefixes` case-insensitive model matching and explicit document-prefix override, `quoteQualifiedIdentifier` quoting (embedded quotes, multi-part names, empty identifier), the default configuration constants, and `SchemaRegistry.DefaultSchema` (zero-value registry, full field definition set, call-to-call consistency).

## [0.5.10] - 2026-09-26

### Added

- **Packaged optional Python services with the seek skill:** the semantic tagger, embedding server, and flashrank reranker now ship inside the `seek` skill/plugin package (marketplace manifests, per-platform setup scripts, and a CI workflow keeping the packaged copies in sync), so agents can bring up the optional NLP endpoints without cloning the repo.

### Fixed

Second multi-agent code-review verification pass — claims re-verified against HEAD, each fix landed with a regression test:

- **Agent hooks:** a settings file containing the literal JSON `null` no longer panics hook install/repair (nil map); it is treated as an empty writable settings map.
- **Windows service:** the Task Scheduler task is registered as a quoted argv (`"<seek.exe>" sync`) launched via CreateProcess instead of routing through `cmd.exe /c`, removing `%VAR%` expansion and quote-injection exposure from the binary path.
- **Semantic enrichment:** a transient semantic `/health` failure no longer persists an empty-capability fingerprint basis, which re-selected the whole collection for re-enrichment (twice with a half-up service). Backfill degrades to a warn + no-op pass; sync records nothing and warns once.
- **Vector index:** cancelling an embedding-space reset (Ctrl-C) can no longer leave the live HNSW index empty for the rest of the process; the restore now runs cancellation-proof and the empty graph is never persisted.
- **Indexer:** the per-operation logger swap (`WithLogger`) is guarded by the instance mutex like every other shared field.
- **xberg extractor:** extraction responses are capped at 64 MiB instead of buffering an unbounded remote body.
- **MCP:** the MCP server reports the real release version (via `internal/buildinfo`, ldflags-injected) instead of a hardcoded `"dev"`.
- **Search:** unknown field-scoped query terms (`tags:go`) now fail at parse time with an actionable error (`supported: title, content`) instead of an opaque FTS5 `no such column` — or silently degrading the hybrid BM25 leg; `title:`/`content:` queries are unchanged.
- **Docs:** corrected the stale full-vector-sync description in AGENTS.md.

## [0.5.9] - 2026-09-25

### Fixed

- **Chunking UTF-8 safety:** overlap truncation (`tailBytes`), snippet generation, and string truncation helpers now snap to rune boundaries, avoiding broken UTF-8 byte sequences.
- **Indexer orphan cleanup guard:** `safeCleanupOrphans` requires the collection directory to exist before purging missing documents, protecting against unmounted or relocated sources wiping indexed collections.
- **Embeddings loopback & error bounding:** direct `VLClient` instances enforce loopback-only connections under `privacy.offline_only`; non-2xx error bodies are bounded to 2 KiB across all embedding/OCR/rerank/batch HTTP clients; batch polling terminates immediately on non-200 responses.
- **Hybrid search content fidelity:** RRF fusion preserves the full chunk payload and line-span attributes over 40-token BM25 snippets when merging vector and lexical hits for the same document.

## [0.5.8] - 2026-09-18

### Added

- **ZCode conversation support:** embedded `zcode` parser schema indexes
  `~/.zcode/cli/rollout` model-I/O JSONL (`seek add --parser zcode`), and the
  JSONL parser driver gained a sliding-window mode (`messages_path` +
  `offset_field`) that dedups cumulative per-request conversation windows by
  global index. A manually configured ZCode `Stop` hook in
  `~/.zcode/cli/config.json` keeps the index fresh (see `docs/service.md`).

## [0.5.7] - 2026-09-18

### Added

- Full local NLP setup for the semantic tag service: per-platform setup
  scripts (`tools/semantic/setup.sh|ps1`), model bootstrap, vendored-license
  policy, and a refreshed local semantic quickstart (`docs/semantic.md`).

### Fixed

Code chunking (correctness of indexed code content):

- Write block-packing overlap tails in forward line order — they were
  reversed, scrambling the head of every overlap-carrying code chunk.
- Fragment oversized code lines at UTF-8 rune boundaries instead of raw byte
  offsets, keeping non-ASCII content valid and matchable.
- Bound `AssignLineNumbers` lookahead and advance past unmatched chunks so
  spans no longer collapse onto the same lines.

Store integrity:

- Run the FTS tokenizer rebuild (DROP + CREATE + repopulate) in a real
  transaction and treat a missing `documents_fts` as rebuild-needed: a crash
  mid-migration can no longer leave keyword search silently empty.
- Run `DeleteCollection`'s five destructive DELETEs in one transaction; an
  interrupted `seek rm` leaves the collection intact.
- Propagate HNSW search errors instead of silently falling back to a linear
  scan; incremental vector sync distinguishes store errors from missing
  embeddings.
- Surface previously swallowed errors: surrounding-context and autocomplete
  row scans, fast-field summary iteration, zstd decompression during FTS
  rebuilds.
- Normalize HNSW `ef_search` so manifest round-trips do not trigger spurious
  rebuilds, and drop an unsynchronized global distance-func registration that
  raced concurrent flushes.
- Speed up indexing by running fast_fields DDL once per store instead of on
  every write; guard the pool with bounded connections and reject `?` in the
  database path before it corrupts the DSN.

Secrets and configuration:

- Mask API keys in `seek config` and `seek doctor --verbose` output.
- `seek auth login` persists only the fields it changes: `${VAR}` env
  indirection survives, plaintext expanded secrets and stale OCR/Rerank
  fallback keys are no longer baked into config.yaml.
- Abort startup on unreadable config files and failed config/cache directory
  creation; fail fast when the home directory cannot be resolved.

CLI behavior:

- Connect SIGINT/SIGTERM to long-running commands (sync, embed, reindex, rm,
  search) so Ctrl+C unwinds through cleanup instead of dying mid-write.
- Route progress and error diagnostics to stderr; result lines stay on stdout.
- Keep the underlying store error in rename/rm diagnostics instead of
  misreporting every failure as "collection not found"; surface systemd
  start/stop failures in `seek service`.
- `seek auth login` returns a non-zero exit code when aborted (Ctrl-C/EOF).

Search quality:

- Render unary `NOT` under `AND` as FTS5 binary NOT: `go AND NOT rust` no
  longer silently searches for just `go`.
- Give mixed-type fast-field sorting a total order; `--sort-by` on columns
  mixing strings and numbers no longer produces arbitrary orderings.
- Reject unrecognized punctuation in parsed queries (including inside NEAR)
  instead of silently dropping it; parsed mode falls back to raw as before.

Sources and parsers:

- Fail fast on collection patterns containing path separators (they could
  never match a basename) instead of silently indexing nothing.
- Percent-encode the path in parserdef SQLite `file:` URIs so `?`/`#`/`%` in
  a source path cannot drop `mode=ro` read-only enforcement.
- Re-assert the allowlist before interpolating a documents column into SQL.

## [0.5.6] - 2026-09-14

### Fixed

- Prevent HNSW duplicate-node panics during forced re-embedding by deferring
  live vector updates until the replacement graph is complete.
- Build full vector-index replacements off to the side and publish them
  atomically, preserving the previous usable graph when rebuilding fails.
- Restore the previous SQLite embedding when an existing-vector update cannot
  be reflected in HNSW, keeping persisted embeddings and vector search aligned.

## [0.5.5] - 2026-09-14

### Added

- `seek add` gains the canonical `--type markdown|code|documents|pdf|images` and
  `--agent claude|codex|opencode|copilot|zed|hermes` selectors (plan C2). Native
  Claude/Codex stay native; `copilot` maps to the `copilot-cli` parser schema.
  All existing flags (`--claude`, `--pdf`, `--opencode`, `--claude-schema`, …)
  keep working as aliases of the new syntax.

### Changed

- **`seek add` now rejects conflicting type selectors instead of silently
  resolving them.** Previously, combining two collection-type flags (e.g.
  `--code --pdf`) resolved to the first match in an internal if-chain with no
  indication that the other flag was ignored. Such combinations now fail fast
  with an explicit error:
  - two different native kinds (`--code --pdf`, `--claude --codex`,
    `--type code --pdf`, `--agent claude --type code`) →
    `conflicting collection types selected (…)`;
  - a native kind together with a parser selector
    (`--claude --parser foo`, `--code --opencode`) → same error;
  - two parser selectors (`--opencode --copilot`, `--claude-schema --codex-schema`)
    → `multiple parser sources selected (…)`.
  Aliases of the **same** kind are not conflicts and are still accepted
  (`--documents` ≡ `--docs` ≡ `--type documents`; `--code` ≡ `--type code`;
  `--claude-schema` ≡ `--parser claude`).

### Fixed

- Rebuild the vector index with the new embedding dimension before re-embedding
  during an explicitly allowed vector-space migration.
- Preserve and restore the searchable index state when migration or reindexing
  fails, including vector metadata, FTS entries, fast fields, and legacy NULL
  document metadata.
- Keep degraded embedding behavior intact for already-matching profiles and
  intentionally skipped image chunks.
