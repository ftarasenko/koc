package gitlab

import (
	"net/http"
	"strings"
	"testing"
)

func TestIncludeSupportsDefaultBranchAndCommitSHA(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v4/projects/a/b" || r.URL.EscapedPath() == "/api/v4/projects/a%2Fb":
			_, _ = w.Write([]byte(`{"id":1,"default_branch":"main"}`))
		case strings.Contains(r.URL.Path, "/repository/commits/main"), strings.Contains(r.URL.Path, "/repository/commits/0123456789012345678901234567890123456789"):
			_, _ = w.Write([]byte(`{"id":"0123456789012345678901234567890123456789"}`))
		default:
			http.NotFound(w, r)
		}
	})
	for _, ref := range []string{"", "0123456789012345678901234567890123456789"} {
		if ok, err := c.IncludeExists(t.Context(), "a/b", ref); err != nil || !ok {
			t.Fatalf("ref %q: found=%t err=%v", ref, ok, err)
		}
	}
	if ok, err := c.IncludeExists(t.Context(), "missing/project", ""); err != nil || ok {
		t.Fatalf("missing include project: found=%t err=%v", ok, err)
	}
}
