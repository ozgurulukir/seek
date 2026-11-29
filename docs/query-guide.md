# Search Query Syntax, Filters & Line Addressing Guide

`seek` features a rich query engine supporting BM25 full-text, HNSW vector search, RRF fusion, Cross-Encoder re-ranking, and structured AST query parsing.

---

## 🎯 Search Modes

| Mode | Flag | Ranking | Description |
|---|---|---|---|
| **Hybrid (Default)** | *(no flag)* | RRF + Re-rank | Combines BM25 and vector semantic search via Reciprocal Rank Fusion + optional Cross-Encoder. |
| **Keyword Only** | `--lex` | BM25 | Pure full-text search with Turkish/Unicode diacritics folding (`remove_diacritics 2`). Fast, 100% offline. |
| **Semantic Only** | `--vec` | Cosine Sim | Vector-only semantic search using HNSW index. |

---

## 🔍 Structured Query Syntax

By default (`search.query_mode: parsed`), queries are parsed into an AST. If syntax is invalid, it falls back to raw FTS5 MATCH automatically.

- **Boolean Operators:**
  `authentication AND middleware`
  `react OR vue`
  `current NOT deprecated`
  `(postgres OR sqlite) AND "connection pool"`

  FTS5 requires a positive match set for every negation branch, so pure
  negations such as `NOT deprecated`, `NOT a AND NOT b`, or `go OR NOT rust`
  fail with an explicit error in both `--lex` and hybrid search rather than
  returning silent or masked results. Combine `NOT` with a positive term on
  the same branch (`current NOT deprecated`).
- **Exact Phrases:** `"deploy the gateway"`
- **Prefix Matching:** `handl*` (matches `handle`, `handler`, `handling`)
- **Field-Scoped Queries:** `title:migration`, `content:sql`
- **Proximity:** `NEAR(docker compose, 3)`
- **Fuzzy:** `service~2` (maps to prefix expansion)

---

## 🎛️ Search Filters

Narrow search results by collection type, language, date, or filesystem path:

```bash
# Filter by collection or repository
seek search "handleRequest" --repo seek
seek search "meeting notes" --collection mynotes

# Filter by programming language (for code collections)
seek search "Open" --lang go
seek search "useEffect" --lang typescript

# Filter by document type
seek search "architecture" --doc-type markdown
seek search "trace" --doc-type code

# Filter by file path pattern (GLOB syntax)
seek search "Client" --path "*extractor*"
seek search "test" --path "internal/store/*"

# Filter by date range (RFC3339)
seek search "summary" --after 2026-01-01 --before 2026-12-31

# Filter by chunk type (supported: text, image; unknown values return an error)
seek search "layout error" --chunk-type image
```

---

## 🔀 Sorting by Metadata Fields (`--sort-by`, `--sort-order`)

By default, search results are ordered by hybrid relevance score (or cross-encoder score if configured). `--sort-by` accepts two families of fields:

- **Document fields** resolved from the index itself: `created_at` (RFC3339,
  so text order is chronological), `line_count` and `mtime` (numeric),
  `path`, `title`.
- **Fast fields** written at index time (e.g. `lang`, `repo`); documents
  missing the field sort last, preserving relevance order.

```bash
# Sort by creation / modification time
seek search "deploy" --sort-by created_at --sort-order desc

# Sort alphabetically by title
seek search "architecture" --sort-by title --sort-order asc

# Sort by line count / document size
seek search "parser" --sort-by line_count --sort-order desc
```

---

## 📍 Precision Source Addressing & Context Expansion (`-C`)

### 1. Best-Effort 1-Based Line Spans
Search outputs 1-based start and end line ranges (`path/to/file.go:L25-L68`) for
immediate IDE and AI agent navigation. These ranges are exact when normalized
chunk text maps directly to source lines. Paragraph normalization and
character-based overlap can prevent an exact match; in those cases the range
is an approximate navigation hint rather than a parser-grade source location.

### 2. Surrounding Context Expansion (`-C` / `--context`)
Pass `-C <radius>` to expand adjacent chunk text and compute expanded line numbers:
```bash
# Expands 1 chunk before and 1 chunk after match hits
seek search "InsertChunkWithLines" -C 1 -l 3
```

---

## 📊 Faceted Search & Aggregations (`--aggs`)

Compute statistical facet distributions alongside search results:

```bash
# Distribution by collection and document type
seek search "error" --aggs "type:terms" --aggs "collection:terms"

# Metadata fast-field facets (markdown frontmatter + code metadata)
seek search "signal" --aggs "tags:terms"        # tags (default 10 buckets)
seek search "error"  --aggs "lang:terms:20"     # code language with explicit limit (top 20)
seek search "req"    --aggs "repo:terms"        # repository/collection name

# Semantic enrichment facets (all text-bearing collections, semantic.enabled)
seek search "note"  --aggs "topics:terms"        # BERTopic labels
seek search "rust"  --aggs "entities:terms"      # "TYPE:Text" NER pairs
seek search "x"     --aggs "language:terms"      # detected ISO 639-1 (e.g. "en")

# Time-based histograms
seek search "release" --aggs "created_at:histogram:month"

# Numeric range buckets
seek search "func" --aggs "line_count:range:0-50,50-200,200+"
```

The `tags`, `lang`, `repo`, `ext`, `filename`, `rel_path`, `topics`,
`entities`, and `language` facets come from the fast-field metadata written
at index time: markdown notes expose their YAML frontmatter keys (e.g.
`tags`, `date`), code files expose language and repository, and the optional
semantic service adds `topics`, `entities` and `language` for all text-bearing
collection types when `semantic.enabled: true` (see
[docs/semantic.md](semantic.md)).

Terms facets are not limited to the curated names: every fast field
physically present in the index is aggregatable (run `seek fields` to
discover what the index holds), each distinct stored value counting as one
bucket. Terms aggregations default to returning the top 10 buckets sorted by
frequency (configurable via `aggregations.default_bucket_limit` in `config.yaml`).
You can override the limit by appending a third segment, e.g. `tags:terms:50`.
Histograms and ranges stay on the numeric/date documents columns. One caveat: a fast field whose name collides with a documents column
(`type`, `path`, `created_at`, ...) shadows it in terms facets whenever any
value is indexed, even outside the collections you filtered to.
All these fields are filterable too via the generic `--field <name>:<value>`
flag (exact for single-value fields, comma-list membership for
`tags`/`topics`/`entities`):

```bash
# Filter to documents tagged in frontmatter / semantic tags
seek search "gradient" --field tags:go

# Semantic enrichment fields
seek search "rust" --field "topics:ownership"          # full topic label token
seek search "sql"  --field language:en

# Combined filters
seek search "error" --lang go --repo myrepo
```

---

## 🏷️ Metadata Discovery & Fast-Field Taxonomy (`seek fields`)

To eliminate guesswork and prevent empty result sets when using `--field`, inspect indexed field values beforehand using `seek fields`:

```bash
# View summary of all fast-fields (mode, distinct count, doc coverage)
seek fields

# Machine-readable JSON summary for agents & scripts
seek fields --json

# List top distinct values for any field (e.g. tags, topics, entities, language)
seek fields tags
seek fields topics --limit 20
seek fields entities --prefix Open

# Filter values within a specific collection
seek fields tags -c mynotes
```
