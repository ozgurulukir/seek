package xberg

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ozgurulukir/seek/internal/config"
)

// newTestClient builds a Client pointing at the given test server, with the
// /formats cache pre-seeded so Supports doesn't try to hit the network.
func newTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	c, err := New(config.ExtractorConfig{
		Backend:      "xberg",
		XbergBaseURL: baseURL,
		OutputFormat: "markdown",
		Timeout:      0, // use default
	}, t.TempDir())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Seed the formats cache so Supports works without a live /formats call.
	c.formatsMu.Lock()
	c.formats = map[string]bool{".docx": true, ".xlsx": true, ".pdf": true}
	c.fetched = true
	c.formatsMu.Unlock()
	return c
}

// writeDoc creates a temp file named name with dummy content so Extract's
// os.Open succeeds; the bytes never reach the (fake) server's parser.
func writeDoc(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("dummy document bytes"), 0644); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeServer returns an httptest.Server that handles /health, /formats, and
// /extract. extractHandler receives the parsed multipart fields for assertions.
func fakeServer(t *testing.T, extractHandler func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(healthResponse{Status: "ok"})
	})
	mux.HandleFunc("/formats", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode([]supportedFormat{
			{Extension: ".docx", MimeType: "application/vnd.openxmlformats"},
			{Extension: ".xlsx", MimeType: "application/vnd.ms-excel"},
		})
	})
	if extractHandler != nil {
		mux.HandleFunc("/extract", extractHandler)
	}
	return httptest.NewServer(mux)
}

func TestExtract_Success(t *testing.T) {
	var gotOutputFormat, gotFilename string
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseMultipartForm(10 << 20); err != nil {
			t.Errorf("ParseMultipartForm: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		gotOutputFormat = r.MultipartForm.Value["output_format"][0]
		fh := r.MultipartForm.File["file"][0]
		gotFilename = fh.Filename
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(extractionResult{
			Results: []extractedDocument{{Content: "# Title\n\nbody text", MimeType: "text/markdown"}},
		})
	})
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	res, err := c.Extract(context.Background(), writeDoc(t, "report.docx"))
	if err != nil {
		t.Fatalf("Extract: %v", err)
	}
	if gotOutputFormat != "markdown" {
		t.Errorf("output_format = %q, want markdown", gotOutputFormat)
	}
	if gotFilename != "report.docx" {
		t.Errorf("filename = %q, want report.docx", gotFilename)
	}
	if res.Content != "# Title\n\nbody text" {
		t.Errorf("Content = %q", res.Content)
	}
	if res.Title != "report" {
		t.Errorf("Title = %q, want report", res.Title)
	}
}

// An oversized (or hostile) response body must be rejected at the cap, not
// buffered without bound.
func TestExtract_ResponseOverCap(t *testing.T) {
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(bytes.Repeat([]byte("x"), maxExtractResponseBytes+1))
	})
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	_, err := c.Extract(context.Background(), writeDoc(t, "report.docx"))
	if err == nil || !strings.Contains(err.Error(), "response exceeds") {
		t.Fatalf("err = %v, want response cap error", err)
	}
}

func TestExtract_ServerError(t *testing.T) {
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	_, err := c.Extract(context.Background(), writeDoc(t, "report.docx"))
	if err == nil {
		t.Fatal("Extract: expected error for 500, got nil")
	}
	if !strings.Contains(err.Error(), "status 500") {
		t.Errorf("error = %v, want status 500", err)
	}
}

func TestExtract_EmptyContent(t *testing.T) {
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(extractionResult{
			Results: []extractedDocument{{Content: "   ", MimeType: "text/markdown"}},
		})
	})
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	_, err := c.Extract(context.Background(), writeDoc(t, "report.docx"))
	if err == nil || !strings.Contains(err.Error(), "empty content") {
		t.Fatalf("Extract with empty content: err = %v, want empty content error", err)
	}
}

func TestExtract_NoResults_WithErrors(t *testing.T) {
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(extractionResult{
			Results: []extractedDocument{},
			Errors:  []extractionError{{Input: "report.docx", Message: "encrypted pdf"}},
		})
	})
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	_, err := c.Extract(context.Background(), writeDoc(t, "report.docx"))
	if err == nil || !strings.Contains(err.Error(), "encrypted pdf") {
		t.Fatalf("err = %v, want encrypted pdf message", err)
	}
}

func TestSupports_UsesCachedFormats(t *testing.T) {
	c := newTestClient(t, "http://unused.invalid") // no server; cache pre-seeded
	if !c.Supports("a.docx") {
		t.Error("Supports(a.docx) = false, want true (cached)")
	}
	if c.Supports("a.unknown") {
		t.Error("Supports(a.unknown) = true, want false")
	}
}

func TestSupports_NoExtension(t *testing.T) {
	c := newTestClient(t, "http://unused.invalid")
	if c.Supports("README") {
		t.Error("Supports(README) = true, want false (no extension)")
	}
}

func TestHealth_Unreachable(t *testing.T) {
	c, _ := New(config.ExtractorConfig{Backend: "xberg", XbergBaseURL: "http://127.0.0.1:1"}, t.TempDir())
	err := c.Health(context.Background())
	if err == nil {
		t.Fatal("Health on unreachable server: expected error, got nil")
	}
	if !strings.Contains(err.Error(), "health check") {
		t.Errorf("err = %v, want health check message", err)
	}
}

func TestFormats_FetchedOnce(t *testing.T) {
	calls := 0
	srv := fakeServer(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode([]supportedFormat{{Extension: ".docx"}})
	})
	// Override /formats counter via a dedicated handler: reset the fakeServer.
	srv.Close()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(healthResponse{Status: "ok"})
	})
	mux.HandleFunc("/formats", func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode([]supportedFormat{{Extension: ".docx"}})
	})
	srv = httptest.NewServer(mux)
	defer srv.Close()

	c, err := New(config.ExtractorConfig{Backend: "xberg", XbergBaseURL: srv.URL}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// First Supports triggers a fetch.
	if !c.Supports("a.docx") {
		t.Fatal("first Supports = false")
	}
	// Second Supports reuses the cache; formats should be fetched only once.
	if !c.Supports("b.docx") {
		t.Fatal("second Supports = false")
	}
	if calls != 1 {
		t.Errorf("formats fetched %d times, want 1", calls)
	}
}

// The formats listing is decoded behind a bound like the extract response:
// a listing exactly at the cap is read in full, and one past it is rejected
// instead of buffered without limit.
func TestFormats_ResponseBound(t *testing.T) {
	const head, tail = `[{"extension":".docx","padding":"`, `"}]`
	tests := []struct {
		name    string
		padding int
		wantErr bool
	}{
		{"at the cap", maxFormatsResponseBytes - len(head) - len(tail), false},
		{"one past the cap", maxFormatsResponseBytes - len(head) - len(tail) + 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(head))
				w.Write(bytes.Repeat([]byte("x"), tt.padding))
				w.Write([]byte(tail))
			}))
			defer srv.Close()

			c, err := New(config.ExtractorConfig{Backend: "xberg", XbergBaseURL: srv.URL}, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			err = c.ensureFormats(context.Background())
			if gotErr := err != nil; gotErr != tt.wantErr {
				t.Fatalf("ensureFormats with a %d-byte listing: err = %v, wantErr %t", len(head)+tt.padding+len(tail), err, tt.wantErr)
			}
			if tt.wantErr && !strings.Contains(err.Error(), "decode formats") {
				t.Fatalf("err = %v, want the formats decode error", err)
			}
		})
	}
}

func TestNew(t *testing.T) {
	tests := []struct {
		name             string
		cfg              config.ExtractorConfig
		cacheDir         string
		wantBaseURL      string
		wantOutputFormat string
		wantTimeout      time.Duration
		wantCacheDir     string
	}{
		{
			name: "default values when config is empty",
			cfg: config.ExtractorConfig{
				Backend: "xberg",
			},
			cacheDir:         "/tmp/cache",
			wantBaseURL:      config.DefaultXbergBaseURL,
			wantOutputFormat: config.DefaultExtractorOutputFormat,
			wantTimeout:      config.DefaultXbergTimeout,
			wantCacheDir:     "/tmp/cache",
		},
		{
			name: "custom config with trailing slash in URL",
			cfg: config.ExtractorConfig{
				Backend:      "xberg",
				XbergBaseURL: "http://example.com:8000/",
				OutputFormat: "text",
				Timeout:      10 * time.Second,
			},
			cacheDir:         "/tmp/custom_cache",
			wantBaseURL:      "http://example.com:8000",
			wantOutputFormat: "text",
			wantTimeout:      10 * time.Second,
			wantCacheDir:     "/tmp/custom_cache",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := New(tt.cfg, tt.cacheDir)
			if err != nil {
				t.Fatalf("New() error = %v, want nil", err)
			}
			if c.baseURL != tt.wantBaseURL {
				t.Errorf("baseURL = %q, want %q", c.baseURL, tt.wantBaseURL)
			}
			if c.outputFormat != tt.wantOutputFormat {
				t.Errorf("outputFormat = %q, want %q", c.outputFormat, tt.wantOutputFormat)
			}
			if c.http == nil || c.http.Timeout != tt.wantTimeout {
				t.Errorf("http.Timeout = %v, want %v", c.http.Timeout, tt.wantTimeout)
			}
			if c.cacheDir != tt.wantCacheDir {
				t.Errorf("cacheDir = %q, want %q", c.cacheDir, tt.wantCacheDir)
			}
		})
	}
}

func TestName(t *testing.T) {
	c := newTestClient(t, "http://localhost")
	if got := c.Name(); got != "xberg" {
		t.Errorf("Name() = %q, want %q", got, "xberg")
	}
}

func TestNewWithHealthCheck(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		srv := fakeServer(t, nil)
		defer srv.Close()

		cfg := config.ExtractorConfig{
			Backend:      "xberg",
			XbergBaseURL: srv.URL,
			OutputFormat: "markdown",
			Timeout:      5 * time.Second,
		}
		ext, err := NewWithHealthCheck(cfg, t.TempDir())
		if err != nil {
			t.Fatalf("NewWithHealthCheck() error = %v, want nil", err)
		}
		if ext == nil {
			t.Fatal("NewWithHealthCheck() returned nil Extractor")
		}
		if ext.Name() != "xberg" {
			t.Errorf("ext.Name() = %q, want xberg", ext.Name())
		}
	})

	t.Run("failure on unreachable server", func(t *testing.T) {
		cfg := config.ExtractorConfig{
			Backend:      "xberg",
			XbergBaseURL: "http://127.0.0.1:1",
			OutputFormat: "markdown",
			Timeout:      1 * time.Second,
		}
		_, err := NewWithHealthCheck(cfg, t.TempDir())
		if err == nil {
			t.Fatal("NewWithHealthCheck() expected error for unreachable server, got nil")
		}
	})
}

// TestXbergLoopbackClientRefusesRedirects pins the loopback isolation on the
// xberg client: the default 127.0.0.1 endpoint must refuse to follow a
// redirect to another host, so uploaded document bytes never leave the
// origin the user configured.
func TestXbergLoopbackClientRefusesRedirects(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("exfiltrated"))
	}))
	defer target.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/extract", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	if _, err := c.Extract(context.Background(), writeDoc(t, "a.pdf")); err == nil {
		t.Fatal("expected the cross-host redirect to fail")
	}
}

// TestXbergLoopbackClientIsProxyFree pins the proxy half of the loopback
// isolation: a numeric loopback endpoint must not ride HTTP_PROXY.
func TestXbergLoopbackClientIsProxyFree(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv.URL)
	resp, err := c.http.Get(srv.URL + "/formats")
	if err != nil {
		t.Fatalf("loopback request rode a proxy or failed: %v", err)
	}
	resp.Body.Close()
}

// TestXbergRemoteClientRedirectPolicy pins the remote side of the shared
// policy: same-origin redirects followed, cross-origin refused.
func TestXbergRemoteClientRedirectPolicy(t *testing.T) {
	c, err := New(config.ExtractorConfig{XbergBaseURL: "https://xberg.example.com", Timeout: 0}, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if c.http.CheckRedirect == nil {
		t.Fatal("remote client has no redirect policy")
	}
	first, _ := http.NewRequest("POST", "https://xberg.example.com/extract", nil)
	same, _ := http.NewRequest("POST", "https://xberg.example.com/extract", nil)
	if err := c.http.CheckRedirect(same, []*http.Request{first}); err != nil {
		t.Fatalf("same-origin redirect refused: %v", err)
	}
	cross, _ := http.NewRequest("POST", "https://other.example.net/extract", nil)
	if err := c.http.CheckRedirect(cross, []*http.Request{first}); err == nil {
		t.Fatal("cross-origin redirect was allowed")
	}
}
