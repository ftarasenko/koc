//go:build functional

package functional

import (
	"strings"
	"testing"

	"github.com/ftarasenko/koc/internal/gitlab"
	"github.com/ftarasenko/koc/internal/gitlab/gitlabtest"
)

// koc's GitLab path end to end: the real binary moving a project between two
// internal/gitlab/gitlabtest instances, with git itself pushing over smart HTTP.
// It needs no cloud, only the git binary.

func gitlabRunner(src, dst *gitlabtest.Server) runner {
	return runner{env: append(baseEnv(),
		"GITLAB_SRC_URL="+src.URL, "GITLAB_SRC_TOKEN="+src.Token,
		"GITLAB_URL="+dst.URL, "GITLAB_TOKEN="+dst.Token)}
}

func TestGitLabProjectMigrate(t *testing.T) {
	src := gitlabtest.New(t, "18.2.8")
	src.AddNamespace("group")
	sp := src.AddProject("group", "region-a", map[string]any{"visibility": "private"})
	src.Commit(sp, "master", map[string]string{"README.md": "region"}, "initial")
	src.Settle(sp)
	val := "v1"
	sp.Variables = []gitlab.Variable{{Key: "A_VAR", Value: &val, VariableType: "env_var", EnvironmentScope: "*"}}

	dst := gitlabtest.New(t, "19.2.9")
	dst.AddNamespace("group")
	r := gitlabRunner(src, dst)
	args := []string{"gitlab", "project", "migrate", "--name", "region-a", "--namespace", "group"}

	var preview []map[string]any
	r.json(t, &preview, "gitlab", "project", "migrate", "--name", "region-a", "--namespace", "group", "--dry-run")
	if dst.Project("group/region-a") != nil {
		t.Fatal("--dry-run created the project")
	}
	if msg := r.fails(t, "gitlab", "project", "migrate", "--name", "region-a", "--namespace", "group", "--verify"); !strings.Contains(msg, "differ") {
		t.Errorf("verify before the move: stderr %q", msg)
	}

	var rows []map[string]any
	r.json(t, &rows, "gitlab", "project", "migrate", "--name", "region-a", "--namespace", "group")
	dp := dst.Project("group/region-a")
	if dp == nil || dst.Ref(dp, "refs/heads/master") != src.Ref(sp, "refs/heads/master") {
		t.Fatalf("project or master missing on the destination; rows %v", rows)
	}
	if len(dp.Variables) != 1 || *dp.Variables[0].Value != "v1" {
		t.Errorf("variables %+v", dp.Variables)
	}

	out := r.ok(t, append(args, "-f", "value", "-c", "Action")...)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line != "up to date" && line != "exists" {
			t.Errorf("second run did %q; want nothing to change\n%s", line, out)
		}
	}
	r.ok(t, append(args, "--verify")...)

	// A destination older than the source is refused before anything is read.
	older := gitlabtest.New(t, "17.0.0")
	if msg := gitlabRunner(src, older).fails(t, args...); !strings.Contains(msg, "newer than destination") {
		t.Errorf("older destination: stderr %q", msg)
	}
}
