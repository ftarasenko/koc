package gitlabcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/ftarasenko/koc/internal/auth"
	"github.com/ftarasenko/koc/internal/gitlab"
	outcome "github.com/ftarasenko/koc/internal/migration"
	"github.com/ftarasenko/koc/internal/output"
)

const migrateLong = `Move one project from the source GitLab to the destination GitLab.

Branches and tags are pushed with ci.skip to suppress branch pipelines. Updates
to branches with open merge requests are refused because ci.skip does not
suppress their merge-request pipelines. The destination must not have broader
visibility than the source.
Then the project's settings are carried over: CI/CD variables, protected
branches and tags (role-based rules), pipeline schedules, deploy keys and direct
members. Running it again fills missing objects. Differing existing variables and member
access are preserved unless --overwrite-variables or --overwrite-members is set;
otherwise the run exits 3 to report the remaining work.

A branch that exists on the destination is updated only by fast-forward; a
diverged branch stops the command before anything is written, unless it is named
in --overwrite-branch. Forced updates use the observed destination commit as a
lease. A wildcard protection that blocks force pushes is never relaxed.
All refs are pushed atomically; unsupported servers fail safely. A tag
that differs always stops it.

Not carried over: merge requests, issues and their history (GitLab's file
export cannot be imported more than two minor versions later), CI job logs and
artifacts, webhooks (their URLs point at the source's surroundings), the
values of hidden variables, which GitLab never returns, and members that are
access-token bots or blocked on the source. Each is reported.

A member whose user is missing or inactive on the destination is left out too,
but that is required work: the run exits 3 so it is not mistaken for complete.

--verify checks a finished move: it writes nothing, lists only what the run
would still change (and conflicts), and exits non-zero if there is any. What is
never carried over, such as issue history, does not count. Hidden variable
values cannot be verified and count as incomplete work (exit 3).

Pipeline schedules are created inactive: their owner becomes the destination
token's user. Pass --activate-schedules to keep the active ones active.

Inherited group and instance variables are checked by key and environment
scope. Missing keys and inventories the token cannot read count as incomplete.
Pipeline triggers and the CI job token allowlist must be recreated manually.
Use each GitLab instance's external URL: clone and LFS repository URLs must
match the configured scheme and host, including the port.

With -f json, project and schedule rows include SourceID and DestinationID.
A null destination ID means no mapping is available. Update external consumers
of schedule IDs after migration. Verification still prints differences only.

Needs the git binary on PATH.`

const migrateExample = `  export GITLAB_SRC_URL=https://gitlab-old.example.com GITLAB_SRC_TOKEN=...
  export GITLAB_URL=https://gitlab.example.com GITLAB_TOKEN=...
  koc gitlab project migrate --name region-a --namespace project_k/deployments --dry-run
  koc gitlab project migrate --name region-a --namespace project_k/deployments`

type migrateOptions struct {
	name               string
	namespace          string
	dstNamespace       string
	overwrite          []string
	overwriteVariables bool
	overwriteMembers   bool
	dryRun             bool
	verify             bool
	activateSchedules  bool
	workDir            string
}

func newProjectMigrateCommand(a *auth.Options, o *output.Options, src, dst *endpointFlags) *cobra.Command {
	var opts migrateOptions
	cmd := &cobra.Command{
		Use:     "migrate --name <project> --namespace <group>",
		Short:   "Move a project with its settings to another GitLab instance",
		Long:    migrateLong,
		Example: migrateExample,
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.Validate(); err != nil {
				return err
			}
			srcClient, err := src.client(a, "source")
			if err != nil {
				return err
			}
			dstClient, err := dst.client(a, "destination")
			if err != nil {
				return err
			}
			env := migrateEnv{src: srcClient, dst: dstClient, git: gitlab.Git{Debug: a.Debug}}
			return runProjectMigrate(cmd.Context(), env, o, opts, cmd.OutOrStdout())
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&opts.name, "name", "", "project path on both instances (required)")
	fl.StringVar(&opts.namespace, "namespace", "", "group of the project on the source (required)")
	fl.StringVar(&opts.dstNamespace, "dst-namespace", "", "group on the destination (default: --namespace); it must exist")
	fl.StringSliceVar(&opts.overwrite, "overwrite-branch", nil,
		"force-push this branch where it has diverged on the destination (repeatable)")
	fl.BoolVar(&opts.dryRun, "dry-run", false, "report what would change without writing to the destination")
	fl.BoolVar(&opts.overwriteVariables, "overwrite-variables", false, "replace differing existing destination variable values and attributes")
	fl.BoolVar(&opts.overwriteMembers, "overwrite-members", false, "replace differing existing destination member access and expiry")
	fl.BoolVar(&opts.verify, "verify", false, "write nothing; list what still differs from the source and fail if anything does")
	fl.BoolVar(&opts.activateSchedules, "activate-schedules", false, "create schedules active when they are active on the source")
	fl.StringVar(&opts.workDir, "work-dir", "", "directory for the temporary mirror clone (default: system temp)")
	_ = cmd.MarkFlagRequired("name")
	_ = cmd.MarkFlagRequired("namespace")
	return cmd
}

// migrateEnv is what runProjectMigrate talks to; tests build it over fakes.
type migrateEnv struct {
	src, dst *gitlab.Client
	git      gitlab.Git
}

var migrateColumns = []string{"Object", "Name", "Action", "Detail"}

// migration is one run's state: the rows it reports and what it found.
type migration struct {
	env              migrateEnv
	opts             migrateOptions
	rows             [][]any
	jsonIDs          bool
	projectRow       int
	srcProj          *gitlab.Project
	dstProj          *gitlab.Project // nil until it exists
	fresh            bool
	priorProtections map[string]bool
	mirror           string
	// gaps are the rows of required work left undone, by index.
	gaps map[int]bool
}

func (m *migration) row(object, name, action, detail string) {
	row := []any{object, name, action, detail}
	if m.jsonIDs {
		row = append(row, nil, nil)
	}
	m.rows = append(m.rows, row)
	if object == "project" && m.srcProj != nil {
		m.mapIDs(len(m.rows)-1, m.srcProj.ID, m.dstID())
	}
}

func (m *migration) mapIDs(index, src, dst int) {
	if !m.jsonIDs {
		return
	}
	m.rows[index][4] = src
	if dst > 0 {
		m.rows[index][5] = dst
	}
}

// gap reports required work that was not done, which makes the run partial.
func (m *migration) gap(object, name, detail string) {
	if m.gaps == nil {
		m.gaps = map[int]bool{}
	}
	m.gaps[len(m.rows)] = true
	m.row(object, name, "not copied", detail)
}

func (m *migration) pending(verb string) string {
	if m.opts.dryRun {
		return m.act(verb)
	}
	return "pending " + verb
}

func (m *migration) complete(kind string) {
	for _, r := range m.rows {
		action, _ := r[2].(string)
		if verb, ok := strings.CutPrefix(action, "pending "); ok && r[0] == kind {
			r[2] = m.act(verb)
		}
	}
}

// act names an action in the tense of the run: "would create" or "created".
func (m *migration) act(verb string) string {
	if m.opts.dryRun {
		return "would " + verb
	}
	switch verb {
	case "overwrite":
		return "overwritten"
	case "add":
		return "added"
	case "copy":
		return "copied"
	}
	if strings.HasSuffix(verb, "e") {
		return verb + "d"
	}
	return verb + "ed"
}

// runProjectMigrate plans every ref before the first write, so a conflict stops
// the run with nothing written and --dry-run shows the same plan.
func runProjectMigrate(ctx context.Context, env migrateEnv, o *output.Options, opts migrateOptions, w io.Writer) error {
	cols := migrateColumns
	if o.Format == output.FormatJSON {
		cols = append(slices.Clone(cols), "SourceID", "DestinationID")
	}
	if err := o.CheckColumns(cols...); err != nil {
		return err
	}
	if opts.dstNamespace == "" {
		opts.dstNamespace = opts.namespace
	}
	opts.dryRun = opts.dryRun || opts.verify
	m := &migration{env: env, opts: opts, jsonIDs: o.Format == output.FormatJSON}
	err := m.run(ctx)
	if m.mirror != "" {
		_ = os.RemoveAll(filepath.Dir(m.mirror))
	}
	if opts.verify {
		var diff [][]any
		for i, r := range m.rows {
			if a := fmt.Sprint(r[2]); strings.HasPrefix(a, "would ") || a == "conflict" || m.gaps[i] {
				diff = append(diff, r)
			}
		}
		m.rows = diff
		fmt.Fprintf(os.Stderr, "%d difference(s) from the source\n", len(m.rows))
		if err == nil && len(m.rows) > 0 {
			err = &outcome.PartialError{Count: len(m.rows)}
		}
	} else if err == nil && !opts.dryRun && len(m.gaps) > 0 {
		err = &outcome.PartialError{Count: len(m.gaps)}
	}
	if len(m.rows) > 0 {
		if werr := o.WriteList(w, output.Table{Columns: cols, Rows: m.rows}); werr != nil && err == nil {
			err = werr
		}
	}
	return err
}

func (m *migration) run(ctx context.Context) error {
	if err := m.checkVersions(ctx); err != nil {
		return err
	}
	srcPath := m.opts.namespace + "/" + m.opts.name
	sp, err := m.env.src.Project(ctx, srcPath)
	if err != nil {
		return fmt.Errorf("source project %s: %w", srcPath, err)
	}
	m.srcProj = sp

	ns, err := m.env.dst.Namespace(ctx, m.opts.dstNamespace)
	if err != nil {
		return fmt.Errorf("destination group %s (it is created by the installer, not by koc): %w", m.opts.dstNamespace, err)
	}
	dstPath := m.opts.dstNamespace + "/" + m.opts.name
	dp, err := m.env.dst.Project(ctx, dstPath)
	switch {
	case err == nil:
		if err := m.acceptDestination(dp, dstPath); err != nil {
			return err
		}
		m.row("project", dstPath, "exists", "reused")
	case gitlab.IsNotFound(err):
		m.row("project", dstPath, m.pending("create"), "settings copied from "+srcPath)
	default:
		return fmt.Errorf("destination project %s: %w", dstPath, err)
	}

	m.projectRow = len(m.rows) - 1
	m.mapIDs(m.projectRow, sp.ID, m.dstID())
	if m.opts.verify {
		m.verifyProjectSettings()
	}
	if err := m.snapshotProtections(ctx); err != nil {
		return err
	}
	updates, err := m.planRefs(ctx)
	if err != nil {
		return err
	}
	if err := m.checkMergeRequests(ctx, updates); err != nil {
		return err
	}
	lfs, err := m.planLFS(ctx)
	if err != nil {
		return err
	}
	m.reportNotCopied(ctx)
	m.checkContent(ctx)

	if m.dstProj == nil {
		if m.opts.dryRun {
			return m.planMetadata(ctx)
		}
		if err := m.createProject(ctx, ns.ID, dstPath); err != nil {
			return err
		}
	}
	if !m.opts.dryRun {
		// GitLab refuses a push whose LFS pointers name objects it does not hold
		if err := gitlab.CopyLFS(ctx, m.env.src, m.env.dst, m.env.src.GitRemote(m.srcProj).URL,
			m.env.dst.GitRemote(m.dstProj).URL, lfs, filepath.Dir(m.mirror)); err != nil {
			return fmt.Errorf("copying LFS objects: %w", err)
		}
		m.complete("lfs")
		if err := m.push(ctx, updates); err != nil {
			return err
		}
	}
	if err := m.setDefaultBranch(ctx); err != nil {
		return err
	}
	return m.planMetadata(ctx)
}

func (m *migration) checkVersions(ctx context.Context) error {
	sv, err := m.env.src.Version(ctx)
	if err != nil {
		return fmt.Errorf("source gitlab version: %w", err)
	}
	dv, err := m.env.dst.Version(ctx)
	if err != nil {
		return fmt.Errorf("destination gitlab version: %w", err)
	}
	if compareVersions(sv, dv) > 0 {
		return fmt.Errorf("source GitLab %s is newer than destination %s; moving a project to an older GitLab is not supported", sv, dv)
	}
	return nil
}

// compareVersions orders "major.minor.patch[-suffix]" strings numerically.
func compareVersions(a, b string) int {
	pa, pb := versionParts(a), versionParts(b)
	for i := range pa {
		if pa[i] != pb[i] {
			if pa[i] < pb[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

func versionParts(v string) [3]int {
	var out [3]int
	v, _, _ = strings.Cut(v, "-")
	for i, p := range strings.SplitN(v, ".", 3) {
		out[i], _ = strconv.Atoi(p)
	}
	return out
}

// planRefs mirrors the source and decides, per branch and tag, what the push
// does. It fails, after reporting every ref, when any ref conflicts.
func (m *migration) planRefs(ctx context.Context) ([]gitlab.RefUpdate, error) {
	tmp, err := os.MkdirTemp(m.opts.workDir, "koc-gitlab-migrate-")
	if err != nil {
		return nil, err
	}
	m.mirror = filepath.Join(tmp, "src.git")
	if err := m.env.git.Mirror(ctx, m.env.src.GitRemote(m.srcProj), m.mirror); err != nil {
		return nil, fmt.Errorf("cloning the source repository: %w", err)
	}
	srcRefs, err := m.env.git.LocalRefs(ctx, m.mirror)
	if err != nil {
		return nil, err
	}
	dstRefs := map[string]string{}
	if m.dstProj != nil {
		if dstRefs, err = m.env.git.LsRemote(ctx, m.env.dst.GitRemote(m.dstProj)); err != nil {
			return nil, fmt.Errorf("listing the destination repository: %w", err)
		}
	}
	m.fresh = len(dstRefs) == 0
	overwrite := map[string]bool{}
	for _, b := range m.opts.overwrite {
		overwrite["refs/heads/"+b] = true
	}

	var updates []gitlab.RefUpdate
	var conflicts int
	for _, ref := range sortedKeys(srcRefs) {
		kind, name := refKind(ref)
		sha, have := srcRefs[ref], dstRefs[ref]
		switch {
		case have == "":
			updates = append(updates, gitlab.RefUpdate{Ref: ref})
			m.row(kind, name, m.pending("create"), short(sha))
		case have == sha:
			m.row(kind, name, "up to date", short(sha))
		case kind == "branch" && overwrite[ref]:
			updates = append(updates, gitlab.RefUpdate{Ref: ref, Force: true, ExpectedSHA: have})
			m.row(kind, name, m.pending("overwrite"), short(have)+" -> "+short(sha)+" (--overwrite-branch)")
		case kind == "branch":
			ff, err := m.env.git.IsAncestor(ctx, m.mirror, have, sha)
			if err != nil {
				return nil, err
			}
			if ff {
				updates = append(updates, gitlab.RefUpdate{Ref: ref})
				m.row(kind, name, m.pending("update"), short(have)+" -> "+short(sha)+" (fast-forward)")
			} else {
				conflicts++
				m.row(kind, name, "conflict", "diverged on the destination; pass --overwrite-branch "+name+" to replace it")
			}
		default:
			conflicts++
			m.row(kind, name, "conflict", "the destination tag points elsewhere ("+short(have)+")")
		}
	}
	for _, ref := range sortedKeys(dstRefs) {
		if _, ok := srcRefs[ref]; !ok {
			kind, name := refKind(ref)
			m.row(kind, name, "kept", "exists only on the destination")
		}
	}
	if conflicts > 0 && !m.opts.verify {
		return nil, fmt.Errorf("%d ref(s) conflict with the destination; nothing was written", conflicts)
	}
	return updates, nil
}

func refKind(ref string) (string, string) {
	if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok {
		return "branch", name
	}
	return "tag", strings.TrimPrefix(ref, "refs/tags/")
}

func short(sha string) string {
	if len(sha) > 8 {
		return sha[:8]
	}
	return sha
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// projectSettings are the source attributes a new project inherits. Identity,
// statistics, URLs and instance-local IDs are left out.
var projectSettings = []string{
	"description", "visibility", "topics",
	"merge_method", "squash_option", "remove_source_branch_after_merge",
	"only_allow_merge_if_pipeline_succeeds", "only_allow_merge_if_all_discussions_are_resolved",
	"allow_merge_on_skipped_pipeline", "merge_commit_template", "squash_commit_template",
	"issues_access_level", "repository_access_level", "merge_requests_access_level",
	"forking_access_level", "wiki_access_level", "builds_access_level", "snippets_access_level",
	"pages_access_level", "container_registry_access_level", "analytics_access_level",
	"ci_config_path", "ci_default_git_depth", "ci_forward_deployment_enabled",
	"auto_cancel_pending_pipelines", "build_timeout", "shared_runners_enabled",
	"keep_latest_artifact", "public_jobs", "lfs_enabled", "request_access_enabled",
}

func (m *migration) createProject(ctx context.Context, namespaceID int, dstPath string) error {
	attrs := map[string]any{
		"name":                   m.srcProj.Name,
		"path":                   m.opts.name,
		"namespace_id":           namespaceID,
		"initialize_with_readme": false,
	}
	for _, k := range projectSettings {
		if v, ok := m.srcProj.Attrs[k]; ok && v != nil {
			attrs[k] = v
		}
	}
	// HEAD must name it before the push: GitLab's first-push worker runs later
	// and resets HEAD to the branch it saw, undoing a default set after the push.
	if b := m.srcProj.DefaultBranch; b != "" {
		attrs["default_branch"] = b
	}
	p, err := m.env.dst.CreateProject(ctx, attrs)
	if err != nil {
		return fmt.Errorf("creating the destination project: %w", err)
	}
	if err := m.acceptDestination(p, dstPath); err != nil {
		return err
	}
	m.complete("project")
	m.mapIDs(m.projectRow, m.srcProj.ID, p.ID)
	return m.snapshotProtections(ctx)
}

// planLFS lists the LFS objects the source's branches and tags point at and
// returns those the destination does not hold.
func (m *migration) planLFS(ctx context.Context) ([]gitlab.LFSObject, error) {
	objs, err := m.env.git.LFSPointers(ctx, m.mirror, []string{"--branches", "--tags"})
	if err != nil || len(objs) == 0 {
		return nil, err
	}
	missing := objs
	if m.dstProj != nil {
		if missing, err = gitlab.MissingLFS(ctx, m.env.dst, m.env.dst.GitRemote(m.dstProj).URL, objs); err != nil {
			return nil, fmt.Errorf("destination LFS store: %w", err)
		}
	}
	if len(missing) == 0 {
		m.row("lfs", fmt.Sprintf("%d object(s)", len(objs)), "up to date", "")
		return nil, nil
	}
	var size int64
	for _, o := range missing {
		size += o.Size
	}
	m.row("lfs", fmt.Sprintf("%d object(s)", len(missing)), m.pending("copy"), fmt.Sprintf("%d bytes", size))
	return missing, nil
}

// push writes the planned refs. A force push to a protected branch that does
// not allow one is let through for that push only.
func (m *migration) push(ctx context.Context, updates []gitlab.RefUpdate) (result error) {
	restore, err := m.unlockForcePush(ctx, updates)
	defer func() {
		// The run's context may already be cancelled (Ctrl-C mid-push); the lock must still come back.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err != nil && len(restore) > 0 {
			last := restore[len(restore)-1]
			check, cancelCheck := context.WithTimeout(rctx, 10*time.Second)
			rules, readErr := m.env.dst.ProtectedBranches(check, m.dstProj.ID)
			cancelCheck()
			if readErr == nil && slices.ContainsFunc(rules, func(rule gitlab.ProtectedBranch) bool { return rule.Name == last && !rule.AllowForcePush }) {
				restore = restore[:len(restore)-1]
			}
		}
		for _, b := range restore {
			if err := m.env.dst.SetForcePush(rctx, m.dstProj.ID, b, false); err != nil {
				undo := fmt.Sprintf("PATCH %s/api/v4/projects/%d/protected_branches/%s with allow_force_push=false", m.env.dst.URL(), m.dstProj.ID, url.PathEscape(b))
				result = errors.Join(result, fmt.Errorf("restoring protection on %s failed: %w; undo: %s", b, err, undo))
				fmt.Fprintf(os.Stderr, "WARNING: restore failed; undo: %s\n", undo)
			}
		}
	}()
	if err != nil {
		return err
	}
	if err := m.env.git.Push(ctx, m.mirror, m.env.dst.GitRemote(m.dstProj), updates); err != nil {
		return fmt.Errorf("pushing to the destination: %w", err)
	}
	m.complete("branch")
	m.complete("tag")
	return nil
}

// protects reports whether a protection rule, possibly a wildcard such as "release/*", covers any of the branches.
func protects(rule string, branches map[string]bool) bool {
	re := regexp.MustCompile("^" + strings.ReplaceAll(regexp.QuoteMeta(rule), `\*`, ".*") + "$")
	for b := range branches {
		if re.MatchString(b) {
			return true
		}
	}
	return false
}

// unlockForcePush allows force pushes on the protected branches the push
// overwrites and returns those it attempted to change, to be locked again.
func (m *migration) unlockForcePush(ctx context.Context, updates []gitlab.RefUpdate) ([]string, error) {
	force := map[string]bool{}
	for _, u := range updates {
		if u.Force {
			_, name := refKind(u.Ref)
			force[name] = true
		}
	}
	if len(force) == 0 {
		return nil, nil
	}
	pbs, err := m.env.dst.ProtectedBranches(ctx, m.dstProj.ID)
	if err != nil {
		return nil, err
	}
	for _, pb := range pbs {
		if !pb.AllowForcePush && strings.Contains(pb.Name, "*") && protects(pb.Name, force) {
			return nil, fmt.Errorf("refusing to relax wildcard protection %s", pb.Name)
		}
	}
	var changed []string
	for _, pb := range pbs {
		if pb.AllowForcePush || !protects(pb.Name, force) {
			continue
		}
		changed = append(changed, pb.Name)
		if err := m.env.dst.SetForcePush(ctx, m.dstProj.ID, pb.Name, true); err != nil {
			return changed, fmt.Errorf("allowing the force push to protected branch %s: %w", pb.Name, err)
		}
	}
	return changed, nil
}

func (m *migration) setDefaultBranch(ctx context.Context) error {
	want := m.srcProj.DefaultBranch
	if want == "" || m.dstProj.DefaultBranch == want {
		return nil
	}
	if m.opts.dryRun {
		m.row("project", m.dstProj.PathWithNamespace, m.act("update"), "default branch "+m.dstProj.DefaultBranch+" -> "+want)
		return nil
	}
	if err := m.env.dst.UpdateProject(ctx, m.dstProj.ID, map[string]any{"default_branch": want}); err != nil {
		return fmt.Errorf("setting the default branch: %w", err)
	}
	m.dstProj.DefaultBranch = want
	m.row("project", m.dstProj.PathWithNamespace, "updated", "default branch "+want)
	return nil
}

// reportNotCopied names what stays behind, so nobody discovers it later.
func (m *migration) reportNotCopied(ctx context.Context) {
	n, err := m.env.src.OpenMergeRequests(ctx, m.srcProj.ID)
	switch {
	case err != nil:
		m.row("merge requests", "", "unchecked", err.Error())
	case n > 0:
		m.row("merge requests", strconv.Itoa(n)+" open", "not copied", "recreate them on the destination if still needed")
	}
	hooks, err := m.env.src.Hooks(ctx, m.srcProj.ID)
	if err != nil {
		m.row("webhook", "", "unchecked", err.Error())
	}
	for _, h := range hooks {
		m.row("webhook", fmt.Sprintf("#%d", h.ID), "not copied", "points at the source's surroundings; recreate if still wanted")
	}
}
