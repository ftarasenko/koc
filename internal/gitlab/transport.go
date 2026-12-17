package gitlab

import (
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"time"
)

// Transport policy mirrors internal/auth, vault, kube and s3 (an import cycle prevents
// sharing it); keep the copies in sync.
const (
	defaultTimeout        = 60 * time.Second
	responseHeaderTimeout = 60 * time.Second
	maxRedirects          = 5
)

// credentialHeaders are dropped on a cross-host redirect; Go itself strips only
// Authorization, Cookie and Www-Authenticate, not Private-Token.
var credentialHeaders = []string{
	"Authorization",
	"Proxy-Authorization",
	"Cookie",
	"Private-Token",
}

func newHTTPClient(tlsCfg *tls.Config, timeout time.Duration) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone() //nolint:forcetypeassert // documented type of http.DefaultTransport
	tr.TLSClientConfig = tlsCfg
	tr.ResponseHeaderTimeout = responseHeaderTimeout
	return &http.Client{
		Transport:     tr,
		Timeout:       timeout,
		CheckRedirect: sameHostRedirect,
	}
}

// sameHostRedirect strips credentials from a redirect that leaves the origin; net/http
// rebuilds each hop from the original headers, hence the comparison with via[0].
func sameHostRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= maxRedirects {
		return fmt.Errorf("stopped after %d redirects", maxRedirects)
	}
	origin := via[0].URL
	if req.URL.Host == origin.Host && req.URL.Scheme == origin.Scheme {
		return nil
	}
	if via[0].Body != nil && via[0].Body != http.NoBody {
		return fmt.Errorf("refusing cross-origin redirect with a request body")
	}
	for _, h := range credentialHeaders {
		req.Header.Del(h)
	}
	return nil
}

func warnInsecure(target string) {
	fmt.Fprintf(os.Stderr,
		"WARNING: TLS certificate verification is disabled for %s; connections are not secure\n", target)
}

func warnCleartext(target, rawURL string) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "http" {
		return
	}
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return
	}
	fmt.Fprintf(os.Stderr,
		"WARNING: %s is plain HTTP (%s); tokens and repository data are sent unencrypted\n", target, rawURL)
}
