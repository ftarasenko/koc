package gitlabtest

import "testing"

func TestNewSkipsWithoutHTTPBackend(t *testing.T) {
	t.Setenv("GIT_EXEC_PATH", t.TempDir())
	skipped := false
	t.Run("missing backend", func(t *testing.T) {
		defer func() { skipped = t.Skipped() }()
		New(t, "19.2.9")
	})
	if !skipped {
		t.Fatal("fake requires git http-backend but did not skip")
	}
}
