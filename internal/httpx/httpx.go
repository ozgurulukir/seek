// Package httpx holds the shared HTTP client policy for the provider
// packages (embed, semantic, extractor/xberg). Two modes:
//
//   - isolated (offline mode, numeric loopback endpoints): no environment
//     proxy and every automatic redirect refused. ProxyFromEnvironment only
//     special-cases the hostname "localhost", so 127.0.0.1/[::1] URLs could
//     otherwise ride HTTP_PROXY, and a loopback service must not be able to
//     steer a private payload to an external host.
//   - same-origin: environment proxy kept, redirects followed only back to
//     the origin of the original request (same scheme and host). Provider
//     payloads (document text, images) are private, so a 307/308 must not
//     re-send them to a different host.
package httpx

import (
	"fmt"
	"net/http"
	"time"
)

// maxRedirectHops bounds same-origin redirect chains.
const maxRedirectHops = 10

// NewClient returns a client with the shared policy. isolated selects the
// offline/loopback mode; see the package comment.
func NewClient(timeout time.Duration, isolated bool) *http.Client {
	client := &http.Client{Timeout: timeout}
	if isolated {
		client.CheckRedirect = denyRedirects
		transport, ok := http.DefaultTransport.(*http.Transport)
		if ok {
			transport = transport.Clone()
		} else {
			transport = &http.Transport{}
		}
		transport.Proxy = nil
		client.Transport = transport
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
// target. Go already strips Authorization/Cookie cross-host, but 307/308
// re-send the body, so the request must simply never leave the origin.
func sameOriginRedirects() func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirectHops {
			return fmt.Errorf("stopped after %d redirects", maxRedirectHops)
		}
		first := via[0].URL
		if req.URL.Scheme != first.Scheme || req.URL.Host != first.Host {
			return fmt.Errorf("cross-origin redirect to %s refused", req.URL)
		}
		return nil
	}
}
