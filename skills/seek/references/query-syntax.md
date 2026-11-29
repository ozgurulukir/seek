# Query Syntax

Structured queries are parsed by default. Invalid syntax falls back to raw FTS5 MATCH automatically.

## Boolean

```bash
seek search "term1 AND term2"
seek search "term1 OR term2"
seek search "current NOT deprecated"
```

FTS5 requires a positive match set for every negation branch. Pure negations
such as `NOT deprecated`, `NOT a AND NOT b`, or `go OR NOT rust` fail with an
explicit error in both `--lex` and hybrid search; combine `NOT` with a positive
term on the same branch as shown above.

## Phrase

```bash
seek search '"exact phrase"'
```

## Prefix

```bash
seek search "pref*"
```

## Fuzzy

Maps to prefix expansion:

```bash
seek search "term~2"
```

## Field-scoped

```bash
seek search "title:term"
seek search "content:term"
```

## Proximity

```bash
seek search "NEAR(term1 term2, 5)"
```

## Aggregations

```bash
seek search "query" --aggs "type:terms"           # terms (default size 10; "type:terms:25" for size 25)
seek search "query" --aggs "collection:terms"
seek search "query" --aggs "created_at:histogram:month"
seek search "query" --aggs "line_count:range:0-100,100-500"
seek search "query" --aggs "count"
```

## Autocomplete

```bash
seek search "hel" --autocomplete --autocomplete-max 10   # max capped at 100
```

## Text Analysis

```bash
seek advanced analyze "running" --lang en # English stemming: [run]
seek advanced analyze "kitaplar" --lang tr # Turkish stemming: [kitap]
```

## Schema

```bash
seek advanced schema --show   # Show field types and options
seek advanced schema --validate # Validate schema against DB
```
