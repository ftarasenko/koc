package gitlabcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/ftarasenko/koc/internal/gitlab"
	"github.com/ftarasenko/koc/internal/gitlab/gitlabtest"
	outcome "github.com/ftarasenko/koc/internal/migration"
	"github.com/ftarasenko/koc/internal/output"
)

const testKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIFakeKeyMaterialForTestsOnly0000000000000 deploy@example"

func strp(s string) *string { return &s }

// seedSource builds a region project the way the installer forks it and an
// operator then customises it.
func seedSource(t *testing.T) (*gitlabtest.Server, *gitlabtest.Project) {
	t.Helper()
	src := gitlabtest.New(t, "18.2.8")
	src.AddNamespace("project_k/deployments")
	p := src.AddProject("project_k/deployments", "region-a", map[string]any{
		"visibility": "private", "merge_method": "merge", "ci_default_git_depth": 20.0, "issues_access_level": "disabled",
	})
	ci := "variables:\n  KEYSTACK_RELEASE: &KEYSTACK_RELEASE ks2026.1\ninclude:\n" +
		"  - project: project_k/ci\n    ref: *KEYSTACK_RELEASE\n    file: keystack.yml\n" +
		"  - project: project_k/ci\n    ref: $RELEASE\n    file: other.yml\n  - local: extra.yml\n"
	base := src.Commit(p, "master", map[string]string{".gitlab-ci.yml": ci, "README.md": "region"}, "initial")
	src.Tag(p, "ks2026.1", base)
	src.Commit(p, "master", map[string]string{"inventory": "vip: 192.0.2.10\nhost: 127.0.0.1\n"}, "customer inventory")
	src.Commit(p, "customer/tuning", map[string]string{"tuning.yml": "ratio: 4"}, "tuning")
	src.Settle(p)

	p.Variables = []gitlab.Variable{
		{Key: "PLAIN", Value: strp("plain"), VariableType: "env_var", EnvironmentScope: "*"},
		{Key: "MASKED", Value: strp("masked-value-123"), VariableType: "env_var", Masked: true, EnvironmentScope: "*"},
		{Key: "FILEVAR", Value: strp("line1\nline2"), VariableType: "file", EnvironmentScope: "*", Description: strp("a file")},
		{Key: "SCOPED", Value: strp("prod"), VariableType: "env_var", EnvironmentScope: "production", Protected: true},
	}
	// The source keeps its default-branch rule but tightens merge to Owners.
	p.Protected[0].MergeAccessLevels = []gitlab.AccessLevel{{AccessLevel: 50}}
	p.Protected = append(p.Protected, gitlab.ProtectedBranch{Name: "customer/*",
		PushAccessLevels: []gitlab.AccessLevel{{AccessLevel: 40}}, MergeAccessLevels: []gitlab.AccessLevel{{AccessLevel: 30}}})
	p.ProtectedTags = []gitlab.ProtectedTag{{Name: "ks*", CreateAccessLevels: []gitlab.AccessLevel{{AccessLevel: 40}}}}
	p.Schedules = []gitlab.Schedule{{ID: 1, Description: "nightly", Ref: "refs/heads/master", Cron: "0 3 * * *", Active: true,
		Variables: []gitlab.ScheduleVariable{{Key: "MODE", Value: "dry", VariableType: "env_var"}}}}
	keyExpiry, memberExpiry := "2031-01-01T00:00:00.000Z", "2030-01-01"
	src.AddDeployKey(p, "ci-deploy", testKey, false).ExpiresAt = &keyExpiry
	p.Hooks = []gitlab.Hook{{ID: 1, URL: "https://hooks.example.com/region-a"}}
	p.Members = []gitlab.Member{{Username: "alice", State: "active", AccessLevel: 40, ExpiresAt: &memberExpiry},
		{Username: "bob", State: "active", AccessLevel: 30}}
	p.OpenMRs = 2
	return src, p
}

func seedDestination(t *testing.T) *gitlabtest.Server {
	t.Helper()
	dst := gitlabtest.New(t, "19.2.9")
	dst.AddNamespace("project_k/deployments")
	dst.AddNamespace("project_k")
	ci := dst.AddProject("project_k", "ci", nil)
	dst.Commit(ci, "ks2026.2", map[string]string{"keystack.yml": "x"}, "ci")
	dst.AddUser("alice", "active")
	dst.AddUser("bob", "active")
	return dst
}

func client(t *testing.T, s *gitlabtest.Server) *gitlab.Client {
	t.Helper()
	c, err := gitlab.New(s.Config())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type migrateRow struct {
	Object, Name, Action, Detail string
	SourceID, DestinationID      int
}

func migrate(t *testing.T, src, dst *gitlabtest.Server, opts migrateOptions) ([]migrateRow, error) {
	t.Helper()
	if opts.name == "" {
		opts.name, opts.namespace = "region-a", "project_k/deployments"
	}
	opts.workDir = t.TempDir()
	env := migrateEnv{src: client(t, src), dst: client(t, dst), git: gitlab.Git{}}
	var buf bytes.Buffer
	err := runProjectMigrate(context.Background(), env, &output.Options{Format: output.FormatJSON}, opts, &buf)
	var rows []migrateRow
	if buf.Len() > 0 {
		if jerr := json.Unmarshal(buf.Bytes(), &rows); jerr != nil {
			t.Fatalf("decoding output: %v\n%s", jerr, buf.String())
		}
	}
	return rows, err
}

func find(rows []migrateRow, object, name string) *migrateRow {
	for i := range rows {
		if rows[i].Object == object && rows[i].Name == name {
			return &rows[i]
		}
	}
	return nil
}

func wantAction(t *testing.T, rows []migrateRow, object, name, action string) {
	t.Helper()
	var seen []string
	for _, r := range rows {
		if r.Object == object && r.Name == name {
			if r.Action == action {
				return
			}
			seen = append(seen, r.Action+" ("+r.Detail+")")
		}
	}
	t.Errorf("%s %q: actions %v, want %q", object, name, seen, action)
}

func writes(s *gitlabtest.Server) int {
	n := 0
	for k, v := range s.Requests {
		if !strings.HasPrefix(k, "GET ") {
			n += v
		}
	}
	return n
}

func TestMigrate_NewProject(t *testing.T) {
	src, sp := seedSource(t)
	dst := seedDestination(t)

	rows, err := migrate(t, src, dst, migrateOptions{dryRun: true})
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if n := writes(dst); n != 0 || dst.Project("project_k/deployments/region-a") != nil {
		t.Fatalf("dry run wrote to the destination: %v", dst.Requests)
	}
	wantAction(t, rows, "project", "project_k/deployments/region-a", "would create")
	wantAction(t, rows, "branch", "master", "would create")
	wantAction(t, rows, "variable", "SCOPED [production]", "would create")
	wantAction(t, rows, "schedule", "nightly (0 3 * * *)", "would create")

	rows, err = migrate(t, src, dst, migrateOptions{})
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	dp := dst.Project("project_k/deployments/region-a")
	if dp == nil {
		t.Fatal("destination project was not created")
	}
	checkMapping := func(rows []migrateRow) {
		t.Helper()
		proj := find(rows, "project", "project_k/deployments/region-a")
		schedule := find(rows, "schedule", "nightly (0 3 * * *)")
		if proj == nil || proj.SourceID != sp.ID || proj.DestinationID != dp.ID || schedule == nil || schedule.SourceID != sp.Schedules[0].ID || schedule.DestinationID != dp.Schedules[0].ID {
			t.Fatalf("ID mapping: project=%+v schedule=%+v", proj, schedule)
		}
	}
	checkMapping(rows)
	for _, ref := range []string{"refs/heads/master", "refs/heads/customer/tuning", "refs/tags/ks2026.1"} {
		if got, want := dst.Ref(dp, ref), src.Ref(sp, ref); got != want || got == "" {
			t.Errorf("%s: destination %q, source %q", ref, got, want)
		}
	}
	if dp.DefaultBranch != "master" || dp.Attrs["issues_access_level"] != "disabled" || dp.Attrs["ci_default_git_depth"] != 20.0 {
		t.Errorf("project settings: default %q, attrs %v", dp.DefaultBranch, dp.Attrs)
	}

	vars := map[string]gitlab.Variable{}
	for _, v := range dp.Variables {
		vars[varName(v)] = v
	}
	if v := vars["FILEVAR"]; v.VariableType != "file" || *v.Value != "line1\nline2" || v.Description == nil {
		t.Errorf("FILEVAR = %+v", v)
	}
	if v := vars["SCOPED [production]"]; !v.Protected || *v.Value != "prod" {
		t.Errorf("SCOPED = %+v", v)
	}
	if _, ok := vars["HIDDEN"]; ok {
		t.Error("a hidden variable was created without its value")
	}

	// The default-branch rule GitLab made on the first push is replaced by the source's.
	wantAction(t, rows, "protected branch", "master", "replaced")
	wantAction(t, rows, "protected branch", "customer/*", "created")
	for _, b := range dp.Protected {
		if b.Name == "master" && gitlab.RoleLevels(b.MergeAccessLevels)[0] != 50 {
			t.Errorf("master merge levels %v, want the source's [50]", gitlab.RoleLevels(b.MergeAccessLevels))
		}
	}
	if len(dp.ProtectedTags) != 1 || dp.ProtectedTags[0].Name != "ks*" {
		t.Errorf("protected tags %+v", dp.ProtectedTags)
	}
	if len(dp.Schedules) != 1 || dp.Schedules[0].Active || len(dp.Schedules[0].Variables) != 1 {
		t.Errorf("schedules %+v, want one inactive with its variable", dp.Schedules)
	}
	if len(dp.DeployKeys) != 1 {
		t.Errorf("deploy keys %v", dp.DeployKeys)
	} else if k := dst.DeployKey(dp.DeployKeys[0]); k.ExpiresAt == nil || *k.ExpiresAt != "2031-01-01T00:00:00.000Z" {
		t.Errorf("deploy key expiry %v, want the source's", k.ExpiresAt)
	}
	if i := slices.IndexFunc(dp.Members, func(m gitlab.Member) bool { return m.Username == "alice" }); i < 0 ||
		dp.Members[i].ExpiresAt == nil || *dp.Members[i].ExpiresAt != "2030-01-01" {
		t.Errorf("members %+v, want alice expiring as on the source", dp.Members)
	}
	wantAction(t, rows, "member", "alice", "added")
	wantAction(t, rows, "member", "bob", "added")
	wantAction(t, rows, "webhook", "#1", "not copied")
	wantAction(t, rows, "merge requests", "2 open", "not copied")
	wantAction(t, rows, "check", "project_k/ci@ks2026.1", "warning")
	if r := find(rows, "check", "127.0.0.1"); r == nil || !strings.Contains(r.Detail, "inventory") {
		t.Errorf("domain check row %+v, want inventory named", r)
	}
	if find(rows, "check", "project_k/ci@$RELEASE") != nil {
		t.Error("a ref given by a CI variable was checked")
	}

	// A second run finds everything in place and writes nothing.
	before := writes(dst)
	rows, err = migrate(t, src, dst, migrateOptions{})
	if err != nil {
		t.Fatalf("second run: %v", err)
	}
	if after := writes(dst); after != before {
		t.Errorf("second run wrote %d request(s): %v", after-before, dst.Requests)
	}
	checkMapping(rows)
	wantAction(t, rows, "project", "project_k/deployments/region-a", "exists")
	wantAction(t, rows, "branch", "master", "up to date")
	wantAction(t, rows, "variable", "PLAIN", "up to date")
	wantAction(t, rows, "protected branch", "master", "up to date")
	wantAction(t, rows, "schedule", "nightly (0 3 * * *)", "up to date")
	wantAction(t, rows, "deploy key", "ci-deploy", "up to date")
	wantAction(t, rows, "member", "alice", "up to date")
}

func TestMigrate_Verify(t *testing.T) {
	src, sp := seedSource(t)
	dst := seedDestination(t)
	rows, err := migrate(t, src, dst, migrateOptions{verify: true})
	if err == nil || writes(dst) != 0 {
		t.Fatalf("verify before the move: err %v, %d write(s)", err, writes(dst))
	}
	wantAction(t, rows, "project", "project_k/deployments/region-a", "would create")

	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	if rows, err = migrate(t, src, dst, migrateOptions{verify: true}); err != nil || len(rows) != 0 {
		t.Fatalf("verify after the move: err %v, rows %v", err, rows)
	}

	src.Commit(sp, "master", map[string]string{"late.txt": "x"}, "changed after the move")
	rows, err = migrate(t, src, dst, migrateOptions{verify: true})
	if err == nil || len(rows) != 1 {
		t.Fatalf("verify after a new commit: err %v, rows %v", err, rows)
	}
	wantAction(t, rows, "branch", "master", "would update")
}

// region1 exists on the destination with the installer's unrelated history:
// the run must stop before writing, and --overwrite-branch must get through
// the branch protection and put it back.
func TestMigrate_DivergedBranch(t *testing.T) {
	src, sp := seedSource(t)
	dst := seedDestination(t)
	dp := dst.AddProject("project_k/deployments", "region-a", nil)
	dst.Commit(dp, "master", map[string]string{"README.md": "installer template"}, "template")
	dst.Commit(dp, "ks2026.2", map[string]string{"README.md": "release"}, "release")
	dst.Settle(dp)
	dp.Variables = []gitlab.Variable{{Key: "PLAIN", Value: strp("old"), VariableType: "env_var", EnvironmentScope: "*"}}

	rows, err := migrate(t, src, dst, migrateOptions{})
	if err == nil || !strings.Contains(err.Error(), "nothing was written") {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if n := writes(dst); n != 0 {
		t.Fatalf("a refused run wrote: %v", dst.Requests)
	}
	wantAction(t, rows, "branch", "master", "conflict")
	wantAction(t, rows, "branch", "ks2026.2", "kept")
	wantAction(t, rows, "branch", "customer/tuning", "pending create")

	rows, err = migrate(t, src, dst, migrateOptions{overwrite: []string{"master"}, overwriteVariables: true})
	if err != nil {
		t.Fatalf("with --overwrite-branch: %v", err)
	}
	wantAction(t, rows, "branch", "master", "overwritten")
	if got, want := dst.Ref(dp, "refs/heads/master"), src.Ref(sp, "refs/heads/master"); got != want {
		t.Errorf("master = %s, want %s", got, want)
	}
	for _, b := range dp.Protected {
		if b.Name == "master" && b.AllowForcePush {
			t.Error("allow_force_push was left enabled on master")
		}
	}
	// An existing project keeps its own differing rule; only reported.
	wantAction(t, rows, "protected branch", "master", "kept")
	wantAction(t, rows, "variable", "PLAIN", "updated")
	if *dp.Variables[0].Value != "plain" {
		t.Errorf("PLAIN = %q after update", *dp.Variables[0].Value)
	}
}

func TestMigrate_RefusesOlderDestination(t *testing.T) {
	src, _ := seedSource(t)
	dst := seedDestination(t)
	dst.Version = "18.1.0-ee"
	if _, err := migrate(t, src, dst, migrateOptions{}); err == nil || !strings.Contains(err.Error(), "newer than destination") {
		t.Fatalf("err = %v", err)
	}
}

func TestMigrate_MissingDestinationGroup(t *testing.T) {
	src, _ := seedSource(t)
	dst := gitlabtest.New(t, "19.2.9")
	_, err := migrate(t, src, dst, migrateOptions{})
	if err == nil || !strings.Contains(err.Error(), "created by the installer") {
		t.Fatalf("err = %v", err)
	}
}

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"18.2.8", "19.2.9", -1}, {"19.2.9-ee", "19.2.9", 0}, {"19.10.0", "19.9.1", 1}, {"18.2", "18.2.0", 0},
	} {
		if got := compareVersions(c.a, c.b); got != c.want {
			t.Errorf("compareVersions(%q, %q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestSourceDomain(t *testing.T) {
	for in, want := range map[string]string{
		"https://gitlab.lab.example.com":  "lab.example.com",
		"https://gitlab.example.com:8443": "example.com",
		"http://127.0.0.1:8080":           "127.0.0.1",
		"https://example.com":             "example.com",
	} {
		if got := sourceDomain(in); got != want {
			t.Errorf("sourceDomain(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCIIncludes(t *testing.T) {
	single := []byte("include:\n  project: a/b\n  ref: main\n")
	incs, err := ciIncludes(single)
	if err != nil || len(incs) != 1 || incs[0].Ref != "main" {
		t.Errorf("single include: %+v, %v", incs, err)
	}
	none, err := ciIncludes([]byte("stages: [a]\n"))
	if err != nil || len(none) != 0 {
		t.Errorf("no include: %+v, %v", none, err)
	}
	if _, err := ciIncludes([]byte("include: [\n")); err == nil {
		t.Error("broken YAML was accepted")
	}
}

// A wildcard rule protecting an overwritten branch is unlocked for the push and locked again.
func TestMigrate_OverwriteUnderWildcardRule(t *testing.T) {
	src, sp := seedSource(t)
	dst := seedDestination(t)
	dp := dst.AddProject("project_k/deployments", "region-a", nil)
	dst.Commit(dp, "customer/tuning", map[string]string{"x": "destination only"}, "diverged")
	dp.DefaultBranch = "customer/tuning"
	dp.Protected = []gitlab.ProtectedBranch{{Name: "customer/*",
		PushAccessLevels: []gitlab.AccessLevel{{AccessLevel: 40}}, MergeAccessLevels: []gitlab.AccessLevel{{AccessLevel: 30}}}}

	_, err := migrate(t, src, dst, migrateOptions{overwrite: []string{"customer/tuning"}})
	if err == nil || !strings.Contains(err.Error(), "wildcard") || dst.Requests["PATCH protected_branch"] != 0 || dst.Ref(dp, "refs/heads/customer/tuning") == src.Ref(sp, "refs/heads/customer/tuning") {
		t.Fatalf("unsafe overwrite: %v", err)
	}
}

// A first run that created the project but failed to push leaves an empty
// repository; the rerun still treats GitLab's first-push rule as replaceable.
func TestMigrate_RerunOnEmptyProject(t *testing.T) {
	src, _ := seedSource(t)
	dst := seedDestination(t)
	dst.AddProject("project_k/deployments", "region-a", nil)
	rows, err := migrate(t, src, dst, migrateOptions{})
	if err != nil {
		t.Fatalf("migrate: %v", err)
	}
	wantAction(t, rows, "protected branch", "master", "replaced")
}

// GitLab's first-push worker runs after the push returns and resets HEAD to the
// branch it saw then; a default other than "master" must survive it.
func TestMigrate_DefaultBranchSurvivesFirstPush(t *testing.T) {
	src, sp := seedSource(t)
	sp.DefaultBranch = "customer/tuning"
	dst := seedDestination(t)
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	dp := dst.Project("project_k/deployments/region-a")
	if dp.DefaultBranch != "customer/tuning" {
		t.Errorf("default branch %q, want customer/tuning", dp.DefaultBranch)
	}
	for _, b := range dp.Protected {
		if b.Name == "customer/tuning" {
			t.Error("GitLab's first-push rule on customer/tuning was kept; the source covers it with customer/* only")
		}
	}
}

func TestMigrate_VariableEdgeCases(t *testing.T) {
	src, sp := seedSource(t)
	dst := seedDestination(t)
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	dp := dst.Project("project_k/deployments/region-a")
	for i := range dp.Variables {
		if dp.Variables[i].Key == "PLAIN" {
			dp.Variables[i].Hidden = true // set hidden by hand on the destination
		}
	}
	for i := range sp.Variables {
		if sp.Variables[i].Key == "FILEVAR" {
			sp.Variables[i].Description = strp("edited")
		}
	}
	dp.DefaultBranch = "customer/tuning"

	rows, err := migrate(t, src, dst, migrateOptions{dryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	wantAction(t, rows, "project", "project_k/deployments/region-a", "would update")
	wantAction(t, rows, "variable", "PLAIN", "not copied")
	wantAction(t, rows, "variable", "FILEVAR", "not copied")

	before := dst.Requests["PUT variable"]
	if _, err := migrate(t, src, dst, migrateOptions{overwriteVariables: true}); !errors.Is(err, outcome.ErrPartial) {
		t.Fatalf("expected hidden variable gap: %v", err)
	}
	if got := dst.Requests["PUT variable"] - before; got != 1 {
		t.Errorf("%d variable update(s), want only FILEVAR's", got)
	}
}

func TestProtects(t *testing.T) {
	b := map[string]bool{"release/1.2": true}
	for rule, want := range map[string]bool{"release/*": true, "release/1.2": true, "rel*": true, "release": false, "release/1.?": false} {
		if got := protects(rule, b); got != want {
			t.Errorf("protects(%q) = %t, want %t", rule, got, want)
		}
	}
}

// GitLab takes a push only once the LFS objects its pointers name are in its store.
func TestMigrate_LFS(t *testing.T) {
	src, sp := seedSource(t)
	dst := seedDestination(t)
	data := bytes.Repeat([]byte("lfs payload "), 1000)
	ptr := src.AddLFS(sp, data)
	src.Commit(sp, "lfs", map[string]string{"payload.dat": ptr}, "an LFS file")

	rows, err := migrate(t, src, dst, migrateOptions{dryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	wantAction(t, rows, "lfs", "1 object(s)", "would copy")
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if got := dst.LFSObject(dst.Project("project_k/deployments/region-a"), hex.EncodeToString(sum[:])); !bytes.Equal(got, data) {
		t.Errorf("LFS object on the destination: %d bytes", len(got))
	}
	if rows, err = migrate(t, src, dst, migrateOptions{verify: true}); err != nil || len(rows) != 0 {
		t.Fatalf("verify after the move: err %v, rows %v", err, rows)
	}
}

func TestInheritedVariableGaps(t *testing.T) {
	src, _ := seedSource(t)
	dst := seedDestination(t)
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	src.InstanceVariables = []gitlab.Variable{{Key: "INSTANCE", Value: strp("never-log-this")}, {Key: "PLAIN"}}
	src.GroupVariables = map[string][]gitlab.Variable{
		"project_k":             {{Key: "OUTER"}, {Key: "INSTANCE"}},
		"project_k/deployments": {{Key: "SCOPED", EnvironmentScope: "other"}, {Key: "INNER"}},
	}
	dst.GroupVariables = map[string][]gitlab.Variable{"project_k": {{Key: "INNER"}}}
	before := writes(dst)
	rows, err := migrate(t, src, dst, migrateOptions{verify: true})
	var partial *outcome.PartialError
	if !errors.As(err, &partial) || len(rows) != 3 || writes(dst) != before {
		t.Fatalf("err=%v rows=%v", err, rows)
	}
	for _, key := range []string{"OUTER", "INSTANCE", "SCOPED [other]"} {
		wantAction(t, rows, "inherited variable", key, "not copied")
	}
	for _, row := range rows {
		if strings.Contains(row.Detail, "never-log-this") {
			t.Fatal("exposed variable value")
		}
	}
}

// A wildcard variable on the destination does not stand in for a source
// variable scoped to an environment.
func TestInheritedScopedVariableNotHiddenByWildcard(t *testing.T) {
	src, _ := seedSource(t)
	dst := seedDestination(t)
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	src.GroupVariables = map[string][]gitlab.Variable{
		"project_k": {{Key: "DEPLOY", EnvironmentScope: "production"}, {Key: "COVERED", EnvironmentScope: "production"}},
	}
	dst.GroupVariables = map[string][]gitlab.Variable{
		"project_k": {{Key: "DEPLOY"}, {Key: "COVERED", EnvironmentScope: "production"}},
	}
	rows, err := migrate(t, src, dst, migrateOptions{verify: true})
	var partial *outcome.PartialError
	if !errors.As(err, &partial) {
		t.Fatalf("err=%v rows=%v", err, rows)
	}
	wantAction(t, rows, "inherited variable", "DEPLOY [production]", "not copied")
	for _, row := range rows {
		if row.Name == "COVERED [production]" {
			t.Fatalf("a covered override is reported: %v", row)
		}
	}
}

// Every project row in JSON carries both IDs, also the one for a default
// branch that differs.
func TestProjectRowsCarryIDs(t *testing.T) {
	src, sp := seedSource(t)
	dst := seedDestination(t)
	if _, err := migrate(t, src, dst, migrateOptions{}); err != nil {
		t.Fatal(err)
	}
	dp := dst.Project("project_k/deployments/region-a")
	dp.DefaultBranch = "elsewhere"
	rows, err := migrate(t, src, dst, migrateOptions{verify: true})
	var partial *outcome.PartialError
	if !errors.As(err, &partial) {
		t.Fatalf("err=%v rows=%v", err, rows)
	}
	seen := 0
	for _, row := range rows {
		if row.Object != "project" {
			continue
		}
		seen++
		if row.SourceID != sp.ID || row.DestinationID != dp.ID {
			t.Errorf("project row without its IDs: %+v", row)
		}
	}
	if seen == 0 {
		t.Fatalf("no project row: %v", rows)
	}
}
