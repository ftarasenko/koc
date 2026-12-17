package gitlab_test

import (
	"path/filepath"
	"testing"

	"github.com/ftarasenko/koc/internal/gitlab"
	"github.com/ftarasenko/koc/internal/gitlab/gitlabtest"
)

func TestPushLeaseRejectsConcurrentDestinationCommit(t *testing.T) {
	s := gitlabtest.New(t, "19.2.9")
	s.AddNamespace("test")
	p := s.AddProject("test", "repo", nil)
	old := s.Commit(p, "main", map[string]string{"README": "initial"}, "initial")
	c, err := gitlab.New(s.Config())
	if err != nil {
		t.Fatal(err)
	}
	project, err := c.Project(t.Context(), "test/repo")
	if err != nil {
		t.Fatal(err)
	}
	r := c.GitRemote(project)
	dir := filepath.Join(t.TempDir(), "mirror.git")
	g := gitlab.Git{}
	if err := g.Mirror(t.Context(), r, dir); err != nil {
		t.Fatal(err)
	}
	concurrent := s.Commit(p, "main", map[string]string{"README": "concurrent"}, "concurrent")
	err = g.Push(t.Context(), dir, r, []gitlab.RefUpdate{{Ref: "refs/heads/main", Force: true, ExpectedSHA: old}})
	if err == nil {
		t.Fatal("stale force lease succeeded")
	}
	refs, err := g.LsRemote(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if refs["refs/heads/main"] != concurrent {
		t.Fatal("concurrent destination commit lost")
	}
}

func TestPushRequiresAtomicCapability(t *testing.T) {
	s := gitlabtest.New(t, "19.2.9")
	s.AddNamespace("test")
	p := s.AddProject("test", "repo", nil)
	old := s.Commit(p, "main", map[string]string{"README": "initial"}, "initial")
	c, err := gitlab.New(s.Config())
	if err != nil {
		t.Fatal(err)
	}
	project, err := c.Project(t.Context(), "test/repo")
	if err != nil {
		t.Fatal(err)
	}
	r := c.GitRemote(project)
	g := gitlab.Git{}
	dir := filepath.Join(t.TempDir(), "mirror.git")
	if err := g.Mirror(t.Context(), r, dir); err != nil {
		t.Fatal(err)
	}
	concurrent := s.Commit(p, "main", map[string]string{"README": "concurrent"}, "concurrent")
	s.SetAtomicPush(p, false)
	if err := g.Push(t.Context(), dir, r, []gitlab.RefUpdate{{Ref: "refs/heads/main", Force: true, ExpectedSHA: concurrent}}); err == nil {
		t.Fatal("push without atomic server capability succeeded")
	}
	refs, err := g.LsRemote(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if refs["refs/heads/main"] == old {
		t.Fatal("unsupported atomic push changed ref")
	}
}

func TestPushAtomicRejectsAllRefs(t *testing.T) {
	s := gitlabtest.New(t, "19.2.9")
	s.AddNamespace("test")
	p := s.AddProject("test", "repo", nil)
	for _, branch := range []string{"main", "other"} {
		s.Commit(p, branch, map[string]string{"README": "initial"}, "initial")
	}
	c, err := gitlab.New(s.Config())
	if err != nil {
		t.Fatal(err)
	}
	project, err := c.Project(t.Context(), "test/repo")
	if err != nil {
		t.Fatal(err)
	}
	r := c.GitRemote(project)
	g := gitlab.Git{}
	before, err := g.LsRemote(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "mirror.git")
	if err := g.Mirror(t.Context(), r, dir); err != nil {
		t.Fatal(err)
	}
	newMain := s.Commit(p, "main", map[string]string{"README": "new main"}, "new main")
	newDir := filepath.Join(t.TempDir(), "new.git")
	if err := g.Mirror(t.Context(), r, newDir); err != nil {
		t.Fatal(err)
	}
	if err := g.Push(t.Context(), dir, r, []gitlab.RefUpdate{{Ref: "refs/heads/main", Force: true, ExpectedSHA: newMain}}); err != nil {
		t.Fatal(err)
	}
	dir = newDir
	concurrent := s.Commit(p, "other", map[string]string{"README": "concurrent"}, "concurrent")
	err = g.Push(t.Context(), dir, r, []gitlab.RefUpdate{{Ref: "refs/heads/main"}, {Ref: "refs/heads/other"}})
	if err == nil {
		t.Fatal("rejected ref push succeeded")
	}
	after, err := g.LsRemote(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if after["refs/heads/other"] != concurrent || after["refs/heads/main"] != before["refs/heads/main"] {
		t.Fatal("atomic rejection changed destination refs")
	}
}
