package netbox

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCrossOriginRedirectDoesNotReplayBody(t *testing.T) {
	for _, status := range []int{307, 308} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			received := false
			dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { received = true }))
			defer dst.Close()
			src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, dst.URL, status) }))
			defer src.Close()
			hc := newHTTPClient(nil, 0)
			req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, src.URL, strings.NewReader("secret-value"))
			resp, err := hc.Do(req)
			if resp != nil {
				_ = resp.Body.Close()
			}
			if err == nil {
				t.Error("cross-origin body redirect accepted")
			}
			if received {
				t.Error("write body reached another origin")
			}
		})
	}
}
