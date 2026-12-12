package embed

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestNewVLClientEndpoint(t *testing.T) {
	// Explicit endpoint is used as-is.
	c := NewVLClient("k", "model", 8, "https://provider.example/v1/embeddings", TaskPrefix{})
	if c.endpoint != "https://provider.example/v1/embeddings" {
		t.Errorf("explicit endpoint = %q, want custom", c.endpoint)
	}

	// Empty endpoint falls back to DashScope default.
	d := NewVLClient("k", "model", 8, "", TaskPrefix{})
	if d.endpoint != DefaultVLEndpoint {
		t.Errorf("empty endpoint = %q, want %q", d.endpoint, DefaultVLEndpoint)
	}
}

// newTestVLClient returns a VLClient pointed at a handler that records the
// text of every embedded content and answers with a single embedding.
func newTestVLClient(t *testing.T, texts *[]string) *VLClient {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req vlRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		mu.Lock()
		for _, content := range req.Input.Contents {
			if txt, ok := content["text"]; ok {
				*texts = append(*texts, txt)
			}
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(vlResponse{
			Output: struct {
				Embeddings []indexedEmbedding `json:"embeddings"`
			}{
				Embeddings: []indexedEmbedding{{Embedding: []float32{0.5, 0.5}, Index: 0}},
			},
		})
	}))
	t.Cleanup(srv.Close)

	c := NewVLClient("k", "vl-model", 2, srv.URL, TaskPrefix{Query: "search_query: ", Document: "search_document: "})
	c.http = srv.Client()
	return c
}

func TestVLClientTaskPrefixes(t *testing.T) {
	var texts []string
	c := newTestVLClient(t, &texts)

	if _, err := c.EmbedTextContext(context.Background(), "query"); err != nil {
		t.Fatalf("EmbedText: %v", err)
	}
	if _, err := c.EmbedBatch([]EmbedItem{{Text: "doc"}}); err != nil {
		t.Fatalf("EmbedBatch: %v", err)
	}

	want := []string{"search_query: query", "search_document: doc"}
	if len(texts) != len(want) {
		t.Fatalf("captured texts = %v, want %v", texts, want)
	}
	for i := range want {
		if texts[i] != want[i] {
			t.Errorf("text[%d] = %q, want %q", i, texts[i], want[i])
		}
	}
}

func TestVLClientZeroPrefixSendsRawText(t *testing.T) {
	var texts []string
	c := newTestVLClient(t, &texts)
	c.taskPrefix = TaskPrefix{}

	if _, err := c.EmbedTextContext(context.Background(), "plain query"); err != nil {
		t.Fatalf("EmbedText: %v", err)
	}
	if len(texts) != 1 || texts[0] != "plain query" {
		t.Errorf("texts = %v, want [plain query]", texts)
	}
}

func TestVLClientPureImagePreservesEmptyText(t *testing.T) {
	var texts []string
	c := newTestVLClient(t, &texts)

	// An image with no caption/text should not get a synthetic document prefix text
	if _, err := c.EmbedBatch([]EmbedItem{{ImageURI: "data:image/png;base64,abc"}}); err != nil {
		t.Fatalf("EmbedBatch: %v", err)
	}
	if len(texts) != 0 {
		t.Errorf("expected 0 text fields sent for pure image, got %v", texts)
	}
}

func TestVLClientPartialResponseErrors(t *testing.T) {
	// The helper's server always answers with a single embedding, so a
	// two-item batch is a partial response and must error instead of
	// leaving a nil hole in the batch results.
	var texts []string
	c := newTestVLClient(t, &texts)

	if _, err := c.EmbedBatch([]EmbedItem{{Text: "a"}, {Text: "b"}}); err == nil {
		t.Fatal("expected error for partial VL response")
	} else if !strings.Contains(err.Error(), "returned 1 embeddings, expected 2") {
		t.Errorf("error = %q, want count mismatch mention", err.Error())
	}
}

// TestNewVLClientOfflineRefusesNonLoopback pins the defense-in-depth guard:
// a direct newVLClient call with offline=true and a non-loopback endpoint must
// refuse to send, so privacy.offline_only cannot be bypassed by skipping the
// factory's check.
func TestNewVLClientOfflineRefusesNonLoopback(t *testing.T) {
	c := newVLClient("k", "vl-model", 2, "https://evil.example/v1", TaskPrefix{}, true)
	if !c.refuseNetwork {
		t.Fatal("refuseNetwork = false for non-loopback offline client, want true")
	}
	_, err := c.EmbedTextContext(context.Background(), "secret")
	if err == nil {
		t.Fatal("expected refusal, got nil error")
	}
	if !strings.Contains(err.Error(), "offline_only") {
		t.Errorf("error = %q, want offline_only mention", err.Error())
	}
}

// TestNewVLClientOfflineAllowsLoopback verifies the guard does not block a
// numeric loopback endpoint: offline=true against 127.0.0.1 must not be
// refused (it may still succeed or fail to connect, but never with an
// offline_only refusal).
func TestNewVLClientOfflineAllowsLoopback(t *testing.T) {
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req vlRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		for _, content := range req.Input.Contents {
			if txt, ok := content["text"]; ok {
				texts = append(texts, txt)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(vlResponse{
			Output: struct {
				Embeddings []indexedEmbedding `json:"embeddings"`
			}{
				Embeddings: []indexedEmbedding{{Embedding: []float32{0.5, 0.5}, Index: 0}},
			},
		})
	}))
	t.Cleanup(srv.Close)

	c := newVLClient("k", "vl-model", 2, srv.URL, TaskPrefix{}, true)
	if c.refuseNetwork {
		t.Fatal("refuseNetwork = true for loopback offline client, want false")
	}
	c.http = srv.Client()

	if _, err := c.EmbedTextContext(context.Background(), "local"); err != nil {
		if strings.Contains(err.Error(), "offline_only") {
			t.Errorf("loopback offline request was refused: %v", err)
		}
	}
}

// TestVLClientSuccessPathStillWorks guards against the offline guard or the
// bounded error-body change regressing the normal online success path.
func TestVLClientSuccessPathStillWorks(t *testing.T) {
	var texts []string
	c := newTestVLClient(t, &texts)
	if _, err := c.EmbedTextContext(context.Background(), "hello"); err != nil {
		t.Fatalf("EmbedText: %v", err)
	}
	if len(texts) != 1 || texts[0] != "search_query: hello" {
		t.Errorf("texts = %v, want [search_query: hello]", texts)
	}
}

// TestEmbedImagesInBatchesReportsReadFailures pins the M15 contract: image
// read failures must surface as an error, not as an apparent success with a
// low count — the old code dropped failed reads with a bare continue and
// returned (0, nil) when every image failed (review 2026-09-17 M15).
func TestEmbedImagesInBatchesReportsReadFailures(t *testing.T) {
	c := NewVLClient("k", "model", 8, "https://provider.example/v1/embeddings", TaskPrefix{})
	items := []ImageBatchItem{
		{ImagePath: filepath.Join(t.TempDir(), "missing1.png")},
		{ImagePath: filepath.Join(t.TempDir(), "missing2.png")},
	}
	updated, err := c.EmbedImagesInBatchesContext(context.Background(), items, 5, 0, nil)
	if err == nil {
		t.Fatal("expected read failures to produce an error, got nil")
	}
	if updated != 0 {
		t.Fatalf("expected 0 updated, got %d", updated)
	}
}

// TestEmbedImagesInBatchesMixedReadFailureMapsValidIndices pins the
// compaction contract between the image batch loop and its onBatch callback:
// images that fail to read are compacted out of the request, and the
// embeddings handed to onBatch align with validIndices, so the caller can map
// result j back to original index validIndices[j]. A regression here would
// silently assign one chunk's vector to a different chunk.
func TestEmbedImagesInBatchesMixedReadFailureMapsValidIndices(t *testing.T) {
	dir := t.TempDir()
	writeImage := func(name string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("png-bytes"), 0o600); err != nil {
			t.Fatalf("write image: %v", err)
		}
		return path
	}
	good1 := writeImage("good1.png")
	missing := filepath.Join(dir, "missing.png")
	good2 := writeImage("good2.png")

	var mu sync.Mutex
	var contentsSeen [][]vlContent
	var batches []struct {
		start        int
		embeddings   [][]float32
		validIndices []int
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req vlRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		mu.Lock()
		contentsSeen = append(contentsSeen, req.Input.Contents)
		mu.Unlock()

		// Answer with one embedding per content, valued by position, so the
		// test can verify the onBatch order matches the compacted indices.
		embeddings := make([]indexedEmbedding, len(req.Input.Contents))
		for k := range req.Input.Contents {
			v := float32(k + 1)
			embeddings[k] = indexedEmbedding{Embedding: []float32{v, v}, Index: k}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(vlResponse{
			Output: struct {
				Embeddings []indexedEmbedding `json:"embeddings"`
			}{Embeddings: embeddings},
		})
	}))
	t.Cleanup(srv.Close)

	c := NewVLClient("k", "model", 2, srv.URL, TaskPrefix{})
	c.http = srv.Client()

	items := []ImageBatchItem{
		{ImagePath: good1, Text: "one"},
		{ImagePath: missing, Text: "gone"},
		{ImagePath: good2, Text: "two"},
	}
	updated, err := c.EmbedImagesInBatchesContext(context.Background(), items, 0, 0,
		func(start int, embeddings [][]float32, validIndices []int) error {
			mu.Lock()
			batches = append(batches, struct {
				start        int
				embeddings   [][]float32
				validIndices []int
			}{start, embeddings, append([]int(nil), validIndices...)})
			mu.Unlock()
			return nil
		})
	if err == nil {
		t.Fatal("expected the read failure to surface as an error, got nil")
	}
	if !strings.Contains(err.Error(), "1 of 3 image(s) could not be read") {
		t.Errorf("error = %q, want read-failure summary", err.Error())
	}
	if updated != 2 {
		t.Fatalf("updated = %d, want 2", updated)
	}
	if len(batches) != 1 {
		t.Fatalf("batches = %d, want 1", len(batches))
	}
	if batches[0].start != 0 {
		t.Errorf("batch start = %d, want 0", batches[0].start)
	}
	if got := batches[0].validIndices; len(got) != 2 || got[0] != 0 || got[1] != 2 {
		t.Errorf("validIndices = %v, want [0 2]", got)
	}
	if len(batches[0].embeddings) != 2 {
		t.Fatalf("onBatch embeddings = %d, want 2", len(batches[0].embeddings))
	}
	// embeddings[j] belongs to original index validIndices[j]: the first
	// embedded image is original 0 (server value 1), the second is original 2
	// (server value 2).
	if got := batches[0].embeddings[0]; len(got) != 2 || got[0] != 1 {
		t.Errorf("embeddings[0] = %v, want [1 1] (original index 0)", got)
	}
	if got := batches[0].embeddings[1]; len(got) != 2 || got[0] != 2 {
		t.Errorf("embeddings[1] = %v, want [2 2] (original index 2)", got)
	}

	// Exactly the two readable images were sent, in compacted order, each as
	// an image content.
	mu.Lock()
	defer mu.Unlock()
	if len(contentsSeen) != 1 {
		t.Fatalf("requests = %d, want 1", len(contentsSeen))
	}
	contents := contentsSeen[0]
	if len(contents) != 2 {
		t.Fatalf("contents = %d, want 2 (failed read compacted out)", len(contents))
	}
	for k, content := range contents {
		if content["image"] == "" {
			t.Errorf("content[%d] has no image field: %v", k, content)
		}
	}
	wantText := map[string]bool{"one": true, "two": true}
	if got := contents[0]["text"]; !wantText[got] {
		t.Errorf("content[0] text = %q, want one of the readable captions", got)
	}
}

// TestSplitIntoBatchesLimits pins the payload limits: no batch may exceed
// vlMaxContents elements or vlMaxImages images, and an item that would break
// a limit starts a new batch. Exceeding these limits is rejected by the
// provider, so a regression here fails every VL sync past the thresholds.
func TestSplitIntoBatchesLimits(t *testing.T) {
	texts := func(n int) []EmbedItem {
		items := make([]EmbedItem, n)
		for i := range items {
			items[i] = EmbedItem{Text: fmt.Sprintf("t%d", i)}
		}
		return items
	}
	images := func(n int) []EmbedItem {
		items := make([]EmbedItem, n)
		for i := range items {
			items[i] = EmbedItem{ImageURI: fmt.Sprintf("data:image/png;base64,i%d", i)}
		}
		return items
	}

	t.Run("text limit", func(t *testing.T) {
		batches := splitIntoBatches(texts(vlMaxContents + 1))
		if len(batches) != 2 {
			t.Fatalf("batches = %d, want 2", len(batches))
		}
		if len(batches[0]) != vlMaxContents || len(batches[1]) != 1 {
			t.Errorf("batch sizes = [%d %d], want [%d 1]", len(batches[0]), len(batches[1]), vlMaxContents)
		}
	})

	t.Run("image limit", func(t *testing.T) {
		batches := splitIntoBatches(images(vlMaxImages + 1))
		if len(batches) != 2 {
			t.Fatalf("batches = %d, want 2", len(batches))
		}
		if len(batches[0]) != vlMaxImages || len(batches[1]) != 1 {
			t.Errorf("batch sizes = [%d %d], want [%d 1]", len(batches[0]), len(batches[1]), vlMaxImages)
		}
	})

	t.Run("image limit flushes mid-batch", func(t *testing.T) {
		// 5 images fill the image budget; a text can still join them; the
		// next image must start a new batch despite the content budget
		// remaining.
		items := images(vlMaxImages)
		items = append(items, EmbedItem{Text: "caption"})
		items = append(items, images(1)...)
		batches := splitIntoBatches(items)
		if len(batches) != 2 {
			t.Fatalf("batches = %d, want 2", len(batches))
		}
		if len(batches[0]) != vlMaxImages+1 {
			t.Errorf("first batch = %d items, want %d (5 images + caption)", len(batches[0]), vlMaxImages+1)
		}
		if len(batches[1]) != 1 || batches[1][0].ImageURI == "" {
			t.Errorf("second batch = %v, want the trailing image alone", batches[1])
		}
	})

	t.Run("empty input", func(t *testing.T) {
		if got := splitIntoBatches(nil); len(got) != 0 {
			t.Errorf("splitIntoBatches(nil) = %v, want no batches", got)
		}
	})

	// Invariant across every case: no batch exceeds either limit.
	t.Run("limits never exceeded", func(t *testing.T) {
		var mixed []EmbedItem
		mixed = append(mixed, texts(vlMaxContents)...)
		mixed = append(mixed, images(vlMaxImages)...)
		mixed = append(mixed, texts(3)...)
		mixed = append(mixed, images(2)...)
		batches := splitIntoBatches(mixed)
		total := 0
		for i, b := range batches {
			imgs := 0
			for _, it := range b {
				if it.ImageURI != "" {
					imgs++
				}
			}
			if len(b) > vlMaxContents {
				t.Errorf("batch %d has %d items, limit %d", i, len(b), vlMaxContents)
			}
			if imgs > vlMaxImages {
				t.Errorf("batch %d has %d images, limit %d", i, imgs, vlMaxImages)
			}
			total += len(b)
		}
		if total != len(mixed) {
			t.Errorf("batches hold %d items, input had %d", total, len(mixed))
		}
	})
}

// TestImageToDataURI pins the per-image byte cap: a normal image still
// encodes to a data URI, while an oversized one is rejected before its bytes
// are read (the file is sparse, so the test uses no real disk space).
func TestImageToDataURI(t *testing.T) {
	t.Run("normal", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "pic.png")
		want := []byte("fake-png-bytes")
		if err := os.WriteFile(path, want, 0o600); err != nil {
			t.Fatalf("write image: %v", err)
		}
		got, err := ImageToDataURI(path, "image/png")
		if err != nil {
			t.Fatalf("ImageToDataURI: %v", err)
		}
		prefix := "data:image/png;base64,"
		if !strings.HasPrefix(got, prefix) {
			t.Fatalf("data URI = %q, want prefix %q", got, prefix)
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(got, prefix))
		if err != nil {
			t.Fatalf("decode data URI: %v", err)
		}
		if string(decoded) != string(want) {
			t.Errorf("decoded = %q, want %q", decoded, want)
		}
	})

	t.Run("oversized", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "huge.png")
		f, err := os.Create(path)
		if err != nil {
			t.Fatalf("create image: %v", err)
		}
		defer f.Close()
		// Sparse truncation: stat reports > maxImageBytes without allocating
		// 100 MiB of disk, so rejection must happen before any read.
		if err := f.Truncate(maxImageBytes + 1); err != nil {
			t.Fatalf("truncate image: %v", err)
		}
		_, err = ImageToDataURI(path, "image/png")
		if err == nil {
			t.Fatal("expected oversized image to be rejected")
		}
		if !strings.Contains(err.Error(), "exceeds") {
			t.Errorf("error = %q, want cap mention", err.Error())
		}
	})
}
