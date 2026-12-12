// Package httpx holds the shared HTTP client policy for the provider
// packages (embed, semantic, extractor/xberg). Two modes:
//
//   - isolated (offline mode, numeric loopback endpoints): no environment
//     proxy and every automatic redirect refused. ProxyFromEnvironment only
//     special-cases the hostname "localhost", so 127.0.0.1/[::1] URLs could
//     otherwise ride HTTP_PROXY, and a loopback service must not be able to
//     steer a private payload to an external host.
//   - same-origin: environment proxy kept, redirects followed only back to
//     the origin of the original request (same canonical scheme, host, and
//     effective port). Provider payloads (document text, images) are
//     private, so a 307/308 must not re-send them to a different host. A
//     scheme change of any kind — including an http→https upgrade — is not
//     same-origin; configure the final URL directly instead.
package httpx

import (
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// maxRedirectHops bounds same-origin redirect chains.
const maxRedirectHops = 10

// isolatedTransport is the shared proxy-free transport for isolated
// clients. http.Transport is safe for concurrent use, so one clone serves
// every isolated client and keeps their connection pools instead of
// fragmenting a fresh pool per client.
var isolatedTransport = cloneDefaultTransport()

func cloneDefaultTransport() *http.Transport {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if ok {
		transport = transport.Clone()
	} else {
		transport = &http.Transport{}
	}
	transport.Proxy = nil
	return transport
}

// NewClient returns a client with the shared policy. isolated selects the
// offline/loopback mode; see the package comment.
func NewClient(timeout time.Duration, isolated bool) *http.Client {
	client := &http.Client{Timeout: timeout}
	if isolated {
		client.CheckRedirect = denyRedirects
		client.Transport = isolatedTransport
		return client
	}
	client.CheckRedirect = sameOriginRedirects()
	return client
}

// denyRedirects refuses every automatic redirect.
func denyRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

// sameOriginRedirects allows a redirect only back to the origin of the
// original request; anything else is refused with an error naming the
// target's scheme and host. Go already strips Authorization/Cookie
// cross-host, but 307/308 re-send the body, so the request must simply
// never leave the origin. The function is defensive about malformed input
// (nil requests, an empty via chain that net/http never produces) instead
// of panicking.
func sameOriginRedirects() func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if req == nil || req.URL == nil || len(via) == 0 || via[0] == nil || via[0].URL == nil {
			return fmt.Errorf("refused redirect without a previous request")
		}
		if len(via) >= maxRedirectHops {
			return fmt.Errorf("stopped after %d redirects", maxRedirectHops)
		}
		if !isSameOrigin(via[0].URL, req.URL) {
			// Name only scheme and host: the full target URL can carry
			// userinfo credentials and query tokens into logs and errors.
			return fmt.Errorf("cross-origin redirect to %s://%s refused", req.URL.Scheme, req.URL.Host)
		}
		return nil
	}
}

// isSameOrigin reports whether target shares the canonical origin of
// first: equal-fold scheme, case-insensitive hostname (a single trailing
// root dot ignored), and equal effective port with scheme defaults filled
// in — so https://api.example.com:443 and https://API.EXAMPLE.com are the
// same origin, while any scheme change (http→https included) is not. A
// URL without a hostname has no origin to compare and never matches.
func isSameOrigin(first, target *url.URL) bool {
	if first.Hostname() == "" || target.Hostname() == "" {
		return false
	}
	if !strings.EqualFold(first.Scheme, target.Scheme) {
		return false
	}
	if canonicalHostname(first.Hostname()) != canonicalHostname(target.Hostname()) {
		return false
	}
	return effectivePort(first) == effectivePort(target)
}

func canonicalHostname(hostname string) string {
	return strings.TrimSuffix(strings.ToLower(hostname), ".")
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err == nil {
			return strconv.Itoa(n)
		}
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return "443"
	case "http":
		return "80"
	default:
		return ""
	}
}
