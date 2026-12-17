package gitlab

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRepositoryCredentialsStayOnConfiguredOrigin(t *testing.T) {
	received := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { received = true; w.WriteHeader(http.StatusOK) }))
	defer other.Close()
	c, err := New(Config{URL: "https://gitlab.example.com", Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{other.URL + "/group/repo.git", "http://gitlab.example.com/group/repo.git", "https://user:pass@gitlab.example.com/group/repo.git"} {
		p := &Project{HTTPURLToRepo: raw}
		if _, err := (Git{}).LsRemote(t.Context(), c.GitRemote(p)); err == nil || !strings.Contains(err.Error(), "repository URL must") {
			t.Errorf("git failed to reject unsafe remote %s: %v", raw, err)
		}
		if _, err := c.lfsBatch(t.Context(), raw, "upload", nil); err == nil || !strings.Contains(err.Error(), "repository URL must") {
			t.Errorf("LFS failed to reject unsafe remote %s: %v", raw, err)
		}
	}
	if received {
		t.Fatal("credentials sent to API-supplied foreign host")
	}
}
