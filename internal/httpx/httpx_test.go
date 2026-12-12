package httpx

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestIsolatedClientRefusesRedirectsAndProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ok"))
	}))
	defer srv.Close()

	client := NewClient(0, true)
	if client.CheckRedirect == nil {
		t.Fatal("isolated client has no redirect policy")
	}
	if err := client.CheckRedirect(nil, nil); err != http.ErrUseLastResponse {
		t.Fatalf("isolated redirect error = %v, want %v", err, http.ErrUseLastResponse)
	}
	resp, err := client.Get(srv.URL)
	if err != nil {
		t.Fatalf("loopback request rode a proxy or failed: %v", err)
	}
	resp.Body.Close()
}

func TestSameOriginRedirects(t *testing.T) {
	check := NewClient(0, false).CheckRedirect
	if check == nil {
		t.Fatal("non-isolated client has no redirect policy")
	}
	first, _ := http.NewRequest("POST", "https://api.example.com/v1/embeddings", nil)

	same, _ := http.NewRequest("POST", "https://api.example.com/v1/embeddings", nil)
	if err := check(same, []*http.Request{first}); err != nil {
		t.Fatalf("same-origin redirect refused: %v", err)
	}

	hostOnly, _ := http.NewRequest("POST", "http://api.example.com/v1/embeddings", nil)
	if err := check(hostOnly, []*http.Request{first}); err == nil {
		t.Fatal("scheme change was allowed")
	}

	cross, _ := http.NewRequest("POST", "https://evil.example.net/embeddings", nil)
	if err := check(cross, []*http.Request{first}); err == nil {
		t.Fatal("cross-origin redirect was allowed")
	} else if _, ok := err.(*url.Error); ok {
		t.Fatalf("redirect refusal must surface as the plain error, got %T", err)
	}

	via := make([]*http.Request, maxRedirectHops)
	for i := range via {
		via[i], _ = http.NewRequest("GET", "https://api.example.com/loop", nil)
	}
	loop, _ := http.NewRequest("GET", "https://api.example.com/loop", nil)
	if err := check(loop, via); err == nil {
		t.Fatal("redirect loop was allowed past the hop cap")
	}
}
