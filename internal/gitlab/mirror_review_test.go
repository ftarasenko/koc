package gitlab_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ftarasenko/koc/internal/gitlab"
	"github.com/ftarasenko/koc/internal/gitlab/gitlabtest"
)

func TestMirrorAcceptsRelativeDestination(t *testing.T) {
	s := gitlabtest.New(t, "19.2.9")
	s.AddNamespace("test")
	p := s.AddProject("test", "repo", nil)
	s.Commit(p, "main", map[string]string{"README": "test"}, "initial")
	c, err := gitlab.New(s.Config())
	if err != nil {
		t.Fatal(err)
	}
	proj, err := c.Project(t.Context(), "test/repo")
	if err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "mirror.git")
	relative, err := filepath.Rel(cwd, dest)
	if err != nil {
		t.Fatal(err)
	}
	if err := (gitlab.Git{}).Mirror(t.Context(), c.GitRemote(proj), relative); err != nil {
		t.Fatalf("relative mirror: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "HEAD")); err != nil {
		t.Fatal(err)
	}
}
