package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/ozgurulukir/seek/internal/app"
	"github.com/ozgurulukir/seek/internal/config"
	"github.com/ozgurulukir/seek/internal/search"
	"github.com/ozgurulukir/seek/internal/store"
)

type SearchCmd struct {
	Query string `arg:"" help:"Search query"`
	Lex   bool   `help:"BM25 full-text search only"`
	Vec   bool   `help:"Vector semantic search only"`
	Limit int    `short:"l" help:"Max results (default: search.default_limit in config, else 10)"`

	// Default surface: the primary query -> filter -> run flow shown directly
	// in `search --help`. Everything below stays ungrouped so kong renders it
	// under the "Flags:" section.
	Collection string `help:"Filter by collection name"`
	Lang       string `help:"Filter code documents by programming language (e.g. go, python, typescript)"`
	Path       string `help:"Filter by path pattern (GLOB)"`
	Context    int    `short:"C" default:"0" help:"Number of surrounding chunks before and after to expand context (capped at 50)"`
	JSON       bool   `help:"Emit machine-readable JSON instead of human-formatted output"`

	// Advanced surface: grouped under an "Advanced" help section via kong's
	// `group` tag (progressive disclosure, plan C3). kong only reorganizes help
	// visibility here — no flag is hidden, removed, or renamed, and the flags
	// keep working exactly as before.
	Repo            string   `group:"Advanced" help:"Filter by repository or collection name (alias for --collection)"`
	DocType         string   `group:"Advanced" help:"Filter by document type (markdown, claude, codex, images, pdf, documents, parser, code)"`
	After           string   `group:"Advanced" help:"Filter documents after this date (RFC3339)"`
	Before          string   `group:"Advanced" help:"Filter documents before this date (RFC3339)"`
	ChunkType       string   `group:"Advanced" help:"Filter by chunk type (text, image)"`
	Workspace       string   `group:"Advanced" help:"Filter parser collections by workspace directory (fast field)"`
	Field           []string `group:"Advanced" help:"Filter by fast field name:value (e.g. topics:concurrency, entities:ORG:OpenAI, language:en, repo:myproject)"`
	Aggs            []string `group:"Advanced" help:"Aggregations to run (e.g., type:terms, tags:terms:20, created_at:histogram:month)"`
	QueryMode       string   `group:"Advanced" help:"Query mode: raw or parsed" default:""`
	SortBy          string   `group:"Advanced" help:"Sort results by field (e.g., created_at, line_count)"`
	SortOrder       string   `group:"Advanced" help:"Sort order: asc or desc" default:"desc"`
	Analyze         bool     `group:"Advanced" help:"Analyze query text (tokenize, stem) and exit"`
	AnalyzeLang     string   `group:"Advanced" help:"Language for analysis (en, tr); defaults to search.analyze_lang in config, then en"`
	Autocomplete    bool     `group:"Advanced" help:"Show autocomplete suggestions for the query prefix"`
	AutocompleteMax int      `group:"Advanced" help:"Max autocomplete suggestions" default:"10"`
}

func (c *SearchCmd) Run(cfg *config.AppConfig) (err error) {
	ctx, stop := commandContext()
	defer stop()

	// Handle analyze mode
	if c.Analyze {
		return c.runAnalyze(cfg)
	}

	// Handle autocomplete mode
	if c.Autocomplete {
		return c.runAutocomplete(cfg)
	}

	runtime, err := app.Open(cfg)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := runtime.Close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	for _, warning := range runtime.Warnings {
		fmt.Fprintf(os.Stderr, "WARN: %s\n", warning)
	}

	runtime.Search.WithLogger(searchLogger{})

	req := c.searchRequest()
	results, err := runtime.RunSearch(ctx, req)
	if err != nil {
		return fmt.Errorf("search: %w", err)
	}

	// JSON mode: machine-readable output for agents; no pretty printing.
	// Content is emitted in full (the FTS snippet carries >>> markers and
	// 40-token truncation; agents decide how much to read). Context expansion
	// is applied here too so --json and MCP seek_search emit identical spans.
	if c.JSON {
		if err := runtime.Search.EnrichContent(ctx, results); err != nil {
			return fmt.Errorf("enrich results: %w", err)
		}
		expandContext(runtime.Store, c.Context, results)
		aggs, err := runtime.RunAggs(ctx, req)
		if err != nil {
			return fmt.Errorf("aggregations: %w", err)
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(search.NewSearchOutput(c.Query, results, aggs))
	}

	// Run aggregations if requested
	if len(c.Aggs) > 0 {
		aggs, err := runtime.RunAggs(ctx, req)
		if err != nil {
			return fmt.Errorf("aggregations: %w", err)
		}
		writeAggregations(os.Stdout, aggs)
	}

	if len(results) == 0 {
		fmt.Println("No results found.")
		return nil
	}

	expandContext(runtime.Store, c.Context, results)
	c.printResults(results)

	return nil
}

// searchRequest maps the CLI flags onto the surface-neutral request. Request
// policy (filter semantics, analyzer gating, RRFK, dispatch) lives in the
// app planner so the MCP tool shares it unchanged.
func (c *SearchCmd) searchRequest() app.SearchRequest {
	req := app.SearchRequest{
		Query:       c.Query,
		Limit:       c.Limit,
		Collection:  c.Collection,
		Repo:        c.Repo,
		DocType:     c.DocType,
		Lang:        c.Lang,
		After:       c.After,
		Before:      c.Before,
		ChunkType:   c.ChunkType,
		Path:        c.Path,
		Workspace:   c.Workspace,
		Fields:      c.Field,
		SortBy:      c.SortBy,
		SortOrder:   c.SortOrder,
		QueryMode:   c.QueryMode,
		AnalyzeLang: c.AnalyzeLang,
		Aggs:        c.Aggs,
	}
	switch {
	case c.Lex:
		req.Mode = app.ModeLex
	case c.Vec:
		req.Mode = app.ModeVec
	}
	return req
}

type searchLogger struct{}

func (searchLogger) Printf(format string, v ...interface{}) {
	fmt.Fprintf(os.Stderr, format, v...)
}

// runAnalyze handles the --analyze flag: tokenizes and stems the query text.
func (c *SearchCmd) runAnalyze(cfg *config.AppConfig) error {
	lang := app.EffectiveAnalyzeLang(c.AnalyzeLang, cfg)
	analyzer := search.NewAnalyzer(lang, true, true)
	tokens := analyzer.Analyze(c.Query)
	fmt.Printf("Analyzed (%s): %v\n", lang, tokens)
	return nil
}

// runAutocomplete handles the --autocomplete flag: shows prefix completions.
func (c *SearchCmd) runAutocomplete(cfg *config.AppConfig) (err error) {
	db, err := app.OpenStore(cfg)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { err = errors.Join(err, db.Close()) }()

	query := strings.TrimSpace(c.Query)
	var results []string

	// Support multi-word queries by completing the last word while preserving prefix
	lastSpace := strings.LastIndex(query, " ")
	if lastSpace >= 0 {
		lead := query[:lastSpace+1]
		word := query[lastSpace+1:]
		if word != "" {
			completions, err := db.AutocompleteTerms(word, clampAutocompleteMax(c.AutocompleteMax))
			if err != nil {
				return fmt.Errorf("autocomplete: %w", err)
			}
			for _, comp := range completions {
				results = append(results, lead+comp)
			}
		}
	} else {
		var err error
		results, err = db.AutocompleteTerms(query, clampAutocompleteMax(c.AutocompleteMax))
		if err != nil {
			return fmt.Errorf("autocomplete: %w", err)
		}
	}

	if c.JSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(search.NewAutocompleteOutput(c.Query, results))
	}

	if len(results) == 0 {
		fmt.Println("No suggestions found.")
		return nil
	}

	fmt.Printf("Suggestions for %q:\n", c.Query)
	for _, r := range results {
		fmt.Printf("  %s\n", r)
	}
	return nil
}

// writeAggregations renders aggregation buckets in a deterministic order.
// Map iteration order is random in Go, so specs are sorted before printing to
// keep human output stable across runs.
func writeAggregations(w io.Writer, aggs map[string][]search.Bucket) {
	specs := make([]string, 0, len(aggs))
	for spec := range aggs {
		specs = append(specs, spec)
	}
	sort.Strings(specs)
	fmt.Fprintln(w, "\nAggregations:")
	for _, spec := range specs {
		fmt.Fprintf(w, "  %s:\n", spec)
		for _, b := range aggs[spec] {
			fmt.Fprintf(w, "    %s: %d\n", b.Key, b.Count)
		}
	}
	fmt.Fprintln(w)
}

func (c *SearchCmd) printResults(results []search.Result) {
	for i, r := range results {
		pathLoc := formatRelPath(r.Path)
		if r.StartLine > 0 {
			if r.EndLine > r.StartLine {
				pathLoc = fmt.Sprintf("%s:L%d-L%d", pathLoc, r.StartLine, r.EndLine)
			} else {
				pathLoc = fmt.Sprintf("%s:L%d", pathLoc, r.StartLine)
			}
		}

		fmt.Printf("\n%s %s\n", fmt.Sprintf("[%d]", i+1), r.Title)
		fmt.Printf("    %s  (%s)  score=%.4f\n", pathLoc, r.Collection, r.Score)
		if r.ChunkType == search.ChunkTypeImage && r.ImagePath != "" {
			fmt.Printf("    %s\n", formatRelPath(r.ImagePath))
			if r.Content != "" {
				snippet := formatSnippet(r.Content, config.DefaultImageSnippetLen)
				fmt.Printf("    context: %s\n", snippet)
			}
		} else if r.Content != "" {
			maxSnippetLen := config.DefaultTextSnippetLen
			if c.Context > 0 {
				ctxVal := c.Context
				if ctxVal > 50 {
					ctxVal = 50
				}
				maxSnippetLen = config.DefaultTextSnippetLen * (ctxVal*2 + 1)
				const maxAllowedSnippetLen = 10000
				if maxSnippetLen > maxAllowedSnippetLen {
					maxSnippetLen = maxAllowedSnippetLen
				}
			}
			snippet := formatSnippet(r.Content, maxSnippetLen)
			fmt.Printf("    %s\n", snippet)
		}
	}
	fmt.Println()
}

// maxContextRadius caps the context expansion radius shared by `seek search
// --context` and the MCP seek_search context argument. Without a cap one
// request can materialize limit × (2·radius+1) chunks; every other response
// size on the MCP surface is already bounded (maxMCPResults,
// clampAutocompleteMax), so the radius is the last unbounded input.
const maxContextRadius = 50

// clampContextRadius bounds an expansion radius to maxContextRadius; values
// <= 0 stay 0 (expansion off).
func clampContextRadius(radius int) int {
	if radius <= 0 {
		return 0
	}
	if radius > maxContextRadius {
		return maxContextRadius
	}
	return radius
}

// expandContext expands each hit with surrounding chunks, shared by the CLI
// human output and the MCP context argument. Applied after EnrichContent;
// content_kind is unaffected (it is derived from ChunkID).
func expandContext(db *store.Store, radius int, results []search.Result) {
	radius = clampContextRadius(radius)
	if radius <= 0 {
		return
	}
	for idx := range results {
		if results[idx].DocumentID > 0 {
			expanded, sLine, eLine, err := db.GetSurroundingContext(results[idx].DocumentID, results[idx].Seq, radius)
			if err == nil && expanded != "" {
				results[idx].Content = expanded
				if sLine > 0 {
					results[idx].StartLine = sLine
				}
				if eLine > 0 {
					results[idx].EndLine = eLine
				}
			}
		}
	}
}

func formatSnippet(content string, maxLen int) string {
	// Clean up whitespace
	s := strings.ReplaceAll(content, "\n", " ")
	s = strings.Join(strings.Fields(s), " ")
	if len([]rune(s)) > maxLen {
		// Truncate by runes, not bytes: a byte slice s[:maxLen] could split a
		// multi-byte UTF-8 rune and emit invalid UTF-8 (M13-style bug in the
		// search display path, distinct from the chunking path).
		runes := []rune(s)
		s = string(runes[:maxLen]) + "..."
	}
	return s
}
