package httpx

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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

// TestSameOriginCanonicalization pins the origin normalization: host case,
// a trailing root dot, and an explicit default port are the same origin;
// any scheme change — http→https upgrade included — and a scheme-relative
// target with no host are not.
func TestSameOriginCanonicalization(t *testing.T) {
	check := NewClient(0, false).CheckRedirect
	cases := []struct {
		name   string
		first  string
		target string
		allow  bool
	}{
		{"host case", "https://api.example.com/v1", "https://API.EXAMPLE.COM/v1", true},
		{"trailing dot", "https://api.example.com/v1", "https://api.example.com./v1", true},
		{"explicit default port", "https://api.example.com:443/v1", "https://api.example.com/v1", true},
		{"explicit default port over http", "http://api.example.com/v1", "http://api.example.com:80/v1", true},
		{"non-default port", "https://api.example.com/v1", "https://api.example.com:8443/v1", false},
		{"https downgrade", "https://api.example.com/v1", "http://api.example.com/v1", false},
		{"http upgrade", "http://api.example.com/v1", "https://api.example.com/v1", false},
		{"hostless target", "https://api.example.com/v1", "/relative", false},
		{"ipv6 loopback", "https://[::1]:8080/v1", "https://[::1]:8080/v2", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			first, _ := http.NewRequest("POST", tc.first, nil)
			target, _ := http.NewRequest("POST", tc.target, nil)
			err := check(target, []*http.Request{first})
			if tc.allow && err != nil {
				t.Fatalf("same-origin redirect refused: %v", err)
			}
			if !tc.allow && err == nil {
				t.Fatal("cross-origin redirect was allowed")
			}
		})
	}
}

// TestSameOriginRedirectsSurviveMalformedInput pins the panic guard: net/http
// always passes a non-empty via chain, but a policy function must refuse
// instead of panicking if handed nothing.
func TestSameOriginRedirectsSurviveMalformedInput(t *testing.T) {
	check := NewClient(0, false).CheckRedirect
	target, _ := http.NewRequest("POST", "https://api.example.com/v1", nil)
	if err := check(target, nil); err == nil {
		t.Fatal("redirect with empty via chain was allowed")
	}
	if err := check(nil, []*http.Request{target}); err == nil {
		t.Fatal("nil redirect target was allowed")
	}
}

// TestCrossOriginErrorOmitsURLSecrets pins that the refusal error never
// echoes userinfo or query data from the redirect target into logs.
func TestCrossOriginErrorOmitsURLSecrets(t *testing.T) {
	check := NewClient(0, false).CheckRedirect
	first, _ := http.NewRequest("POST", "https://api.example.com/v1", nil)
	target, _ := http.NewRequest("POST", "https://user:s3cret@evil.example.net/tag?token=abc123", nil)
	err := check(target, []*http.Request{first})
	if err == nil {
		t.Fatal("cross-origin redirect was allowed")
	}
	for _, secret := range []string{"s3cret", "abc123", "user:"} {
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaks %q: %v", secret, err)
		}
	}
}

// TestSameOriginRedirectEndToEnd runs the policy through a live client: a
// same-origin 307 is followed and a redirect naming a different host
// ("localhost" for a server bound to 127.0.0.1 — same listener, different
// origin string) is refused with the cross-origin error.
func TestSameOriginRedirectEndToEnd(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/target", http.StatusTemporaryRedirect)
	})
	mux.HandleFunc("/target", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("reached"))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := NewClient(0, false)
	resp, err := client.Post(srv.URL+"/moved", "text/plain", strings.NewReader("payload"))
	if err != nil {
		t.Fatalf("same-origin 307 not followed: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("same-origin 307 status = %d, want 200", resp.StatusCode)
	}

	crossMux := http.NewServeMux()
	crossMux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, srv.URL+"/target", http.StatusTemporaryRedirect)
	})
	crossSrv := httptest.NewServer(crossMux)
	defer crossSrv.Close()
	// Rewrite the listener host to the "localhost" name: same socket, but
	// the origin string now differs from the 127.0.0.1 first request.
	_, err = client.Post(strings.Replace(crossSrv.URL, "127.0.0.1", "localhost", 1)+"/moved", "text/plain", strings.NewReader("payload"))
	if err == nil {
		t.Fatal("cross-origin 307 was followed")
	}
	if !strings.Contains(err.Error(), "cross-origin redirect") {
		t.Fatalf("cross-origin refusal error = %v, want named cross-origin error", err)
	}
}
